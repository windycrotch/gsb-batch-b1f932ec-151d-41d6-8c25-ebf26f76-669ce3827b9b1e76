package orderflow_test

import (
	"context"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/honestbank/event-driver/event"
	"github.com/honestbank/event-driver/handlers"
	"github.com/honestbank/event-driver/storage"
)

// ---- counting business handler ----

type bizHandler struct {
	entries  atomic.Int64
	success  atomic.Int64
	failures atomic.Int64

	// failFirst, when > 0, makes the first failFirst invocations return an error.
	failFirst atomic.Int64

	// blockEveryFirst blocks the very first invocation until release is closed
	// or its context is done. Used by timeout/recovery scenarios.
	blockFirst chan struct{}
}

func (b *bizHandler) Process(ctx context.Context, _ *event.Message, _ handlers.CallNext) error {
	n := b.entries.Add(1)
	if b.blockFirst != nil && n == 1 {
		select {
		case <-b.blockFirst:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if remaining := b.failFirst.Load(); remaining > 0 {
		if b.failFirst.CompareAndSwap(remaining, remaining-1) {
			b.failures.Add(1)
			return errBizFailed
		}
	}
	b.success.Add(1)
	return nil
}

var errBizFailed = &bizError{msg: "business failed"}

type bizError struct{ msg string }

func (e *bizError) Error() string { return e.msg }

// ---- blocking handler (timeout/leak scenarios) ----

type blockingHandler struct {
	release   chan struct{}
	active    atomic.Int64
	entries   atomic.Int64
	ctxAware  bool
	workDelay time.Duration
}

func (h *blockingHandler) Process(ctx context.Context, _ *event.Message, _ handlers.CallNext) error {
	h.entries.Add(1)
	h.active.Add(1)
	defer h.active.Add(-1)

	if h.workDelay > 0 {
		timer := time.NewTimer(h.workDelay)
		defer timer.Stop()
		select {
		case <-timer.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	if h.ctxAware {
		select {
		case <-h.release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	<-h.release
	return nil
}

// ---- instrumented store wrapper ----

type countingStore struct {
	*storage.InMemoryStore
	persists atomic.Int64
	lookups  atomic.Int64
}

func newCountingStore() *countingStore {
	return &countingStore{InMemoryStore: storage.NewInMemoryStore()}
}

func (s *countingStore) Persist(ctx context.Context, key, source, content string) error {
	s.persists.Add(1)
	return s.InMemoryStore.Persist(ctx, key, source, content)
}

func (s *countingStore) LookUp(ctx context.Context, key, source string) (*event.Message, error) {
	s.lookups.Add(1)
	return s.InMemoryStore.LookUp(ctx, key, source)
}

// ---- helpers ----

func percentile(latencies []time.Duration, p float64) time.Duration {
	if len(latencies) == 0 {
		return 0
	}
	sorted := make([]time.Duration, len(latencies))
	copy(sorted, latencies)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !cond() {
		t.Fatalf("condition not met within %s: %s", timeout, msg)
	}
}

func sourcesFor(orderID string) []*event.Message {
	return []*event.Message{
		event.NewMessage(orderID, "order", `{"orderId":"`+orderID+`","amount":100}`),
		event.NewMessage(orderID, "payment", `{"paymentId":"pay-`+orderID+`","paid":true}`),
		event.NewMessage(orderID, "inventory", `{"sku":"SKU-`+orderID+`","qty":1}`),
	}
}
