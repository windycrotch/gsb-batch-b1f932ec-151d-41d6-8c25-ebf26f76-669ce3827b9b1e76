package importstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"Post_Analyzer_Webserver/internal/models"

	"github.com/lib/pq"
)

// PostgresStore implements idempotent bulk imports in PostgreSQL.
//
// Correctness hinges on three database properties:
//
//   - UNIQUE(request_id) on bulk_import_requests makes a second same-key
//     submission fail the insert, which (combined with the transactional
//     read-after-insert) turns into a deterministic replay.
//   - pg_advisory_xact_lock(hashtext($request_id)) serializes concurrent
//     same-key submissions *before* either can insert, so exactly one
//     request performs the post writes; the loser blocks, finds the
//     winner's snapshot, and replays. Different keys hash to different
//     locks and stay fully parallel.
//   - posts, the request record, and per-item results all commit in one
//     transaction, so a crash can never leave "posts written but no
//     snapshot" (the state that would make replays ambiguous).
type PostgresStore struct {
	db *sql.DB
}

// NewPostgresStore opens the store and ensures the idempotency schema
// exists. It shares the database/connection pool of the main
// PostgresStorage — only adds two tables.
func NewPostgresStore(db *sql.DB) (*PostgresStore, error) {
	s := &PostgresStore{db: db}
	if err := s.initSchema(); err != nil {
		return nil, fmt.Errorf("init import schema: %w", err)
	}
	return s, nil
}

func (s *PostgresStore) initSchema() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS bulk_import_requests (
			request_id   VARCHAR(128) PRIMARY KEY,
			submitted    INTEGER NOT NULL,
			created_cnt  INTEGER NOT NULL,
			failed_cnt   INTEGER NOT NULL,
			snapshot     JSONB NOT NULL,
			created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE TABLE IF NOT EXISTS bulk_import_items (
			request_id   VARCHAR(128) NOT NULL REFERENCES bulk_import_requests(request_id),
			item_index   INTEGER NOT NULL,
			success      BOOLEAN NOT NULL,
			post_id      INTEGER,
			reason       TEXT,
			PRIMARY KEY (request_id, item_index)
		)`,
		// import_request_id records which batch created a post. NULL for
		// posts created through the single-create path; Postgres treats
		// NULLs as distinct in a unique index, so ordinary creates are
		// unaffected while batch posts are protected against duplicates
		// even at the table level (defence in depth alongside the request
		// table's primary key).
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS import_request_id VARCHAR(128)`,
		`ALTER TABLE posts ADD COLUMN IF NOT EXISTS import_item_index INTEGER`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_posts_import_item
			ON posts(import_request_id, import_item_index)
			WHERE import_request_id IS NOT NULL`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// Close is a no-op: the store shares the main PostgresStorage pool, whose
// lifecycle is managed by bootstrap.
func (s *PostgresStore) Close() error { return nil }

// GetSnapshot returns the stored snapshot or (nil, nil) when unknown.
func (s *PostgresStore) GetSnapshot(ctx context.Context, requestID string) (*Snapshot, error) {
	var raw []byte
	err := s.db.QueryRowContext(ctx,
		`SELECT snapshot FROM bulk_import_requests WHERE request_id = $1`, requestID,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var snap Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil, err
	}
	return &snap, nil
}

func (s *PostgresStore) IdempotentBatchCreate(ctx context.Context, requestID string, valid []ValidatedPost, failed []models.BulkItemResult) (*Result, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	// Serialize same-key submissions. The lock is held until commit.
	if _, err := tx.ExecContext(ctx,
		`SELECT pg_advisory_xact_lock(hashtext($1))`, requestID); err != nil {
		return nil, fmt.Errorf("acquire import lock: %w", err)
	}

	// Replay path: winner already committed.
	var raw []byte
	err = tx.QueryRowContext(ctx,
		`SELECT snapshot FROM bulk_import_requests WHERE request_id = $1`, requestID,
	).Scan(&raw)
	if err == nil {
		var snap Snapshot
		if uErr := json.Unmarshal(raw, &snap); uErr != nil {
			return nil, uErr
		}
		if cErr := tx.Commit(); cErr != nil {
			return nil, cErr
		}
		return &Result{Snapshot: snap, Replayed: true}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	// First execution: insert valid posts in one multi-row statement.
	now := time.Now().UTC()
	items := make([]models.BulkItemResult, 0, len(valid)+len(failed))
	if len(valid) > 0 {
		valueParts := make([]string, 0, len(valid))
		args := make([]interface{}, 0, len(valid)*7)
		argIdx := 1
		for _, vp := range valid {
			valueParts = append(valueParts, fmt.Sprintf(
				"($%d, $%d, $%d, $%d, $%d, $%d, $%d)",
				argIdx, argIdx+1, argIdx+2, argIdx+3, argIdx+4, argIdx+5, argIdx+6,
			))
			args = append(args,
				vp.UserID, vp.Title, vp.Body, now, now,
				requestID, vp.ItemIndex,
			)
			argIdx += 7
		}
		insertSQL := `INSERT INTO posts
			(user_id, title, body, created_at, updated_at, import_request_id, import_item_index)
			VALUES ` + joinComma(valueParts) + `
			RETURNING id, import_item_index ORDER BY import_item_index`

		rows, qErr := tx.QueryContext(ctx, insertSQL, args...)
		if qErr != nil {
			return nil, fmt.Errorf("insert batch posts: %w", qErr)
		}
		type idPair struct {
			id    int
			index int
		}
		pairs := make([]idPair, 0, len(valid))
		for rows.Next() {
			var p idPair
			if sErr := rows.Scan(&p.id, &p.index); sErr != nil {
				_ = rows.Close()
				return nil, sErr
			}
			pairs = append(pairs, p)
		}
		if cErr := rows.Close(); cErr != nil {
			return nil, cErr
		}
		if eErr := rows.Err(); eErr != nil {
			return nil, eErr
		}
		for _, p := range pairs {
			items = append(items, models.BulkItemResult{Index: p.index, Success: true, PostID: p.id})
		}
	}
	items = append(items, failed...)
	sortItemsByIndex(items)

	snap := Snapshot{
		RequestID: requestID,
		Submitted: len(valid) + len(failed),
		Created:   len(valid),
		Failed:    len(failed),
		Items:     items,
		CreatedAt: now.Format(time.RFC3339Nano),
	}
	snapJSON, err := json.Marshal(snap)
	if err != nil {
		return nil, err
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO bulk_import_requests (request_id, submitted, created_cnt, failed_cnt, snapshot, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		requestID, snap.Submitted, snap.Created, snap.Failed, string(snapJSON), now); err != nil {
		return nil, fmt.Errorf("record import request: %w", err)
	}

	for _, it := range items {
		var postID interface{}
		if it.Success {
			postID = it.PostID
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO bulk_import_items (request_id, item_index, success, post_id, reason)
			VALUES ($1, $2, $3, $4, $5)`,
			requestID, it.Index, it.Success, postID, it.Reason); err != nil {
			return nil, fmt.Errorf("record import item: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		// Belt-and-braces: a unique violation here means a concurrent
		// winner beat us despite the advisory lock — surface its snapshot.
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" {
			existing, gErr := s.GetSnapshot(context.Background(), requestID)
			if gErr == nil && existing != nil {
				return &Result{Snapshot: *existing, Replayed: true}, nil
			}
		}
		return nil, err
	}
	return &Result{Snapshot: snap, Replayed: false}, nil
}

// joinComma joins SQL value-groups.
func joinComma(parts []string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += ", "
		}
		out += p
	}
	return out
}

func sortItemsByIndex(items []models.BulkItemResult) {
	for i := 1; i < len(items); i++ {
		for j := i; j > 0 && items[j-1].Index > items[j].Index; j-- {
			items[j-1], items[j] = items[j], items[j-1]
		}
	}
}
