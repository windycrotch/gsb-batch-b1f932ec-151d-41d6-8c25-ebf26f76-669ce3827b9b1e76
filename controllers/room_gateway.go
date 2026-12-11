package controllers

import (
	"encoding/json"
	"fmt"
	"sync"
	"time"

	socketio "github.com/googollee/go-socket.io"
	"github.com/kooinam/fab.io/actors"
	"github.com/kooinam/fab.io/logger"
)

// Room event names on the socket.io namespace. The wire payload is a JSON
// string (the established fab.io convention: handlers receive `message string`).
const (
	SocketEventJoin    = "RoomJoin"
	SocketEventMessage = "RoomMessage"
	SocketEventQuery   = "RoomQuery"
	SocketEventClose   = "RoomClose"

	SocketPushMembers = "RoomMembers"
	SocketPushEvent   = "RoomEvent"
	SocketPushClosed  = "RoomClosed"
)

// ackEnvelope is the JSON body returned in socket.io acknowledgements.
type ackEnvelope struct {
	Status   string      `json:"status"`
	Response interface{} `json:"response,omitempty"`
	Error    string      `json:"error,omitempty"`
}

func ackSuccess(response interface{}) string {
	payload, _ := json.Marshal(ackEnvelope{Status: StatusSuccess, Response: response})
	return string(payload)
}

func ackFailure(err error) string {
	payload, _ := json.Marshal(ackEnvelope{Status: StatusError, Error: err.Error()})
	return string(payload)
}

// ConnBinding is the identity binding of one physical socket.io connection to
// a stable player ID. Player identity is the application-supplied playerId,
// never the transport connection ID alone.
type ConnBinding struct {
	PlayerID   string
	RoomID     string
	ConnID     string
	Generation uint64
	conn       socketio.Conn
}

// ConnectionRegistry maintains the connection-lifecycle ownership map:
//
//	connID   -> binding (every live connection that has joined)
//	playerID -> the single currently valid binding
//
// When a player reconnects, Bind bumps the generation and supersedes the
// previous binding. The old connection's callbacks then fail Authorize and
// its late disconnect is a no-op for membership.
type ConnectionRegistry struct {
	mu       sync.RWMutex
	byConn   map[string]*ConnBinding
	byPlayer map[string]*ConnBinding
	nextGen  map[string]uint64
}

// NewConnectionRegistry creates an empty registry.
func NewConnectionRegistry() *ConnectionRegistry {
	return &ConnectionRegistry{
		byConn:   make(map[string]*ConnBinding),
		byPlayer: make(map[string]*ConnBinding),
		nextGen:  make(map[string]uint64),
	}
}

// Bind registers conn as the current connection for playerID. It returns the
// new binding (with a monotonic per-player generation). Any previous binding
// for the player is superseded and removed from the conn index.
func (registry *ConnectionRegistry) Bind(playerID string, conn socketio.Conn) *ConnBinding {
	registry.mu.Lock()
	defer registry.mu.Unlock()

	generation := registry.nextGen[playerID] + 1
	registry.nextGen[playerID] = generation

	binding := &ConnBinding{
		PlayerID:   playerID,
		ConnID:     conn.ID(),
		Generation: generation,
		conn:       conn,
	}

	if old := registry.byPlayer[playerID]; old != nil {
		delete(registry.byConn, old.ConnID)
	}

	registry.byPlayer[playerID] = binding
	registry.byConn[binding.ConnID] = binding

	return binding
}

// Binding returns the binding for a connection ID, or nil.
func (registry *ConnectionRegistry) Binding(connID string) *ConnBinding {
	registry.mu.RLock()
	defer registry.mu.RUnlock()

	return registry.byConn[connID]
}

// Current returns the current binding for a player, or nil.
func (registry *ConnectionRegistry) Current(playerID string) *ConnBinding {
	registry.mu.RLock()
	defer registry.mu.RUnlock()

	return registry.byPlayer[playerID]
}

// Authorize reports whether conn is the single current connection of its
// bound player. A connection that was superseded by a reconnect is rejected.
func (registry *ConnectionRegistry) Authorize(conn socketio.Conn) (*ConnBinding, bool) {
	registry.mu.RLock()
	defer registry.mu.RUnlock()

	binding := registry.byConn[conn.ID()]
	if binding == nil {
		return nil, false
	}

	current := registry.byPlayer[binding.PlayerID]
	if current == nil || current.ConnID != binding.ConnID {
		return binding, false
	}

	return binding, true
}

// Unbind removes a connection. It returns the binding and whether it was the
// active connection for the player (i.e. whether room membership should be
// removed). A superseded old connection returns active=false.
func (registry *ConnectionRegistry) Unbind(connID string) (binding *ConnBinding, active bool) {
	registry.mu.Lock()
	defer registry.mu.Unlock()

	binding = registry.byConn[connID]
	if binding == nil {
		return nil, false
	}

	delete(registry.byConn, connID)

	current := registry.byPlayer[binding.PlayerID]
	if current != nil && current.ConnID == connID {
		delete(registry.byPlayer, binding.PlayerID)
		return binding, true
	}

	return binding, false
}

// ActivePlayers returns the number of players with one current connection.
func (registry *ConnectionRegistry) ActivePlayers() int {
	registry.mu.RLock()
	defer registry.mu.RUnlock()

	return len(registry.byPlayer)
}

// TrackedConnections returns the number of connection bindings still in the
// conn index (includes superseded connections whose disconnect has not yet
// been observed).
func (registry *ConnectionRegistry) TrackedConnections() int {
	registry.mu.RLock()
	defer registry.mu.RUnlock()

	return len(registry.byConn)
}

// RoomGateway wires real socket.io connections to actor-serialized rooms.
type RoomGateway struct {
	manager  *Manager
	rooms    *actors.RoomManager
	registry *ConnectionRegistry
	nsp      string
	timeout  time.Duration
}

// NewRoomGateway creates a gateway on namespace nsp (e.g. "/game").
func NewRoomGateway(manager *Manager, rooms *actors.RoomManager, nsp string) *RoomGateway {
	if nsp == "" {
		nsp = "/"
	}

	return &RoomGateway{
		manager:  manager,
		rooms:    rooms,
		registry: NewConnectionRegistry(),
		nsp:      nsp,
		timeout:  5 * time.Second,
	}
}

// Registry exposes the connection ownership registry.
func (gateway *RoomGateway) Registry() *ConnectionRegistry { return gateway.registry }

// Rooms exposes the actor-backed room manager.
func (gateway *RoomGateway) Rooms() *actors.RoomManager { return gateway.rooms }

// Namespace returns the wired socket.io namespace.
func (gateway *RoomGateway) Namespace() string { return gateway.nsp }

// Register installs the connect/disconnect/event handlers on the real
// socket.io server.
func (gateway *RoomGateway) Register() {
	server := gateway.manager.server

	server.OnConnect(gateway.nsp, func(conn socketio.Conn) error {
		logger.Debug("room gateway connected nsp=%v conn=%v", gateway.nsp, conn.ID())
		return nil
	})

	server.OnDisconnect(gateway.nsp, func(conn socketio.Conn, reason string) {
		gateway.handleDisconnect(conn, reason)
	})

	server.OnEvent(gateway.nsp, SocketEventJoin, func(conn socketio.Conn, message string) string {
		return gateway.handleJoin(conn, message)
	})

	server.OnEvent(gateway.nsp, SocketEventMessage, func(conn socketio.Conn, message string) string {
		return gateway.handleMessage(conn, message)
	})

	server.OnEvent(gateway.nsp, SocketEventQuery, func(conn socketio.Conn, message string) string {
		return gateway.handleQuery(conn, message)
	})

	server.OnEvent(gateway.nsp, SocketEventClose, func(conn socketio.Conn, message string) string {
		return gateway.handleClose(conn, message)
	})
}

type socketRoomRequest struct {
	RoomID   string                 `json:"roomId"`
	PlayerID string                 `json:"playerId"`
	Event    string                 `json:"event"`
	Data     map[string]interface{} `json:"data"`
}

func decodeRoomRequest(message string) socketRoomRequest {
	var request socketRoomRequest
	if message != "" {
		_ = json.Unmarshal([]byte(message), &request)
	}

	return request
}

func (gateway *RoomGateway) roomFor(roomID string) (*actors.Room, error) {
	if roomID == "" {
		return nil, fmt.Errorf("roomId is required")
	}

	room := gateway.rooms.GetRoom(roomID)
	if room == nil {
		var err error
		room, err = gateway.rooms.CreateRoom(roomID)
		if err != nil {
			return nil, err
		}

		gateway.installCloseHook(room)
	}

	return room, nil
}

func (gateway *RoomGateway) installCloseHook(room *actors.Room) {
	room.OnClosed = func(closedRoom *actors.Room, report *actors.CloseReport) {
		// Tell clients the room is gone, then release the socket.io room
		// routing table entry. The actor mailbox/goroutine was already
		// released by Room.Close.
		gateway.manager.server.BroadcastToRoom(gateway.nsp, closedRoom.ID(), SocketPushClosed, report)
		gateway.manager.server.ClearRoom(gateway.nsp, closedRoom.ID())
	}
}

func (gateway *RoomGateway) broadcastMembers(room *actors.Room, snapshot *actors.RoomSnapshot) {
	gateway.manager.server.BroadcastToRoom(gateway.nsp, room.ID(), SocketPushMembers, snapshot)
}

func (gateway *RoomGateway) handleJoin(conn socketio.Conn, message string) string {
	request := decodeRoomRequest(message)

	if request.PlayerID == "" {
		return ackFailure(fmt.Errorf("playerId is required"))
	}

	room, err := gateway.roomFor(request.RoomID)
	if err != nil {
		return ackFailure(err)
	}

	// Assign stable identity + monotonic generation at the socket boundary.
	binding := gateway.registry.Bind(request.PlayerID, conn)
	binding.RoomID = request.RoomID

	snapshot, err := room.Join(request.PlayerID, conn.ID(), binding.Generation)
	if err != nil {
		// The actor rejected the join (closed room / stale generation). Roll
		// the socket binding back so the registry never claims a membership
		// the actor does not have.
		if current := gateway.registry.Current(request.PlayerID); current != nil && current.ConnID == conn.ID() {
			gateway.registry.Unbind(conn.ID())
		}

		return ackFailure(err)
	}

	// Real socket.io room membership for delivery routing.
	conn.Join(room.ID())

	gateway.broadcastMembers(room, snapshot)

	return ackSuccess(snapshot)
}

func (gateway *RoomGateway) handleMessage(conn socketio.Conn, message string) string {
	request := decodeRoomRequest(message)

	// Socket-layer fencing: only the player's current connection may inject
	// events. A superseded old connection is rejected before the actor entry.
	binding, authorized := gateway.registry.Authorize(conn)
	if !authorized {
		logger.Debug("reject stale socket message conn=%v player=%v", conn.ID(), request.PlayerID)
		return ackFailure(fmt.Errorf("%w: connection %s is no longer the active connection",
			actors.ErrStaleConnection, conn.ID()))
	}

	room, err := gateway.roomFor(request.RoomID)
	if err != nil {
		return ackFailure(err)
	}

	eventName := request.Event
	if eventName == "" {
		eventName = "GameEvent"
	}

	result, err := room.Message(binding.PlayerID, conn.ID(), binding.Generation, eventName, request.Data)
	if err != nil {
		return ackFailure(err)
	}

	// Fan the accepted event out over the real socket.io room.
	gateway.manager.server.BroadcastToRoom(gateway.nsp, room.ID(), SocketPushEvent, map[string]interface{}{
		"playerId": binding.PlayerID,
		"connId":   conn.ID(),
		"event":    eventName,
		"data":     request.Data,
		"result":   result,
	})

	return ackSuccess(result)
}

func (gateway *RoomGateway) handleQuery(conn socketio.Conn, message string) string {
	request := decodeRoomRequest(message)

	room, err := gateway.roomFor(request.RoomID)
	if err != nil {
		return ackFailure(err)
	}

	snapshot, err := room.Query()
	if err != nil {
		return ackFailure(err)
	}

	// Attach the socket-server's own room connection count as a
	// cross-check observable through the real transport.
	socketCount := gateway.manager.server.RoomLen(gateway.nsp, room.ID())

	return ackSuccess(map[string]interface{}{
		"room":         snapshot,
		"socketRoomConns": socketCount,
		"registryPlayers": gateway.registry.ActivePlayers(),
	})
}

func (gateway *RoomGateway) handleClose(conn socketio.Conn, message string) string {
	request := decodeRoomRequest(message)

	room, err := gateway.roomFor(request.RoomID)
	if err != nil {
		return ackFailure(err)
	}

	report, err := room.Close(gateway.timeout)
	if err != nil {
		return ackFailure(err)
	}

	return ackSuccess(report)
}

func (gateway *RoomGateway) handleDisconnect(conn socketio.Conn, reason string) {
	binding, active := gateway.registry.Unbind(conn.ID())
	if binding == nil {
		// Connection that never completed a RoomJoin (or whose conn index
		// entry was evicted when a reconnect Bind superseded it).
		return
	}

	if !active {
		// This is a superseded old connection closing after the player
		// reconnected. The new binding owns the membership; do not remove it.
		logger.Debug("superseded connection disconnected conn=%v player=%v reason=%v",
			conn.ID(), binding.PlayerID, reason)
		return
	}

	if binding.RoomID == "" {
		return
	}

	room := gateway.rooms.GetRoom(binding.RoomID)
	if room == nil || !room.IsOpen() {
		// Room already closed/drained; its membership is released with it.
		return
	}

	snapshot, err := room.Leave(binding.PlayerID, conn.ID(), binding.Generation)
	if err != nil {
		logger.Debug("disconnect leave failed player=%v conn=%v: %v",
			binding.PlayerID, conn.ID(), err)
		return
	}

	gateway.broadcastMembers(room, snapshot)
}
