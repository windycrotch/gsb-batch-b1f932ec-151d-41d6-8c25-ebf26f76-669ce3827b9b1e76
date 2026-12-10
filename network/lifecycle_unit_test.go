package network

import (
	"net"
	"sync"
	"testing"
	"time"

	"github.com/Cyinx/einx/queue"
)

// TestCondQueueNilMarkerWakesWriter verifies the shutdown sentinel (nil) is
// never lost: a consumer blocked in Get must wake when Push(nil) happens,
// repeated across many iterations. This regression test targets the old
// no-op-Mutex Cond handshake that could miss the close marker.
func TestCondQueueNilMarkerWakesWriter(t *testing.T) {
	for i := 0; i < 200; i++ {
		q := queue.NewCondQueue()
		list := make([]interface{}, 16)
		got := make(chan uint32, 1)
		go func() {
			got <- q.Get(list, 16)
		}()

		// Give the consumer time to register its wait, then push the marker.
		time.Sleep(time.Duration(i%5) * time.Millisecond)
		q.Push(nil)

		select {
		case n := <-got:
			if n != 1 || list[0] != nil {
				t.Fatalf("iteration %d: Get returned count=%d first=%v, want 1/nil", i, n, list[0])
			}
		case <-time.After(time.Second):
			t.Fatalf("iteration %d: consumer did not wake after nil marker (lost wakeup)", i)
		}
	}
}

type unitFakeAgent struct {
	id AgentID
}

func (a *unitFakeAgent) GetID() AgentID { return a.id }
func (a *unitFakeAgent) Close()         {}

func TestSessionRegistryGenerationFenceDirect(t *testing.T) {
	r := NewSessionRegistry()
	var mu sync.Mutex
	var offlineKeys []string
	r.OnOffline = func(s *Session, reason OfflineReason) {
		mu.Lock()
		offlineKeys = append(offlineKeys, s.Key)
		mu.Unlock()
	}

	old := &unitFakeAgent{id: 101}
	neu := &unitFakeAgent{id: 102}
	r.Connect(old)
	r.Connect(neu)

	if s := r.BindPlayer(old, "player-x"); s == nil || s.Generation != 1 {
		t.Fatalf("old bind failed: %+v", s)
	}
	if s := r.BindPlayer(neu, "player-x"); s == nil || s.Generation != 2 {
		t.Fatalf("new bind failed: %+v", s)
	}

	// Old connection's late close arrives after the reconnect.
	if !r.Offline(old.GetID(), OfflineReasonPeerClose) {
		t.Fatal("first Offline of old session should perform the transition")
	}
	if r.StaleFenced() != 1 {
		t.Fatalf("staleFenced=%d want 1", r.StaleFenced())
	}
	if r.OfflineCallbacks() != 0 {
		t.Fatalf("stale close must not deliver player offline, got %d", r.OfflineCallbacks())
	}
	cur, ok := r.PlayerSession("player-x")
	if !ok || cur.ID != neu.GetID() {
		t.Fatalf("new session not preserved: cur=%+v ok=%v", cur, ok)
	}
	if r.ConnCount() != 1 {
		t.Fatalf("active conns=%d want 1", r.ConnCount())
	}

	// New generation closes normally -> exactly one offline callback.
	if !r.Offline(neu.GetID(), OfflineReasonPeerClose) {
		t.Fatal("new session Offline should win")
	}
	if r.OfflineCallbacks() != 1 {
		t.Fatalf("offline callbacks=%d want 1", r.OfflineCallbacks())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(offlineKeys) != 1 || offlineKeys[0] != "player-x" {
		t.Fatalf("offline keys=%v want [player-x]", offlineKeys)
	}
}

func TestSessionRegistryConcurrentSourcesExactlyOnce(t *testing.T) {
	r := NewSessionRegistry()
	r.Connect(&unitFakeAgent{id: 201})

	var wg sync.WaitGroup
	for i := 0; i < 128; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_ = r.Offline(201, OfflineReason(i%4+1))
		}(i)
	}
	wg.Wait()

	if r.OfflineCallbacks() != 1 {
		t.Fatalf("callbacks=%d want exactly 1 under concurrent sources", r.OfflineCallbacks())
	}
	if r.ConnCount() != 0 {
		t.Fatalf("conn count=%d want 0", r.ConnCount())
	}
	if r.Offline(201, OfflineReasonPeerClose) {
		t.Fatal("post-terminal Offline must return false")
	}
	if r.OfflineCallbacks() != 1 {
		t.Fatalf("callback count changed to %d after duplicate", r.OfflineCallbacks())
	}
}

func TestTcpConnCloseReasonAndDestroyOnce(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()

	n := &TcpConn{
		agentID:    301,
		conn:       server,
		writeQueue: queue.NewCondQueue(),
		option:     &TransportOption{ping_time: 1000},
	}

	n.CloseWithReason(CloseReasonHeartbeat)
	if got := n.CloseReason(); got != CloseReasonHeartbeat {
		t.Fatalf("reason=%v want heartbeat", got)
	}
	if !n.IsClosed() {
		t.Fatal("IsClosed should be true after Close")
	}
	// A later source must not overwrite the winning reason.
	n.CloseWithReason(CloseReasonPeer)
	if got := n.CloseReason(); got != CloseReasonHeartbeat {
		t.Fatalf("reason overwritten by later source: %v", got)
	}
	// Destroy is idempotent and must not panic on repeated calls.
	n.Destroy()
	n.Destroy()
}
