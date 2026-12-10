package cache_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/honestbank/event-driver/event"
	"github.com/honestbank/event-driver/handlers/cache"
	"github.com/honestbank/event-driver/storage"
)

// flakyCallNext fails the first failFirst calls and then succeeds.
type flakyCallNext struct {
	calls     atomic.Int64
	failFirst int64
}

func (n *flakyCallNext) Call(_ context.Context, _ *event.Message) error {
	calls := n.calls.Add(1)
	if calls <= n.failFirst {
		return errors.New("downstream failure")
	}
	return nil
}

// blockingCallNext enters once and blocks until release is closed.
type blockingCallNext struct {
	calls   atomic.Int64
	enter   chan struct{}
	release chan struct{}
	once    sync.Once
}

func (n *blockingCallNext) Call(ctx context.Context, _ *event.Message) error {
	n.calls.Add(1)
	n.once.Do(func() { close(n.enter) })
	select {
	case <-n.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TestCacheMarkerOnlyCommittedAfterSuccess verifies the A5 contract at the cache
// layer: a failed downstream leaves no processed marker, the retry runs the
// downstream again and commits, and a later duplicate is skipped.
func TestCacheMarkerOnlyCommittedAfterSuccess(t *testing.T) {
	ctx := context.Background()
	store := storage.NewInMemoryStore()
	handler := cache.New(store) // default ConflictResolver is SkipOnConflict

	key, source := "order-1", "composed-event"
	msg := event.NewMessage(key, source, `{"order":"x"}`)
	next := &flakyCallNext{failFirst: 1}

	// First attempt: downstream fails -> error propagates, no marker.
	err := handler.Process(ctx, msg, next)
	require.Error(t, err)
	assert.Equal(t, int64(1), next.calls.Load())
	marker, err := store.LookUp(ctx, key, source)
	require.NoError(t, err)
	assert.Nil(t, marker, "no processed marker may remain after a downstream failure")

	// Retry: downstream succeeds -> marker committed.
	require.NoError(t, handler.Process(ctx, msg, next))
	assert.Equal(t, int64(2), next.calls.Load())
	marker, err = store.LookUp(ctx, key, source)
	require.NoError(t, err)
	require.NotNil(t, marker, "marker must be committed after success")

	// Duplicate: cache hit -> SkipOnConflict, downstream not called again.
	require.NoError(t, handler.Process(ctx, msg, next))
	assert.Equal(t, int64(2), next.calls.Load())
}

// TestCacheConcurrentDuplicatesCallDownstreamOnce proves the per-key critical
// section makes concurrent duplicate messages collapse to a single downstream
// invocation even when the first invocation is slow.
func TestCacheConcurrentDuplicatesCallDownstreamOnce(t *testing.T) {
	ctx := context.Background()
	store := storage.NewInMemoryStore()
	handler := cache.New(store)

	next := &blockingCallNext{
		enter:   make(chan struct{}),
		release: make(chan struct{}),
	}
	msg := event.NewMessage("order-concurrent", "composed-event", `{}`)

	const n = 32
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs <- handler.Process(ctx, msg, next)
		}()
	}
	close(start)

	select {
	case <-next.enter:
	case <-time.After(2 * time.Second):
		t.Fatal("leader never entered downstream")
	}
	// Give the remaining goroutines time to queue on the per-key guard.
	time.Sleep(50 * time.Millisecond)
	close(next.release)

	wg.Wait()
	close(errs)
	for err := range errs {
		assert.NoError(t, err)
	}
	assert.Equal(t, int64(1), next.calls.Load(), "concurrent duplicates must reach downstream exactly once")

	marker, err := store.LookUp(ctx, msg.GetKey(), msg.GetSource())
	require.NoError(t, err)
	assert.NotNil(t, marker)
}
