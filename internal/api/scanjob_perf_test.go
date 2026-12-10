package api

import (
	"context"
	"net/http"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/291-Group/LAN-Orangutan/internal/auth"
	"github.com/291-Group/LAN-Orangutan/internal/config"
	"github.com/291-Group/LAN-Orangutan/internal/storage"
)

// newPerfHandler builds a handler in a retry-cleaned temp directory so the
// test itself does not fail inside t.TempDir's one-shot removal on Windows.
func newPerfHandler(t *testing.T, devices int) (*Handler, *storage.Storage) {
	t.Helper()
	dir := testDataDir(t)
	store, err := storage.New(filepath.Join(dir, "devices.json"), filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Storage.DataDir = dir
	authn, _ := auth.New("", time.Hour)
	h := NewHandler(store, cfg, authn)
	h.exec = newFakeExecutor(devices)
	return h, store
}

// percentile returns the value below which pct of the samples fall.
func percentile(samples []time.Duration, pct float64) time.Duration {
	sorted := append([]time.Duration(nil), samples...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	idx := int(float64(len(sorted)-1) * pct)
	return sorted[idx]
}

// On a 500-device inventory the progress endpoint must stay cheap: it only
// copies a handful of counters and the per-network summary, never the device
// list, so its P95 stays well inside the 50ms budget.
func TestProgressEndpointP95UnderBudgetWith500Devices(t *testing.T) {
	const devices = 500
	h, _ := newPerfHandler(t, devices)

	if code, _ := startScanThroughAPI(h, "192.0.2.0/24"); code != http.StatusOK {
		t.Fatal("start failed")
	}
	waitForScanStarted(t, h.exec.(*fakeExecutor))

	// Warm the path, then measure.
	for i := 0; i < 20; i++ {
		_ = progressOf(h)
	}
	const samples = 300
	latencies := make([]time.Duration, 0, samples)
	for i := 0; i < samples; i++ {
		start := time.Now()
		_ = progressOf(h)
		latencies = append(latencies, time.Since(start))
	}

	fake := h.exec.(*fakeExecutor)
	close(fake.gate)
	waitFor(t, "done", func() bool { return progressOf(h).Status == "done" })

	p95 := percentile(latencies, 0.95)
	max := latencies[0]
	for _, d := range latencies[1:] {
		if d > max {
			max = d
		}
	}
	t.Logf("progress endpoint: p95=%v max=%v over %d samples", p95, max, samples)
	if p95 > 50*time.Millisecond {
		t.Fatalf("progress P95 = %v, budget 50ms", p95)
	}
}

// The time from an accepted cancel to progress reading a non-running status
// must have a P95 under one second. Because requestCancel flips the status
// synchronously, the observed latency is just handler overhead.
func TestCancelToNonRunningP95UnderBudget(t *testing.T) {
	const iterations = 25
	latencies := make([]time.Duration, 0, iterations)

	for i := 0; i < iterations; i++ {
		fake := newFakeExecutor(10)
		h, _ := newJobTestAPI(t, fake)

		if code, _ := startScanThroughAPI(h, "192.0.2.0/24"); code != http.StatusOK {
			t.Fatal("start failed")
		}
		waitForScanStarted(t, fake)

		start := time.Now()
		if code, _ := h.serveJSON(http.MethodPost, "/api/scan/cancel"); code != http.StatusOK {
			t.Fatalf("cancel = %d", code)
		}
		// The first progress read after the accepted cancel must be non-running.
		if p := progressOf(h); p.Status == "running" {
			t.Fatal("progress still running immediately after cancel")
		}
		latencies = append(latencies, time.Since(start))

		waitFor(t, "cancelled", func() bool { return progressOf(h).Status == "cancelled" })
	}

	p95 := percentile(latencies, 0.95)
	t.Logf("cancel-to-non-running: p95=%v over %d iterations", p95, iterations)
	if p95 > time.Second {
		t.Fatalf("cancel-to-non-running P95 = %v, budget 1s", p95)
	}
	// The stricter acceptance line is two seconds for every individual read.
	for i, d := range latencies {
		if d > 2*time.Second {
			t.Fatalf("iteration %d took %v to leave running, hard budget 2s", i, d)
		}
	}
}

// The scan must stop within five seconds of the shutdown context being
// cancelled: the nmap child is killed by the context and no commit is awaited
// for a discarded job.
func TestShutdownStopsWithinFiveSeconds(t *testing.T) {
	fake := newFakeExecutor(10)
	h, _ := newJobTestAPI(t, fake)

	ctx, cancel := context.WithCancel(context.Background())
	h.SetScanContext(ctx)

	if code, _ := startScanThroughAPI(h, "192.0.2.0/24"); code != http.StatusOK {
		t.Fatal("start failed")
	}
	waitForScanStarted(t, fake)

	start := time.Now()
	cancel()
	waitFor(t, "cancelled", func() bool { return progressOf(h).Status == "cancelled" })
	statusLatency := time.Since(start)

	done := make(chan struct{})
	go func() {
		h.WaitForScans()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("scan goroutine did not unwind within 5s of shutdown")
	}
	total := time.Since(start)
	t.Logf("shutdown: status non-running in %v, goroutine unwound in %v", statusLatency, total)
	if total > 5*time.Second {
		t.Fatalf("shutdown unwind took %v, budget 5s", total)
	}
}
