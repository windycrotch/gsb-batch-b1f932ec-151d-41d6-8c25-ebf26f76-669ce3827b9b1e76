package reconnect

import (
	"context"
	"testing"
	"time"
)

// testTimeout is the per-wait upper bound used by the probe tests. The
// simulated network uses millisecond delays, so any wait approaching this
// bound indicates a real stall rather than slow simulation.
const testTimeout = 10 * time.Second

func waitConnected(t *testing.T, s *Session) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	if _, err := s.WaitForState(ctx, StateConnected); err != nil {
		t.Fatalf("session %s did not reach connected: %v (history=%v)", s.ID(), err, stateNames(s.StateHistory()))
	}
}

func waitState(t *testing.T, s *Session, want State) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	if _, err := s.WaitForState(ctx, want); err != nil {
		t.Fatalf("session %s did not reach state %s: %v (history=%v)", s.ID(), want, err, stateNames(s.StateHistory()))
	}
}

func waitTransition(t *testing.T, s *Session, want State) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	if err := s.WaitForTransition(ctx, want); err != nil {
		t.Fatalf("session %s never transitioned to %s: %v (history=%v)", s.ID(), want, err, stateNames(s.StateHistory()))
	}
}

func stateNames(evs []StateEvent) []string {
	out := make([]string, 0, len(evs))
	for _, ev := range evs {
		out = append(out, string(ev.To))
	}
	return out
}

// newTestSession builds a healthy fast session with a deterministic message
// pool and replay enabled, suitable for lifecycle assertions.
func newTestSession(t *testing.T, id string, opts ...func(*SessionConfig)) *Session {
	t.Helper()
	src := NewMessageSource(SourceConfig{
		SessionID:         id,
		ThreadCount:       3,
		MessagesPerThread: 5,
		ReplayLastN:       3,
		ReplayEvery:       1,
		Seed:              42,
	})
	net := NewSimNetwork(DialPlan{Delay: 2 * time.Millisecond})
	cfg := SessionConfig{
		ID:               id,
		Network:          net,
		Source:           src,
		Cache:            NewMemoryCache(),
		Sink:             NewCollectingSink(0),
		RetryBaseDelay:   time.Millisecond,
		RetryMaxDelay:    10 * time.Millisecond,
		LoopGraceTimeout: 2 * time.Second,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	s := NewSession(cfg)
	t.Cleanup(func() { s.Close() })
	return s
}

func assertNoDuplicates(t *testing.T, s *Session) {
	t.Helper()
	sink := s.Sink().(*CollectingSink)
	if dups := sink.DuplicateIDs(); len(dups) != 0 {
		t.Fatalf("session %s delivered duplicate message IDs: %v", s.ID(), dups)
	}
}

func assertSinkCount(t *testing.T, s *Session, want int) {
	t.Helper()
	sink := s.Sink().(*CollectingSink)
	if got := sink.Count(); got != want {
		t.Fatalf("session %s sink delivered %d messages, want %d", s.ID(), got, want)
	}
	if got := s.Progress().DeliveredCount(); got != want {
		t.Fatalf("session %s progress committed %d messages, want %d", s.ID(), got, want)
	}
}
