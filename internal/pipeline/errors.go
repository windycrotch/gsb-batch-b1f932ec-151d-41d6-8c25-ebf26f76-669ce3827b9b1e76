package pipeline

import (
	"context"
	"errors"
	"strconv"
)

// Stable error codes returned in API responses so callers can distinguish
// failure classes without parsing message text.
const (
	// CodeStepTimeout: an http.request step exceeded its timeout (or the
	// request's total deadline) while waiting for the external service.
	CodeStepTimeout = "step_timeout"
	// CodeRequestCanceled: the client (or a server shutdown) canceled the
	// request while it was still running.
	CodeRequestCanceled = "request_canceled"
	// CodeRollbackFailed: a request failed and its cleanup could not be
	// guaranteed — database rows may have been partially written.
	CodeRollbackFailed = "rollback_failed"
	// CodeCommitFailed: a request's work could not be committed; the state
	// of its writes is unknown.
	CodeCommitFailed = "commit_failed"
	// CodePartialEffects: database writes were rolled back, but external
	// effects (HTTP calls, emails) had already completed.
	CodePartialEffects = "partial_effects"
)

// StepTimeoutError marks an http.request step that ended because its
// deadline elapsed. It carries no response data: a timed-out step never
// writes its (partial) response into the pipeline context.
type StepTimeoutError struct {
	Step      string
	TimeoutMS int64
	ElapsedMS int64
	// ContextDdl is true when the request's overall deadline — not the
	// step's own timeout — cut the call short.
	ContextDdl bool
}

func (e *StepTimeoutError) Error() string {
	if e.ContextDdl {
		return "http.request step " + e.Step + " timed out: request deadline reached after " +
			strconv.FormatInt(e.ElapsedMS, 10) + "ms"
	}
	return "http.request step " + e.Step + " timed out after " +
		strconv.FormatInt(e.TimeoutMS, 10) + "ms"
}

// Is makes errors.Is(err, context.DeadlineExceeded) recognize a step timeout.
func (e *StepTimeoutError) Is(target error) bool {
	return target == context.DeadlineExceeded
}

// IsTimeout reports whether err is any kind of pipeline timeout.
func IsTimeout(err error) bool {
	var st *StepTimeoutError
	return errors.As(err, &st) || errors.Is(err, context.DeadlineExceeded)
}

// RollbackError wraps the original step failure when the transaction that
// held the request's writes could not be rolled back (or committed). A
// caller receiving this must assume some writes may already be durable
// instead of treating the request as cleanly failed.
type RollbackError struct {
	Cause error
	// Err is the rollback/commit failure from the database.
	Err   error
	Phase string // "rollback" or "commit"
}

func (e *RollbackError) Error() string {
	return "database " + e.Phase + " failed while cleaning up a failed request: " +
		e.Err.Error() + " (original failure: " + e.Cause.Error() + ")"
}

func (e *RollbackError) Unwrap() error { return e.Cause }

// IsRollbackFailure reports whether err means the request's writes may be
// partially durable (rollback or commit failed).
func IsRollbackFailure(err error) bool {
	var re *RollbackError
	return errors.As(err, &re)
}

// PartialEffectsError wraps the original failure when the request's
// database writes were rolled back cleanly, but one or more external side
// effects (HTTP calls, emails) had already completed and cannot be undone.
// It carries the explicit list of those effects, so the caller is never
// left guessing which parts of the request took effect.
type PartialEffectsError struct {
	Cause   error
	Effects []ExternalEffect
}

func (e *PartialEffectsError) Error() string {
	return "request failed; database writes were rolled back but " +
		strconv.Itoa(len(e.Effects)) + " external effect(s) already completed"
}

func (e *PartialEffectsError) Unwrap() error { return e.Cause }

// IsPartialEffects reports whether err means external effects outlived
// the (rolled-back) database transaction.
func IsPartialEffects(err error) (*PartialEffectsError, bool) {
	var pe *PartialEffectsError
	if errors.As(err, &pe) {
		return pe, true
	}
	return nil, false
}

// CanceledError wraps context.Canceled (client disconnect / server
// shutdown) so the handler answers with a stable code.
type CanceledError struct{ Cause error }

func (e *CanceledError) Error() string { return "request canceled: " + e.Cause.Error() }
func (e *CanceledError) Unwrap() error { return e.Cause }

// Is makes errors.Is(err, context.Canceled) recognize a canceled request.
func (e *CanceledError) Is(target error) bool { return target == context.Canceled }

// IsCanceled reports whether err stems from the request being canceled.
func IsCanceled(err error) bool {
	var c *CanceledError
	return errors.As(err, &c) || errors.Is(err, context.Canceled)
}
