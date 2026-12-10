// Package powerjob implements the per-target serial, cross-request trackable
// power-operation job registry that backs magellan's REST service.
//
// The central invariant is: for a given target (a BMC URI plus a Redfish
// System ID), at most one job is dispatched to the BMC at any instant. Every
// accepted submission gets a stable, queryable identifier and a terminal state
// (succeeded, failed, or unconfirmed). Submissions that carry the same
// idempotency key for the same target collapse onto the same job, so a
// retried request can never cause a second BMC dispatch.
//
// Completed job records are retained in memory up to MaxCompleted (default
// 1000); the oldest completed records are evicted by completion time. A
// lookup of an evicted identifier returns ErrJobExpired (HTTP 410), distinct
// from ErrJobNotFound (HTTP 404) for identifiers that never existed.
//
// On shutdown the manager stops accepting work and gives in-flight jobs a
// bounded drain window. Whatever has not reached a terminal state by the end
// of that window is force-terminalized as StatusUnconfirmed with reason
// ReasonShutdown, so the process never leaves a "issued but unconfirmed"
// record in an unknown state. An optional append-only JSONL journal provides
// restart recovery: jobs left non-terminal by a hard crash are reconciled to
// StatusUnconfirmed/ReasonRestartRecovered when the manager next starts, and
// are never resurrected as success.
package powerjob

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Status is the lifecycle state of a power job.
type Status string

const (
	// StatusQueued means the job is accepted and waiting in its target's FIFO
	// queue for the preceding job(s) to finish.
	StatusQueued Status = "queued"
	// StatusRunning means the executor is currently talking to the BMC.
	StatusRunning Status = "running"
	// StatusSucceeded is the terminal success state: the power operation was
	// issued and, when confirmation was requested, reached its target state.
	StatusSucceeded Status = "succeeded"
	// StatusFailed is the terminal failure state for definitive failures
	// (validation, unsupported operation, BMC rejected the request, ...).
	// Failed jobs are never retried by the manager.
	StatusFailed Status = "failed"
	// StatusUnconfirmed is the terminal "issued (or possibly issued) but the
	// outcome could not be confirmed" state: confirmation timeout, dispatch
	// timeout/ambiguous transport error, shutdown cancellation, or restart
	// recovery. It is deliberately distinct from success so operators can
	// reconcile the machine's real power state.
	StatusUnconfirmed Status = "unconfirmed"
)

// Terminal reports whether s is a final job state.
func (s Status) Terminal() bool {
	switch s {
	case StatusSucceeded, StatusFailed, StatusUnconfirmed:
		return true
	default:
		return false
	}
}

// Terminal reason and error-code vocabulary. These are stable strings surfaced
// in job JSON and used by callers (and tests) to distinguish why a job ended
// non-successfully.
const (
	// ReasonUnsupportedOperation: the BMC advertised no reset type satisfying
	// the requested vendor-neutral operation. The job fails without retry.
	ReasonUnsupportedOperation = "unsupported_operation"
	// ReasonTimeout: a deadline elapsed while issuing or confirming.
	ReasonTimeout = "timeout"
	// ReasonConfirmationTimeout: the reset was accepted but the target did not
	// reach the expected power state before the confirmation deadline.
	ReasonConfirmationTimeout = "confirmation_timeout"
	// ReasonUnconfirmable: the operation was issued but its result cannot be
	// confirmed from power state or a task handle (e.g. a restart).
	ReasonUnconfirmable = "unconfirmable"
	// ReasonShutdown: the process was stopping and the job had not completed.
	ReasonShutdown = "shutdown"
	// ReasonRestartRecovered: a non-terminal record from a previous process was
	// recovered from the journal after a restart/crash.
	ReasonRestartRecovered = "restart_recovered"
	// ReasonExecutionError: the executor returned an unclassified error.
	ReasonExecutionError = "execution_error"
)

// Stable error codes used in JobView.ErrorCode and HTTP error bodies.
const (
	CodeUnsupported  = "unsupported_operation"
	CodeTimeout      = "timeout_unconfirmed"
	CodeShutdown     = "shutdown_unconfirmed"
	CodeRestart      = "restart_recovered"
	CodeBMCError     = "bmc_error"
	CodeValidation   = "validation_error"
	CodeShuttingDown = "shutting_down"
	CodeJobNotFound  = "job_not_found"
	CodeJobExpired   = "job_expired"
	CodeInternal     = "internal_error"
)

// Sentinel lookup/control errors.
var (
	// ErrJobNotFound is returned when no job record exists for the identifier
	// (it was never accepted by this or a recovered store).
	ErrJobNotFound = errors.New("power job not found")
	// ErrJobExpired is returned when the job existed but its completed record
	// was evicted under the retention cap.
	ErrJobExpired = errors.New("power job record expired and was evicted")
	// ErrShuttingDown is returned by Submit after Shutdown has begun.
	ErrShuttingDown = errors.New("power job manager is shutting down")
	// ErrInvalidRequest is returned for malformed submissions.
	ErrInvalidRequest = errors.New("invalid power job request")
)

// Default capacity and timing budgets. The retention cap and the 15s process
// shutdown budget come from the task contract; the internal drain window is
// kept below the HTTP server's 15s graceful-shutdown grace so the whole
// process exits inside the limit even when a BMC call is hung.
const (
	// DefaultMaxCompletedRecords is the maximum number of terminal job records
	// retained in resident memory.
	DefaultMaxCompletedRecords = 1000
	// DefaultDrainTimeout is how long Shutdown waits for queued/running jobs to
	// finish naturally before cancelling in-flight execution.
	DefaultDrainTimeout = 10 * time.Second
	// DefaultWinddown is the short window after cancellation for context-aware
	// executors to return before records are force-terminalized.
	DefaultWinddown = 1500 * time.Millisecond
	// DefaultDispatchTimeout bounds a single non-confirmed BMC dispatch so a
	// hung BMC cannot pin a target worker forever. It matches the HTTP server's
	// historical 120s request timeout.
	DefaultDispatchTimeout = 120 * time.Second
	// DefaultConfirmationGrace is added to a caller-supplied confirmation
	// timeout when bounding the whole job execution.
	DefaultConfirmationGrace = 30 * time.Second
)

// Target identifies the machine a job acts on. The serialisation key is the
// normalized (BMC URI, System ID) pair: two requests for the same BMC but
// different Redfish systems are independent targets.
type Target struct {
	// BMC is the BMC base URL, e.g. https://172.16.0.10.
	BMC string `json:"bmc"`
	// System is the Redfish ComputerSystem ID, e.g. Node0.
	System string `json:"system"`
	// Insecure requests TLS verification to be skipped for the BMC session.
	Insecure bool `json:"insecure,omitempty"`
}

// Key returns the stable per-target serialisation key.
func (t Target) Key() string {
	bmc := strings.TrimSpace(t.BMC)
	bmc = strings.TrimRight(bmc, "/")
	return bmc + "\x00" + strings.TrimSpace(t.System)
}

// Kind selects the power action shape.
type Kind string

const (
	// KindOperation is a vendor-neutral bmc.Operation (on|off|...).
	KindOperation Kind = "operation"
	// KindReset is a raw Redfish ResetType token.
	KindReset Kind = "reset"
)

// Request is the immutable, validated description of a submitted power job.
type Request struct {
	Target
	// Kind is either KindOperation or KindReset.
	Kind Kind
	// Operation is the vendor-neutral operation for KindOperation.
	Operation string
	// ResetType is the raw Redfish reset token for KindReset.
	ResetType string
	// Wait asks the executor to confirm the operation reached its target state.
	Wait bool
	// Timeout bounds confirmation when Wait is true. Zero lets the executor
	// apply its own default.
	Timeout time.Duration
	// IdempotencyKey optionally dedupes submissions scoped to this target.
	IdempotencyKey string
}

// Validate checks the request shape. Unknown operation validation stays in the
// HTTP/service layer (which owns the bmc registry); here we enforce the
// structural contract the engine depends on.
func (r Request) Validate() error {
	if strings.TrimSpace(r.BMC) == "" || strings.TrimSpace(r.System) == "" {
		return fmt.Errorf("%w: fields 'bmc' and 'system' are required", ErrInvalidRequest)
	}
	switch r.Kind {
	case KindOperation:
		if strings.TrimSpace(r.Operation) == "" {
			return fmt.Errorf("%w: 'operation' is required for kind %s", ErrInvalidRequest, KindOperation)
		}
	case KindReset:
		if strings.TrimSpace(r.ResetType) == "" {
			return fmt.Errorf("%w: 'resetType' is required for kind %s", ErrInvalidRequest, KindReset)
		}
	default:
		return fmt.Errorf("%w: unknown job kind %q", ErrInvalidRequest, r.Kind)
	}
	if r.Wait && r.Kind == KindReset {
		return fmt.Errorf("%w: 'wait' is only supported with 'operation', not raw 'resetType'", ErrInvalidRequest)
	}
	if r.Timeout < 0 {
		return fmt.Errorf("%w: timeout must be non-negative", ErrInvalidRequest)
	}
	return nil
}

// Result is the executor-independent outcome detail stored on a job.
type Result struct {
	// Dispatched reports that the BMC accepted the reset request (an HTTP
	// response was received for the action).
	Dispatched bool `json:"dispatched,omitempty"`
	// TransitionStatus carries the bmc.TransitionStatus vocabulary
	// (confirmed|timed-out|unconfirmable) for confirmed operations.
	TransitionStatus string `json:"transitionStatus,omitempty"`
	// Confirmed reports whether the operation reached its target state.
	Confirmed bool `json:"confirmed,omitempty"`
	// FinalState is the last observed Redfish power state.
	FinalState string `json:"finalState,omitempty"`
	// Escalated reports whether a graceful→forced fallback was issued.
	Escalated bool `json:"escalated,omitempty"`
	// EscalatedTo is the forced operation used after escalation.
	EscalatedTo string `json:"escalatedTo,omitempty"`
	// TaskMonitor is the Redfish task-monitor URI when the BMC modeled the
	// action as an async task.
	TaskMonitor string `json:"taskMonitor,omitempty"`
}

// JobView is the immutable, JSON-serializable snapshot of a job. Get and
// Submit return copies so callers (and test races) never observe partial
// mutation.
type JobView struct {
	ID string `json:"id"`
	// JobID and JobIDSnake are compatibility aliases of ID for callers that
	// expect a jobId/job_id field.
	JobID          string `json:"jobId"`
	JobIDSnake     string `json:"job_id,omitempty"`
	IdempotencyKey string `json:"idempotencyKey,omitempty"`

	BMC    string `json:"bmc"`
	System string `json:"system"`
	// Insecure reports whether the BMC session skips TLS verification.
	Insecure bool `json:"insecure,omitempty"`
	Kind     Kind `json:"kind"`

	Operation string `json:"operation,omitempty"`
	ResetType string `json:"resetType,omitempty"`
	Wait      bool   `json:"wait,omitempty"`

	Status Status `json:"status"`
	// State mirrors Status for callers that use a "state" field name.
	State Status `json:"state,omitempty"`

	Reason    string  `json:"reason,omitempty"`
	ErrorCode string  `json:"errorCode,omitempty"`
	Error     string  `json:"error,omitempty"`
	Result    *Result `json:"result,omitempty"`

	// Attempts is always 1 for a job: the manager never retries a job itself.
	Attempts int `json:"attempts"`

	CreatedAt   time.Time  `json:"createdAt"`
	StartedAt   *time.Time `json:"startedAt,omitempty"`
	CompletedAt *time.Time `json:"completedAt,omitempty"`
}

// Terminal reports whether the snapshot is in a terminal state.
func (v JobView) Terminal() bool { return v.Status.Terminal() }

// ExecutionError is returned by an Executor to tell the manager how to
// terminalize a failed/ambiguous execution. The server-side adapter maps the
// BMC error taxonomy into it.
type ExecutionError struct {
	// Err is the underlying error.
	Err error
	// Code is the stable error code (CodeUnsupported, CodeTimeout, ...).
	Code string
	// Terminal is the job terminal status to assign (StatusFailed or
	// StatusUnconfirmed).
	Terminal Status
	// Reason is the stable terminal reason.
	Reason string
}

func (e *ExecutionError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return e.Reason
}

// Unwrap exposes the underlying error for errors.As/Is.
func (e *ExecutionError) Unwrap() error { return e.Err }

// Executor performs one job's BMC interaction. It must be safe for concurrent
// use across different targets (the manager runs one worker per target, so a
// single executor instance is invoked concurrently for distinct targets).
//
// Implementations should honor ctx cancellation: when the manager shuts down
// it cancels the job context to unblock hung BMC calls. Return an
// *ExecutionError to control the terminal classification; any other error is
// recorded as StatusFailed/ReasonExecutionError.
type Executor interface {
	Execute(ctx context.Context, req Request) (*Result, error)
}

// ExecutorFunc adapts a function to an Executor.
type ExecutorFunc func(ctx context.Context, req Request) (*Result, error)

// Execute implements Executor.
func (f ExecutorFunc) Execute(ctx context.Context, req Request) (*Result, error) {
	return f(ctx, req)
}
