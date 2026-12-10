package reconnect

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestReconnectLifecycle verifies the full state flow
// connecting -> connected -> transient_disconnect -> connected and the
// permanent-failure terminal transition, together with the core consistency
// invariants: no duplicate delivery after replay-heavy reconnects, monotonic
// per-thread progress, and no leaked resources.
//
// The probe command runs this with -count=5; every iteration builds fresh
// sessions and must converge deterministically.
func TestReconnectLifecycle(t *testing.T) {
	ctx := context.Background()

	t.Run("happy path with replay and repeated reconnects", func(t *testing.T) {
		s := newTestSession(t, "life-happy", func(c *SessionConfig) {
			c.AutoRecoverDrop = true
		})
		src := s.cfg.Source
		poolSize := src.TotalMessages()

		if err := s.Connect(ctx); err != nil {
			t.Fatalf("initial connect: %v", err)
		}
		waitConnected(t, s)

		if got := s.State(); got != StateConnected {
			t.Fatalf("state after connect = %s, want connected", got)
		}
		assertSinkCount(t, s, poolSize)
		assertNoDuplicates(t, s)

		// The initial full pull must have advanced every thread high-water.
		before := s.Progress().HighWaterSnapshot()
		if len(before) != 3 {
			t.Fatalf("high-water threads = %d, want 3 (snapshot=%v)", len(before), before)
		}

		// Ten consecutive reconnects; the source replays its trailing batch on
		// every sync, which must be absorbed by the dedupe/progress layer.
		for i := 0; i < 10; i++ {
			if err := s.Reconnect(ctx); err != nil {
				t.Fatalf("reconnect %d: %v", i+1, err)
			}
			waitConnected(t, s)
		}

		assertSinkCount(t, s, poolSize)
		assertNoDuplicates(t, s)
		if suppressed := s.Progress().SuppressedCount(); suppressed == 0 {
			t.Fatal("expected replayed messages to be suppressed, got 0")
		}
		after := s.Progress().HighWaterSnapshot()
		for thread, seq := range before {
			if after[thread] < seq {
				t.Fatalf("progress regressed for thread %s: %d -> %d", thread, seq, after[thread])
			}
		}
		if s.Progress().RegressionRejectedCount() != 0 {
			t.Fatalf("unexpected regression rejections: %d", s.Progress().RegressionRejectedCount())
		}

		// State history must contain the connecting->connected edges and never
		// a permanent failure on the healthy path.
		names := stateNames(s.StateHistory())
		var sawConnecting, sawConnected bool
		for _, n := range names {
			if n == string(StateConnecting) {
				sawConnecting = true
			}
			if n == string(StateConnected) {
				sawConnected = true
			}
			if n == string(StatePermanentFailure) {
				t.Fatalf("healthy session entered permanent failure: %v", names)
			}
		}
		if !sawConnecting || !sawConnected {
			t.Fatalf("state history missing connecting/connected: %v", names)
		}

		// Simulate a network socket drop; the watcher must move through
		// transient_disconnect and auto-recover to connected.
		s.SimulateRemoteDrop()
		waitTransition(t, s, StateTransientDisconnect)
		waitConnected(t, s)

		assertSinkCount(t, s, poolSize)
		assertNoDuplicates(t, s)

		// Clean shutdown must release the connection and all tracked loops.
		s.Close()
		if active, loops := s.Resources(); active != 0 || loops != 0 {
			t.Fatalf("after Close resources remain: conns=%d loops=%d", active, loops)
		}
		if s.LeakCount() != 0 {
			t.Fatalf("generation cleanup leaks: %d", s.LeakCount())
		}
	})

	t.Run("permanent credential error is terminal", func(t *testing.T) {
		src := NewMessageSource(SourceConfig{SessionID: "life-perm", ThreadCount: 2, MessagesPerThread: 4, Seed: 7})
		net := NewSimNetwork(DialPlan{Delay: time.Millisecond, PermanentOnAttempt: 1})
		s := NewSession(SessionConfig{
			ID:               "life-perm",
			Network:          net,
			Source:           src,
			Cache:            NewMemoryCache(),
			Sink:             NewCollectingSink(0),
			LoopGraceTimeout: time.Second,
		})
		t.Cleanup(s.Close)

		err := s.Connect(ctx)
		if err == nil {
			t.Fatal("expected permanent credential error, got nil")
		}
		pe, ok := AsPermanent(err)
		if !ok {
			t.Fatalf("expected *PermanentError, got %T: %v", err, err)
		}
		if pe.Reason == "" {
			t.Fatal("permanent error missing reason")
		}
		waitState(t, s, StatePermanentFailure)
		if !s.Permanent() {
			t.Fatal("session permanent latch not set")
		}

		// Further triggers must short-circuit into the terminal state without
		// touching the network again (no infinite retry).
		attemptsBefore := dialAttempts(t, net)
		for i := 0; i < 5; i++ {
			if err := s.Reconnect(ctx); !errors.Is(err, ErrPermanentFailure) {
				t.Fatalf("post-permanent reconnect %d error = %v, want ErrPermanentFailure", i, err)
			}
		}
		if got := dialAttempts(t, net); got != attemptsBefore {
			t.Fatalf("network dial attempts grew from %d to %d after permanent failure", attemptsBefore, got)
		}

		// A credential reset (re-login) followed by a healthy network restores
		// the session through the full path.
		net.SetPlan(DialPlan{Delay: time.Millisecond})
		s.ResetPermanent()
		if err := s.Connect(ctx); err != nil {
			t.Fatalf("reconnect after credential reset: %v", err)
		}
		waitConnected(t, s)
		assertSinkCount(t, s, src.TotalMessages())
		assertNoDuplicates(t, s)
	})

	t.Run("transient dial failure is retried within the attempt", func(t *testing.T) {
		// First dial fails transiently; the in-attempt backoff retry succeeds.
		net := NewSimNetwork(DialPlan{
			Delay:        time.Millisecond,
			FailAttempts: []int{1},
		})
		src := NewMessageSource(SourceConfig{SessionID: "life-transient", ThreadCount: 1, MessagesPerThread: 3, Seed: 3})
		s := NewSession(SessionConfig{
			ID:               "life-transient",
			Network:          net,
			Source:           src,
			Cache:            NewMemoryCache(),
			Sink:             NewCollectingSink(0),
			MaxDialRetries:   2,
			RetryBaseDelay:   time.Millisecond,
			RetryMaxDelay:    5 * time.Millisecond,
			LoopGraceTimeout: time.Second,
		})
		t.Cleanup(s.Close)

		start := time.Now()
		if err := s.Connect(ctx); err != nil {
			t.Fatalf("connect with one transient dial failure: %v", err)
		}
		waitConnected(t, s)
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("retry path took too long: %v", d)
		}
		opened, closed, attempts, fails := net.DialCounters()
		if attempts < 2 {
			t.Fatalf("expected at least 2 dial attempts (failure+retry), got %d", attempts)
		}
		if fails != 1 {
			t.Fatalf("expected 1 transient failure recorded, got %d", fails)
		}
		if opened != 1 || closed != 0 {
			t.Fatalf("connection accounting opened=%d closed=%d, want 1/0 while connected", opened, closed)
		}
		assertSinkCount(t, s, src.TotalMessages())
	})
}

func dialAttempts(t *testing.T, n *SimNetwork) int64 {
	t.Helper()
	_, _, attempts, _ := n.DialCounters()
	return attempts
}
