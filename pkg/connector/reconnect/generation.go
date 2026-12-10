package reconnect

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// Generation is one immutable connection attempt lifecycle. It owns the
// cancellation context for every resource spawned by the attempt (dial calls,
// the table/sync pump, periodic loops) and a WaitGroup for the background
// goroutines that must be stopped before the generation is considered cleaned
// up.
//
// A Generation is created by Session for each effective reconnect. Cancelling
// it propagates to all child operations; Close cancels and then waits for
// tracked goroutines with a bounded timeout so a stuck loop cannot block
// reconnect forever while still being reported.
type Generation struct {
	ID uint64

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	closeOnce sync.Once
	closed    atomic.Bool

	// loopsStarted / loopsFinished are deterministic counters used by tests to
	// prove no background loop outlives its generation.
	loopsStarted  atomic.Int64
	loopsFinished atomic.Int64
}

// NewGeneration creates a generation derived from parent (usually the session
// background context). The returned context is cancelled by Cancel/Close or
// when parent is done.
func NewGeneration(parent context.Context, id uint64) *Generation {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	return &Generation{ID: id, ctx: ctx, cancel: cancel}
}

// Context returns the generation's cancellation context.
func (g *Generation) Context() context.Context { return g.ctx }

// Cancel cancels the generation without waiting for goroutines.
func (g *Generation) Cancel() { g.cancel() }

// Go runs fn as a tracked background loop bound to this generation. The loop
// receives the generation context and is counted for leak verification.
func (g *Generation) Go(fn func(ctx context.Context)) {
	g.loopsStarted.Add(1)
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		defer g.loopsFinished.Add(1)
		fn(g.ctx)
	}()
}

// Wait blocks until all tracked loops have exited.
func (g *Generation) Wait() { g.wg.Wait() }

// Close cancels the generation and waits up to timeout for tracked loops to
// exit. It returns true when every tracked loop stopped; false means a loop
// exceeded the grace period (the caller should record this as a leak rather
// than silently continuing).
func (g *Generation) Close(timeout time.Duration) bool {
	g.closeOnce.Do(func() {
		g.cancel()
		g.closed.Store(true)
	})
	done := make(chan struct{})
	go func() {
		g.wg.Wait()
		close(done)
	}()
	if timeout <= 0 {
		<-done
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// LoopsAlive returns the number of tracked loops that have started but not yet
// finished.
func (g *Generation) LoopsAlive() int64 {
	return g.loopsStarted.Load() - g.loopsFinished.Load()
}

// Closed reports whether Close/Cancel has been invoked.
func (g *Generation) Closed() bool { return g.closed.Load() }
