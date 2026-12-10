package reliability

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// ShutdownReport describes how a shutdown ended.
type ShutdownReport struct {
	// Elapsed is the wall time Shutdown took.
	Elapsed time.Duration
	// Drained is true when every tracked worker/goroutine exited cleanly
	// before the deadline.
	Drained bool
	// TimedOut is true when the deadline elapsed while work was still in
	// flight; that work is left durable (PENDING or an expiring lease) and
	// will be recovered on restart.
	TimedOut bool
	// ActiveAtReturn is the number of tracked operations still active when
	// Shutdown returned.
	ActiveAtReturn int64
}

// Lifecycle coordinates worker startup and bounded graceful shutdown.
//
// Usage:
//
//	lc := reliability.NewLifecycle(ctx)
//	lc.Go(func(ctx context.Context) { outbox.Run(lc) })
//	lc.Go(func(ctx context.Context) { compensator.Run(lc) })
//	...
//	report := lc.Shutdown(ctx, 5*time.Second)
//
// Closing Stop() makes worker loops stop claiming NEW work. In-flight
// operations run under DrainContext(), which is canceled only when the
// shutdown deadline expires (or the parent context is canceled), giving
// handlers the full drain window to finish and persist their result.
type Lifecycle struct {
	rootCtx    context.Context
	rootCancel context.CancelFunc

	drainCtx    context.Context
	drainCancel context.CancelFunc

	stopCh   chan struct{}
	stopOnce sync.Once

	doneCh chan struct{}

	wg     sync.WaitGroup
	active atomic.Int64

	shutdownOnce sync.Once
	doneOnce     sync.Once
}

// NewLifecycle creates a Lifecycle derived from parent. If parent is nil,
// context.Background is used.
func NewLifecycle(parent context.Context) *Lifecycle {
	if parent == nil {
		parent = context.Background()
	}
	rootCtx, rootCancel := context.WithCancel(parent)
	drainCtx, drainCancel := context.WithCancel(rootCtx)
	return &Lifecycle{
		rootCtx:     rootCtx,
		rootCancel:  rootCancel,
		drainCtx:    drainCtx,
		drainCancel: drainCancel,
		stopCh:      make(chan struct{}),
		doneCh:      make(chan struct{}),
	}
}

// Root returns the long-lived context for worker loops. It is canceled when
// the lifecycle is force-stopped or its parent is canceled.
func (l *Lifecycle) Root() context.Context { return l.rootCtx }

// Drain returns the context for in-flight processing. It stays alive until the
// Shutdown deadline expires or the lifecycle is stopped.
func (l *Lifecycle) Drain() context.Context { return l.drainCtx }

// Stop returns a channel that is closed as soon as graceful shutdown begins.
func (l *Lifecycle) Stop() <-chan struct{} { return l.stopCh }

// Done closes when every tracked goroutine/operation has exited.
func (l *Lifecycle) Done() <-chan struct{} { return l.doneCh }

// Active returns the number of currently tracked operations.
func (l *Lifecycle) Active() int64 { return l.active.Load() }

// Track marks one unit of in-flight work; the returned release function must
// be called when the work finishes.
func (l *Lifecycle) Track() (release func()) {
	l.wg.Add(1)
	l.active.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			l.active.Add(-1)
			l.wg.Done()
		})
	}
}

// Go runs fn in a tracked goroutine. fn receives the root context.
func (l *Lifecycle) Go(fn func(ctx context.Context)) {
	release := l.Track()
	go func() {
		defer release()
		fn(l.rootCtx)
	}()
}

// Shutdown begins draining and waits up to timeout for tracked work. Worker
// loops must select on <-l.Stop() to stop claiming new work. The drain
// context is canceled at the deadline so stuck handlers abort and leave
// durable state for recovery. Shutdown always returns at (roughly) timeout
// when the drain does not complete in time.
func (l *Lifecycle) Shutdown(parent context.Context, timeout time.Duration) ShutdownReport {
	start := time.Now()
	if parent == nil {
		parent = context.Background()
	}

	l.shutdownOnce.Do(func() {
		l.stopOnce.Do(func() { close(l.stopCh) })

		// Start the completion waiter only now: tracked workers have been
		// registered via Go/Track before Shutdown is called. Starting a
		// waiter in NewLifecycle would race a zero WaitGroup and close
		// Done() before any worker existed.
		go func() {
			l.wg.Wait()
			l.doneOnce.Do(func() { close(l.doneCh) })
		}()

		// Cancel in-flight work at the deadline.
		deadlineCtx, cancelDeadline := context.WithTimeout(parent, timeout)
		go func() {
			<-deadlineCtx.Done()
			cancelDeadline()
			l.drainCancel()
		}()
		// Cancel the drain early if the caller's parent is canceled.
		go func() {
			select {
			case <-parent.Done():
				l.drainCancel()
			case <-l.stopCh:
			}
		}()
	})

	select {
	case <-l.doneCh:
		l.drainCancel()
		return ShutdownReport{
			Elapsed:        time.Since(start),
			Drained:        true,
			ActiveAtReturn: 0,
		}
	case <-time.After(timeout):
		l.rootCancel()
		l.drainCancel()
		return ShutdownReport{
			Elapsed:        time.Since(start),
			Drained:        false,
			TimedOut:       true,
			ActiveAtReturn: l.active.Load(),
		}
	}
}

// HardStop immediately cancels all contexts without waiting. Used by tests to
// simulate a process kill; durable rows remain and are recovered on restart.
func (l *Lifecycle) HardStop() {
	l.stopOnce.Do(func() { close(l.stopCh) })
	l.rootCancel()
	l.drainCancel()
}
