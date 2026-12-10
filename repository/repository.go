package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/jmoiron/sqlx"
	"github.com/tengen-io/server/pubsub"
)

type Repository struct {
	db     *sqlx.DB
	tx     *sqlx.Tx
	pubsub *pubsub.DbPubSub
}

func NewRepository(db *sqlx.DB, pubsub *pubsub.DbPubSub) *Repository {
	return &Repository{
		db:     db,
		pubsub: pubsub,
	}
}

// WithTx runs f inside a single database transaction. The transaction is
// committed only when f returns nil; every other outcome rolls the whole
// transaction back, so callers get strict all-or-nothing semantics even when
// f fails midway or the commit itself errors.
func (r *Repository) WithTx(f func(r *Repository) error) error {
	return r.withTx(f)
}

func (r *Repository) withTx(f func(r *Repository) error) error {
	tx, err := r.db.Beginx()
	if err != nil {
		return err
	}

	rTx := &Repository{
		db:     r.db,
		tx:     tx,
		pubsub: r.pubsub,
	}

	if err := f(rTx); err != nil {
		// A failed commit may also leave the transaction open; the rollback
		// is unconditional and its error is secondary to the original one.
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return err
		}
		return err
	}

	if err := tx.Commit(); err != nil {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return err
		}
		return err
	}
	return nil
}

func (r *Repository) Publish(topic pubsub.TopicCategory, payload pubsub.Event) error {
	var tx *sqlx.Tx
	if r.tx == nil {
		itx, err := r.db.Beginx()
		if err != nil {
			return err
		}

		tx = itx
		defer tx.Rollback()
	} else {
		tx = r.tx
	}

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	// pg_notify only delivers once the surrounding transaction commits. When
	// called inside WithTx this therefore participates in the same atomic
	// unit as the data changes: a rollback suppresses the notification too.
	if _, err = tx.Exec("SELECT pg_notify($1, $2)", string(topic), string(payloadBytes)); err != nil {
		return err
	}

	if r.tx == nil {
		if err = tx.Commit(); err != nil {
			return err
		}
	}

	return nil
}

func (r *Repository) Subscribe(topic pubsub.Topic) <-chan pubsub.Event {
	return r.pubsub.Subscribe(topic)
}

// Exec runs a statement against the repository's transaction (when inside
// WithTx) or its connection pool. It exists so callers — including tests
// injecting failures inside a transaction — do not need to reach into the
// unexported tx field.
func (r *Repository) Exec(query string, args ...interface{}) error {
	_, err := r.execer().Exec(query, args...)
	return err
}

// matchmakeAdvisoryKey is a fixed, arbitrary key identifying the global
// matchmaking run lock. Only one matchmaker process across the whole
// deployment can hold it at a time, so ticks from overlapping processes
// (e.g. during a restart) can never interleave.
const matchmakeAdvisoryKey int64 = 746362663746363 // "tengen" flavoured

// MatchmakeLock is a session-level Postgres advisory lock. Postgres releases
// it automatically if the holding process dies, which is exactly the
// crash-safe behavior a restarting matchmaker relies on.
type MatchmakeLock struct {
	conn *sql.Conn
}

func (r *Repository) AcquireMatchmakeLock(ctx context.Context) (*MatchmakeLock, error) {
	conn, err := r.db.Conn(ctx)
	if err != nil {
		return nil, err
	}

	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", matchmakeAdvisoryKey); err != nil {
		conn.Close()
		return nil, err
	}

	return &MatchmakeLock{conn: conn}, nil
}

func (l *MatchmakeLock) Release(ctx context.Context) error {
	if l == nil || l.conn == nil {
		return nil
	}
	_, err := l.conn.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", matchmakeAdvisoryKey)
	_ = l.conn.Close()
	l.conn = nil
	return err
}
