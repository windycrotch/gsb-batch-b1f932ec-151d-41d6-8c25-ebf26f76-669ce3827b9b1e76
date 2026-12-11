// Package importstore holds the persistence contract for idempotent bulk
// post imports.
//
// A batch import is made exactly-once by keying every submission on a
// client-supplied request id (Idempotency-Key). The first submission for
// a request id executes and persists, atomically with its full outcome
// (which posts were created and which entries failed validation and why).
// Every later submission with the same request id returns the stored
// outcome without touching the posts table — including under concurrent
// submissions, where the storage implementation serializes same-key
// requests so only one can perform the writes.
package importstore

import (
	"context"

	"Post_Analyzer_Webserver/internal/models"
)

// Snapshot is the complete, frozen outcome of one bulk submission. It is
// persisted in the same atomic step as the post writes, so a replay can
// reconstruct the response byte-for-byte in terms of business data even
// if the process died halfway through.
type Snapshot struct {
	RequestID string
	Submitted int
	Created   int
	Failed    int
	Items     []models.BulkItemResult
	CreatedAt string // RFC3339
}

// ValidatedPost is a post that has already passed service-layer
// validation and is ready to be persisted. ItemIndex is its zero-based
// position in the submitted batch, stamped by the service layer so the
// store can record per-item outcomes in submitted order.
type ValidatedPost struct {
	ItemIndex int
	UserID    int
	Title     string
	Body      string
}

// Result is returned by IdempotentBatchCreate. Replayed distinguishes a
// first execution (false) from a cached replay (true).
type Result struct {
	Snapshot Snapshot
	Replayed bool
}

// Store is the storage-side contract for idempotent bulk imports.
type Store interface {
	// IdempotentBatchCreate runs one batch under the request-id key.
	//
	// Semantics implementations MUST guarantee:
	//   - Concurrent calls with the same requestID are serialized; exactly
	//     one executes, the others receive its result with Replayed=true.
	//   - On replay, no new posts are created and the returned snapshot is
	//     identical (same per-index successes/failures and post ids) to the
	//     one produced by the first execution.
	//   - Posts and the snapshot are committed atomically: a crash leaves
	//     either both visible or neither.
	//   - valid posts are inserted in order; failed[i] carries a readable
	//     reason for each rejected entry and its index matches the
	//     submitted position.
	IdempotentBatchCreate(ctx context.Context, requestID string, valid []ValidatedPost, failed []models.BulkItemResult) (*Result, error)

	// GetSnapshot returns a previously persisted snapshot, or nil without
	// error when the request id is unknown.
	GetSnapshot(ctx context.Context, requestID string) (*Snapshot, error)

	// Close releases any underlying resources (no-op for the file store).
	Close() error
}
