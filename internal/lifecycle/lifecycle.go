// Package lifecycle coordinates process-wide graceful shutdown.
//
// A single Lifecycle is created when the MCP server starts and is shared with
// the meta-tool handlers. While the server is running, handlers "begin" a unit
// of work and "end" it once finished. When the process receives a termination
// signal, BeginShutdown flips the lifecycle into the shutting-down state:
//
//   - new work is rejected immediately with ErrServerShuttingDown, so no new
//     batch/execute requests are accepted;
//   - work already in flight is allowed to finish naturally or converge via
//     its own timeouts;
//   - Wait blocks until all in-flight work has ended, allowing the caller to
//     bound the drain with its own deadline before forcing an exit.
package lifecycle

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
)

// ErrServerShuttingDown is returned by Begin (and surfaced through
// meta-tool results) once BeginShutdown has been called.
var ErrServerShuttingDown = errors.New("server is shutting down: request not executed")

// Lifecycle is a process-wide gate coordinating graceful shutdown.
// The zero value is not usable; create one with New.
type Lifecycle struct {
	shuttingDown atomic.Bool
	activeCount  atomic.Int64

	// beginMu makes the "check shutting-down then register" pair in Begin
	// atomic against BeginShutdown's state flip.
	beginMu sync.Mutex

	// shutdown is closed once when BeginShutdown first runs, giving callers a
	// selectable signal without polling IsShuttingDown.
	shutdown  chan struct{}
	allDone   chan struct{} // closed once activeCount reaches zero after shutdown
	closeOnce sync.Once
}

// New returns a ready-to-use Lifecycle.
func New() *Lifecycle {
	return &Lifecycle{
		shutdown: make(chan struct{}),
		allDone:  make(chan struct{}),
	}
}

// Begin registers a new unit of work. It returns a non-nil end function while
// the server is accepting work, or ErrServerShuttingDown after BeginShutdown
// has been called. The returned end function is idempotent and must always be
// invoked when Begin succeeds, even if the work fails.
func (l *Lifecycle) Begin() (end func(), err error) {
	l.beginMu.Lock()
	defer l.beginMu.Unlock()

	if l.shuttingDown.Load() {
		return nil, ErrServerShuttingDown
	}
	l.activeCount.Add(1)

	ended := atomic.Bool{}
	return func() {
		if !ended.CompareAndSwap(false, true) {
			return
		}
		if l.activeCount.Add(-1) == 0 && l.shuttingDown.Load() {
			l.closeOnce.Do(func() { close(l.allDone) })
		}
	}, nil
}

// BeginShutdown stops accepting new work. It is idempotent: only the first
// call flips the state. Work already in flight keeps running and must be
// drained via Wait (or WaitCtx).
func (l *Lifecycle) BeginShutdown() {
	l.beginMu.Lock()
	defer l.beginMu.Unlock()

	if !l.shuttingDown.CompareAndSwap(false, true) {
		return
	}
	close(l.shutdown)
	// Handle the case where no work is in flight (or the last unit ends
	// concurrently before anyone calls Wait).
	if l.activeCount.Load() == 0 {
		l.closeOnce.Do(func() { close(l.allDone) })
	}
}

// ShutdownChan returns a channel that is closed when BeginShutdown is first
// invoked. Handlers select on it to stop dispatching queued work promptly.
func (l *Lifecycle) ShutdownChan() <-chan struct{} {
	return l.shutdown
}

// IsShuttingDown reports whether BeginShutdown has been invoked.
func (l *Lifecycle) IsShuttingDown() bool {
	return l.shuttingDown.Load()
}

// Active returns the number of currently in-flight work units.
func (l *Lifecycle) Active() int64 {
	return l.activeCount.Load()
}

// Wait blocks until every in-flight work unit has ended. It must only be
// called after BeginShutdown; pair it with a select/timer to bound the drain.
func (l *Lifecycle) Wait() {
	<-l.allDone
}

// WaitChan returns a channel that is closed once every in-flight work unit
// has ended. Useful in select statements alongside other shutdown events.
func (l *Lifecycle) WaitChan() <-chan struct{} {
	return l.allDone
}

// WaitCtx waits for in-flight work to end or ctx to expire. It returns nil if
// the drain completed and ctx.Err() otherwise.
func (l *Lifecycle) WaitCtx(ctx context.Context) error {
	select {
	case <-l.allDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
