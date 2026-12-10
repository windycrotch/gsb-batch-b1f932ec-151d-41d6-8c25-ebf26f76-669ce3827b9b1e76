package bench

import (
	"context"
	"os"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elastiflow/pipelines"
	"github.com/elastiflow/pipelines/datastreams"
	"github.com/elastiflow/pipelines/datastreams/sources"
	"github.com/elastiflow/pipelines/datastreams/windower"
)

// This file contains the reproducible local load test and shutdown
// verification for the keyed window aggregation pipeline.
//
// Run the full 30s load test and the 5s cancel-under-load verification with:
//
//	WINDOW_LOADTEST=1 go test ./bench -run 'TestWindowLoad|TestWindowCancelUnderLoad' -v -timeout 10m
//
// The fast shutdown verification runs as part of the normal suite:
//
//	go test -race ./datastreams/windower/
//
// Budget verified by the load test (single key, 5000 elements/s for 30s):
//   - end-to-end window output latency P95 <= 200ms, P99 <= 500ms
//   - peak heap allocation <= 256MB
//   - goroutine count returns to the pre-run level after shutdown
//   - every element is covered by exactly one window batch

// loadEvent is the payload used by the load test: a sequence number and the
// time it was handed to the pipeline, so end-to-end latency can be measured
// at the window output.
type loadEvent struct {
	seq  int
	sent time.Time
}

// loadReport collects latency samples and element counts from window batches.
type loadReport struct {
	mu        sync.Mutex
	latencies []time.Duration
	elements  int
	batches   int
}

func (r *loadReport) observe(batch []loadEvent, now time.Time) {
	oldest := now
	for _, e := range batch {
		if e.sent.Before(oldest) {
			oldest = e.sent
		}
	}
	r.mu.Lock()
	r.latencies = append(r.latencies, now.Sub(oldest))
	r.elements += len(batch)
	r.batches++
	r.mu.Unlock()
}

func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(p*float64(len(sorted))) - 1
	if idx < 0 {
		idx = 0
	}
	return sorted[idx]
}

// memSampler tracks peak heap allocation until stop is closed.
func memSampler(stop <-chan struct{}) (peak *atomic.Uint64, done <-chan struct{}) {
	peak = &atomic.Uint64{}
	d := make(chan struct{})
	go func() {
		defer close(d)
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		var ms runtime.MemStats
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				runtime.ReadMemStats(&ms)
				if ms.HeapAlloc > peak.Load() {
					peak.Store(ms.HeapAlloc)
				}
			}
		}
	}()
	return peak, d
}

// startLoadPipeline builds a single-key tumbling-window pipeline over in.
func startLoadPipeline(
	ctx context.Context,
	in <-chan loadEvent,
	errCh chan error,
	windowDur time.Duration,
) (*pipelines.Pipeline[loadEvent, []loadEvent], <-chan []loadEvent) {
	pl := pipelines.New[loadEvent, []loadEvent](
		ctx,
		sources.FromChannel(in, sources.Params{BufferSize: 4096}),
		errCh,
	)
	out := pl.Stream(func(ds datastreams.DataStream[loadEvent]) datastreams.DataStream[[]loadEvent] {
		keyed := datastreams.KeyBy[loadEvent, string](ds, func(loadEvent) string { return "single-key" })
		return datastreams.Window[loadEvent, string, []loadEvent](
			keyed,
			func(win []loadEvent) ([]loadEvent, error) { return win, nil },
			windower.NewTumbling[loadEvent, string](windowDur),
			datastreams.Params{SegmentName: "load-window", BufferSize: 128},
		)
	})
	return pl, out.Out()
}

// produceLoad sends rate events per second for dur into in, in small bursts
// to stay robust against coarse scheduler timers.
func produceLoad(in chan<- loadEvent, rate int, dur time.Duration) (sent *atomic.Int64) {
	sent = &atomic.Int64{}
	go func() {
		defer close(in)
		const burst = 50
		ticker := time.NewTicker(time.Second / time.Duration(rate/burst))
		defer ticker.Stop()
		deadline := time.Now().Add(dur)
		seq := 0
		for time.Now().Before(deadline) {
			<-ticker.C
			for i := 0; i < burst; i++ {
				seq++
				in <- loadEvent{seq: seq, sent: time.Now()}
				sent.Store(int64(seq))
			}
		}
	}()
	return sent
}

// TestWindowLoad is the 30s, 5000 elements/s, single-key load test. It is
// skipped unless WINDOW_LOADTEST=1 is set.
func TestWindowLoad(t *testing.T) {
	if os.Getenv("WINDOW_LOADTEST") == "" {
		t.Skip("set WINDOW_LOADTEST=1 to run the 30s window load test")
	}
	const (
		rate      = 5000
		duration  = 30 * time.Second
		windowDur = 100 * time.Millisecond
	)

	runtime.GC()
	beforeGoroutines := runtime.NumGoroutine()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1024)
	in := make(chan loadEvent, 4096)

	stopSampler := make(chan struct{})
	peakHeap, samplerDone := memSampler(stopSampler)

	var errCount atomic.Int64
	go func() {
		for range errCh {
			errCount.Add(1)
		}
	}()

	pl, out := startLoadPipeline(ctx, in, errCh, windowDur)
	sent := produceLoad(in, rate, duration)

	report := &loadReport{}
	for batch := range out {
		report.observe(batch, time.Now())
	}

	close(stopSampler)
	<-samplerDone
	pl.Close()
	pl.Wait()
	close(errCh)

	lat := report.latencies
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	p50 := percentile(lat, 0.50)
	p95 := percentile(lat, 0.95)
	p99 := percentile(lat, 0.99)
	peakMB := float64(peakHeap.Load()) / (1024 * 1024)

	t.Logf("load report: sent=%d received=%d batches=%d errors=%d",
		sent.Load(), report.elements, report.batches, errCount.Load())
	t.Logf("latency: p50=%v p95=%v p99=%v", p50, p95, p99)
	t.Logf("memory: peak HeapAlloc=%.1fMB", peakMB)
	t.Logf("goroutines: before=%d after=%d", beforeGoroutines, runtime.NumGoroutine())

	if got, want := report.elements, int(sent.Load()); got != want {
		t.Errorf("element count mismatch: sent %d, received %d", want, got)
	}
	if errCount.Load() != 0 {
		t.Errorf("expected no dropped-element records, got %d", errCount.Load())
	}
	if p95 > 200*time.Millisecond {
		t.Errorf("P95 latency %v exceeds 200ms budget", p95)
	}
	if p99 > 500*time.Millisecond {
		t.Errorf("P99 latency %v exceeds 500ms budget", p99)
	}
	if peakHeap.Load() > 256*1024*1024 {
		t.Errorf("peak HeapAlloc %.1fMB exceeds 256MB budget", peakMB)
	}

	// Goroutines must settle back to the pre-run level after shutdown.
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > beforeGoroutines+2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > beforeGoroutines+2 {
		t.Errorf("goroutines did not settle: before=%d after=%d", beforeGoroutines, n)
	}
}

// TestWindowCancelUnderLoad verifies the shutdown contract under sustained
// load: after cancellation the pipeline stops accepting elements and finishes
// within 2 seconds, with no duplicate deliveries. Skipped unless
// WINDOW_LOADTEST=1 is set.
func TestWindowCancelUnderLoad(t *testing.T) {
	if os.Getenv("WINDOW_LOADTEST") == "" {
		t.Skip("set WINDOW_LOADTEST=1 to run the cancel-under-load verification")
	}
	const (
		rate      = 5000
		runFor    = 5 * time.Second
		windowDur = 100 * time.Millisecond
	)

	beforeGoroutines := runtime.NumGoroutine()
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1024)
	in := make(chan loadEvent, 4096)

	var errCount atomic.Int64
	go func() {
		for range errCh {
			errCount.Add(1)
		}
	}()

	pl, out := startLoadPipeline(ctx, in, errCh, windowDur)
	sent := produceLoad(in, rate, runFor)

	// Cancel in the middle of the load window.
	time.Sleep(runFor / 2)
	cancelStart := time.Now()
	cancel()

	seen := make(map[int]int)
	received := 0
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for batch := range out {
			for _, e := range batch {
				seen[e.seq]++
				received++
			}
		}
	}()
	select {
	case <-drained:
	case <-time.After(2 * time.Second):
		t.Fatal("pipeline did not finish shutdown within 2s of cancellation under load")
	}
	shutdownTook := time.Since(cancelStart)

	pl.Close()
	pl.Wait()
	close(errCh)

	for seq, n := range seen {
		if n != 1 {
			t.Fatalf("element %d delivered %d times under cancellation", seq, n)
		}
	}
	t.Logf("cancel-under-load: sent=%d received=%d errors=%d shutdown=%v goroutines=%d->%d",
		sent.Load(), received, errCount.Load(), shutdownTook, beforeGoroutines, runtime.NumGoroutine())
	if shutdownTook > 2*time.Second {
		t.Errorf("shutdown took %v, budget is 2s", shutdownTook)
	}
}
