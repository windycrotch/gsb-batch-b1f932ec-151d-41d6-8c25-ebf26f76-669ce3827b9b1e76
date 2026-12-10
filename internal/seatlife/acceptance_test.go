package seatlife_test

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"game-server/internal/error_handling"
	"game-server/internal/server/api/ws"
	"game-server/internal/server/domain"

	"github.com/gorilla/websocket"
)

// A1/A9: repeated joins by the same player always succeed and collapse to one
// seat; this holds under both sequential replay and concurrent fan-out.
func TestAcceptance_A1_A9_RepeatedJoinSingleSeat(t *testing.T) {
	e := newEnv(t)
	roomID := e.createRoom("dup", 10)

	// Sequential replay, including 10x as specified by A9.
	for i := 0; i < 10; i++ {
		if code := e.join(roomID, "p1"); code != http.StatusOK {
			t.Fatalf("sequential join #%d: expected 200, got %d", i+1, code)
		}
	}

	room := e.room(roomID)
	if len(room.PlayerIDs) != 1 || room.PlayerIDs[0] != "p1" {
		t.Fatalf("expected exactly one seat [p1], got %v", room.PlayerIDs)
	}

	// Concurrent replay from many goroutines.
	const n = 64
	var wg sync.WaitGroup
	codes := make(chan int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes <- e.join(roomID, "p1")
		}()
	}
	wg.Wait()
	close(codes)
	for code := range codes {
		if code != http.StatusOK {
			t.Fatalf("concurrent duplicate join expected 200, got %d", code)
		}
	}

	room = e.room(roomID)
	if len(room.PlayerIDs) != 1 {
		t.Fatalf("concurrent repeated joins produced %d seats: %v", len(room.PlayerIDs), room.PlayerIDs)
	}
}

// A2: a full room rejects a brand-new player with 409, while an existing
// member's replay join and WS reconnect still succeed.
func TestAcceptance_A2_FullRoomKeepsExistingMembers(t *testing.T) {
	e := newEnv(t)
	roomID := e.createRoom("full", 2)

	if code := e.join(roomID, "p1"); code != http.StatusOK {
		t.Fatalf("p1 join: %d", code)
	}
	if code := e.join(roomID, "p2"); code != http.StatusOK {
		t.Fatalf("p2 join: %d", code)
	}

	// New player must be rejected.
	code, ec := e.joinErrCode(roomID, "p3")
	if code != http.StatusConflict || ec != error_handling.CodeConflict {
		t.Fatalf("new player in full room: expected 409 CONFLICT, got %d %s", code, ec)
	}

	// Existing members replay-join despite the room being full.
	if code := e.join(roomID, "p1"); code != http.StatusOK {
		t.Fatalf("p1 replay while full: expected 200, got %d", code)
	}
	if code := e.join(roomID, "p2"); code != http.StatusOK {
		t.Fatalf("p2 replay while full: expected 200, got %d", code)
	}

	room := e.room(roomID)
	if len(room.PlayerIDs) != 2 {
		t.Fatalf("expected 2 seats, got %v", room.PlayerIDs)
	}

	// Existing members can also reconnect over WebSocket while the room is full.
	c1 := e.dialWS(roomID, "p1", "P1")
	r1 := newEventReader(c1, 256)
	if _, ok := r1.wait(2*time.Second, isJoined("p1")); !ok {
		t.Fatal("p1 WS connect did not receive player_joined")
	}

	c2 := e.dialWS(roomID, "p2", "P2")
	r2 := newEventReader(c2, 256)
	if _, ok := r2.wait(2*time.Second, isJoined("p2")); !ok {
		t.Fatal("p2 WS connect did not receive player_joined")
	}

	// p1 disconnects and reconnects with a fresh connection.
	_ = c1.Close()
	if !e.waitSeatAbsent(roomID, "p1", 2*time.Second) {
		t.Fatal("p1 seat did not disappear after disconnect")
	}

	c1b := e.dialWS(roomID, "p1", "P1-reconnected")
	r1b := newEventReader(c1b, 256)
	if _, ok := r1b.wait(2*time.Second, isJoined("p1")); !ok {
		t.Fatal("p1 reconnect WS did not receive player_joined")
	}
	if !e.waitSeatPresent(roomID, "p1", 2*time.Second) {
		t.Fatal("p1 seat not restored after reconnect")
	}
	if got := e.hub.RoomSeatCount(roomID); got != 2 {
		t.Fatalf("expected 2 live seats after reconnect, got %d", got)
	}
}

// A3: after a player disconnects, position and nickname leave the room state
// within 2s; an observer connecting afterwards receives a clean snapshot.
func TestAcceptance_A3_DisconnectStateVanishesWithin2s(t *testing.T) {
	e := newEnv(t)
	roomID := e.createRoom("ghost", 10)
	e.join(roomID, "w1")
	e.join(roomID, "p1")

	wConn := e.dialWS(roomID, "w1", "Watcher")
	w := newEventReader(wConn, 512)
	p1Conn := e.dialWS(roomID, "p1", "GhostPlayer")
	p1 := newEventReader(p1Conn, 512)

	if _, ok := w.wait(2*time.Second, isJoined("w1")); !ok {
		t.Fatal("w1 missing join")
	}
	if _, ok := p1.wait(2*time.Second, isJoined("p1")); !ok {
		t.Fatal("p1 missing join")
	}

	// Establish positions in the room.
	sendMove(t, wConn, 500, 500)
	sendMove(t, p1Conn, 100, 200)
	if _, ok := w.wait(2*time.Second, isMoved("p1", 100, 200)); !ok {
		t.Fatal("w1 did not receive p1 move")
	}
	if !e.waitPosition(roomID, "p1", ws.PlayerPos{X: 100, Y: 200}, 2*time.Second) {
		t.Fatal("hub did not record p1 position")
	}

	// Disconnect p1 and measure convergence.
	t0 := time.Now()
	if err := p1Conn.Close(); err != nil {
		t.Fatalf("close p1: %v", err)
	}

	if _, ok := w.wait(2*time.Second, isLeft("p1")); !ok {
		t.Fatal("w1 did not receive player_left for p1 within 2s")
	}
	if afterLeft := time.Since(t0); afterLeft > 2*time.Second {
		t.Fatalf("player_left delivered after %v (>2s)", afterLeft)
	}

	if !e.waitSeatAbsent(roomID, "p1", 2*time.Second) {
		pos, nicks := e.hub.SnapshotRoomState(roomID)
		t.Fatalf("ghost state remains after %v: positions=%v nicknames=%v", time.Since(t0), pos, nicks)
	}
	if d := time.Since(t0); d > 2*time.Second {
		t.Fatalf("hub state convergence took %v (>2s)", d)
	}

	// A brand-new observer must get a room_state without the ghost.
	oConn := e.dialWS(roomID, "o1", "Observer")
	o := newEventReader(oConn, 512)
	rsEv, ok := o.wait(2*time.Second, func(ev domain.Event) bool {
		return ev.Type == domain.EventRoomState
	})
	if !ok {
		t.Fatal("observer did not receive room_state")
	}
	rs := decodeRoomState(t, rsEv)
	if ghost, ok := rs.Positions["p1"]; ok {
		t.Fatalf("room_state still contains ghost position: %+v", ghost)
	}
	if ghost, ok := rs.Nicknames["p1"]; ok {
		t.Fatalf("room_state still contains ghost nickname: %q", ghost)
	}
	if _, ok := rs.Positions["w1"]; !ok {
		t.Fatal("room_state lost the live player w1 position")
	}
}

// A4: immediate reconnect after clean disconnect starts from the new
// connection only — no old coordinates in the snapshot, and subsequent
// broadcasts come from the new connection.
func TestAcceptance_A4_ReconnectNewConnectionWins(t *testing.T) {
	e := newEnv(t)
	roomID := e.createRoom("reconnect", 10)
	e.join(roomID, "w1")
	e.join(roomID, "p1")

	wConn := e.dialWS(roomID, "w1", "Watcher")
	w := newEventReader(wConn, 512)
	aConn := e.dialWS(roomID, "p1", "OldName")
	a := newEventReader(aConn, 512)

	w.wait(2*time.Second, isJoined("w1"))
	a.wait(2*time.Second, isJoined("p1"))

	// Another live player keeps the position snapshot gate open.
	sendMove(t, wConn, 700, 700)

	// Old connection reports a distinctive stale position.
	sendMove(t, aConn, 1111, 2222)
	if _, ok := w.wait(2*time.Second, isMoved("p1", 1111, 2222)); !ok {
		t.Fatal("w did not receive old p1 move")
	}
	if !e.waitPosition(roomID, "p1", ws.PlayerPos{X: 1111, Y: 2222}, 2*time.Second) {
		t.Fatal("old p1 position not recorded")
	}

	// Full disconnect before reconnecting.
	_ = aConn.Close()
	if !e.waitSeatAbsent(roomID, "p1", 2*time.Second) {
		t.Fatal("old p1 seat not cleaned up")
	}
	w.wait(2*time.Second, isLeft("p1"))

	// New connection, new nickname, immediately.
	bConn := e.dialWS(roomID, "p1", "NewName")
	b := newEventReader(bConn, 512)

	rsEv, ok := b.wait(2*time.Second, func(ev domain.Event) bool {
		return ev.Type == domain.EventRoomState
	})
	if !ok {
		t.Fatal("reconnected p1 did not receive room_state")
	}
	rs := decodeRoomState(t, rsEv)
	if old, present := rs.Positions["p1"]; present && old == (ws.PlayerPos{X: 1111, Y: 2222}) {
		t.Fatalf("reconnect snapshot carried old position %+v", old)
	}
	if rs.Nicknames["p1"] != "NewName" {
		t.Fatalf("reconnect snapshot nickname = %q, want NewName", rs.Nicknames["p1"])
	}

	// The new connection's moves are what the room sees now.
	sendMove(t, bConn, 33, 44)
	if _, ok := w.wait(2*time.Second, isMoved("p1", 33, 44)); !ok {
		t.Fatal("w did not receive move from the new p1 connection")
	}
	if !e.waitPosition(roomID, "p1", ws.PlayerPos{X: 33, Y: 44}, 2*time.Second) {
		t.Fatal("hub did not adopt new p1 position")
	}
}

// A4/A5 overlap variant: a second connection for the same player appears
// while the old one is still open (fast switching). The new generation wins,
// the old connection is evicted and its late teardown must not emit a
// misleading player_left or clobber the new seat.
func TestAcceptance_A4b_RapidConnectionSwitchFencesOldConn(t *testing.T) {
	e := newEnv(t)
	roomID := e.createRoom("switch", 10)
	e.join(roomID, "w1")
	e.join(roomID, "p1")

	wConn := e.dialWS(roomID, "w1", "Watcher")
	w := newEventReader(wConn, 1024)
	aConn := e.dialWS(roomID, "p1", "P1-old")
	a := newEventReader(aConn, 1024)
	w.wait(2*time.Second, isJoined("w1"))
	a.wait(2*time.Second, isJoined("p1"))

	sendMove(t, wConn, 10, 10) // keep snapshot gate populated
	sendMove(t, aConn, 1, 1)
	w.wait(2*time.Second, isMoved("p1", 1, 1))

	// Open the replacement without closing A.
	bConn, err := dialWSErr(e.server, roomID, "p1", "P1-new")
	if err != nil {
		t.Fatalf("dial replacement: %v", err)
	}
	t.Cleanup(func() { _ = bConn.Close() })
	b := newEventReader(bConn, 1024)

	rsEv, ok := b.wait(2*time.Second, func(ev domain.Event) bool {
		return ev.Type == domain.EventRoomState
	})
	if !ok {
		t.Fatal("replacement did not receive room_state")
	}
	rs := decodeRoomState(t, rsEv)
	if old, present := rs.Positions["p1"]; present && old == (ws.PlayerPos{X: 1, Y: 1}) {
		t.Fatal("replacement snapshot carried the superseded connection position")
	}
	if rs.Nicknames["p1"] != "P1-new" {
		t.Fatalf("nickname not taken over by new generation: %q", rs.Nicknames["p1"])
	}

	// The old connection must have been evicted from the seat table.
	if !pollUntil(2*time.Second, func() bool {
		return e.hub.RoomSeatCount(roomID) == 2
	}) {
		t.Fatalf("expected 2 live seats (w1 + p1-new), got %d", e.hub.RoomSeatCount(roomID))
	}

	// New generation's move reaches the watcher.
	sendMove(t, bConn, 99, 88)
	if _, ok := w.wait(2*time.Second, isMoved("p1", 99, 88)); !ok {
		t.Fatal("w did not receive move from replacement connection")
	}

	// The stale connection's teardown must not announce p1 leaving.
	for _, ev := range w.collect(400 * time.Millisecond) {
		if ev.Type == domain.EventPlayerLeft && ev.PlayerID == "p1" {
			t.Fatal("stale connection teardown emitted player_left for the active seat")
		}
	}
}

// A5: concurrent HTTP joins never oversell MaxPlayers and never duplicate;
// concurrent WS registration of many players yields exactly one seat each,
// and mixed churn for shared player IDs stays consistent under race.
func TestAcceptance_A5_ConcurrentJoinsNoOversell(t *testing.T) {
	e := newEnv(t)

	// 100 distinct players racing for 20 seats.
	roomID := e.createRoom("race-http", 20)
	const total = 100
	var wg sync.WaitGroup
	statuses := make(chan int, total)
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			statuses <- e.join(roomID, fmt.Sprintf("c%03d", i))
		}(i)
	}
	wg.Wait()
	close(statuses)

	accepted, rejected := 0, 0
	for code := range statuses {
		switch code {
		case http.StatusOK:
			accepted++
		case http.StatusConflict:
			rejected++
		default:
			t.Fatalf("unexpected join status %d", code)
		}
	}
	if accepted != 20 || rejected != 80 {
		t.Fatalf("capacity race: accepted=%d rejected=%d, want 20/80", accepted, rejected)
	}
	room := e.room(roomID)
	if len(room.PlayerIDs) != 20 {
		t.Fatalf("stored seats = %d, want 20: %v", len(room.PlayerIDs), room.PlayerIDs)
	}
	seen := map[string]bool{}
	for _, pid := range room.PlayerIDs {
		if seen[pid] {
			t.Fatalf("duplicate seat %s", pid)
		}
		seen[pid] = true
	}

	// 80 WS connections, each one distinct seat, each reporting a position.
	wsRoom := e.createRoom("race-ws", 0)
	const n = 80
	conns := make([]*websocket.Conn, n)
	for i := 0; i < n; i++ {
		c := e.dialWS(wsRoom, fmt.Sprintf("w%02d", i), fmt.Sprintf("W%02d", i))
		conns[i] = c
		newEventReader(c, 1024)
	}
	for i := 0; i < n; i++ {
		sendMove(t, conns[i], float64(i), float64(i)*2)
	}

	if !pollUntil(2*time.Second, func() bool {
		pos, _ := e.hub.SnapshotRoomState(wsRoom)
		return len(pos) == n
	}) {
		pos, nicks := e.hub.SnapshotRoomState(wsRoom)
		t.Fatalf("WS positions = %d nicks = %d, want %d", len(pos), len(nicks), n)
	}
	if got := e.hub.RoomSeatCount(wsRoom); got != n {
		t.Fatalf("live WS seats = %d, want %d", got, n)
	}

	// A late observer receives a complete, duplicate-free snapshot.
	oConn := e.dialWS(wsRoom, "observer", "Obs")
	o := newEventReader(oConn, 1024)
	rsEv, ok := o.wait(2*time.Second, func(ev domain.Event) bool {
		return ev.Type == domain.EventRoomState
	})
	if !ok {
		t.Fatal("observer missing room_state under concurrency")
	}
	rs := decodeRoomState(t, rsEv)
	if len(rs.Positions) != n {
		t.Fatalf("snapshot positions = %d, want %d", len(rs.Positions), n)
	}
	if len(rs.Nicknames) != n+1 { // 80 players + observer
		t.Fatalf("snapshot nicknames = %d, want %d", len(rs.Nicknames), n+1)
	}

	// Concurrent churn: many short-lived connections, including repeated
	// connections for the same 10 player IDs (fast switching).
	var churnWG sync.WaitGroup
	errCh := make(chan error, 40)
	for i := 0; i < 40; i++ {
		churnWG.Add(1)
		go func(i int) {
			defer churnWG.Done()
			pid := fmt.Sprintf("churn%d", i%10)
			c, err := dialWSErr(e.server, wsRoom, pid, pid)
			if err != nil {
				errCh <- err
				return
			}
			time.Sleep(15 * time.Millisecond)
			_ = c.Close()
		}(i)
	}
	churnWG.Wait()
	close(errCh)
	for err := range errCh {
		t.Errorf("churn dial: %v", err)
	}

	// Let Run process all unregisters.
	if !pollUntil(2*time.Second, func() bool {
		_, nicks := e.hub.SnapshotRoomState(wsRoom)
		for i := 0; i < 10; i++ {
			if _, ok := nicks[fmt.Sprintf("churn%d", i)]; ok {
				return false
			}
		}
		return e.hub.RoomSeatCount(wsRoom) == n+1 // 80 stable + observer
	}) {
		_, nicks := e.hub.SnapshotRoomState(wsRoom)
		t.Fatalf("churn did not settle: seats=%d nicks=%d", e.hub.RoomSeatCount(wsRoom), len(nicks))
	}

	// Stable seats still intact.
	pos, _ := e.hub.SnapshotRoomState(wsRoom)
	for i := 0; i < n; i++ {
		pid := fmt.Sprintf("w%02d", i)
		if _, ok := pos[pid]; !ok {
			t.Fatalf("stable seat %s lost after churn", pid)
		}
	}
}

// A6: with Redis absent (nil client), the durable member list returned by the
// HTTP API and the in-memory realtime seat projection describe the same
// players; repeated joins and a disconnect/reconnect cycle never split them.
func TestAcceptance_A6_RedisNilStoreRealtimeConsistency(t *testing.T) {
	e := newEnv(t)
	roomID := e.createRoom("no-redis", 5)

	// HTTP join (service has nil redis -> no pub/sub, local stack only).
	if code := e.join(roomID, "p1"); code != http.StatusOK {
		t.Fatalf("join p1: %d", code)
	}
	for i := 0; i < 5; i++ {
		if code := e.join(roomID, "p1"); code != http.StatusOK {
			t.Fatalf("idempotent replay %d: %d", i, code)
		}
	}

	apiRoom := e.room(roomID)
	if len(apiRoom.PlayerIDs) != 1 || apiRoom.PlayerIDs[0] != "p1" {
		t.Fatalf("API member list inconsistent: %v", apiRoom.PlayerIDs)
	}

	// Open the realtime connection with the same identity/nickname and move so
	// a snapshot exists for the observer.
	p1 := e.dialWS(roomID, "p1", "Alice")
	r1 := newEventReader(p1, 256)
	r1.wait(2*time.Second, isJoined("p1"))
	sendMove(t, p1, 42, 42)
	if !e.waitPosition(roomID, "p1", ws.PlayerPos{X: 42, Y: 42}, 2*time.Second) {
		t.Fatal("realtime projection missing p1 position")
	}
	if !e.waitSeatPresent(roomID, "p1", 2*time.Second) {
		t.Fatal("realtime projection missing p1 nickname")
	}

	// An observer sees the same membership through room_state.
	o := e.dialWS(roomID, "o1", "Obs")
	ro := newEventReader(o, 256)
	rsEv, ok := ro.wait(2*time.Second, func(ev domain.Event) bool {
		return ev.Type == domain.EventRoomState
	})
	if !ok {
		t.Fatal("observer did not receive room_state")
	}
	rs := decodeRoomState(t, rsEv)
	if rs.Nicknames["p1"] != "Alice" {
		t.Fatalf("room_state nickname p1 = %q, want Alice", rs.Nicknames["p1"])
	}
	if pos, ok := rs.Positions["p1"]; !ok || pos != (ws.PlayerPos{X: 42, Y: 42}) {
		t.Fatalf("room_state p1 position = %+v, want {42 42}", rs.Positions["p1"])
	}

	// Disconnect -> realtime presence converges away (A3); durable seat stays
	// for the returning member (membership is the capacity reservation).
	_ = p1.Close()
	if !e.waitSeatAbsent(roomID, "p1", 2*time.Second) {
		t.Fatal("p1 realtime seat did not converge away")
	}
	if apiRoomAfter := e.room(roomID); len(apiRoomAfter.PlayerIDs) != 1 {
		t.Fatalf("durable membership should survive a WS disconnect: %v", apiRoomAfter.PlayerIDs)
	}

	// Reconnect -> realtime and API agree again, and the replay join is still
	// accepted.
	p1b := e.dialWS(roomID, "p1", "Alice")
	r1b := newEventReader(p1b, 256)
	r1b.wait(2*time.Second, isJoined("p1"))
	if code := e.join(roomID, "p1"); code != http.StatusOK {
		t.Fatalf("reconnect-time join replay: expected 200, got %d", code)
	}
	if !e.waitSeatPresent(roomID, "p1", 2*time.Second) {
		t.Fatal("realtime seat not restored on reconnect")
	}
	apiFinal := e.room(roomID)
	if len(apiFinal.PlayerIDs) != 1 {
		t.Fatalf("API list drifted after reconnect: %v", apiFinal.PlayerIDs)
	}
}

// Explicit leave releases the durable seat and is idempotent.
func TestAcceptance_LeaveRoom(t *testing.T) {
	e := newEnv(t)
	roomID := e.createRoom("leave", 10)
	if code := e.join(roomID, "p1"); code != http.StatusOK {
		t.Fatalf("join: %d", code)
	}

	body := fmt.Sprintf(`{"roomId":%q,"playerId":"p1"}`, roomID)
	resp, err := e.hc.Post(e.url("/leave-room"), "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("leave status = %d", resp.StatusCode)
	}
	if got := e.room(roomID); len(got.PlayerIDs) != 0 {
		t.Fatalf("members after leave = %v", got.PlayerIDs)
	}

	// Idempotent leave.
	resp, err = e.hc.Post(e.url("/leave-room"), "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("idempotent leave status = %d", resp.StatusCode)
	}

	// Leaving a missing room is 404.
	missing := `{"roomId":"nope","playerId":"p1"}`
	resp, err = e.hc.Post(e.url("/leave-room"), "application/json", strings.NewReader(missing))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("leave missing room status = %d, want 404", resp.StatusCode)
	}

	// Health endpoint for harness readiness probes.
	resp, err = e.hc.Get(e.url("/health"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health status = %d", resp.StatusCode)
	}
}
