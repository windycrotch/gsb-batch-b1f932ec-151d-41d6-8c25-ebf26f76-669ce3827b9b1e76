package shutdowntest

import (
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/Cyinx/einx/internal/lifecycle"
	"github.com/Cyinx/einx/network"
)

// TestShutdownDrain covers A4/A8 (and the resource-release half of A6):
//   - with 40 live heartbeating connections plus a concurrent dial storm at
//     shutdown time, CloseAndWait must stop accepting, reject/fence in-flight
//     accepts, close every connection and delete every heartbeat timer within
//     2 seconds;
//   - after shutdown the listen address refuses new connections;
//   - during a quiet period longer than several heartbeat periods no further
//     offline callback or timer activity appears.
//
// Probe: go test ./module/... -run TestShutdownDrain -count=5
func TestShutdownDrain(t *testing.T) {
	h := lifecycle.New(t, lifecycle.Config{PingMS: 80})

	const n = 40
	clients := make([]*lifecycle.Client, 0, n)
	for i := 0; i < n; i++ {
		c := h.NewClient()
		if err := c.Login(fmt.Sprintf("shutdown-player-%02d", i)); err != nil {
			t.Fatalf("client %d login: %v", i, err)
		}
		clients = append(clients, c)
	}
	if !h.WaitFor(5*time.Second, func() bool {
		return h.Registry().ConnCount() == n && h.Registry().PlayerCount() == n
	}) {
		t.Fatalf("clients not registered: conns=%d players=%d",
			h.Registry().ConnCount(), h.Registry().PlayerCount())
	}
	for _, c := range clients {
		c.StartTraffic(50 * time.Millisecond) // 20 heartbeats + 20 business/s
	}
	time.Sleep(600 * time.Millisecond)

	// Concurrent in-flight accept storm while shutdown begins.
	var stormWG sync.WaitGroup
	stopStorm := make(chan struct{})
	var stormOK, stormFail int64
	var stormMu sync.Mutex
	for g := 0; g < 8; g++ {
		stormWG.Add(1)
		go func() {
			defer stormWG.Done()
			for {
				select {
				case <-stopStorm:
					return
				default:
				}
				conn, err := net.DialTimeout("tcp", h.Addr(), 100*time.Millisecond)
				if err != nil {
					stormMu.Lock()
					stormFail++
					stormMu.Unlock()
					continue
				}
				stormMu.Lock()
				stormOK++
				stormMu.Unlock()
				// Close immediately; if the server is already shutting down the
				// accept is rejected and the socket closed server-side.
				_ = conn.Close()
			}
		}()
	}

	rep := h.DrainServer(2 * time.Second)
	close(stopStorm)
	stormWG.Wait()

	t.Logf("shutdown drain report: %s", rep.String())
	t.Logf("accept storm: dialOK=%d dialFailed=%d", stormOK, stormFail)

	if !rep.DrainOK {
		t.Fatal("DrainServer did not complete within 2s")
	}
	if rep.DrainElapsed > 2*time.Second {
		t.Fatalf("shutdown drain elapsed=%v exceeds 2s budget", rep.DrainElapsed)
	}
	if !rep.ModuleStopped {
		t.Fatal("module event loop did not stop")
	}
	if rep.ActiveServerConns != 0 {
		t.Fatalf("server still tracks %d connections after drain", rep.ActiveServerConns)
	}
	if rep.PingLinkers != 0 || network.PingLinkerCount() != 0 {
		t.Fatalf("heartbeat timers residual: report=%d global=%d", rep.PingLinkers, network.PingLinkerCount())
	}
	if h.Registry().ConnCount() != 0 || h.Registry().PlayerCount() != 0 {
		t.Fatalf("online set not converged to empty: conns=%d players=%d",
			h.Registry().ConnCount(), h.Registry().PlayerCount())
	}

	// A8: no new connection may be accepted after shutdown.
	conn, err := net.DialTimeout("tcp", h.Addr(), 500*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		t.Fatal("dial to shut-down server succeeded; new connection was accepted")
	}
	t.Logf("post-shutdown dial correctly rejected: %v", err)

	// A8 quiet period: ping interval is 80ms, wait well beyond several
	// periods; callback counters and timer gauge must stay frozen.
	offlineBefore := h.Registry().OfflineCallbacks()
	staleBefore := h.Registry().StaleFenced()
	dupBefore := h.Registry().DuplicateSuppressed()
	time.Sleep(500 * time.Millisecond)
	if got := h.Registry().OfflineCallbacks(); got != offlineBefore {
		t.Fatalf("offline callbacks increased after shutdown: %d -> %d", offlineBefore, got)
	}
	if got := h.Registry().StaleFenced(); got != staleBefore {
		t.Fatalf("stale counter changed after shutdown: %d -> %d", staleBefore, got)
	}
	if got := h.Registry().DuplicateSuppressed(); got != dupBefore {
		t.Fatalf("duplicate counter changed after shutdown: %d -> %d", dupBefore, got)
	}
	if network.PingLinkerCount() != 0 {
		t.Fatalf("heartbeat timers reappeared after quiet period: %d", network.PingLinkerCount())
	}

	// Release test clients and the global ping supervisor, then check the
	// process has no leaked goroutines/resources.
	h.CloseClients()
	h.StopPing()
	rss, heap, goroutines := h.MemorySnapshot()
	t.Logf("post-teardown: goroutines=%d RSS=%dMB heapAlloc=%dMB", goroutines, rss>>20, heap>>20)
	if goroutines > rep.GoroutineBase+40 {
		t.Fatalf("goroutine leak after shutdown: base=%d end=%d", rep.GoroutineBase, goroutines)
	}
}
