package store

import (
	"context"
	"errors"

	"game-server/internal/server/domain"
)

var ErrNotFound = errors.New("not found")

// ErrRoomFull is returned by atomic seat joins when a NEW player would exceed
// the room's MaxPlayers. An existing member rejoining is never rejected.
var ErrRoomFull = errors.New("room is full")

// JoinOutcome describes the result of an idempotent seat join.
type JoinOutcome int

const (
	// JoinAdded means a new seat was created for the player.
	JoinAdded JoinOutcome = iota
	// JoinAlreadyMember means the player already held a seat; no state changed.
	JoinAlreadyMember
)

type Store interface {
	CreatePlayer(ctx context.Context, player domain.Player) error
	GetPlayer(ctx context.Context, id string) (domain.Player, error)
	CreateRoom(ctx context.Context, room domain.Room) error
	GetRoom(ctx context.Context, id string) (domain.Room, error)
	AddPlayerToRoom(ctx context.Context, roomID, playerID string) error

	// JoinRoomSeat atomically assigns playerID exactly one seat in roomID.
	// It is idempotent: joining again as an existing member returns
	// JoinAlreadyMember without appending a duplicate and without enforcing
	// capacity against the returning member. A brand-new player is rejected
	// with ErrRoomFull when the room is at capacity.
	JoinRoomSeat(ctx context.Context, roomID, playerID string) (JoinOutcome, error)

	// RemovePlayerFromRoom removes a player's durable seat (explicit leave).
	// Removing a player that is not a member is a no-op.
	RemovePlayerFromRoom(ctx context.Context, roomID, playerID string) error
}
