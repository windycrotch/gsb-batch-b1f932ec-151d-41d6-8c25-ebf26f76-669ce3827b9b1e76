package store

import (
	"context"
	"fmt"
	"sync"

	"game-server/internal/server/domain"
)

type MemoryStore struct {
	mu      sync.RWMutex
	rooms   map[string]domain.Room
	players map[string]domain.Player
}

var Global = NewMemoryStore()

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		rooms:   make(map[string]domain.Room),
		players: make(map[string]domain.Player),
	}
}

func (s *MemoryStore) CreatePlayer(_ context.Context, player domain.Player) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.players[player.ID] = player
	return nil
}

func (s *MemoryStore) GetPlayer(_ context.Context, id string) (domain.Player, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	player, ok := s.players[id]
	if !ok {
		return player, ErrNotFound
	}
	return player, nil
}

func (s *MemoryStore) CreateRoom(_ context.Context, room domain.Room) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.rooms[room.ID]; ok {
		return fmt.Errorf("room %s already exists", room.ID)
	}
	s.rooms[room.ID] = room
	return nil
}

func (s *MemoryStore) GetRoom(_ context.Context, id string) (domain.Room, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	room, ok := s.rooms[id]
	if !ok {
		return room, ErrNotFound
	}
	// Return a copy so callers can never mutate the stored slice without the
	// lock (the slice header is copied; callers only read).
	room.PlayerIDs = append([]string(nil), room.PlayerIDs...)
	return room, nil
}

// AddPlayerToRoom appends a player unconditionally. It is retained for
// backwards compatibility with low-level callers/tests; production join
// flows use JoinRoomSeat, which is idempotent and capacity-safe.
func (s *MemoryStore) AddPlayerToRoom(_ context.Context, roomID, playerID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	room, ok := s.rooms[roomID]
	if !ok {
		return ErrNotFound
	}
	room.PlayerIDs = append(room.PlayerIDs, playerID)
	s.rooms[roomID] = room
	return nil
}

// JoinRoomSeat serializes the check-then-write sequence under the store lock,
// so concurrent joins can neither duplicate a seat nor oversell capacity.
func (s *MemoryStore) JoinRoomSeat(_ context.Context, roomID, playerID string) (JoinOutcome, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	room, ok := s.rooms[roomID]
	if !ok {
		return JoinAdded, ErrNotFound
	}

	for _, pid := range room.PlayerIDs {
		if pid == playerID {
			// Idempotent replay (repeated join / reconnect): the seat already
			// exists and must not consume another capacity slot.
			return JoinAlreadyMember, nil
		}
	}

	if room.MaxPlayers > 0 && len(room.PlayerIDs) >= room.MaxPlayers {
		return JoinAdded, ErrRoomFull
	}

	room.PlayerIDs = append(room.PlayerIDs, playerID)
	s.rooms[roomID] = room
	return JoinAdded, nil
}

func (s *MemoryStore) RemovePlayerFromRoom(_ context.Context, roomID, playerID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	room, ok := s.rooms[roomID]
	if !ok {
		return ErrNotFound
	}

	kept := room.PlayerIDs[:0]
	removed := false
	for _, pid := range room.PlayerIDs {
		if pid == playerID {
			removed = true
			continue
		}
		kept = append(kept, pid)
	}
	if removed {
		// Copy to a fresh backing array so the removed slot cannot retain
		// the old player ID through the reused slice.
		room.PlayerIDs = append([]string(nil), kept...)
		s.rooms[roomID] = room
	}
	return nil
}
