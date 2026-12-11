package burrow

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// DrainTimeout bounds in-flight work after a shutdown signal. The in-process
// HTTP server uses the same window so the operating process never outlives
// the agreed deployment grace period.
const DrainTimeout = 10 * time.Second

// lifecycle coordinates graceful shutdown. Once draining starts the router
// rejects new requests with a recognizable failure, while requests already in
// the processing chain keep running until they finish or DrainTimeout elapses.
// A canceled request context rolls the surrounding database transaction back,
// so no half-finished authorization or login state is committed.
type lifecycle struct {
	mu       sync.RWMutex
	draining bool
	done     chan struct{}

	// inFlight counts requests that entered the router before draining. The
	// WaitGroup is only used by Shutdown to bound the process exit window.
	inFlight sync.WaitGroup

	// drain is canceled as soon as Shutdown starts, giving in-flight handlers
	// an immediate signal that they should stop issuing new work. deadline is
	// a child additionally canceled when the drain window expires.
	drain          context.Context
	drainCancel    context.CancelFunc
	deadline       context.Context
	deadlineCancel context.CancelFunc
}

func newLifecycle() *lifecycle {
	drain, drainCancel := context.WithCancel(context.Background())
	deadline, deadlineCancel := context.WithCancel(drain)
	return &lifecycle{
		done:           make(chan struct{}),
		drain:          drain,
		drainCancel:    drainCancel,
		deadline:       deadline,
		deadlineCancel: deadlineCancel,
	}
}

// Draining reports whether shutdown has started.
func (l *lifecycle) Draining() bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.draining
}

// Context is canceled when shutdown begins and again (the same context) when
// the drain window expires. Database calls derived from request contexts fail
// fast once it fires.
func (l *lifecycle) Context() context.Context { return l.deadline }

// begin admits a request while serving and rejects every request received after
// Shutdown. The returned release function must be invoked when the request ends.
func (l *lifecycle) begin() (release func(), ok bool) {
	l.mu.RLock()
	if l.draining {
		l.mu.RUnlock()
		return nil, false
	}
	l.inFlight.Add(1)
	l.mu.RUnlock()
	return l.inFlight.Done, true
}

// Shutdown flips the server into draining mode, cancels every in-flight request
// context at DrainTimeout and waits either for all admitted requests to finish
// or for the window to expire. It is safe to call more than once.
func (l *lifecycle) Shutdown() {
	l.mu.Lock()
	if l.draining {
		l.mu.Unlock()
		<-l.done
		return
	}
	l.draining = true
	l.mu.Unlock()

	l.drainCancel()
	timer := time.AfterFunc(DrainTimeout, l.deadlineCancel)
	defer timer.Stop()

	finished := make(chan struct{})
	go func() {
		l.inFlight.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(DrainTimeout):
	}
	l.deadlineCancel()
	close(l.done)
}

// drainMiddleware fails new requests once shutdown starts, binds admitted
// requests to the drain deadline and tracks them for the wait in Shutdown.
// Liveness probes stay answerable so orchestration does not kill the process
// before the bounded drain completes; readiness is flipped separately.
func (b *Server) drainMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		release, ok := b.lifecycle.begin()
		if !ok {
			fail(w, r, http.StatusServiceUnavailable, "shutting_down")
			return
		}
		defer release()
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		go func() {
			select {
			case <-b.lifecycle.Context().Done():
				cancel()
			case <-ctx.Done():
			}
		}()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
