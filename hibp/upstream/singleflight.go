package upstream

import (
	"context"
	"sync"
)

// flight represents one in-progress load for a key.
type flight struct {
	done chan struct{}
	val  any
	err  error
}

// singleFlight coalesces concurrent loads for the same key: while one leader
// is loading, all other callers with the same key wait for the shared result
// instead of issuing their own upstream request.
//
// Waiters that cancel their own context stop waiting and receive their
// context error; they do not cancel the leader's load, which continues and
// whose result is cached by the caller (see Fetch).
type singleFlight struct {
	mu    sync.Mutex
	calls map[string]*flight
}

func newSingleFlight() *singleFlight {
	return &singleFlight{calls: make(map[string]*flight)}
}

// Do runs fn once for key across all concurrent callers. The leader's context
// is passed to fn; waiters are unblocked when the leader finishes or when
// their own context is canceled.
func (g *singleFlight) Do(ctx context.Context, key string, fn func(context.Context) (any, error)) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	g.mu.Lock()
	if f, ok := g.calls[key]; ok {
		g.mu.Unlock()
		select {
		case <-f.done:
			return f.val, f.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f := &flight{done: make(chan struct{})}
	g.calls[key] = f
	g.mu.Unlock()

	// The leader executes the load. No lock is held while fn runs.
	f.val, f.err = fn(ctx)
	close(f.done)

	g.mu.Lock()
	delete(g.calls, key)
	g.mu.Unlock()

	return f.val, f.err
}

// InFlight reports whether a load for key is currently running. It is mainly
// useful for diagnostics/tests.
func (g *singleFlight) InFlight(key string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.calls[key]
	return ok
}
