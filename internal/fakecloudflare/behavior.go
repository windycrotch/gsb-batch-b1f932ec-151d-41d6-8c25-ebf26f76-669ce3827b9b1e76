package fakecloudflare

import (
	"net/http"
	"time"
)

// Behavior controls how the fake API responds. All fields are optional; the
// zero value serves requests normally and immediately.
type Behavior struct {
	// ListDelay is how long each list request is delayed before responding.
	// The delay is interruptible by the client canceling the request.
	ListDelay time.Duration

	// WriteDelay is how long each write request is delayed before it is applied.
	// The delay is interruptible by the client canceling the request.
	WriteDelay time.Duration

	// HangWrites makes each write request wait for this long, ignoring client
	// cancellation, before it is applied. It simulates a provider that does not
	// terminate requests promptly, so a shutdown must be able to abandon an
	// in-flight sync on its own schedule.
	HangWrites time.Duration

	// FailLists makes every list request return an API failure response.
	FailLists bool

	// FailWrites makes every write request return an API failure response
	// without applying it.
	FailWrites bool
}

// SetBehavior replaces the server's behavior atomically.
func (s *Server) SetBehavior(b Behavior) {
	s.mu.Lock()
	s.behavior = b
	s.mu.Unlock()
}

// Behavior returns the current behavior.
func (s *Server) Behavior() Behavior {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.behavior
}

// beginWrite records an incoming write request and applies the configured
// delays and failures. It returns false if the request should be answered with
// an API failure without being applied.
func (s *Server) beginWrite(r *http.Request, method, typ, content string) bool {
	s.mu.Lock()
	b := s.behavior
	s.mu.Unlock()

	if d := b.WriteDelay; d > 0 {
		if !sleepInterruptible(r, d) {
			s.recordObservedWrite(method, typ, content)
			s.markAbandonedWrite(method, typ, content)
			return false
		}
	}
	s.recordObservedWrite(method, typ, content)
	if d := b.HangWrites; d > 0 {
		// Deliberately ignores cancellation to simulate a provider that keeps
		// working on a request even after the client gives up.
		time.Sleep(d)
	}
	return !b.FailWrites
}

// recordObservedWrite appends a pending write so observers see every request
// that reached the server.
func (s *Server) recordObservedWrite(method, typ, content string) {
	s.mu.Lock()
	s.writes = append(s.writes, WriteRequest{
		Time:       time.Now(),
		Method:     method,
		RecordType: typ,
		Content:    content,
	})
	s.mu.Unlock()
}

// markAbandonedWrite marks the most recent unapplied write as failed because
// the client gave up before it was applied.
func (s *Server) markAbandonedWrite(method, typ, content string) {
	s.mu.Lock()
	for i := len(s.writes) - 1; i >= 0; i-- {
		w := &s.writes[i]
		if w.Method == method && w.RecordType == typ && !w.Applied {
			w.Failed = true
			break
		}
	}
	s.mu.Unlock()
}

// markAppliedWrite marks the pending observed write as applied.
func (s *Server) markAppliedWrite(method, typ, content, recordID string) {
	s.mu.Lock()
	for i := len(s.writes) - 1; i >= 0; i-- {
		w := &s.writes[i]
		if w.Method == method && w.RecordType == typ && !w.Applied && !w.Failed {
			w.Applied = true
			w.RecordID = recordID
			break
		}
	}
	s.mu.Unlock()
}

// markFailedWrite marks the pending write as failed.
func (s *Server) markFailedWrite(method, typ, content string) {
	s.markAbandonedWrite(method, typ, content)
}

// beginList applies the configured list delay and reports whether the list
// request should succeed.
func (s *Server) beginList(r *http.Request) bool {
	s.mu.Lock()
	b := s.behavior
	s.mu.Unlock()

	if d := b.ListDelay; d > 0 && !sleepInterruptible(r, d) {
		return false
	}
	return !b.FailLists
}

// sleepInterruptible sleeps for d unless the request context is canceled first.
// It reports whether the full sleep elapsed.
func sleepInterruptible(r *http.Request, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-r.Context().Done():
		return false
	case <-timer.C:
		return true
	}
}
