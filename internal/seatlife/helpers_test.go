// Package seatlife_test contains end-to-end acceptance checks for the
// room-seat lifecycle: idempotent join, capacity protection, disconnect
// convergence (<2s), generation-fenced reconnect, and concurrency safety.
//
// It lives in its own package so its helpers cannot collide with the
// in-package test helpers of internal/server/api/http.
package seatlife_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"game-server/internal/error_handling"
	httpserver "game-server/internal/server/api/http"
	"game-server/internal/server/api/ws"
	"game-server/internal/server/domain"
	"game-server/internal/service"
	"game-server/internal/store"

	"github.com/gorilla/websocket"
)

type env struct {
	t      *testing.T
	server *httptest.Server
	hub    *ws.Hub
	st     *store.MemoryStore
	hc     *http.Client
}

func newEnv(t *testing.T) *env {
	t.Helper()

	st := store.NewMemoryStore()
	svcs := service.NewServices(st, nil) // Redis unavailable -> local-only fan-out
	hub := ws.NewHub()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go hub.Run(ctx, nil)

	h := &httpserver.Handler{Services: svcs, Hub: hub}
	srv := httptest.NewServer(h.SetupHandler())
	t.Cleanup(srv.Close)

	return &env{
		t:      t,
		server: srv,
		hub:    hub,
		st:     st,
		hc:     srv.Client(),
	}
}

func (e *env) url(path string) string { return e.server.URL + path }

func (e *env) createRoom(name string, maxPlayers int) string {
	e.t.Helper()
	body := fmt.Sprintf(`{"name":%q,"max-players":%d}`, name, maxPlayers)
	resp, err := e.hc.Post(e.url("/create-room"), "application/json", strings.NewReader(body))
	if err != nil {
		e.t.Fatalf("create-room: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		e.t.Fatalf("create-room status=%d body=%s", resp.StatusCode, b)
	}
	var ar error_handling.APIResponse
	if err := json.NewDecoder(resp.Body).Decode(&ar); err != nil {
		e.t.Fatalf("decode create-room: %v", err)
	}
	data, _ := json.Marshal(ar.Data)
	var room domain.Room
	if err := json.Unmarshal(data, &room); err != nil {
		e.t.Fatalf("decode room data: %v", err)
	}
	return room.ID
}

// join returns the HTTP status code of POST /join-room.
func (e *env) join(roomID, playerID string) int {
	e.t.Helper()
	body := fmt.Sprintf(`{"roomId":%q,"playerId":%q}`, roomID, playerID)
	resp, err := e.hc.Post(e.url("/join-room"), "application/json", strings.NewReader(body))
	if err != nil {
		e.t.Fatalf("join-room: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

// joinErrCode returns the decoded error code for a failed join.
func (e *env) joinErrCode(roomID, playerID string) (int, error_handling.Code) {
	e.t.Helper()
	body := fmt.Sprintf(`{"roomId":%q,"playerId":%q}`, roomID, playerID)
	resp, err := e.hc.Post(e.url("/join-room"), "application/json", strings.NewReader(body))
	if err != nil {
		e.t.Fatalf("join-room: %v", err)
	}
	defer resp.Body.Close()
	var ar error_handling.APIResponse
	_ = json.NewDecoder(resp.Body).Decode(&ar)
	if ar.Error == nil {
		return resp.StatusCode, ""
	}
	return resp.StatusCode, ar.Error.Code
}

func (e *env) room(roomID string) domain.Room {
	e.t.Helper()
	resp, err := e.hc.Get(e.url("/get-room?roomId=" + url.QueryEscape(roomID)))
	if err != nil {
		e.t.Fatalf("get-room: %v", err)
	}
	defer resp.Body.Close()
	var ar error_handling.APIResponse
	if err := json.NewDecoder(resp.Body).Decode(&ar); err != nil {
		e.t.Fatalf("decode get-room: %v", err)
	}
	data, _ := json.Marshal(ar.Data)
	var room domain.Room
	if err := json.Unmarshal(data, &room); err != nil {
		e.t.Fatalf("decode room: %v", err)
	}
	return room
}

func wsURL(server *httptest.Server, roomID, playerID, nickname string) string {
	return "ws" + strings.TrimPrefix(server.URL, "http") +
		"/ws?roomId=" + url.QueryEscape(roomID) +
		"&playerId=" + url.QueryEscape(playerID) +
		"&nickname=" + url.QueryEscape(nickname)
}

// dialWS connects a WebSocket and arranges closure at test end.
func (e *env) dialWS(roomID, playerID, nickname string) *websocket.Conn {
	e.t.Helper()
	c, _, err := websocket.DefaultDialer.Dial(wsURL(e.server, roomID, playerID, nickname), nil)
	if err != nil {
		e.t.Fatalf("dial ws room=%s player=%s: %v", roomID, playerID, err)
	}
	e.t.Cleanup(func() { _ = c.Close() })
	return c
}

func dialWSErr(server *httptest.Server, roomID, playerID, nickname string) (*websocket.Conn, error) {
	c, _, err := websocket.DefaultDialer.Dial(wsURL(server, roomID, playerID, nickname), nil)
	return c, err
}

func sendMove(t *testing.T, c *websocket.Conn, x, y float64) {
	t.Helper()
	msg := fmt.Sprintf(`{"type":"move","x":%v,"y":%v}`, x, y)
	if err := c.WriteMessage(websocket.TextMessage, []byte(msg)); err != nil {
		t.Fatalf("send move: %v", err)
	}
}

// eventReader continuously reads a connection and buffers events.
type eventReader struct {
	conn *websocket.Conn
	ch   chan domain.Event
}

func newEventReader(c *websocket.Conn, buffer int) *eventReader {
	r := &eventReader{conn: c, ch: make(chan domain.Event, buffer)}
	go func() {
		for {
			_, msg, err := c.ReadMessage()
			if err != nil {
				return
			}
			var ev domain.Event
			if err := json.Unmarshal(msg, &ev); err != nil {
				continue
			}
			select {
			case r.ch <- ev:
			default:
				// Buffer overflow: drop rather than block the read pump.
			}
		}
	}()
	return r
}

// wait waits for an event matching pred, draining the channel meanwhile.
func (r *eventReader) wait(timeout time.Duration, pred func(domain.Event) bool) (domain.Event, bool) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		select {
		case ev := <-r.ch:
			if pred == nil || pred(ev) {
				return ev, true
			}
		case <-deadline.C:
			return domain.Event{}, false
		}
	}
}

// drain discards events already buffered for the given duration.
func (r *eventReader) drain(d time.Duration) {
	deadline := time.After(d)
	for {
		select {
		case <-r.ch:
		case <-deadline:
			return
		}
	}
}

// collect reads and returns every event arriving within d.
func (r *eventReader) collect(d time.Duration) []domain.Event {
	var out []domain.Event
	deadline := time.NewTimer(d)
	defer deadline.Stop()
	for {
		select {
		case ev := <-r.ch:
			out = append(out, ev)
		case <-deadline.C:
			return out
		}
	}
}

func isJoined(playerID string) func(domain.Event) bool {
	return func(ev domain.Event) bool {
		return ev.Type == domain.EventPlayerJoined && ev.PlayerID == playerID
	}
}

func isLeft(playerID string) func(domain.Event) bool {
	return func(ev domain.Event) bool {
		return ev.Type == domain.EventPlayerLeft && ev.PlayerID == playerID
	}
}

func isMoved(playerID string, x, y float64) func(domain.Event) bool {
	return func(ev domain.Event) bool {
		if ev.Type != domain.EventPlayerMoved || ev.PlayerID != playerID {
			return false
		}
		p, ok := ev.Payload.(map[string]any)
		if !ok {
			return false
		}
		fx, _ := p["x"].(float64)
		fy, _ := p["y"].(float64)
		return fx == x && fy == y
	}
}

type roomStatePayload struct {
	Positions map[string]ws.PlayerPos `json:"positions"`
	Nicknames map[string]string       `json:"nicknames"`
}

func decodeRoomState(t *testing.T, ev domain.Event) roomStatePayload {
	t.Helper()
	var rs roomStatePayload
	data, err := json.Marshal(ev.Payload)
	if err != nil {
		t.Fatalf("marshal room_state payload: %v", err)
	}
	if err := json.Unmarshal(data, &rs); err != nil {
		t.Fatalf("unmarshal room_state: %v", err)
	}
	return rs
}

// waitSeatAbsent polls the hub projection until playerID has no position and
// no nickname, or the timeout elapses.
func (e *env) waitSeatAbsent(roomID, playerID string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		pos, nicks := e.hub.SnapshotRoomState(roomID)
		_, hasPos := pos[playerID]
		_, hasNick := nicks[playerID]
		if !hasPos && !hasNick {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

func (e *env) waitSeatPresent(roomID, playerID string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		_, nicks := e.hub.SnapshotRoomState(roomID)
		if _, ok := nicks[playerID]; ok {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

func (e *env) waitPosition(roomID, playerID string, want ws.PlayerPos, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		pos, _ := e.hub.SnapshotRoomState(roomID)
		if got, ok := pos[playerID]; ok && got == want {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

// pollUntil runs pred repeatedly until it returns true or the timeout.
func pollUntil(timeout time.Duration, pred func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pred() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return pred()
}
