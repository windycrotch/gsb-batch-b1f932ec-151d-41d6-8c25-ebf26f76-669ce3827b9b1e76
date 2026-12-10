package http

import (
	"context"
	"net/http"

	"github.com/efegreat/forgo"

	"github.com/rs/xid"
)

// beginShutdown switches the server into its draining state exactly once. It sets the atomic flag
// the drain gate reads and closes State.Terminating, which is the active shutdown signal of
// long-lived responses and hijacked connections. It is called by Terminate and by the TermSig
// watcher, so either entry point starts the same state transition.
func (h *server) beginShutdown() {
	h.terminateOnce.Do(func() {
		h.shuttingDown.Store(true)
		close(h.terminating)
	})
}

// shuttingDownNow reports whether new requests must be rejected: this server's Terminate has begun,
// or the TermSig of its configuration was signaled by App or forgotest. Checking the TermSig here
// makes the gate flip at the very start of the App termination sequence, during TermSig.Wait and
// before the TermSig watcher is scheduled or Terminate is called.
func (h *server) shuttingDownNow() bool {
	if h.shuttingDown.Load() {
		return true
	}
	if ts := h.cfg.Term.TermSig; ts != nil && ts.Signaled() {
		return true
	}
	return false
}

// admit registers a request that may enter the router. It returns false once shutdown has begun;
// the caller then answers the request as unavailable and must not call inFlight.Done. The mutex
// makes the WaitGroup Add of an admitted request happen-before the Wait of Terminate: Terminate
// takes admitMu after beginShutdown and before waiting, while every later admit sees the closed
// drain under the same lock and adds nothing.
func (h *server) admit() bool {
	h.admitMu.Lock()
	defer h.admitMu.Unlock()
	if h.shuttingDownNow() {
		return false
	}
	h.inFlight.Add(1)
	return true
}

// drainGate is the outermost handler of the HTTP server. While the server runs it passes every
// request to the router and counts it in inFlight until the whole handler chain, including a
// hijacked handler, returns. Once shutdown begins it answers new requests with the canonical 503
// "terminating" response instead of letting them reach a closing listener or a reset connection.
// The listener stays open for the drain grace so these responses are actually delivered over TCP.
func (h *server) drainGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !h.admit() {
			writeTerminating(h.cfg.Serializer, w, r)
			return
		}
		defer h.inFlight.Done()
		next.ServeHTTP(w, r)
	})
}

// watchTermSig bridges the termination signal App and forgotest signal before they call Terminate
// to the server's own drain state. It exits when the signal fires or when Terminate begins the
// shutdown itself, so it never outlives the server.
func (h *server) watchTermSig(ts *forgo.TermSig) {
	defer h.bg.Done()
	select {
	case <-ts.Done():
		h.beginShutdown()
	case <-h.terminating:
	}
}

// waitDrain waits for every admitted request to finish, or for ctx to end. The wait runs in its
// own goroutine so the caller can bound it with the drain context without polling. On a deadline
// the waiter keeps running until the force close makes the stuck connections' handlers return;
// the WaitGroup then reaches zero and the goroutine exits.
func (h *server) waitDrain(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		h.inFlight.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// writeTerminating answers a request that arrived after shutdown began with the same JSON envelope
// and status as HealthHandler's terminating error. For HTTP/1.1 it asks the client to close the
// connection, so a request sent on a pooled keep-alive connection is answered once and the
// connection is not reused during the drain. The write goes through the configured serializer, so
// custom response envelopes and the X-Request-ID convention apply to drain rejections too.
func writeTerminating(sf SerializerFactory, w http.ResponseWriter, r *http.Request) {
	if r.ProtoMajor == 1 {
		w.Header().Set("Connection", "close")
	}
	id := r.Header.Get(ReqIDHeader)
	if id == "" {
		id = xid.New().String()
	}
	_ = sf(id, w).Error(errTerminating)
}
