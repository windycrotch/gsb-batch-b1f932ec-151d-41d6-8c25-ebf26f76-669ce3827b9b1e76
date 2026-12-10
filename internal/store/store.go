// Package store defines the persistence interface the sync engine writes
// through. The schema it targets is specified in docs/schema-contract.md;
// internal/store/postgres is the v1 implementation, and the interface exists
// so additional stores (SQLite is the roadmap candidate) can slot in without
// touching the engine.
package store

import (
	"context"
	"time"

	"github.com/piotrsenkow/mlsgrid-sync/internal/mlsgrid"
	"github.com/piotrsenkow/mlsgrid-sync/internal/ratelimit"
)

// Store persists feed records and replication bookkeeping.
type Store interface {
	// Migrate applies pending schema migrations. Idempotent.
	Migrate(ctx context.Context) error

	// ContractVersion returns schema_meta's contract_version row.
	ContractVersion(ctx context.Context) (string, error)

	// ApplyPage commits one replication page atomically: the record upserts,
	// the revoked-key deletes, the cursor row, and (when non-nil) the
	// rate-budget snapshot all share a single transaction. Either the whole
	// page is visible, or none of it is — the persisted cursor can never lead
	// the stored records. The cursor's last_modification_ts advances
	// monotonically, so a writer holding a stale snapshot (a second sync
	// process, a reconcile pass that read state earlier) cannot move it
	// backwards.
	ApplyPage(ctx context.Context, p PageApply) (PageStats, error)

	// UpsertProperties writes one page of Property records (with expanded
	// children) in a single transaction, capturing listing_event rows for
	// detected changes. Records lacking a ListingKey or ModificationTimestamp
	// are counted in Stats.Skipped rather than failing the page. It does not
	// touch the cursor; replication loops use ApplyPage instead.
	UpsertProperties(ctx context.Context, recs []mlsgrid.Record) (UpsertStats, error)

	// DeleteProperties hard-deletes listings and their children (rooms,
	// unit types, media rows) and appends a delisted listing_event per row
	// that existed. Used for MlgCanView=false records — a license
	// obligation. Returns the number of property rows deleted.
	DeleteProperties(ctx context.Context, listingKeys []string) (int64, error)

	// UpsertOpenHouses writes OpenHouse records in a single transaction.
	UpsertOpenHouses(ctx context.Context, recs []mlsgrid.Record) (UpsertStats, error)

	// DeleteOpenHouses removes open-house rows by key.
	DeleteOpenHouses(ctx context.Context, openHouseKeys []string) (int64, error)

	// SyncState returns the cursor row for (resource, originatingSystem),
	// or nil when none exists — the caller decides what an absent cursor
	// means (backfill: fresh start; sync: refuse to run).
	SyncState(ctx context.Context, resource, originatingSystem string) (*SyncState, error)

	// SetSyncState upserts the cursor row.
	SetSyncState(ctx context.Context, s SyncState) error

	// Count reports stored rows for a resource ("Property" or "OpenHouse");
	// backfill's --force guard and status use it.
	Count(ctx context.Context, resource string) (int64, error)

	// ListKeys returns every stored key for a resource with its local
	// modification timestamp — the local side of a reconcile diff.
	ListKeys(ctx context.Context, resource string) (map[string]time.Time, error)

	// PendingMedia returns up to limit media rows with
	// storage_status='pending', ordered by media_key, strictly after afterKey
	// ("" starts from the beginning). Keyset iteration lets one download pass
	// visit each queued row exactly once even as failed attempts flip rows
	// back to pending behind the cursor.
	PendingMedia(ctx context.Context, afterKey string, limit int) ([]MediaItem, error)

	// MarkMediaDownloaded records a completed download. Because MediaKeys are
	// immutable, a downloaded row is never queued again.
	MarkMediaDownloaded(ctx context.Context, mediaKey, localPath, contentType string, bytes int64) error

	// MarkMediaFailed increments failure_count. With permanent the row moves
	// to storage_status='failed' (out of the queue until RequeueFailedMedia);
	// otherwise it stays pending for the next pass.
	MarkMediaFailed(ctx context.Context, mediaKey string, permanent bool) error

	// RequeueFailedMedia flips failed rows back to pending with a reset
	// failure_count, returning how many were requeued (`media retry`).
	RequeueFailedMedia(ctx context.Context) (int64, error)

	// MediaStats counts media rows by storage_status.
	MediaStats(ctx context.Context) (map[string]int64, error)

	// RateBudget loads the persisted rate-limit window counters (zero Usage
	// when none are stored). Persisting budgets means a crash-looping
	// process cannot launder its rate-limit usage.
	RateBudget(ctx context.Context) (ratelimit.Usage, error)

	// SetRateBudget upserts the current window counters and opportunistically
	// prunes windows older than 48h.
	SetRateBudget(ctx context.Context, u ratelimit.Usage) error

	// Close releases the underlying connections.
	Close()
}

// MediaItem is one media row in the download queue.
type MediaItem struct {
	MediaKey     string
	ListingKey   string
	MediaURL     string
	FailureCount int
}

// PageApply is one atomic replication-page unit of work. The engine fills it
// per page and the store commits everything in it under one transaction.
type PageApply struct {
	Resource          string
	OriginatingSystem string
	// Records are the viewable records to upsert (already partitioned from
	// revoked keys by the engine).
	Records []mlsgrid.Record
	// RevokedKeys are records with MlgCanView=false: hard-deleted as a
	// license obligation.
	RevokedKeys []string
	// Watermark is the new cursor value. It is applied monotonically: the
	// stored value only moves forward, never back — a concurrent writer with
	// a stale snapshot cannot rewind progress.
	Watermark *time.Time
	// InProgressURL is the backfill resume link (nil outside backfill, which
	// clears it).
	InProgressURL *string
	// CompletedAt, when non-nil, stamps backfill_completed_at (backfill
	// completion).
	CompletedAt *time.Time
	// ClearCompletion nulls backfill_completed_at: a backfill in progress is
	// not complete, so incremental sync must refuse until it finishes.
	ClearCompletion bool
	// ReconcileAt, when non-nil, refreshes last_full_reconcile_at.
	ReconcileAt *time.Time
	// Budget, when non-nil, persists the rate-limiter window snapshot inside
	// the same transaction — budget and cursor converge together.
	Budget *ratelimit.Usage
}

// PageStats summarizes one ApplyPage commit.
type PageStats struct {
	Upserted int // Inserted + Updated
	Deleted  int
	Skipped  int
	Events   int
}

// UpsertStats summarizes one page write.
type UpsertStats struct {
	Inserted int // rows that did not exist before
	Updated  int // rows that existed and were overwritten
	Skipped  int // records missing ListingKey/ModificationTimestamp
	Events   int // listing_event rows appended
}

// SyncState mirrors the sync_state table (see docs/schema-contract.md).
// Pointer fields are NULLable columns.
type SyncState struct {
	Resource            string
	OriginatingSystem   string
	LastModificationTS  *time.Time
	InProgressURL       *string
	BackfillCompletedAt *time.Time
	LastFullReconcileAt *time.Time
}
