package joiner_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/honestbank/event-driver/event"
	"github.com/honestbank/event-driver/handlers"
	"github.com/honestbank/event-driver/handlers/joiner"
	"github.com/honestbank/event-driver/pipeline"
	"github.com/honestbank/event-driver/storage"
)

// countTerminalHandler is a last-in-pipeline handler that counts invocations.
type countTerminalHandler struct {
	calls atomic.Int64
}

func (h *countTerminalHandler) Process(_ context.Context, _ *event.Message, _ handlers.CallNext) error {
	h.calls.Add(1)
	return nil
}

// flakyNext is a CallNext that fails the first failFirst calls.
type flakyNext struct {
	calls     atomic.Int64
	failFirst int64
}

func (n *flakyNext) Call(_ context.Context, _ *event.Message) error {
	calls := n.calls.Add(1)
	if calls <= n.failFirst {
		return errors.New("dispatch failed")
	}
	return nil
}

func orderSourceMessages(key string) []*event.Message {
	return []*event.Message{
		event.NewMessage(key, "order", `{"orderId":"`+key+`"}`),
		event.NewMessage(key, "payment", `{"paymentId":"pay-`+key+`"}`),
		event.NewMessage(key, "inventory", `{"sku":"SKU-`+key+`"}`),
	}
}

// TestJoinerConcurrentDuplicateCompletionDispatchesOnce exercises A2 at the
// joiner layer without the cache: a barrier-released storm of duplicate
// completing events for many orders must produce exactly one downstream call
// per order, and the race detector must report no data race.
func TestJoinerConcurrentDuplicateCompletionDispatchesOnce(t *testing.T) {
	const orders = 16
	const duplicates = 12

	store := storage.NewInMemoryStore()
	biz := &countTerminalHandler{}
	p := pipeline.New().
		WithNextHandler(joiner.New(joiner.MatchAll("order", "payment", "inventory"), store)).
		WithNextHandler(biz)

	start := make(chan struct{})
	var wg sync.WaitGroup
	for o := 0; o < orders; o++ {
		key := fmt.Sprintf("joiner-concurrent-%d", o)
		msgs := orderSourceMessages(key)
		jobs := make([]*event.Message, 0, 3+duplicates)
		jobs = append(jobs, msgs[0], msgs[1], msgs[2])
		for d := 0; d < duplicates; d++ {
			jobs = append(jobs, event.NewMessage(key, "inventory", msgs[2].GetContent()))
		}
		for _, m := range jobs {
			wg.Add(1)
			go func(m *event.Message) {
				defer wg.Done()
				<-start
				_ = p.Process(context.Background(), m)
			}(m)
		}
	}
	close(start)
	wg.Wait()

	assert.Equal(t, int64(orders), biz.calls.Load(), "each order must be dispatched exactly once")
}

// TestJoinerFailedDispatchAllowsRetry verifies A5/A7 at the joiner layer:
// when the downstream call fails the key is not marked completed, so re-sending
// the completing source joins and dispatches again; after a successful
// dispatch a further duplicate is suppressed.
func TestJoinerFailedDispatchAllowsRetryAndDuplicateSuppressed(t *testing.T) {
	ctx := context.Background()
	store := storage.NewInMemoryStore()
	j := joiner.New(joiner.MatchAll("order", "payment", "inventory"), store)
	next := &flakyNext{failFirst: 1}

	key := "joiner-retry"
	msgs := orderSourceMessages(key)
	require.NoError(t, j.Process(ctx, msgs[0], next))
	require.NoError(t, j.Process(ctx, msgs[1], next))

	// First completion: downstream fails.
	err := j.Process(ctx, msgs[2], next)
	require.Error(t, err)
	assert.Equal(t, int64(1), next.calls.Load())

	// Retry the completing event: join again, downstream succeeds.
	require.NoError(t, j.Process(ctx, msgs[2], next))
	assert.Equal(t, int64(2), next.calls.Load())

	// A later duplicate must not dispatch again.
	require.NoError(t, j.Process(ctx, event.NewMessage(key, "inventory", msgs[2].GetContent()), next))
	assert.Equal(t, int64(2), next.calls.Load())

	// The source store still contains all three required sources.
	messages, err := store.LookUpByKey(ctx, key)
	require.NoError(t, err)
	sources := make(map[string]bool, len(messages))
	for _, m := range messages {
		sources[m.GetSource()] = true
	}
	assert.True(t, sources["order"] && sources["payment"] && sources["inventory"])
}
