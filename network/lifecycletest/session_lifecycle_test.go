package lifecycletest

import (
	"sync"
	"testing"
	"time"

	"github.com/Cyinx/einx/internal/lifecycle"
	"github.com/Cyinx/einx/network"
)

// TestSessionLifecycle covers acceptance A1/A7:
//   - a single connection registers exactly one session and a clean active
//     disconnect delivers exactly one offline callback and removes it from
//     the online set;
//   - redundant Offline calls (multiple sources racing) are suppressed and
//     never produce a second callback.
//
// The probe runs this with -count=5; every iteration builds a fresh server
// generation on an ephemeral port and must stay deterministic.
func TestSessionLifecycle(t *testing.T) {
	t.Run("single-player-clean-disconnect", testSingleCleanDisconnect)
	t.Run("duplicate-offline-suppressed", testDuplicateOfflineSuppressed)
}

func testSingleCleanDisconnect(t *testing.T) {
	h := lifecycle.New(t, lifecycle.Config{PingMS: 200})

	c := h.NewClient()
	key := "player-life-clean"
	if err := c.Login(key); err != nil {
		t.Fatalf("login: %v", err)
	}

	sess := h.ServerSessionForClient(c)
	if sess == nil {
		t.Fatal("server never registered the accepted connection")
	}
	if !h.WaitPlayer(key, sess.ID, 2*time.Second) {
		t.Fatalf("player %q did not bind to session %d", key, sess.ID)
	}
	if got := h.Registry().ConnCount(); got != 1 {
		t.Fatalf("active conn sessions = %d, want 1", got)
	}
	if got := h.Registry().PlayerCount(); got != 1 {
		t.Fatalf("player count = %d, want 1", got)
	}

	// Peer actively disconnects.
	c.Close()

	if !h.WaitFor(3*time.Second, func() bool { return h.Registry().ConnCount() == 0 }) {
		t.Fatalf("session still online after disconnect: conns=%d players=%d",
			h.Registry().ConnCount(), h.Registry().PlayerCount())
	}
	if h.Registry().PlayerCount() != 0 {
		t.Fatalf("player set not emptied: %d", h.Registry().PlayerCount())
	}

	events := h.OfflineEvents()
	if len(events) != 1 {
		t.Fatalf("offline callbacks = %d, want exactly 1: %+v", len(events), events)
	}
	ev := events[0]
	if ev.ConnID != sess.ID {
		t.Fatalf("offline event conn=%d, want %d", ev.ConnID, sess.ID)
	}
	if ev.Key != key {
		t.Fatalf("offline event key=%q, want %q", ev.Key, key)
	}
	if ev.Reason != network.OfflineReasonPeerClose {
		t.Fatalf("offline reason=%v, want peer_close", ev.Reason)
	}
	if h.Registry().OfflineCallbacks() != 1 {
		t.Fatalf("registry offline callback gauge = %d, want 1", h.Registry().OfflineCallbacks())
	}

	// A late/repeated offline source for the same incarnation must be ignored.
	if h.Registry().Offline(sess.ID, network.OfflineReasonHeartbeatTimeout) {
		t.Fatal("repeated Offline on a finished session must return false (already terminal)")
	}
	if h.Registry().OfflineCallbacks() != 1 {
		t.Fatalf("duplicate offline delivery changed callback count to %d", h.Registry().OfflineCallbacks())
	}
	if h.Registry().DuplicateSuppressed() < 1 {
		t.Fatalf("expected duplicate suppression counter >= 1, got %d", h.Registry().DuplicateSuppressed())
	}
}

func testDuplicateOfflineSuppressed(t *testing.T) {
	h := lifecycle.New(t, lifecycle.Config{PingMS: 100})

	c := h.NewClient()
	sess := h.ServerSessionForClient(c)
	if sess == nil {
		t.Fatal("server never registered the connection")
	}

	// Simulate all termination sources hitting the coordinator concurrently
	// while the peer also closes the socket.
	const goroutines = 32
	var wg sync.WaitGroup
	reasons := []network.OfflineReason{
		network.OfflineReasonPeerClose,
		network.OfflineReasonHeartbeatTimeout,
		network.OfflineReasonServerShutdown,
		network.OfflineReasonLocalClose,
	}
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_ = h.Registry().Offline(sess.ID, reasons[i%len(reasons)])
		}(i)
	}
	c.Close()
	wg.Wait()

	if !h.WaitFor(3*time.Second, func() bool { return h.Registry().ConnCount() == 0 }) {
		t.Fatalf("session remained active after concurrent offline storm")
	}

	if got := h.Registry().OfflineCallbacks(); got != 1 {
		t.Fatalf("offline callbacks under concurrent sources = %d, want exactly 1", got)
	}
	events := h.OfflineEvents()
	if len(events) != 1 {
		t.Fatalf("recorded offline events = %d, want 1 (%+v)", len(events), events)
	}
	// The winning reason must be one of the four valid sources.
	switch events[0].Reason {
	case network.OfflineReasonPeerClose,
		network.OfflineReasonHeartbeatTimeout,
		network.OfflineReasonServerShutdown,
		network.OfflineReasonLocalClose:
	default:
		t.Fatalf("unexpected winning reason %v", events[0].Reason)
	}
}
