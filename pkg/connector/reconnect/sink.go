package reconnect

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ErrSinkFailure is returned by a scripted failing sink.
var ErrSinkFailure = errors.New("sim: sink delivery failure")

// Sink is the downstream delivery endpoint (the simulated Matrix bridge
// pipeline). The Session calls Deliver only for messages that pass the
// processed-progress dedupe and are ready to be committed.
type Sink interface {
	Deliver(ctx context.Context, msg *Message) error
}

// CollectingSink records every delivered message ID and can inject a small
// per-message processing delay or failure. It is the observable "what the
// bridge actually sent to Matrix" in the verification harness.
type CollectingSink struct {
	mu        sync.Mutex
	ids       []string
	delay     time.Duration
	failAfter int // if >0, Deliver returns an error after this many deliveries
	delivered int
}

// NewCollectingSink creates a sink.
func NewCollectingSink(delay time.Duration) *CollectingSink {
	return &CollectingSink{delay: delay}
}

// SetFailAfter makes Deliver fail after n successful deliveries (used to
// exercise the commit-failure path).
func (s *CollectingSink) SetFailAfter(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failAfter = n
}

// Deliver implements Sink.
func (s *CollectingSink) Deliver(ctx context.Context, msg *Message) error {
	if s.delay > 0 {
		timer := time.NewTimer(s.delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delivered++
	if s.failAfter > 0 && s.delivered > s.failAfter {
		return ErrSinkFailure
	}
	s.ids = append(s.ids, msg.ID)
	return nil
}

// IDs returns a copy of delivered IDs in delivery order.
func (s *CollectingSink) IDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.ids))
	copy(out, s.ids)
	return out
}

// Count returns the number of messages actually delivered to the sink.
func (s *CollectingSink) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.ids)
}

// DuplicateIDs returns IDs delivered more than once. The acceptance tests
// require this to be empty after every reconnect storm.
func (s *CollectingSink) DuplicateIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	counts := make(map[string]int, len(s.ids))
	for _, id := range s.ids {
		counts[id]++
	}
	var dups []string
	for id, n := range counts {
		if n > 1 {
			dups = append(dups, id)
		}
	}
	return dups
}
