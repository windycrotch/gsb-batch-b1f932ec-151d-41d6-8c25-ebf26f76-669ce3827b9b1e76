package actors

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kooinam/fab.io/helpers"
)

// Room-domain errors. Messages crossing the actor reply boundary carry the
// rendered text; the sentinels remain usable inside the package and by
// in-process callers.
var (
	// ErrRoomNotFound is returned when closing/querying an unknown room.
	ErrRoomNotFound = errors.New("room not found")
	// ErrRoomClosed is returned when an event reaches a room after its
	// close gate has flipped or its actor has finalized shutdown.
	ErrRoomClosed = errors.New("room is closed")
	// ErrStaleConnection is returned when an event/leave comes from a
	// connection that has been superseded by a newer connection for the same
	// player.
	ErrStaleConnection = errors.New("stale connection")
)

func sortMembers(members []Member) {
	sort.Slice(members, func(i, j int) bool {
		if members[i].PlayerID != members[j].PlayerID {
			return members[i].PlayerID < members[j].PlayerID
		}
		return members[i].ConnID < members[j].ConnID
	})
}

// Room event names handled by the serial room actor.
const (
	// RoomActionJoin registers (or replaces) the active connection of a player.
	RoomActionJoin = "Room.Join"
	// RoomActionLeave removes a player only when the leaving connection is the
	// currently active one (a superseded old connection's leave is a no-op).
	RoomActionLeave = "Room.Leave"
	// RoomActionQuery returns an immutable snapshot of the room membership.
	RoomActionQuery = "Room.Query"
	// RoomActionMessage applies a player event after connection fencing.
	RoomActionMessage = "Room.Message"
	// RoomActionRecord appends a drain marker (used by ordering/drain tests).
	RoomActionRecord = "Room.Record"
	// RoomActionPing is a cheap request/reply used for latency measurement.
	RoomActionPing = "Room.Ping"
	// RoomActionClose is the ordered shutdown marker: everything enqueued
	// before it is processed first.
	RoomActionClose = "Room.Close"
)

const defaultRoomRequestTimeout = 5 * time.Second

// RoomPhase is the lifecycle phase of a room handle.
type RoomPhase int32

const (
	// RoomPhaseOpen accepts new events.
	RoomPhaseOpen RoomPhase = 0
	// RoomPhaseClosing rejects new events while queued events drain.
	RoomPhaseClosing RoomPhase = 1
	// RoomPhaseClosed has finished draining and released its actor.
	RoomPhaseClosed RoomPhase = 2
)

func (phase RoomPhase) String() string {
	switch phase {
	case RoomPhaseOpen:
		return "open"
	case RoomPhaseClosing:
		return "closing"
	case RoomPhaseClosed:
		return "closed"
	default:
		return "unknown"
	}
}

// Member is one player's authoritative membership record. Within a room each
// player has at most one Member: the entry is replaced atomically (inside the
// serial actor) when the player reconnects with a newer connection.
type Member struct {
	PlayerID     string    `json:"playerId"`
	ConnID       string    `json:"connId"`
	Generation   uint64    `json:"generation"`
	JoinedAt     time.Time `json:"joinedAt"`
	LastSeenAt   time.Time `json:"lastSeenAt"`
	MessageCount int64     `json:"messageCount"`
}

// RoomSnapshot is a point-in-time, JSON-friendly view of a room.
type RoomSnapshot struct {
	RoomID    string    `json:"roomId"`
	Phase     string    `json:"phase"`
	Members   []Member  `json:"members"`
	Count     int       `json:"count"`
	Processed uint64    `json:"processed"`
}

// CloseReport summarises the ordered shutdown drain.
type CloseReport struct {
	RoomID          string  `json:"roomId"`
	ProcessedEvents uint64  `json:"processedEvents"`
	MembersLeft     int     `json:"membersLeft"`
	RecordCount     int     `json:"recordCount"`
	Records         []int64 `json:"records,omitempty"`
}

// RoomActorIdentifier returns the actor address of a room. Room actors are
// root actors with one serial mailbox per room.
func RoomActorIdentifier(roomID string) string {
	return "room:" + roomID
}

// RoomManager owns the set of live rooms and their actor-backed state.
type RoomManager struct {
	manager *Manager

	mu    sync.RWMutex
	rooms map[string]*Room
}

// NewRoomManager creates a room manager bound to an actor manager.
func NewRoomManager(manager *Manager) *RoomManager {
	return &RoomManager{
		manager: manager,
		rooms:   make(map[string]*Room),
	}
}

// CreateRoom creates (or returns the existing) room with the given ID and
// registers its serial actor with the actor manager.
func (rm *RoomManager) CreateRoom(roomID string) (*Room, error) {
	if roomID == "" {
		return nil, fmt.Errorf("room id is empty")
	}

	rm.mu.Lock()
	defer rm.mu.Unlock()

	if room, ok := rm.rooms[roomID]; ok {
		return room, nil
	}

	room := &Room{
		rm:      rm,
		id:      roomID,
		actorID: RoomActorIdentifier(roomID),
		done:    make(chan struct{}),
	}
	atomic.StoreInt32(&room.phase, int32(RoomPhaseOpen))

	actor := &roomActor{
		room:  room,
		state: newRoomState(roomID),
	}

	if err := rm.manager.RegisterActor(actor); err != nil {
		return nil, err
	}

	room.actor = rm.manager.GetActor(room.actorID)
	if room.actor == nil {
		return nil, fmt.Errorf("%w: room actor %v", ErrActorNotRegistered, room.actorID)
	}

	rm.rooms[roomID] = room

	return room, nil
}

// GetRoom returns the room handle, including rooms that have been closed
// (their phase is closed and submissions are rejected explicitly).
func (rm *RoomManager) GetRoom(roomID string) *Room {
	rm.mu.RLock()
	defer rm.mu.RUnlock()

	return rm.rooms[roomID]
}

// RoomIDs returns all known room IDs.
func (rm *RoomManager) RoomIDs() []string {
	rm.mu.RLock()
	defer rm.mu.RUnlock()

	ids := make([]string, 0, len(rm.rooms))
	for id := range rm.rooms {
		ids = append(ids, id)
	}

	return ids
}

// CloseRoom runs the ordered close protocol for one room.
func (rm *RoomManager) CloseRoom(roomID string, timeout time.Duration) (*CloseReport, error) {
	room := rm.GetRoom(roomID)
	if room == nil {
		return nil, fmt.Errorf("%w: %v", ErrRoomNotFound, roomID)
	}

	return room.Close(timeout)
}

// CloseAll closes every room.
func (rm *RoomManager) CloseAll(timeout time.Duration) {
	rm.mu.RLock()
	rooms := make([]*Room, 0, len(rm.rooms))
	for _, room := range rm.rooms {
		rooms = append(rooms, room)
	}
	rm.mu.RUnlock()

	for _, room := range rooms {
		_, _ = room.Close(timeout)
	}
}

// Room is the concurrency-safe client handle to one actor-serialized room.
// All authoritative state lives inside the room actor; this handle only
// implements the lifecycle gate and typed entry points.
type Room struct {
	rm      *RoomManager
	id      string
	actorID string
	actor   *Actor

	// phase is accessed atomically: open -> closing -> closed.
	phase int32

	// gateMu orders the phase flip/close marker against accepted enqueues so
	// that every event accepted before close is ahead of the close marker and
	// every submission after the flip is rejected.
	gateMu    sync.Mutex
	done      chan struct{}
	closeOnce sync.Once

	report *CloseReport
	err    error

	// OnClosed, when set, is invoked after the drain completed and the actor
	// was released. The socket layer uses it to clear socket.io room state.
	OnClosed func(room *Room, report *CloseReport)
}

// ID returns the room ID.
func (room *Room) ID() string { return room.id }

// ActorID returns the actor address backing the room.
func (room *Room) ActorID() string { return room.actorID }

// Phase returns the current lifecycle phase.
func (room *Room) Phase() RoomPhase {
	return RoomPhase(atomic.LoadInt32(&room.phase))
}

// IsOpen reports whether new events are accepted.
func (room *Room) IsOpen() bool { return room.Phase() == RoomPhaseOpen }

// Done is closed once the room has fully closed and released its actor.
func (room *Room) Done() <-chan struct{} { return room.done }

// CloseReport returns the report produced by Close (nil if not closed yet).
func (room *Room) CloseReport() *CloseReport { return room.report }

// Join records playerID's connection as the single active connection. A newer
// generation/connection replaces any previous one for the same player.
func (room *Room) Join(playerID, connID string, generation uint64) (*RoomSnapshot, error) {
	result, err := room.Request(RoomActionJoin, helpers.H{
		"playerId":   playerID,
		"connId":     connID,
		"generation": generation,
	}, defaultRoomRequestTimeout)
	if err != nil {
		return nil, err
	}

	snapshot, _ := result.(*RoomSnapshot)
	return snapshot, nil
}

// Leave removes the player's membership when connID is still the active
// connection. A late leave from a superseded connection is ignored.
func (room *Room) Leave(playerID, connID string, generation uint64) (*RoomSnapshot, error) {
	result, err := room.Request(RoomActionLeave, helpers.H{
		"playerId":   playerID,
		"connId":     connID,
		"generation": generation,
	}, defaultRoomRequestTimeout)
	if err != nil {
		return nil, err
	}

	snapshot, _ := result.(*RoomSnapshot)
	return snapshot, nil
}

// Message delivers a fenced player event through the actor entry. Stale
// connections are rejected and do not mutate room state.
func (room *Room) Message(playerID, connID string, generation uint64, eventName string, data map[string]interface{}) (interface{}, error) {
	params := helpers.H{
		"playerId":   playerID,
		"connId":     connID,
		"generation": generation,
		"event":      eventName,
	}
	for key, value := range data {
		params[key] = value
	}

	return room.Request(RoomActionMessage, params, defaultRoomRequestTimeout)
}

// Query returns a membership snapshot via the actor event entry.
func (room *Room) Query() (*RoomSnapshot, error) {
	result, err := room.Request(RoomActionQuery, helpers.H{}, defaultRoomRequestTimeout)
	if err != nil {
		return nil, err
	}

	snapshot, _ := result.(*RoomSnapshot)
	return snapshot, nil
}

// Ping is a minimal request/reply event used by latency benchmarks.
func (room *Room) Ping() (uint64, error) {
	result, err := room.Request(RoomActionPing, helpers.H{}, defaultRoomRequestTimeout)
	if err != nil {
		return 0, err
	}

	seq, _ := result.(uint64)
	return seq, nil
}

// Record enqueues an ordered drain marker asynchronously.
func (room *Room) Record(seq int64) error {
	return room.Tell(RoomActionRecord, helpers.H{"seq": seq})
}

// Tell enqueues an event without waiting for a reply, subject to the close
// gate and mailbox backpressure.
func (room *Room) Tell(action string, params helpers.H) error {
	room.gateMu.Lock()
	defer room.gateMu.Unlock()

	if atomic.LoadInt32(&room.phase) != int32(RoomPhaseOpen) {
		return ErrRoomClosed
	}

	event := makeEvent(room.actorID, action, params, nil, false)
	return room.actor.sendEvent(event)
}

// Request enqueues a synchronous event through the actor entry while holding
// the lifecycle gate for the enqueue ordering.
func (room *Room) Request(action string, params helpers.H, timeout time.Duration) (interface{}, error) {
	if timeout <= 0 {
		timeout = defaultRoomRequestTimeout
	}

	room.gateMu.Lock()
	if atomic.LoadInt32(&room.phase) != int32(RoomPhaseOpen) {
		room.gateMu.Unlock()
		return nil, ErrRoomClosed
	}

	resCh := make(chan Response, 1)
	event := makeEvent(room.actorID, action, params, resCh, false)
	if err := room.actor.sendEvent(event); err != nil {
		room.gateMu.Unlock()
		return nil, err
	}
	room.gateMu.Unlock()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case response := <-resCh:
		if response.status != 0 {
			return nil, fmt.Errorf("%s", response.message)
		}

		return response.result, nil
	case <-timer.C:
		return nil, ErrRequestTimeout
	}
}

// Close implements the ordered shutdown protocol required by the acceptance
// contract:
//  1. flip the gate to closing so new events are rejected immediately;
//  2. enqueue the Close marker behind every already-accepted event;
//  3. wait for the marker reply, which means all queued events drained;
//  4. release the actor mailbox/pump and run the OnClosed hook.
//
// Events arriving after the gate flip receive ErrRoomClosed from the handle
// (or an explicit actor error if they bypass the handle and reach a
// not-yet-deregistered actor).
func (room *Room) Close(timeout time.Duration) (*CloseReport, error) {
	if timeout <= 0 {
		timeout = defaultRoomRequestTimeout
	}

	room.closeOnce.Do(func() {
		room.gateMu.Lock()
		atomic.StoreInt32(&room.phase, int32(RoomPhaseClosing))

		resCh := make(chan Response, 1)
		event := makeEvent(room.actorID, RoomActionClose, helpers.H{}, resCh, false)
		sendErr := room.actor.sendEvent(event)
		room.gateMu.Unlock()

		if sendErr != nil {
			room.err = sendErr
			atomic.StoreInt32(&room.phase, int32(RoomPhaseClosed))
			close(room.done)
			return
		}

		select {
		case response := <-resCh:
			if response.status != 0 {
				room.err = fmt.Errorf("room close drain failed: %s", response.message)
			} else {
				room.report, _ = response.result.(*CloseReport)
			}
		case <-time.After(timeout):
			room.err = ErrRequestTimeout
		}

		atomic.StoreInt32(&room.phase, int32(RoomPhaseClosed))

		// Release the serial actor: shutdown drains any residual queued
		// events and stops the pump goroutine.
		if deregisterErr := room.rm.manager.DeregisterActor(room.actorID); deregisterErr != nil && room.err == nil {
			room.err = deregisterErr
		}

		if room.OnClosed != nil {
			room.OnClosed(room, room.report)
		}

		close(room.done)
	})

	return room.report, room.err
}

// roomState is the authoritative membership state, touched only by the room
// actor's serial pump.
type roomState struct {
	roomID     string
	members    map[string]*Member
	connIndex  map[string]string // connID -> playerID
	generation map[string]uint64 // playerID -> highest generation seen
	processed  uint64
	records    []int64
	closed     bool
	report     *CloseReport
}

func newRoomState(roomID string) *roomState {
	return &roomState{
		roomID:     roomID,
		members:    make(map[string]*Member),
		connIndex:  make(map[string]string),
		generation: make(map[string]uint64),
		records:    make([]int64, 0),
	}
}

func (state *roomState) snapshot(phase RoomPhase) *RoomSnapshot {
	members := make([]Member, 0, len(state.members))
	for _, member := range state.members {
		members = append(members, *member)
	}

	// Stable ordering makes observations and tests deterministic.
	sortMembers(members)

	return &RoomSnapshot{
		RoomID:    state.roomID,
		Phase:     phase.String(),
		Members:   members,
		Count:     len(members),
		Processed: state.processed,
	}
}

// roomActor adapts roomState to the Actable actor contract.
type roomActor struct {
	room  *Room
	state *roomState
}

func (actor *roomActor) GetActorIdentifier() string { return actor.room.actorID }

func (actor *roomActor) RegisterActorActions(actionsHandler *ActionsHandler) {
	actionsHandler.RegisterAction(RoomActionJoin, actor.join)
	actionsHandler.RegisterAction(RoomActionLeave, actor.leave)
	actionsHandler.RegisterAction(RoomActionQuery, actor.query)
	actionsHandler.RegisterAction(RoomActionMessage, actor.message)
	actionsHandler.RegisterAction(RoomActionRecord, actor.record)
	actionsHandler.RegisterAction(RoomActionPing, actor.ping)
	actionsHandler.RegisterAction(RoomActionClose, actor.close)
}

func roomPhaseOf(room *Room) RoomPhase { return room.Phase() }

func (actor *roomActor) join(context *Context) (interface{}, error) {
	state := actor.state
	state.processed++

	if state.closed {
		return nil, fmt.Errorf("%w: room %s", ErrRoomClosed, state.roomID)
	}

	playerID := context.ParamsStr("playerId")
	connID := context.ParamsStr("connId")
	generation := uint64Param(context, "generation")

	if playerID == "" || connID == "" {
		return nil, fmt.Errorf("Room.Join requires playerId and connId")
	}

	// Monotonic generation fencing at the actor boundary: a replay or late
	// join carrying an older generation can never supersede the current
	// connection.
	if currentGen := state.generation[playerID]; generation != 0 && generation < currentGen {
		return nil, fmt.Errorf("%w: player=%s generation=%d current=%d",
			ErrStaleConnection, playerID, generation, currentGen)
	}

	now := time.Now()

	member, exists := state.members[playerID]
	if !exists {
		member = &Member{PlayerID: playerID, JoinedAt: now}
	}

	// A new connection supersedes the previous one: drop the old conn index
	// so late disconnects/messages can be recognised as stale.
	if member.ConnID != "" && member.ConnID != connID {
		delete(state.connIndex, member.ConnID)
	}

	member.ConnID = connID
	if generation != 0 {
		member.Generation = generation
	} else if member.Generation == 0 {
		member.Generation = state.generation[playerID] + 1
	}
	member.LastSeenAt = now

	state.members[playerID] = member
	state.connIndex[connID] = playerID
	if generation > state.generation[playerID] {
		state.generation[playerID] = generation
	}

	return state.snapshot(roomPhaseOf(actor.room)), nil
}

func (actor *roomActor) leave(context *Context) (interface{}, error) {
	state := actor.state
	state.processed++

	playerID := context.ParamsStr("playerId")
	connID := context.ParamsStr("connId")
	generation := uint64Param(context, "generation")

	if playerID == "" {
		return nil, fmt.Errorf("Room.Leave requires playerId")
	}

	member, ok := state.members[playerID]
	if !ok {
		// Idempotent leave for an already-removed player.
		return state.snapshot(roomPhaseOf(actor.room)), nil
	}

	// Conditional removal: only the connection that currently owns the
	// membership may remove it. A disconnect event from a superseded old
	// connection (possibly processed after the reconnect join) must leave
	// the new membership intact.
	if connID != "" && member.ConnID != connID {
		return state.snapshot(roomPhaseOf(actor.room)), nil
	}

	if generation != 0 && generation < member.Generation {
		return state.snapshot(roomPhaseOf(actor.room)), nil
	}

	delete(state.members, playerID)
	delete(state.connIndex, member.ConnID)

	return state.snapshot(roomPhaseOf(actor.room)), nil
}

func (actor *roomActor) query(context *Context) (interface{}, error) {
	actor.state.processed++
	return actor.state.snapshot(roomPhaseOf(actor.room)), nil
}

func (actor *roomActor) message(context *Context) (interface{}, error) {
	state := actor.state
	state.processed++

	if state.closed {
		return nil, fmt.Errorf("%w: room %s", ErrRoomClosed, state.roomID)
	}

	playerID := context.ParamsStr("playerId")
	connID := context.ParamsStr("connId")
	generation := uint64Param(context, "generation")

	member, ok := state.members[playerID]
	if !ok {
		return nil, fmt.Errorf("%w: player %s is not a member of room %s",
			ErrStaleConnection, playerID, state.roomID)
	}

	// Connection fencing at the actor entry: only the player's current valid
	// connection may mutate room state. Any message from a superseded old
	// connection is rejected before touching state.
	if connID != "" && member.ConnID != connID {
		return nil, fmt.Errorf("%w: player=%s oldConn=%s currentConn=%s",
			ErrStaleConnection, playerID, connID, member.ConnID)
	}

	if generation != 0 && generation < member.Generation {
		return nil, fmt.Errorf("%w: player=%s generation=%d current=%d",
			ErrStaleConnection, playerID, generation, member.Generation)
	}

	member.MessageCount++
	member.LastSeenAt = time.Now()

	return helpers.H{
		"accepted": true,
		"playerId": playerID,
		"seq":      state.processed,
		"event":    context.ParamsStr("event"),
	}, nil
}

func (actor *roomActor) record(context *Context) (interface{}, error) {
	state := actor.state
	state.processed++

	seq := int64Param(context, "seq")
	state.records = append(state.records, seq)

	return helpers.H{"recorded": seq, "count": len(state.records)}, nil
}

func (actor *roomActor) ping(context *Context) (interface{}, error) {
	actor.state.processed++
	return actor.state.processed, nil
}

func (actor *roomActor) close(context *Context) (interface{}, error) {
	state := actor.state
	state.processed++

	if state.report != nil {
		return state.report, nil
	}

	state.closed = true

	report := &CloseReport{
		RoomID:          state.roomID,
		ProcessedEvents: state.processed,
		MembersLeft:     len(state.members),
		RecordCount:     len(state.records),
		Records:         append([]int64(nil), state.records...),
	}
	state.report = report

	return report, nil
}

// uint64Param reads a numeric parameter that may arrive as any Go numeric
// type or as a JSON-decoded float64.
func uint64Param(context *Context, key string) uint64 {
	return toUint64(context.Params(key))
}

func int64Param(context *Context, key string) int64 {
	value := context.Params(key)
	switch number := value.(type) {
	case int:
		return int64(number)
	case int8:
		return int64(number)
	case int16:
		return int64(number)
	case int32:
		return int64(number)
	case int64:
		return number
	case uint:
		return int64(number)
	case uint64:
		return int64(number)
	case float64:
		return int64(number)
	case float32:
		return int64(number)
	case json.Number:
		n, _ := number.Int64()
		return n
	case string:
		var parsed int64
		_, _ = fmt.Sscanf(number, "%d", &parsed)
		return parsed
	default:
		return 0
	}
}

func toUint64(value interface{}) uint64 {
	switch number := value.(type) {
	case int:
		if number > 0 {
			return uint64(number)
		}
	case int64:
		if number > 0 {
			return uint64(number)
		}
	case uint:
		return uint64(number)
	case uint64:
		return number
	case float64:
		if number > 0 {
			return uint64(number)
		}
	case float32:
		if number > 0 {
			return uint64(number)
		}
	case json.Number:
		if parsed, err := strconv.ParseUint(number.String(), 10, 64); err == nil {
			return parsed
		}
	case string:
		var parsed uint64
		_, _ = fmt.Sscanf(number, "%d", &parsed)
		return parsed
	}

	return 0
}
