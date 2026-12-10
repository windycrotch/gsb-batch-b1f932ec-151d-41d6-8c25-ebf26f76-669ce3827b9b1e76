package postgres

import (
	"context"
	"fmt"

	"github.com/piotrsenkow/mlsgrid-sync/internal/store"
)

// ApplyPage commits one replication page as a single unit of work: record
// upserts, revoked-key deletes, the cursor row, and the rate-budget snapshot
// all commit or roll back together. This is the invariant the incremental sync
// depends on — the persisted cursor can never advance past records that were
// not stored, and a budget snapshot can never disagree with the cursor it was
// taken alongside.
//
// The cursor is applied monotonically (GREATEST with the stored value), so two
// concurrent sync processes holding stale snapshots cannot move the cursor
// backwards — whichever commits the furthest watermark wins, and the loser
// re-fetches forward rather than overwriting progress it did not see.
func (s *Store) ApplyPage(ctx context.Context, p store.PageApply) (store.PageStats, error) {
	var out store.PageStats

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 1. Records. Children/events are captured inside this tx; a failure rolls
	//    the whole page back.
	var stats store.UpsertStats
	switch p.Resource {
	case "Property":
		stats, err = s.upsertPropertiesTx(ctx, tx, p.Records)
	case "OpenHouse":
		stats, err = s.upsertOpenHousesTx(ctx, tx, p.Records)
	default:
		return out, fmt.Errorf("ApplyPage: unknown resource %q", p.Resource)
	}
	if err != nil {
		return out, err
	}

	// 2. Revoked records (MlgCanView=false) are hard-deleted — license
	//    obligation. Same transaction as the cursor.
	var deleted int64
	var removePaths []string
	if len(p.RevokedKeys) > 0 {
		switch p.Resource {
		case "Property":
			// Sink paths are captured here but removed only after commit, so a
			// rolled-back page never loses files.
			deleted, removePaths, err = s.deletePropertiesTx(ctx, tx, p.RevokedKeys)
		case "OpenHouse":
			deleted, err = s.deleteOpenHouses(ctx, tx, p.RevokedKeys)
		}
		if err != nil {
			return out, err
		}
	}

	// 3. Cursor row, monotonic and same-commit as the records.
	if err := s.applyPageStateTx(ctx, tx, p); err != nil {
		return out, err
	}

	// 4. Rate-budget snapshot, same commit boundary.
	if p.Budget != nil {
		if err := s.setRateBudgetTx(ctx, tx, *p.Budget); err != nil {
			return out, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return out, err
	}

	// Post-commit, best effort: remove sink files for deleted listings.
	if len(removePaths) > 0 && s.mediaRemover != nil {
		s.mediaRemover(ctx, removePaths)
	}

	out.Upserted = stats.Inserted + stats.Updated
	out.Skipped = stats.Skipped
	out.Events = stats.Events
	out.Deleted = int(deleted)
	return out, nil
}
