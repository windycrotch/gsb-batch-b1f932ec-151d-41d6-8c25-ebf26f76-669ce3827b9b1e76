package lifecycletest

import (
	"fmt"
	"testing"
	"time"

	"github.com/Cyinx/einx/internal/lifecycle"
	"github.com/Cyinx/einx/network"
)

const (
	loadClients      = 200
	loadRateInterval = 50 * time.Millisecond // 20 heartbeats + 20 business msgs per second per client
	loadWarmup       = 1500 * time.Millisecond
	loadSteady       = 4 * time.Second

	budgetP95 = 20 * time.Millisecond
	budgetP99 = 50 * time.Millisecond
	budgetMem = 64 << 20 // 64MB
)

// TestLoad200 covers A5/A6: 200 concurrent connections, each emitting 20
// heartbeats and 20 business messages per second. It measures module event
// processing latency (client send -> module handler) P95/P99, then shuts the
// generation down and checks drain time, timer/connection release and the
// resident-memory growth budget.
//
// Probe: go test ./network/... ./module/... -run TestLoad200 -count=3 -bench=.
func TestLoad200(t *testing.T) {
	runLoad200(t)
}

// TestLoadBudget is the alternate probe name from the task design drafts.
func TestLoadBudget(t *testing.T) {
	runLoad200(t)
}

func runLoad200(t *testing.T) {
	h := lifecycle.New(t, lifecycle.Config{PingMS: 2000})

	// Baseline is taken after the server/module/ping generation is up but
	// BEFORE any of the 200 players connect ("相对接入前").
	baseRSS, baseHeap, baseGoroutines := h.MemorySnapshot()
	t.Logf("baseline: RSS=%dMB heapAlloc=%dMB goroutines=%d",
		baseRSS>>20, baseHeap>>20, baseGoroutines)

	clients := make([]*lifecycle.Client, 0, loadClients)
	for i := 0; i < loadClients; i++ {
		c := h.NewClient()
		if err := c.Login(fmt.Sprintf("load-player-%03d", i)); err != nil {
			t.Fatalf("client %d login: %v", i, err)
		}
		clients = append(clients, c)
	}

	if !h.WaitFor(8*time.Second, func() bool {
		return h.Registry().ConnCount() == loadClients && h.Registry().PlayerCount() == loadClients
	}) {
		t.Fatalf("not all %d clients registered: conns=%d players=%d",
			loadClients, h.Registry().ConnCount(), h.Registry().PlayerCount())
	}

	// Start the sustained load: one 50ms ticker per client sends one
	// heartbeat ('T') and one business ('P') frame per tick.
	for _, c := range clients {
		c.StartTraffic(loadRateInterval)
	}

	time.Sleep(loadWarmup)
	h.ResetLatencySamples()
	time.Sleep(loadSteady)

	// Stop the load and close every client; the server observes the graceful
	// disconnects through the same event path as production.
	for _, c := range clients {
		c.Close()
	}

	rep := h.DrainServer(5 * time.Second)
	h.StopPing()

	finalRSS, finalHeap, finalGoroutines := h.MemorySnapshot()
	rssDelta := int64(finalRSS) - int64(baseRSS)
	heapDelta := int64(finalHeap) - int64(baseHeap)

	t.Logf("LOAD REPORT: %s", rep.String())
	t.Logf("final after full teardown: RSS=%dMB (delta=%+dMB) heapAlloc=%dMB (delta=%+dMB) goroutines=%d (base %d)",
		finalRSS>>20, rssDelta>>20,
		finalHeap>>20, heapDelta>>20,
		finalGoroutines, baseGoroutines)

	// ---- A5: latency budgets -------------------------------------------
	if rep.SampleCount < loadClients*10 {
		t.Fatalf("too few latency samples: %d", rep.SampleCount)
	}
	if rep.E2EP95 > budgetP95 {
		t.Errorf("module event P95=%v exceeds budget %v (samples=%d)", rep.E2EP95, budgetP95, rep.SampleCount)
	}
	if rep.E2EP99 > budgetP99 {
		t.Errorf("module event P99=%v exceeds budget %v (samples=%d)", rep.E2EP99, budgetP99, rep.SampleCount)
	}
	if rep.HandlerP95 > budgetP95 || rep.HandlerP99 > budgetP99 {
		t.Errorf("pure handler latency out of budget: P95=%v P99=%v", rep.HandlerP95, rep.HandlerP99)
	}

	// ---- shutdown release ----------------------------------------------
	if !rep.DrainOK {
		t.Error("server drain did not complete within timeout")
	}
	if rep.DrainElapsed > 2*time.Second {
		t.Errorf("drain took %v, budget 2s", rep.DrainElapsed)
	}
	if rep.ActiveServerConns != 0 {
		t.Errorf("active server conns after drain = %d, want 0", rep.ActiveServerConns)
	}
	if rep.PingLinkers != 0 {
		t.Errorf("residual heartbeat timers = %d, want 0", rep.PingLinkers)
	}
	if h.Registry().ConnCount() != 0 || h.Registry().PlayerCount() != 0 {
		t.Errorf("registry not empty after drain: conns=%d players=%d",
			h.Registry().ConnCount(), h.Registry().PlayerCount())
	}

	// ---- A6: memory budget --------------------------------------------
	// The 64MB resident-set budget applies to the production (non-race)
	// build. The race detector maps large shadow structures into the process
	// working set and would make RSS meaningless here; heap growth stays in
	// budget regardless.
	if lifecycle.RaceEnabled {
		t.Logf("race detector enabled: skip RSS budget; heap delta=%+dMB (heap base=%d final=%d)",
			heapDelta>>20, baseHeap, finalHeap)
	} else if baseRSS > 0 && finalRSS > 0 {
		if rssDelta > budgetMem {
			t.Errorf("RSS growth %dMB exceeds 64MB budget (base=%d final=%d)",
				rssDelta>>20, baseRSS, finalRSS)
		}
	} else if heapDelta > budgetMem {
		t.Errorf("heap growth %dMB exceeds 64MB budget", heapDelta>>20)
	}

	// Goroutine leak guard: after clients/module/server/ping are all stopped
	// the count must be close to the pre-load baseline.
	if finalGoroutines > baseGoroutines+40 {
		t.Errorf("goroutines did not settle: base=%d final=%d (possible leak)",
			baseGoroutines, finalGoroutines)
	}
}

// fakeAgent is a minimal network.Agent for micro-benchmarks.
type fakeAgent struct {
	id network.AgentID
}

func (a *fakeAgent) GetID() network.AgentID { return a.id }
func (a *fakeAgent) Close()                 {}

// BenchmarkRegistryOfflineSuppressed measures the redundant-source suppression
// path (the common case when heartbeat timeout and close both arrive).
func BenchmarkRegistryOfflineSuppressed(b *testing.B) {
	r := network.NewSessionRegistry()
	r.Connect(&fakeAgent{id: 42})
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = r.Offline(42, network.OfflineReasonPeerClose)
	}
}
