package ws

import (
	"context"
	"encoding/json"
	"log"
	"sync"
	"time"

	"game-server/internal/redis"
	"game-server/internal/server/domain"
)

type PlayerPos struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// Hub is the realtime authority for room presence.
//
// Identity model: a seat is keyed by (RoomID, PlayerID). A player holds at
// most one seat in a room at any time, regardless of how many connections
// they open or how often they (re)join. Each connection claims a generation
// of that seat; a newer connection supersedes an older one, and the old
// connection's late teardown can never remove the new generation's state.
//
// The maps kept here are the in-memory realtime projection of room
// membership. The durable membership lives in the store behind
// RoomService; the two are kept consistent by the idempotent join flow and
// by the single-seat-per-player rule on both sides.
type Hub struct {
	// clients is the registry of live connection objects. A connection is
	// removed here exactly once, when its ownership ends.
	clients map[*Client]bool
	// rooms maps roomID -> the set of connections that currently own a seat
	// in that room. At most one connection per (room, player) is present.
	rooms map[string]map[*Client]bool

	register   chan *Client
	unregister chan *Client

	// mu guards all maps above and the presence maps below. Broadcast fan-out
	// holds the read lock while doing non-blocking channel sends; connection
	// teardown closes Send under the write lock, so a send can never race a
	// channel close.
	mu sync.RWMutex

	// playerPositions[roomID][playerID] is the latest known position of the
	// seat's current generation. It is deleted the moment the owning
	// connection goes away (and cleared when a replacement connection claims
	// the seat), so stale coordinates never reach a fresh room_state.
	playerPositions map[string]map[string]PlayerPos
	// nicknames[roomID][playerID] is the display name of the seat.
	nicknames map[string]map[string]string
	// seatGen[roomID][playerID] is the current seat generation.
	seatGen map[string]map[string]uint64
}

func NewHub() *Hub {
	return &Hub{
		clients:         make(map[*Client]bool),
		rooms:           make(map[string]map[*Client]bool),
		register:        make(chan *Client),
		unregister:      make(chan *Client),
		playerPositions: make(map[string]map[string]PlayerPos),
		nicknames:       make(map[string]map[string]string),
		seatGen:         make(map[string]map[string]uint64),
	}
}

func (h *Hub) Run(ctx context.Context, rdb *redis.Client) {
	go h.startRedisSubscriber(ctx, rdb)

	for {
		select {
		case client := <-h.register:
			h.handleRegister(client)
		case client := <-h.unregister:
			h.handleUnregister(client)
		case <-ctx.Done():
			return
		}
	}
}

// handleRegister claims (or re-claims) the player's seat for this connection.
// All map mutation happens here in the single Run goroutine.
func (h *Hub) handleRegister(client *Client) {
	roomID := client.RoomID
	playerID := client.PlayerID
	nickname := client.Nickname
	if nickname == "" {
		nickname = playerID
	}

	h.mu.Lock()

	h.clients[client] = true
	if h.rooms[roomID] == nil {
		h.rooms[roomID] = make(map[*Client]bool)
	}

	if h.seatGen[roomID] == nil {
		h.seatGen[roomID] = make(map[string]uint64)
	}
	h.seatGen[roomID][playerID]++
	client.gen = h.seatGen[roomID][playerID]

	// Fast switching / duplicate connections for the same player: evict the
	// previous connection that still owns this seat. Its delayed unregister
	// is fenced because it is no longer in the client registry.
	var previous *Client
	for c := range h.rooms[roomID] {
		if c != client && c.PlayerID == playerID {
			previous = c
			break
		}
	}
	if previous != nil {
		delete(h.rooms[roomID], previous)
		delete(h.clients, previous)
		previous.closeSend()
		_ = previous.Conn.Close()
	}

	h.rooms[roomID][client] = true

	if h.nicknames[roomID] == nil {
		h.nicknames[roomID] = make(map[string]string)
	}
	h.nicknames[roomID][playerID] = nickname

	// The new connection starts with no carried position. Drop any
	// coordinates left by the previous generation so the snapshot sent below
	// (and every later observer) reflects the new connection only.
	if positions := h.playerPositions[roomID]; positions != nil {
		delete(positions, playerID)
	}

	h.mu.Unlock()

	// Snapshot first (direct to the newcomer), then announce the join to the
	// whole room — preserving the established event ordering.
	h.sendRoomState(client)

	h.BroadcastToRoom(roomID, domain.Event{
		Type:      domain.EventPlayerJoined,
		RoomID:    roomID,
		PlayerID:  playerID,
		Payload:   map[string]string{"nickname": nickname},
		Timestamp: time.Now(),
	})
}

// handleUnregister releases the seat only when the departing connection is
// the seat's current generation. A superseded connection's teardown is a
// no-op for seat state and does not emit player_left, because the newer
// connection still owns the seat.
func (h *Hub) handleUnregister(client *Client) {
	roomID := client.RoomID
	playerID := client.PlayerID

	h.mu.Lock()

	_, registered := h.clients[client]
	announceLeft := false

	if registered {
		delete(h.clients, client)

		if roomClients, ok := h.rooms[roomID]; ok {
			delete(roomClients, client)

			currentGen := uint64(0)
			if gens := h.seatGen[roomID]; gens != nil {
				currentGen = gens[playerID]
			}
			isCurrentSeat := client.gen != 0 && client.gen == currentGen
			announceLeft = isCurrentSeat

			if isCurrentSeat {
				// The live seat went away: remove position and nickname now so
				// the player vanishes from room state well within the 2s SLA.
				if positions := h.playerPositions[roomID]; positions != nil {
					delete(positions, playerID)
				}
				if nicks := h.nicknames[roomID]; nicks != nil {
					delete(nicks, playerID)
				}
				if gens := h.seatGen[roomID]; gens != nil {
					delete(gens, playerID)
				}
			}

			if len(roomClients) == 0 {
				// No live connections remain in the room: drop all projections.
				delete(h.rooms, roomID)
				delete(h.playerPositions, roomID)
				delete(h.nicknames, roomID)
				delete(h.seatGen, roomID)
			}
		}

		client.closeSend()
	}

	h.mu.Unlock()

	if announceLeft {
		h.BroadcastToRoom(roomID, domain.Event{
			Type:      domain.EventPlayerLeft,
			RoomID:    roomID,
			PlayerID:  playerID,
			Timestamp: time.Now(),
		})
	}
}

// sendRoomState sends the current position/nickname snapshot to a newly
// registered client. The snapshot is copied and marshaled under the read
// lock to avoid concurrent map access with move updates.
func (h *Hub) sendRoomState(client *Client) {
	h.mu.RLock()
	positions := h.playerPositions[client.RoomID]
	nicks := h.nicknames[client.RoomID]

	// Preserve the historical gate: a snapshot is only emitted once the room
	// has at least one known position and at least two nicknames. This keeps
	// the first event of a lone joining client as player_joined.
	if len(positions) == 0 || len(nicks) <= 1 {
		h.mu.RUnlock()
		return
	}

	posCopy := make(map[string]PlayerPos, len(positions))
	for pid, pos := range positions {
		posCopy[pid] = pos
	}
	nickCopy := make(map[string]string, len(nicks))
	for pid, nick := range nicks {
		nickCopy[pid] = nick
	}
	h.mu.RUnlock()

	payload := map[string]interface{}{
		"positions": posCopy,
		"nicknames": nickCopy,
	}

	event := domain.Event{
		Type:      domain.EventRoomState,
		RoomID:    client.RoomID,
		Payload:   payload,
		Timestamp: time.Now(),
	}

	data, err := json.Marshal(event)
	if err != nil {
		return
	}

	h.mu.RLock()
	defer h.mu.RUnlock()
	select {
	case client.Send <- data:
	default:
		// Newcomer's queue is full already (unlikely); the next state events
		// will converge its view.
	}
}

func (h *Hub) HandleMessage(client *Client, data []byte) {
	var msg struct {
		Type   string   `json:"type"`
		X      *float64 `json:"x,omitempty"`
		Y      *float64 `json:"y,omitempty"`
		CoinId string   `json:"coinId,omitempty"`
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		return
	}

	switch msg.Type {
	case "move":
		if msg.X == nil || msg.Y == nil {
			return
		}

		h.mu.Lock()
		// Fence stale connections: only the connection that currently owns the
		// seat generation may update its position. This prevents an old
		// connection's late moves from repopulating a reconnecting seat.
		if gens := h.seatGen[client.RoomID]; gens != nil {
			if current, ok := gens[client.PlayerID]; ok && current != client.gen {
				h.mu.Unlock()
				return
			}
		}
		if h.playerPositions[client.RoomID] == nil {
			h.playerPositions[client.RoomID] = make(map[string]PlayerPos)
		}
		h.playerPositions[client.RoomID][client.PlayerID] = PlayerPos{X: *msg.X, Y: *msg.Y}
		h.mu.Unlock()

		event := domain.Event{
			Type:     domain.EventPlayerMoved,
			RoomID:   client.RoomID,
			PlayerID: client.PlayerID,
			Payload: map[string]float64{
				"x": *msg.X,
				"y": *msg.Y,
			},
			Timestamp: time.Now(),
		}
		h.BroadcastToRoom(client.RoomID, event)

	case "collect":
		if msg.CoinId == "" {
			return
		}

		event := domain.Event{
			Type:     domain.EventCoinCollected,
			RoomID:   client.RoomID,
			PlayerID: client.PlayerID,
			Payload: map[string]interface{}{
				"coinId": msg.CoinId,
			},
			Timestamp: time.Now(),
		}
		h.BroadcastToRoom(client.RoomID, event)
	}
}

// BroadcastToRoom fans a serialized event out to every connection that
// currently owns a seat in the room. Marshaling happens once; fan-out is
// non-blocking so one slow consumer cannot delay the rest of the room.
func (h *Hub) BroadcastToRoom(roomID string, event domain.Event) {
	data, err := json.Marshal(event)
	if err != nil {
		return
	}

	h.mu.RLock()
	defer h.mu.RUnlock()

	for client := range h.rooms[roomID] {
		select {
		case client.Send <- data:
		default:
			// Drop this frame for a stalled consumer. Continuous move state
			// self-heals on the next update; the WritePump write deadline and
			// disconnect path eventually reclaim the connection.
		}
	}
}

// RoomSeatCount returns the number of live seats (current connections) in a
// room. It is intended for diagnostics/tests.
func (h *Hub) RoomSeatCount(roomID string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.rooms[roomID])
}

// SnapshotRoomState returns the current position/nickname maps for a room.
// It is intended for diagnostics/tests and returns copies.
func (h *Hub) SnapshotRoomState(roomID string) (map[string]PlayerPos, map[string]string) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	positions := make(map[string]PlayerPos, len(h.playerPositions[roomID]))
	for pid, pos := range h.playerPositions[roomID] {
		positions[pid] = pos
	}
	nicks := make(map[string]string, len(h.nicknames[roomID]))
	for pid, nick := range h.nicknames[roomID] {
		nicks[pid] = nick
	}
	return positions, nicks
}

func (h *Hub) startRedisSubscriber(ctx context.Context, rdb *redis.Client) {
	if rdb == nil {
		return
	}

	pubsub := rdb.PSubscribe(ctx, "room:*")
	defer pubsub.Close()

	ch := pubsub.Channel()
	for msg := range ch {
		var event domain.Event
		if err := json.Unmarshal([]byte(msg.Payload), &event); err != nil {
			log.Printf("Failed to unmarshal Redis event: %v", err)
			continue
		}
		h.BroadcastToRoom(event.RoomID, event)
	}
}
