package store

import (
	"context"
	"errors"
	"fmt"

	"game-server/internal/database"
	"game-server/internal/server/domain"

	"github.com/jackc/pgx/v5"
)

type PostgresStore struct {
	db *database.Postgres
}

func NewPostgresStore(db *database.Postgres) *PostgresStore {
	return &PostgresStore{db: db}
}

func (s *PostgresStore) CreatePlayer(ctx context.Context, player domain.Player) error {
	_, err := s.db.Pool.Exec(ctx,
		`INSERT INTO players (id, nickname, hp) VALUES ($1, $2, $3)`,
		player.ID, player.Nickname, player.HP,
	)
	if err != nil {
		return fmt.Errorf("insert player: %w", err)
	}
	return nil
}

func (s *PostgresStore) GetPlayer(ctx context.Context, id string) (domain.Player, error) {
	var player domain.Player
	err := s.db.Pool.QueryRow(ctx,
		`SELECT id, nickname, hp FROM players WHERE id = $1`, id,
	).Scan(&player.ID, &player.Nickname, &player.HP)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return player, ErrNotFound
		}
		return player, fmt.Errorf("get player: %w", err)
	}
	return player, nil
}

func (s *PostgresStore) CreateRoom(ctx context.Context, room domain.Room) error {
	_, err := s.db.Pool.Exec(ctx,
		`INSERT INTO rooms (id, name, max_players) VALUES ($1, $2, $3)`,
		room.ID, room.Name, room.MaxPlayers,
	)
	if err != nil {
		return fmt.Errorf("insert room: %w", err)
	}
	return nil
}

func (s *PostgresStore) GetRoom(ctx context.Context, id string) (domain.Room, error) {
	var room domain.Room
	err := s.db.Pool.QueryRow(ctx,
		`SELECT id, name, max_players FROM rooms WHERE id = $1`, id,
	).Scan(&room.ID, &room.Name, &room.MaxPlayers)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return room, ErrNotFound
		}
		return room, fmt.Errorf("get room: %w", err)
	}

	rows, err := s.db.Pool.Query(ctx,
		`SELECT player_id FROM room_players WHERE room_id = $1 ORDER BY joined_at`, id,
	)
	if err != nil {
		return room, fmt.Errorf("get room players: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var playerID string
		if err := rows.Scan(&playerID); err != nil {
			return room, fmt.Errorf("scan player id: %w", err)
		}
		room.PlayerIDs = append(room.PlayerIDs, playerID)
	}

	return room, rows.Err()
}

func (s *PostgresStore) AddPlayerToRoom(ctx context.Context, roomID, playerID string) error {
	_, err := s.db.Pool.Exec(ctx,
		`INSERT INTO room_players (room_id, player_id) VALUES ($1, $2)
		 ON CONFLICT (room_id, player_id) DO NOTHING`,
		roomID, playerID,
	)
	if err != nil {
		return fmt.Errorf("add player to room: %w", err)
	}
	return nil
}

// JoinRoomSeat is the production-safe seat assignment. The rooms row is
// locked FOR UPDATE for the duration of the transaction, serializing joins
// to the same room so the count check and insert cannot oversell. The
// (room_id, player_id) primary key makes the seat idempotent even if two
// transactions race past the membership check.
func (s *PostgresStore) JoinRoomSeat(ctx context.Context, roomID, playerID string) (JoinOutcome, error) {
	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		return JoinAdded, fmt.Errorf("begin join tx: %w", err)
	}
	defer tx.Rollback(ctx)

	var maxPlayers int
	err = tx.QueryRow(ctx,
		`SELECT max_players FROM rooms WHERE id = $1 FOR UPDATE`, roomID,
	).Scan(&maxPlayers)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return JoinAdded, ErrNotFound
		}
		return JoinAdded, fmt.Errorf("lock room for join: %w", err)
	}

	// Existing member? Idempotent replay must succeed even when the room is
	// full (a returning member keeps their seat).
	var exists bool
	err = tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM room_players WHERE room_id = $1 AND player_id = $2)`,
		roomID, playerID,
	).Scan(&exists)
	if err != nil {
		return JoinAdded, fmt.Errorf("check existing seat: %w", err)
	}
	if exists {
		if err := tx.Commit(ctx); err != nil {
			return JoinAdded, fmt.Errorf("commit idempotent join: %w", err)
		}
		return JoinAlreadyMember, nil
	}

	if maxPlayers > 0 {
		var count int
		if err := tx.QueryRow(ctx,
			`SELECT COUNT(*) FROM room_players WHERE room_id = $1`, roomID,
		).Scan(&count); err != nil {
			return JoinAdded, fmt.Errorf("count room seats: %w", err)
		}
		if count >= maxPlayers {
			return JoinAdded, ErrRoomFull
		}
	}

	if _, err := tx.Exec(ctx,
		`INSERT INTO room_players (room_id, player_id) VALUES ($1, $2)
		 ON CONFLICT (room_id, player_id) DO NOTHING`,
		roomID, playerID,
	); err != nil {
		return JoinAdded, fmt.Errorf("insert room seat: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return JoinAdded, fmt.Errorf("commit join: %w", err)
	}
	return JoinAdded, nil
}

func (s *PostgresStore) RemovePlayerFromRoom(ctx context.Context, roomID, playerID string) error {
	_, err := s.db.Pool.Exec(ctx,
		`DELETE FROM room_players WHERE room_id = $1 AND player_id = $2`,
		roomID, playerID,
	)
	if err != nil {
		return fmt.Errorf("remove player from room: %w", err)
	}
	return nil
}
