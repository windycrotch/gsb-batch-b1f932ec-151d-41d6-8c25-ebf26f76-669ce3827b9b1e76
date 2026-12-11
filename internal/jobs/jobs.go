// Package jobs holds the durable job store and lifecycle state machine
// for asynchronous reanalysis.
//
// The store is the single source of truth for a job's state — unlike a
// message queue, which only says "some work is pending", every state
// transition (queued -> running -> succeeded/failed) is persisted here
// before or atomically with the work it represents, and every transition
// is validated against the one-way state machine:
//
//	queued -> running -> succeeded
//	                      \-> failed
//
// Nothing can leave a terminal state. A worker that dies while a job is
// running leaves it visibly "running"; on restart the runner's recovery
// sweep moves stale running jobs back to queued so another worker picks
// them up. Already-terminal jobs are never touched.
package jobs

import (
	"context"
	"errors"
	"time"

	"Post_Analyzer_Webserver/internal/models"
)

// ErrNotFound is returned when no job exists for the given id.
var ErrNotFound = errors.New("reanalysis job not found")

// ErrConflict is returned when a requested state transition violates the
// one-way lifecycle (e.g. trying to run a job that already succeeded).
var ErrConflict = errors.New("illegal job state transition")

// ErrDuplicate is returned by CreateIfAbsent when the idempotency key
// (request id) is already taken by another job. Callers should fetch the
// existing job instead of treating this as a hard failure.
var ErrDuplicate = errors.New("duplicate reanalysis request id")

// StaleRunningThreshold is how long a job may stay "running" without a
// heartbeat before recovery considers its worker dead and requeues it.
const StaleRunningThreshold = 45 * time.Second

// Store is the persistence contract for reanalysis jobs.
type Store interface {
	// CreateIfAbsent inserts a new queued job. When a job with the same
	// RequestID already exists it returns (nil, ErrDuplicate) without
	// creating anything — this is the idempotency guarantee and must hold
	// under concurrent calls (a unique constraint / atomic insert).
	CreateIfAbsent(ctx context.Context, job *models.ReanalysisJob) error

	// Get fetches a job by its public job id.
	Get(ctx context.Context, jobID string) (*models.ReanalysisJob, error)

	// GetByRequestID fetches a job by its idempotency key.
	GetByRequestID(ctx context.Context, requestID string) (*models.ReanalysisJob, error)

	// ClaimNext atomically marks the oldest eligible queued job running
	// and returns it. Returns (nil, nil) when the queue is empty. It is
	// also responsible for the recovery sweep: running jobs whose
	// heartbeat is older than StaleRunningThreshold are requeued first.
	ClaimNext(ctx context.Context) (*models.ReanalysisJob, error)

	// Succeed moves a running job to succeeded, storing its result.
	// Terminal/non-running jobs return ErrConflict.
	Succeed(ctx context.Context, jobID string, result *models.AnalyticsResult) error

	// Fail moves a running job to failed with a readable reason.
	// Terminal/non-running jobs return ErrConflict.
	Fail(ctx context.Context, jobID, reason string) error

	// Heartbeat refreshes UpdatedAt on a running job so the recovery
	// sweep does not mistake a long-but-alive job for a dead worker.
	// No-op (nil) on a job no longer in running state.
	Heartbeat(ctx context.Context, jobID string) error

	// List returns the most recent jobs, newest first, capped at limit.
	List(ctx context.Context, limit int) ([]models.ReanalysisJob, error)

	// Close releases underlying resources.
	Close() error
}
