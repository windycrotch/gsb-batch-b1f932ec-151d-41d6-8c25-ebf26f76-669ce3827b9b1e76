package lifecycletest

import (
	"sync"
	"testing"
	"time"

	"github.com/Cyinx/einx/internal/lifecycle"
	"github.com/Cyinx/einx/network"
)

// TestReconnectRace covers A2/A3/A7 under the race detector:
//
//	A3: same player reconnects on a brand-new connection; the OLD connection's
//	    close event is processed only after the new generation is registered and
//	    must be fenced so the new session stays online and no player-offline
//	    callback is emitted for the stale generation.
//	A2: a silently-idle connection reaches the heartbeat timeout window at the
//	    same time the peer closes; exactly one offline callback survives.
//	A7: a concurrent multi-source Offline storm on one incarnation delivers the
//	    offline callback exactly once.
//
// The probe runs `go test ./network/... ./module/... -run TestReconnectRace
// -race -count=5`.
func TestReconnectRace(t *testing.T) {
	runReconnectAndRace(t)
}

// TestConcurrentCloseAndPing is the alias used by the alternate probe name in
// the task design drafts.
func TestConcurrentCloseAndPing(t *testing.T) {
	runReconnectAndRace(t)
}

func runReconnectAndRace(t *testing.T) {
	// Short heartbeat interval makes the timeout window (~2*ping+500ms)
	// reachable within the test while the reconnect clients stay alive with
	// periodic heartbeats.
	h := lifecycle.New(t, lifecycle.Config{PingMS: 150})
	key := "player-reconnect-race"

	// ---- A3: generation fencing across fast reconnect -------------------
	c1 := h.NewClient()
	if err := c1.Login(key); err != nil {
		t.Fatalf("c1 login: %v", err)
	}
	s1 := h.ServerSessionForClient(c1)
	if s1 == nil {
		t.Fatal("c1 session missing")
	}
	if !h.WaitPlayer(key, s1.ID, 2*time.Second) {
		t.Fatalf("c1 did not bind player %q", key)
	}
	// Keep c1 alive while c2 arrives (the old connection is still open at the
	// TCP level when the reconnect happens).
	c1.StartTraffic(50 * time.Millisecond)

	c2 := h.NewClient()
	if err := c2.Login(key); err != nil {
		t.Fatalf("c2 login: %v", err)
	}
	s2 := h.ServerSessionForClient(c2)
	if s2 == nil {
		t.Fatal("c2 session missing")
	}
	if s2.ID == s1.ID {
		t.Fatalf("reconnect reused connection id %d", s1.ID)
	}
	if !h.WaitPlayer(key, s2.ID, 2*time.Second) {
		t.Fatalf("c2 did not become current for %q", key)
	}
	current, ok := h.Registry().PlayerSession(key)
	if !ok || current.ID != s2.ID {
		t.Fatalf("current player session = %+v ok=%v, want c2 id=%d", current, ok, s2.ID)
	}
	if current.Generation != s1.Generation+1 {
		t.Fatalf("generation did not advance: old=%d new=%d", s1.Generation, current.Generation)
	}
	if h.Registry().PlayerBinds() < 2 {
		t.Fatalf("expected >=2 player bindings, got %d", h.Registry().PlayerBinds())
	}

	// Now the old connection closes: its CLOSED event is deliberately late
	// relative to c2's ACCEPTED+login.
	c1.Close()

	if !h.WaitFor(3*time.Second, func() bool { return h.Registry().StaleFenced() >= 1 }) {
		t.Fatalf("old close was not recognized as stale; staleEvents=%+v", h.StaleEvents())
	}

	// The new session must still be the current online session.
	current, ok = h.Registry().PlayerSession(key)
	if !ok || current.ID != s2.ID {
		t.Fatalf("after stale close current = %+v ok=%v, want c2 %d", current, ok, s2.ID)
	}
	if got := h.Registry().ConnCount(); got != 1 {
		t.Fatalf("active conn count after stale close = %d, want 1 (c2)", got)
	}
	for _, ev := range h.OfflineEvents() {
		if ev.Key == key {
			t.Fatalf("stale close of c1 triggered a player offline callback: %+v", ev)
		}
	}
	if err := c2.SendBusiness(); err != nil {
		t.Fatalf("new session not usable after old close: %v", err)
	}
	if readErr, ok := c2.ReadError(); ok && readErr != nil {
		t.Fatalf("new connection observed read error: %v", readErr)
	}

	// Closing the CURRENT generation delivers exactly one player offline.
	c2.Close()
	if !h.WaitFor(3*time.Second, func() bool { return h.Registry().OfflineCallbacks() == 1 }) {
		t.Fatalf("expected exactly one offline callback after c2 close, got %d events=%+v",
			h.Registry().OfflineCallbacks(), h.OfflineEvents())
	}
	if h.Registry().PlayerCount() != 0 {
		t.Fatalf("player map not empty after current session close: %d", h.Registry().PlayerCount())
	}
	finalEvents := h.OfflineEvents()
	if len(finalEvents) != 1 || finalEvents[0].ConnID != s2.ID || finalEvents[0].Key != key {
		t.Fatalf("unexpected final offline events: %+v", finalEvents)
	}

	// ---- A2: heartbeat timeout vs. peer disconnect in one window --------
	c3 := h.NewClient()
	s3 := h.ServerSessionForClient(c3)
	if s3 == nil {
		t.Fatal("c3 session missing")
	}
	// c3 sends nothing: no pong refreshes lastPingTick. The timeout becomes
	// due around ping*2+500 (~800ms). Close the peer at the edge of that
	// window so both termination sources are armed concurrently.
	closeAt := time.NewTimer(850 * time.Millisecond)
	go func() {
		<-closeAt.C
		c3.Close()
	}()

	if !h.WaitFor(4*time.Second, func() bool { return !h.Registry().HasConn(s3.ID) }) {
		t.Fatalf("c3 session never terminated under heartbeat/close competition")
	}
	closeAt.Stop()

	var c3Callbacks int
	for _, ev := range h.OfflineEvents() {
		if ev.ConnID == s3.ID {
			c3Callbacks++
		}
	}
	if c3Callbacks != 1 {
		t.Fatalf("c3 offline callbacks = %d, want exactly 1 (heartbeat/peer race)", c3Callbacks)
	}

	// ---- A7: deterministic multi-source storm on one incarnation -------
	c4 := h.NewClient()
	s4 := h.ServerSessionForClient(c4)
	if s4 == nil {
		t.Fatal("c4 session missing")
	}
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			reason := network.OfflineReason(i%4 + 1)
			_ = h.Registry().Offline(s4.ID, reason)
		}(i)
	}
	// Also exercise the transport close path concurrently.
	go c4.Close()
	wg.Wait()

	if !h.WaitFor(3*time.Second, func() bool { return !h.Registry().HasConn(s4.ID) }) {
		t.Fatal("c4 session survived the offline storm")
	}
	var c4Callbacks int
	for _, ev := range h.OfflineEvents() {
		if ev.ConnID == s4.ID {
			c4Callbacks++
		}
	}
	if c4Callbacks != 1 {
		t.Fatalf("c4 offline callbacks under 64-source storm = %d, want 1", c4Callbacks)
	}

	t.Logf("race scenario OK: offlineCB=%d staleFenced=%d dupSuppressed=%d",
		h.Registry().OfflineCallbacks(), h.Registry().StaleFenced(), h.Registry().DuplicateSuppressed())
}
