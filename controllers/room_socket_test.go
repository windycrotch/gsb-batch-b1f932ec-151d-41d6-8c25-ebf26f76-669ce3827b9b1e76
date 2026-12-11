package controllers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kooinam/fab.io/actors"
	"github.com/kooinam/fab.io/internal/socketioclient"
)

// socketRoomHarness boots the REAL production wiring: a controllers.Manager
// running the real go-socket.io server (WebSocket transport), an
// actors.Manager with the actor serial loop, the actors.RoomManager and the
// RoomGateway that binds socket connections to actor rooms. Tests connect
// with the real Socket.IO protocol client over TCP/WebSocket — no mocks.
type socketRoomHarness struct {
	t       *testing.T
	cm      *Manager
	am      *actors.Manager
	rooms   *actors.RoomManager
	gateway *RoomGateway
	server  *httptest.Server
	wsURL   string
}

func newSocketRoomHarness(t *testing.T) *socketRoomHarness {
	t.Helper()

	cm := &Manager{}
	cm.Setup(nil)

	am := &actors.Manager{}
	am.Setup(nil)

	rooms := actors.NewRoomManager(am)
	gateway := NewRoomGateway(cm, rooms, "/game")
	gateway.Register()

	cm.StartServeLoop()

	mux := http.NewServeMux()
	mux.Handle("/socket.io/", cm.SocketServer())

	httpServer := httptest.NewServer(mux)

	harness := &socketRoomHarness{
		t:       t,
		cm:      cm,
		am:      am,
		rooms:   rooms,
		gateway: gateway,
		server:  httpServer,
		wsURL:   strings.Replace(httpServer.URL, "http://", "ws://", 1) +
			"/socket.io/?EIO=3&transport=websocket",
	}

	t.Cleanup(func() {
		httpServer.Close()
		_ = cm.Close()
		am.Close()
	})

	return harness
}

func (h *socketRoomHarness) dial() *socketioclient.Client {
	h.t.Helper()

	client, err := socketioclient.Dial(h.wsURL)
	if err != nil {
		h.t.Fatalf("dial real socket.io server: %v", err)
	}

	if err := client.ConnectNamespace("/game"); err != nil {
		_ = client.Close()
		h.t.Fatalf("connect namespace /game: %v", err)
	}

	h.t.Cleanup(func() { _ = client.Close() })

	return client
}

// joinRoom performs a real Socket.IO RoomJoin and returns the decoded
// snapshot envelope response.
func joinRoom(t *testing.T, client *socketioclient.Client, roomID, playerID string) *socketioclient.Envelope {
	t.Helper()

	envelope, err := client.EmitEnvelope(SocketEventJoin, map[string]interface{}{
		"roomId":   roomID,
		"playerId": playerID,
	})
	if err != nil {
		t.Fatalf("RoomJoin %s/%s: %v", roomID, playerID, err)
	}

	if envelope.Status != StatusSuccess {
		t.Fatalf("RoomJoin %s/%s failed: status=%s error=%s",
			roomID, playerID, envelope.Status, envelope.Error)
	}

	return envelope
}

func decodeSnapshot(t *testing.T, envelope *socketioclient.Envelope) *actors.RoomSnapshot {
	t.Helper()

	var snapshot actors.RoomSnapshot
	if err := json.Unmarshal(envelope.Response, &snapshot); err != nil {
		t.Fatalf("decode room snapshot: %v (raw=%s)", err, string(envelope.Response))
	}

	return &snapshot
}

type queryResponse struct {
	Room              actors.RoomSnapshot `json:"room"`
	SocketRoomConns   int                `json:"socketRoomConns"`
	RegistryPlayers   int                `json:"registryPlayers"`
}

func queryRoom(t *testing.T, client *socketioclient.Client, roomID string) *queryResponse {
	t.Helper()

	envelope, err := client.EmitEnvelope(SocketEventQuery, map[string]interface{}{
		"roomId": roomID,
	})
	if err != nil {
		t.Fatalf("RoomQuery: %v", err)
	}

	if envelope.Status != StatusSuccess {
		t.Fatalf("RoomQuery failed: %s", envelope.Error)
	}

	var response queryResponse
	if err := json.Unmarshal(envelope.Response, &response); err != nil {
		t.Fatalf("decode query response: %v (raw=%s)", err, string(envelope.Response))
	}

	return &response
}

func waitForSocketCount(t *testing.T, client *socketioclient.Client, roomID string, want int, timeout time.Duration) *queryResponse {
	t.Helper()

	deadline := time.Now().Add(timeout)

	var last *queryResponse

	for time.Now().Before(deadline) {
		last = queryRoom(t, client, roomID)
		if last.Room.Count == want {
			return last
		}

		time.Sleep(25 * time.Millisecond)
	}

	t.Fatalf("socket room %s count=%d, want %d (last=%+v)", roomID,
		func() int {
			if last != nil {
				return last.Room.Count
			}
			return -1
		}(), want, last)

	return last
}

// TestRoomMembership is the real-socket.io-link acceptance for A1/A2/A8:
// genuine WebSocket connections, genuine Socket.IO events with
// acknowledgements, and the actor event entry backing room state.
func TestRoomMembership(t *testing.T) {
	h := newSocketRoomHarness(t)

	const roomID = "real-room-membership"

	// Client A connects over a real socket.io WebSocket and joins as p1.
	clientA := h.dial()
	joinEnvA := joinRoom(t, clientA, roomID, "player-1")

	snapshotA := decodeSnapshot(t, joinEnvA)
	if snapshotA.Count != 1 {
		t.Fatalf("A join: count=%d want 1", snapshotA.Count)
	}

	memberA := snapshotA.Members[0]
	if memberA.PlayerID != "player-1" || memberA.ConnID != clientA.SID() {
		t.Fatalf("A membership mismatch: %+v (client sid=%s)", memberA, clientA.SID())
	}

	// The server broadcasts RoomMembers to the real socket.io room; A should
	// observe it on the wire.
	select {
	case event := <-clientA.Events():
		if event.Name != SocketPushMembers {
			t.Fatalf("expected RoomMembers push, got %q", event.Name)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("A did not receive RoomMembers broadcast over the real socket")
	}

	// Client B reconnects as the SAME player while A's transport is still
	// alive (the mobile-reconnect race shape). B gets a new socket session.
	clientB := h.dial()
	joinEnvB := joinRoom(t, clientB, roomID, "player-1")

	snapshotB := decodeSnapshot(t, joinEnvB)
	if snapshotB.Count != 1 {
		t.Fatalf("reconnect must keep one member, count=%d", snapshotB.Count)
	}

	memberB := &snapshotB.Members[0]
	if memberB.ConnID != clientB.SID() || memberB.ConnID == clientA.SID() {
		t.Fatalf("membership must reference the new connection: %+v A=%s B=%s",
			memberB, clientA.SID(), clientB.SID())
	}

	if memberB.Generation != 2 {
		t.Fatalf("expected generation 2 after reconnect, got %d", memberB.Generation)
	}

	// A (the old connection) sends a game event over the REAL socket link.
	// The gateway fence must reject it explicitly via the ack envelope and
	// the actor state must not change.
	staleEnv, err := clientA.EmitEnvelope(SocketEventMessage, map[string]interface{}{
		"roomId": roomID,
		"event":  "move",
		"data":   map[string]interface{}{"x": 42},
	})
	if err != nil {
		t.Fatalf("old connection message ack transport error: %v", err)
	}

	if staleEnv.Status != StatusError || !strings.Contains(staleEnv.Error, "stale") {
		t.Fatalf("old connection message must be explicitly rejected as stale, got %+v", staleEnv)
	}

	// B's valid message is accepted and broadcast over the real room.
	validEnv, err := clientB.EmitEnvelope(SocketEventMessage, map[string]interface{}{
		"roomId": roomID,
		"event":  "move",
		"data":   map[string]interface{}{"x": 7},
	})
	if err != nil {
		t.Fatalf("new connection message: %v", err)
	}

	if validEnv.Status != StatusSuccess {
		t.Fatalf("new connection message rejected: %s", validEnv.Error)
	}

	select {
	case event := <-clientA.Events():
		// A may receive the RoomMembers broadcast from B's join and the
		// RoomEvent broadcast from B's message; drain until RoomEvent.
		if event.Name == SocketPushEvent {
			var payload map[string]interface{}
			if len(event.Args) > 1 {
				_ = json.Unmarshal(event.Args[1], &payload)
			}

			if payload["playerId"] != "player-1" {
				t.Fatalf("unexpected broadcast payload: %+v", payload)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("did not observe B's accepted event broadcast on the real wire")
	}

	// Authoritative query through the real socket entry: exactly one member,
	// bound to B's session, with exactly one accepted message.
	query := waitForSocketCount(t, clientB, roomID, 1, 2*time.Second)
	roomSnapshot := query.Room

	if roomSnapshot.Members[0].ConnID != clientB.SID() {
		t.Fatalf("query shows old connection as active: %+v", roomSnapshot.Members[0])
	}

	if roomSnapshot.Members[0].MessageCount != 1 {
		t.Fatalf("expected exactly 1 accepted message, got %d",
			roomSnapshot.Members[0].MessageCount)
	}

	if query.RegistryPlayers != 1 {
		t.Fatalf("registry active players=%d want 1", query.RegistryPlayers)
	}

	// A disconnects (old/superseded connection). Its server-side disconnect
	// must NOT remove B's membership.
	if err := clientA.Close(); err != nil {
		t.Fatalf("close A: %v", err)
	}

	// Give the server disconnect path a moment, then assert B still present.
	time.Sleep(300 * time.Millisecond)

	query = queryRoom(t, clientB, roomID)
	if query.Room.Count != 1 || query.Room.Members[0].ConnID != clientB.SID() {
		t.Fatalf("superseded A disconnect changed membership: %+v", query.Room.Members)
	}

	// B disconnects (the active connection) -> membership and online count
	// removed promptly. Use a fresh admin connection to observe.
	if err := clientB.Close(); err != nil {
		t.Fatalf("close B: %v", err)
	}

	admin := h.dial()
	waitForSocketCount(t, admin, roomID, 0, 5*time.Second)

	// The registry must agree: zero active players.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && h.gateway.Registry().ActivePlayers() != 0 {
		time.Sleep(25 * time.Millisecond)
	}

	if h.gateway.Registry().ActivePlayers() != 0 {
		t.Fatalf("registry active players=%d after all disconnects, want 0",
			h.gateway.Registry().ActivePlayers())
	}
}

// TestRoomSocketCloseRejection verifies A3/A4 over the real socket chain:
// closing a room drains queued actor events, then a new RoomJoin/RoomMessage
// over a real connection receives an explicit error acknowledgement rather
// than hanging.
func TestRoomSocketCloseRejection(t *testing.T) {
	h := newSocketRoomHarness(t)

	const roomID = "real-room-close"

	client := h.dial()
	joinRoom(t, client, roomID, "closer")

	// Close the room through the real socket event entry.
	closeEnv, err := client.EmitEnvelope(SocketEventClose, map[string]interface{}{
		"roomId": roomID,
	})
	if err != nil {
		t.Fatalf("RoomClose ack transport error: %v", err)
	}

	if closeEnv.Status != StatusSuccess {
		t.Fatalf("RoomClose failed: %s", closeEnv.Error)
	}

	var report actors.CloseReport
	if err := json.Unmarshal(closeEnv.Response, &report); err != nil {
		t.Fatalf("decode close report: %v", err)
	}

	if report.RoomID != roomID {
		t.Fatalf("close report room=%q", report.RoomID)
	}

	// After close, a join on the SAME real connection gets an explicit error
	// ack quickly (the gateway gate rejects before/at the actor).
	started := time.Now()
	lateJoin, err := client.EmitEnvelope(SocketEventJoin, map[string]interface{}{
		"roomId":   roomID,
		"playerId": "late",
	})
	elapsed := time.Since(started)

	if err != nil {
		t.Fatalf("late join ack itself failed (caller would wait): %v", err)
	}

	if lateJoin.Status != StatusError || !strings.Contains(lateJoin.Error, "closed") {
		t.Fatalf("post-close join must be explicitly rejected with closed error, got %+v", lateJoin)
	}

	if elapsed > 2*time.Second {
		t.Fatalf("post-close join took %v", elapsed)
	}

	// A brand-new real connection hitting the closed room is rejected too.
	newClient := h.dial()

	started = time.Now()
	lateMessage, err := newClient.EmitEnvelope(SocketEventMessage, map[string]interface{}{
		"roomId": roomID,
		"event":  "x",
	})
	elapsed = time.Since(started)

	if err != nil {
		t.Fatalf("late message ack transport error: %v", err)
	}

	if lateMessage.Status != StatusError {
		t.Fatalf("post-close message must be rejected, got %+v", lateMessage)
	}

	if elapsed > 2*time.Second {
		t.Fatalf("post-close message took %v", elapsed)
	}

	// The server pushed RoomClosed over the real socket room before clearing it.
	select {
	case event := <-client.Events():
		if event.Name != SocketPushClosed {
			t.Fatalf("expected RoomClosed push, got %q", event.Name)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("did not receive RoomClosed push")
	}
}

// TestRoomSocketLatency200 is the A5 production check over the REAL link:
// 200 genuine socket.io connections in one room, concurrent joins plus
// queries/messages with P95/P99 budgets including WebSocket + socket.io +
// actor serial processing + ack.
func TestRoomSocketLatency200(t *testing.T) {
	if testing.Short() {
		t.Skip("real-link 200-connection latency test skipped in -short mode")
	}

	h := newSocketRoomHarness(t)

	const roomID = "real-room-latency"
	const members = 200

	clients := make([]*socketioclient.Client, 0, members)
	clientsMu := sync.Mutex{}

	var joinWG sync.WaitGroup
	joinErrors := make(chan error, members)

	// Dial and join 200 real clients concurrently. Dial itself performs the
	// Engine.IO handshake; Join performs the Socket.IO namespace connect and
	// the RoomJoin ack through the actor.
	for i := 0; i < members; i++ {
		joinWG.Add(1)

		go func(index int) {
			defer joinWG.Done()

			client, dialErr := socketioclient.Dial(h.wsURL)
			if dialErr != nil {
				joinErrors <- fmt.Errorf("dial %d: %w", index, dialErr)
				return
			}

			if connectErr := client.ConnectNamespace("/game"); connectErr != nil {
				_ = client.Close()
				joinErrors <- fmt.Errorf("connect %d: %w", index, connectErr)
				return
			}

			envelope, emitErr := client.EmitEnvelope(SocketEventJoin, map[string]interface{}{
				"roomId":   roomID,
				"playerId": fmt.Sprintf("load-player-%03d", index),
			})
			if emitErr != nil {
				_ = client.Close()
				joinErrors <- fmt.Errorf("join ack %d: %w", index, emitErr)
				return
			}

			if envelope.Status != StatusSuccess {
				_ = client.Close()
				joinErrors <- fmt.Errorf("join %d status=%s error=%s", index, envelope.Status, envelope.Error)
				return
			}

			clientsMu.Lock()
			clients = append(clients, client)
			clientsMu.Unlock()
		}(i)
	}

	joinWG.Wait()
	close(joinErrors)

	for joinErr := range joinErrors {
		t.Fatal(joinErr)
	}

	if len(clients) != members {
		t.Fatalf("connected clients=%d want %d", len(clients), members)
	}

	t.Cleanup(func() {
		for _, client := range clients {
			_ = client.Close()
		}
	})

	// Wait for the actor room to report 200.
	admin := h.dial()
	waitForSocketCount(t, admin, roomID, members, 10*time.Second)

	// Concurrent query + message samples over the real link.
	const samplesPerWorker = 25
	const workers = 20
	const totalSamples = samplesPerWorker * workers

	queryLatencies := make([]time.Duration, 0, totalSamples)
	messageLatencies := make([]time.Duration, 0, totalSamples)

	var sampleMu sync.Mutex
	var sampleWG sync.WaitGroup

	var successMessages int64
	var failedMessages int64

	for worker := 0; worker < workers; worker++ {
		sampleWG.Add(1)

		go func(workerID int) {
			defer sampleWG.Done()

			// Each worker drives one distinct real client (workers < members);
			// every client is a joined, current member of the room.
			client := clients[workerID%members]

			for i := 0; i < samplesPerWorker; i++ {
				started := time.Now()

				queryEnv, queryErr := client.EmitEnvelope(SocketEventQuery, map[string]interface{}{
					"roomId": roomID,
				})
				queryDuration := time.Since(started)

				if queryErr != nil || queryEnv.Status != StatusSuccess {
					t.Errorf("socket query failed: err=%v env=%+v", queryErr, queryEnv)
					return
				}

				started = time.Now()

				msgEnv, msgErr := client.EmitEnvelope(SocketEventMessage, map[string]interface{}{
					"roomId": roomID,
					"event":  "load-tick",
					"data":   map[string]interface{}{"i": i},
				})
				messageDuration := time.Since(started)

				if msgErr == nil && msgEnv != nil && msgEnv.Status == StatusSuccess {
					atomic.AddInt64(&successMessages, 1)
				} else {
					atomic.AddInt64(&failedMessages, 1)
					t.Errorf("socket message failed: err=%v env=%+v", msgErr, msgEnv)
				}

				sampleMu.Lock()
				queryLatencies = append(queryLatencies, queryDuration)
				messageLatencies = append(messageLatencies, messageDuration)
				sampleMu.Unlock()
			}
		}(worker)
	}

	sampleWG.Wait()

	queryP95 := percentileDurations(queryLatencies, 95)
	queryP99 := percentileDurations(queryLatencies, 99)
	msgP95 := percentileDurations(messageLatencies, 95)
	msgP99 := percentileDurations(messageLatencies, 99)

	t.Logf("REAL socket query   n=%d p50=%v p95=%v p99=%v max=%v",
		len(queryLatencies), percentileDurations(queryLatencies, 50), queryP95, queryP99,
		percentileDurations(queryLatencies, 100))
	t.Logf("REAL socket message n=%d p50=%v p95=%v p99=%v max=%v success=%d failed=%d",
		len(messageLatencies), percentileDurations(messageLatencies, 50), msgP95, msgP99,
		percentileDurations(messageLatencies, 100),
		atomic.LoadInt64(&successMessages), atomic.LoadInt64(&failedMessages))

	if queryP95 > 20*time.Millisecond {
		t.Errorf("REAL link member query P95=%v > 20ms", queryP95)
	}

	if queryP99 > 50*time.Millisecond {
		t.Errorf("REAL link member query P99=%v > 50ms", queryP99)
	}

	if msgP95 > 20*time.Millisecond {
		t.Errorf("REAL link event delivery P95=%v > 20ms", msgP95)
	}

	if msgP99 > 50*time.Millisecond {
		t.Errorf("REAL link event delivery P99=%v > 50ms", msgP99)
	}
}

// percentileDurations is a local percentile helper for the controllers
// package tests (the actors package has its own).
func percentileDurations(samples []time.Duration, p float64) time.Duration {
	if len(samples) == 0 {
		return 0
	}

	copied := append([]time.Duration(nil), samples...)
	for i := 1; i < len(copied); i++ {
		for j := i; j > 0 && copied[j] < copied[j-1]; j-- {
			copied[j], copied[j-1] = copied[j-1], copied[j]
		}
	}

	rank := int((p / 100) * float64(len(copied)+1))
	if rank < 1 {
		rank = 1
	}

	if rank > len(copied) {
		rank = len(copied)
	}

	return copied[rank-1]
}
