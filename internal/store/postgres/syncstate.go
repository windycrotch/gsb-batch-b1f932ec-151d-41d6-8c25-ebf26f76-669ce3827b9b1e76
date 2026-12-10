package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/piotrsenkow/mlsgrid-sync/internal/store"
)

// SyncState returns the cursor row, or nil when none exists. The caller owns
// the semantics of absence: backfill treats it as a fresh start, incremental
// sync refuses to run (an empty cursor must never mean "fetch everything").
func (s *Store) SyncState(ctx context.Context, resource, originatingSystem string) (*store.SyncState, error) {
	st := store.SyncState{Resource: resource, OriginatingSystem: originatingSystem}
	err := s.pool.QueryRow(ctx, fmt.Sprintf(
		`SELECT last_modification_ts, in_progress_url, backfill_completed_at, last_full_reconcile_at
		 FROM %s WHERE resource = $1 AND originating_system = $2`,
		s.table("sync_state")), resource, originatingSystem).
		Scan(&st.LastModificationTS, &st.InProgressURL, &st.BackfillCompletedAt, &st.LastFullReconcileAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &st, nil
}

// SetSyncState upserts the cursor row. The cursor watermark advances
// monotonically: the stored value is never moved backwards, so a writer with a
// stale in-memory snapshot (a concurrent process, or reconcile holding state it
// read earlier) cannot overwrite newer progress. Other columns are written as
// given.
func (s *Store) SetSyncState(ctx context.Context, st store.SyncState) error {
	return s.applySyncState(ctx, s.pool, st)
}

// execer is the subset shared by *pgxpool.Pool and pgx.Tx.
type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// applySyncState advances the cursor through q (pool or tx).
func (s *Store) applySyncState(ctx context.Context, q execer, st store.SyncState) error {
	_, err := q.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s (resource, originating_system, last_modification_ts, in_progress_url,
		                 backfill_completed_at, last_full_reconcile_at)
		 VALUES ($1, $2, $3, $4, $5, $6)
		 ON CONFLICT (resource, originating_system) DO UPDATE SET
		     last_modification_ts   = GREATEST(
		         %s.last_modification_ts, EXCLUDED.last_modification_ts),
		     in_progress_url        = EXCLUDED.in_progress_url,
		     backfill_completed_at  = COALESCE(
		         EXCLUDED.backfill_completed_at, %s.backfill_completed_at),
		     last_full_reconcile_at = COALESCE(
		         EXCLUDED.last_full_reconcile_at, %s.last_full_reconcile_at),
		     updated_at             = now()`,
		s.table("sync_state"),
		s.table("sync_state"), s.table("sync_state"), s.table("sync_state")),
		st.Resource, st.OriginatingSystem, st.LastModificationTS, st.InProgressURL,
		st.BackfillCompletedAt, st.LastFullReconcileAt)
	return err
}

// applyPageStateTx writes the cursor row for an ApplyPage. Unlike
// applySyncState it can also *clear* backfill_completed_at (a running
// backfill), which a plain COALESCE upsert cannot express.
func (s *Store) applyPageStateTx(ctx context.Context, tx pgx.Tx, p store.PageApply) error {
	completed := p.CompletedAt
	if p.ClearCompletion {
		if _, err := tx.Exec(ctx, fmt.Sprintf(
			`INSERT INTO %s (resource, originating_system, last_modification_ts, in_progress_url,
			                 backfill_completed_at, last_full_reconcile_at)
			 VALUES ($1, $2, $3, $4, NULL, $5)
			 ON CONFLICT (resource, originating_system) DO UPDATE SET
			     last_modification_ts   = GREATEST(
			         %s.last_modification_ts, EXCLUDED.last_modification_ts),
			     in_progress_url        = EXCLUDED.in_progress_url,
			     backfill_completed_at  = NULL,
			     last_full_reconcile_at = COALESCE(
			         EXCLUDED.last_full_reconcile_at, %s.last_full_reconcile_at),
			     updated_at             = now()`,
			s.table("sync_state"), s.table("sync_state"), s.table("sync_state")),
			p.Resource, p.OriginatingSystem, p.Watermark, p.InProgressURL, p.ReconcileAt); err != nil {
			return err
		}
		return nil
	}
	tbl := s.table("sync_state")
	_, err := tx.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s (resource, originating_system, last_modification_ts, in_progress_url,
		                 backfill_completed_at, last_full_reconcile_at)
		 VALUES ($1, $2, $3, $4, $5, $6)
		 ON CONFLICT (resource, originating_system) DO UPDATE SET
		     last_modification_ts   = GREATEST(
		         %s.last_modification_ts, EXCLUDED.last_modification_ts),
		     in_progress_url        = EXCLUDED.in_progress_url,
		     backfill_completed_at  = COALESCE(
		         EXCLUDED.backfill_completed_at, %s.backfill_completed_at),
		     last_full_reconcile_at = COALESCE(
		         EXCLUDED.last_full_reconcile_at, %s.last_full_reconcile_at),
		     updated_at             = now()`,
		tbl, tbl, tbl, tbl),
		p.Resource, p.OriginatingSystem, p.Watermark, p.InProgressURL,
		completed, p.ReconcileAt)
	return err
}
