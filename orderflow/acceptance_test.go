package orderflow_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/honestbank/event-driver/event"
	"github.com/honestbank/event-driver/handlers"
	"github.com/honestbank/event-driver/handlers/cache"
	"github.com/honestbank/event-driver/handlers/joiner"
	"github.com/honestbank/event-driver/pipeline"
	"github.com/honestbank/event-driver/storage"
)

const (
	loadOrders         = 200
	loadSources        = 3
	loadConcurrency    = 20
	p95Budget          = 50 * time.Millisecond
	p99Budget          = 120 * time.Millisecond
	reclaimBudget      = time.Second
	goroutineTolerance = 5
)

func buildFullPipeline(store storage.EventStore, biz handlers.Handler) pipeline.Pipeline {
	return pipeline.New().
		WithNextHandler(joiner.New(joiner.MatchAll("order", "payment", "inventory"), store)).
		WithNextHandler(cache.New(store)).
		WithNextHandler(biz)
}

func bg() context.Context { return context.Background() }

// A1: sequential delivery of all three sources -> exactly one business effect,
// and the joint message contains every arrived source.
func TestA1_SequentialExactlyOnce_AllContent(t *testing.T) {
	store := storage.NewInMemoryStore()
	biz := &bizHandler{}
	p := buildFullPipeline(store, biz)

	key := "A1-order-1"
	for _, m := range sourcesFor(key) {
		if err := p.Process(bg(), m); err != nil {
			t.Fatalf("Process(%s) returned error: %v", m.GetSource(), err)
		}
	}
	if got := biz.success.Load(); got != 1 {
		t.Fatalf("business success count = %d, want 1 (entries=%d)", got, biz.entries.Load())
	}

	composed, err := store.LookUp(bg(), key, "composed-event")
	if err != nil {
		t.Fatal(err)
	}
	if composed == nil {
		t.Fatal("composed-event marker/message not found in store")
	}
	var joint map[string]any
	if err := json.Unmarshal([]byte(composed.GetContent()), &joint); err != nil {
		t.Fatalf("joint content not JSON: %v (%s)", err, composed.GetContent())
	}
	for _, src := range []string{"order", "payment", "inventory"} {
		raw, ok := joint[src]
		if !ok {
			t.Fatalf("joint content missing source %q: %s", src, composed.GetContent())
		}
		if m, ok := raw.(map[string]any); !ok {
			t.Fatalf("source %q content not an object: %#v", src, raw)
		} else if m["orderId"] != key && m["paymentId"] != "pay-"+key && m["sku"] != "SKU-"+key {
			t.Fatalf("source %q content mismatch: %#v", src, m)
		}
	}
	t.Logf("A1 joint content: %s", composed.GetContent())
}

// A2: aggressive concurrent duplicate delivery of the completing source (and
// others) must still produce exactly one business effect per order, both with
// the full joiner+cache wiring and with the joiner alone.
func TestA2_ConcurrentDuplicates_ExactlyOnce(t *testing.T) {
	for _, wiring := range []string{"full", "joiner-only"} {
		t.Run(wiring, func(t *testing.T) {
			const orders = 24
			const dupes = 16

			store := storage.NewInMemoryStore()
			biz := &bizHandler{}
			var p pipeline.Pipeline
			if wiring == "full" {
				p = buildFullPipeline(store, biz)
			} else {
				p = pipeline.New().
					WithNextHandler(joiner.New(joiner.MatchAll("order", "payment", "inventory"), store)).
					WithNextHandler(biz)
			}

			start := make(chan struct{})
			var wg sync.WaitGroup
			for o := 0; o < orders; o++ {
				key := fmt.Sprintf("A2-%s-%d", wiring, o)
				msgs := sourcesFor(key)
				jobs := make([]*event.Message, 0, 3+dupes*2)
				jobs = append(jobs, msgs[0], msgs[1], msgs[2])
				for d := 0; d < dupes; d++ {
					jobs = append(jobs, event.NewMessage(key, "inventory", msgs[2].GetContent()))
					if d%2 == 0 {
						jobs = append(jobs, event.NewMessage(key, "order", msgs[0].GetContent()))
					}
				}
				for _, m := range jobs {
					wg.Add(1)
					go func(m *event.Message) {
						defer wg.Done()
						<-start
						_ = p.Process(bg(), m)
					}(m)
				}
			}
			close(start)
			wg.Wait()

			if got := biz.success.Load(); got != orders {
				t.Errorf("successful business effects = %d, want %d (entries=%d)", got, orders, biz.entries.Load())
			}
			if got := biz.entries.Load(); got != orders {
				t.Errorf("business handler entries = %d, want exactly %d", got, orders)
			}
		})
	}
}

// A3: only a subset of sources arrives -> no join, no business call, no
// composed marker. Out-of-order arrival is handled the same way once complete.
func TestA3_MissingSources_NoEarlyJoin(t *testing.T) {
	store := storage.NewInMemoryStore()
	biz := &bizHandler{}
	p := buildFullPipeline(store, biz)
	key := "A3-partial"

	if err := p.Process(bg(), event.NewMessage(key, "payment", "pay")); err != nil {
		t.Fatal(err)
	}
	if err := p.Process(bg(), event.NewMessage(key, "order", "ord")); err != nil {
		t.Fatal(err)
	}
	if biz.entries.Load() != 0 || biz.success.Load() != 0 {
		t.Fatalf("business called before all sources arrived: entries=%d success=%d", biz.entries.Load(), biz.success.Load())
	}
	if composed, _ := store.LookUp(bg(), key, "composed-event"); composed != nil {
		t.Fatal("composed message synthesized while sources missing")
	}
	sources, err := store.ListSourcesByKey(bg(), key)
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 2 {
		t.Fatalf("persisted sources = %v, want 2", sources)
	}

	// The missing source arrives last (out of the nominal order) -> join once.
	if err := p.Process(bg(), event.NewMessage(key, "inventory", "inv")); err != nil {
		t.Fatal(err)
	}
	if biz.success.Load() != 1 {
		t.Fatalf("after completion success=%d want 1", biz.success.Load())
	}
}

// A4: after a timeout wave, executor/goroutine count returns to the pre-test
// baseline (+/-5) within one second. Covers the concurrency-20 shape and a
// larger 200-job accumulation/reclaim wave, plus cooperative (ctx-aware) work.
func TestA4_Timeout_ExecutorReclaim(t *testing.T) {
	t.Run("20 blocking handlers released", func(t *testing.T) {
		h := &blockingHandler{release: make(chan struct{})}
		p := pipeline.New().WithNextHandler(h)
		before := runtime.NumGoroutine()

		var wg sync.WaitGroup
		for i := 0; i < loadConcurrency; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(bg(), 20*time.Millisecond)
				defer cancel()
				err := p.Process(ctx, event.NewMessage("k", "s", "c"))
				if err == nil || err.Error() != "pipeline timed out" {
					t.Errorf("unexpected timeout error: %v", err)
				}
			}()
		}
		wg.Wait()
		if h.active.Load() != loadConcurrency {
			t.Fatalf("active blockers after timeout = %d, want %d", h.active.Load(), loadConcurrency)
		}

		close(h.release)
		deadline := time.Now().Add(reclaimBudget)
		for runtime.NumGoroutine() > before+goroutineTolerance && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		after := runtime.NumGoroutine()
		t.Logf("goroutines before=%d after=%d active=%d", before, after, h.active.Load())
		if after > before+goroutineTolerance {
			t.Errorf("executor count not reclaimed within %s: before=%d after=%d", reclaimBudget, before, after)
		}
		waitUntil(t, reclaimBudget, func() bool { return h.active.Load() == 0 }, "blocking handlers to exit")
	})

	t.Run("200 timed-out jobs drain after release", func(t *testing.T) {
		h := &blockingHandler{release: make(chan struct{})}
		p := pipeline.New().WithNextHandler(h)
		before := runtime.NumGoroutine()

		jobs := make(chan struct{}, 200)
		for i := 0; i < 200; i++ {
			jobs <- struct{}{}
		}
		close(jobs)

		var wg sync.WaitGroup
		for w := 0; w < loadConcurrency; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range jobs {
					ctx, cancel := context.WithTimeout(bg(), 25*time.Millisecond)
					_ = p.Process(ctx, event.NewMessage("k", "s", "c"))
					cancel()
				}
			}()
		}
		wg.Wait()
		peak := h.active.Load()
		t.Logf("accumulated blocked executors peak/current=%d", peak)
		if peak == 0 {
			t.Fatal("expected blocked executors to accumulate")
		}

		close(h.release)
		deadline := time.Now().Add(reclaimBudget)
		for runtime.NumGoroutine() > before+goroutineTolerance && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		after := runtime.NumGoroutine()
		t.Logf("goroutines before=%d after=%d active=%d", before, after, h.active.Load())
		if after > before+goroutineTolerance {
			t.Errorf("executor count not reclaimed within %s: before=%d after=%d", reclaimBudget, before, after)
		}
		waitUntil(t, reclaimBudget, func() bool { return h.active.Load() == 0 }, "all blocked executors to exit")
	})

	t.Run("ctx-aware long work cancels promptly", func(t *testing.T) {
		h := &blockingHandler{release: make(chan struct{}), ctxAware: true, workDelay: 5 * time.Second}
		p := pipeline.New().WithNextHandler(h)
		before := runtime.NumGoroutine()

		var wg sync.WaitGroup
		for i := 0; i < loadConcurrency; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(bg(), 20*time.Millisecond)
				defer cancel()
				_ = p.Process(ctx, event.NewMessage("k", "s", "c"))
			}()
		}
		wg.Wait()

		// No release is closed: cooperative handlers must exit via ctx cancellation.
		waitUntil(t, reclaimBudget, func() bool { return h.active.Load() == 0 }, "ctx-aware handlers to cancel")
		deadline := time.Now().Add(reclaimBudget)
		for runtime.NumGoroutine() > before+goroutineTolerance && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		after := runtime.NumGoroutine()
		t.Logf("ctx-aware drain: goroutines before=%d after=%d active=%d", before, after, h.active.Load())
		if after > before+goroutineTolerance {
			t.Errorf("goroutines not reclaimed after cancellation: before=%d after=%d", before, after)
		}
	})
}

// A5: a handler error stops later handlers; the order leaves no processed
// marker; retrying the same order succeeds exactly once.
func TestA5_ErrorStopsChain_NoMarker_RetrySucceeds(t *testing.T) {
	t.Run("later handler not invoked after error", func(t *testing.T) {
		failing := &bizHandler{}
		failing.failFirst.Store(1)
		after := &countingTerminal{}
		p := pipeline.New().
			WithNextHandler(failing).
			WithNextHandler(after)

		err := p.Process(bg(), event.NewMessage("k", "s", "c"))
		if !errors.Is(err, errBizFailed) {
			t.Fatalf("expected biz error, got %v", err)
		}
		if after.calls.Load() != 0 {
			t.Fatalf("downstream handler called %d times after upstream error", after.calls.Load())
		}
	})

	t.Run("order retry after business failure", func(t *testing.T) {
		store := storage.NewInMemoryStore()
		biz := &bizHandler{}
		biz.failFirst.Store(1)
		p := buildFullPipeline(store, biz)
		key := "A5-order"

		for _, m := range sourcesFor(key)[:2] {
			if err := p.Process(bg(), m); err != nil {
				t.Fatal(err)
			}
		}
		// First completion: business fails.
		err := p.Process(bg(), sourcesFor(key)[2])
		if !errors.Is(err, errBizFailed) {
			t.Fatalf("expected business failure propagated, got %v", err)
		}
		if biz.success.Load() != 0 {
			t.Fatal("business reported success despite returning error")
		}
		if composed, _ := store.LookUp(bg(), key, "composed-event"); composed != nil {
			t.Fatal("processed marker committed after downstream failure")
		}

		// Retry the same completing event.
		retry := event.NewMessage(key, "inventory", `{"sku":"SKU-A5-order","qty":1}`)
		if err := p.Process(bg(), retry); err != nil {
			t.Fatalf("retry failed: %v", err)
		}
		if got := biz.success.Load(); got != 1 {
			t.Fatalf("retry success count = %d, want 1 (entries=%d)", got, biz.entries.Load())
		}
		if composed, _ := store.LookUp(bg(), key, "composed-event"); composed == nil {
			t.Fatal("processed marker not committed after successful retry")
		}

		// A duplicate after success must not produce a second effect.
		if err := p.Process(bg(), event.NewMessage(key, "inventory", retry.GetContent())); err != nil {
			t.Fatal(err)
		}
		if got := biz.success.Load(); got != 1 {
			t.Fatalf("after duplicate success count = %d, want 1", got)
		}
	})
}

type countingTerminal struct{ calls atomic.Int64 }

func (h *countingTerminal) Process(_ context.Context, _ *event.Message, _ handlers.CallNext) error {
	h.calls.Add(1)
	return nil
}

// A6: the mandated load shape: 200 orders x 3 sources, concurrency 20.
// Reports P50/P95/P99 of per-Process latency and enforces the budgets.
func TestA6_Load_200Orders_3Sources_Concurrency20(t *testing.T) {
	store := storage.NewInMemoryStore()
	biz := &bizHandler{}
	p := buildFullPipeline(store, biz)

	jobs := make([]*event.Message, 0, loadOrders*loadSources)
	for o := 0; o < loadOrders; o++ {
		key := fmt.Sprintf("load-%03d", o)
		jobs = append(jobs, sourcesFor(key)...)
	}
	if len(jobs) != 600 {
		t.Fatalf("jobs = %d want 600", len(jobs))
	}

	runtime.GC()
	jobCh := make(chan *event.Message, len(jobs))
	for _, m := range jobs {
		jobCh <- m
	}
	close(jobCh)

	var (
		wg        sync.WaitGroup
		latMu     sync.Mutex
		latencies = make([]time.Duration, 0, len(jobs))
	)
	wallStart := time.Now()
	for w := 0; w < loadConcurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for m := range jobCh {
				start := time.Now()
				if err := p.Process(bg(), m); err != nil {
					t.Errorf("load Process failed for %s/%s: %v", m.GetKey(), m.GetSource(), err)
					return
				}
				d := time.Since(start)
				latMu.Lock()
				latencies = append(latencies, d)
				latMu.Unlock()
			}
		}()
	}
	wg.Wait()
	wall := time.Since(wallStart)

	p50 := percentile(latencies, 0.50)
	p95 := percentile(latencies, 0.95)
	p99 := percentile(latencies, 0.99)
	var maxD time.Duration
	for _, d := range latencies {
		if d > maxD {
			maxD = d
		}
	}
	t.Logf("A6 wall=%s calls=%d p50=%s p95=%s p99=%s max=%s bizSuccess=%d",
		wall, len(latencies), p50, p95, p99, maxD, biz.success.Load())

	if biz.success.Load() != loadOrders {
		t.Errorf("business successes = %d want %d", biz.success.Load(), loadOrders)
	}
	if p95 > p95Budget {
		t.Errorf("P95 = %s exceeds budget %s", p95, p95Budget)
	}
	if p99 > p99Budget {
		t.Errorf("P99 = %s exceeds budget %s", p99, p99Budget)
	}
}

// A7: a source delivery whose completion attempt times out (blocked business)
// must not poison the order; re-delivering the missing/completing source later
// completes the join and produces exactly one successful business effect.
func TestA7_TimeoutThenRecomplete_ExactlyOnce(t *testing.T) {
	store := storage.NewInMemoryStore()
	biz := &bizHandler{blockFirst: make(chan struct{})}
	p := buildFullPipeline(store, biz)
	key := "A7-order"

	if err := p.Process(bg(), sourcesFor(key)[0]); err != nil {
		t.Fatal(err)
	}
	if err := p.Process(bg(), sourcesFor(key)[1]); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(bg(), 50*time.Millisecond)
	err := p.Process(ctx, sourcesFor(key)[2])
	cancel()
	if err == nil || err.Error() != "pipeline timed out" {
		t.Fatalf("first completion err = %v, want pipeline timed out", err)
	}
	waitUntil(t, time.Second, func() bool { return biz.entries.Load() == 1 }, "first blocked biz entry")
	if biz.success.Load() != 0 {
		t.Fatal("timed-out attempt must not count as a successful business effect")
	}
	if composed, _ := store.LookUp(bg(), key, "composed-event"); composed != nil {
		t.Fatal("marker committed by timed-out attempt")
	}

	// Later the source is re-delivered with a fresh deadline; the order joins.
	if err := p.Process(bg(), event.NewMessage(key, "inventory", `{"sku":"SKU-A7-order","qty":1}`)); err != nil {
		t.Fatalf("recovery processing failed: %v", err)
	}
	if got := biz.success.Load(); got != 1 {
		t.Fatalf("business success after recovery = %d, want exactly 1 (entries=%d)", got, biz.entries.Load())
	}
}

// A8: after a timeout while a handler does not exit by itself, no residual
// executor may persist markers or invoke downstream handlers; and the late
// return of the orphaned handler must not commit an idempotency marker.
func TestA8_NoSideEffectsAfterTimeout(t *testing.T) {
	store := newCountingStore()
	h := &blockingHandler{release: make(chan struct{}), ctxAware: false}
	p := pipeline.New().
		WithNextHandler(joiner.New(joiner.MatchAll("order", "payment", "inventory"), store)).
		WithNextHandler(cache.New(store)).
		WithNextHandler(h)
	key := "A8-order"

	if err := p.Process(bg(), sourcesFor(key)[0]); err != nil {
		t.Fatal(err)
	}
	if err := p.Process(bg(), sourcesFor(key)[1]); err != nil {
		t.Fatal(err)
	}
	persistsBeforeComplete := store.persists.Load()

	ctx, cancel := context.WithTimeout(bg(), 30*time.Millisecond)
	err := p.Process(ctx, sourcesFor(key)[2])
	cancel()
	if err == nil || err.Error() != "pipeline timed out" {
		t.Fatalf("expected timeout, got %v", err)
	}
	waitUntil(t, time.Second, func() bool { return h.entries.Load() == 1 }, "blocked handler entry")

	// Quiet window: the non-cooperative handler is still blocked; counters must
	// not advance due to residual pipeline execution.
	p1 := store.persists.Load()
	e1 := h.entries.Load()
	a1 := h.active.Load()
	time.Sleep(250 * time.Millisecond)
	if p2 := store.persists.Load(); p2 != p1 {
		t.Errorf("Persist calls advanced after timeout: %d -> %d", p1, p2)
	}
	if e2 := h.entries.Load(); e2 != e1 {
		t.Errorf("downstream handler entries advanced after timeout: %d -> %d", e1, e2)
	}
	if h.active.Load() != a1 || h.active.Load() != 1 {
		t.Errorf("blocked handler active = %d, want 1 (a1=%d)", h.active.Load(), a1)
	}
	if composed, _ := store.LookUp(bg(), key, "composed-event"); composed != nil {
		t.Fatal("composed marker present while downstream never succeeded")
	}

	// Release the orphaned handler; even when it returns late, the already
	// unwound cache/joiner must not commit the marker or re-invoke anything.
	close(h.release)
	waitUntil(t, time.Second, func() bool { return h.active.Load() == 0 }, "orphan handler to exit")
	time.Sleep(100 * time.Millisecond)

	if composed, _ := store.LookUp(bg(), key, "composed-event"); composed != nil {
		t.Fatal("composed marker committed after the orphaned handler returned late")
	}
	if got := store.persists.Load(); got != persistsBeforeComplete+1 {
		t.Errorf("total Persist calls = %d, want %d (only the completing source persist)", got, persistsBeforeComplete+1)
	}
	if got := h.entries.Load(); got != 1 {
		t.Errorf("downstream entries = %d, want 1", got)
	}
}
