package pipeline_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/honestbank/event-driver/event"
	"github.com/honestbank/event-driver/handlers"
	"github.com/honestbank/event-driver/pipeline"
)

// cancellationAwareHandler unblocks as soon as its context is Canceled and
// records that it observed the cancellation.
type cancellationAwareHandler struct {
	entered  atomic.Int64
	Canceled atomic.Bool
}

func (h *cancellationAwareHandler) Process(ctx context.Context, _ *event.Message, _ handlers.CallNext) error {
	h.entered.Add(1)
	<-ctx.Done()
	h.Canceled.Store(true)
	return ctx.Err()
}

// TestPipelineTimeoutReturnsSentinelAndCancelsContext verifies the timeout
// contract: the caller gets the stable "pipeline timed out" error (wrapping the
// exported sentinel), and a context-aware handler observes cancellation and
// exits instead of lingering.
func TestPipelineTimeoutReturnsSentinelAndCancelsContext(t *testing.T) {
	h := &cancellationAwareHandler{}
	p := pipeline.New().WithNextHandler(h)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	err := p.Process(ctx, event.NewMessage("k", "s", "c"))
	require.Error(t, err)
	assert.True(t, errors.Is(err, pipeline.ErrPipelineTimeout), "expected ErrPipelineTimeout, got %v", err)
	assert.Equal(t, "pipeline timed out", err.Error())

	deadline := time.Now().Add(time.Second)
	for !h.Canceled.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	assert.True(t, h.Canceled.Load(), "handler did not observe context cancellation")
	assert.Equal(t, int64(1), h.entered.Load())
}

// TestPipelineAlreadyCanceledDoesNotStartHandler ensures no executor is
// spawned (and no side effect can run) when the context is already done.
func TestPipelineAlreadyCanceledDoesNotStartHandler(t *testing.T) {
	h := &cancellationAwareHandler{}
	p := pipeline.New().WithNextHandler(h)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := p.Process(ctx, event.NewMessage("k", "s", "c"))
	require.Error(t, err)
	assert.True(t, errors.Is(err, pipeline.ErrPipelineTimeout), "expected ErrPipelineTimeout, got %v", err)
	assert.Equal(t, int64(0), h.entered.Load(), "handler must not start for an already-Canceled context")
}
