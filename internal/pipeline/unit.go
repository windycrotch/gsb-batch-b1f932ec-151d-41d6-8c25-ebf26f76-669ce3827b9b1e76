package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/attisvalentin/supacraft/internal/tenant"
)

type unitKey struct{}

// Unit is one request's recoverable execution unit.
//
// All database writes made while serving a request run inside a single
// SQLite transaction that starts lazily on the first write and ends when
// the whole request finishes:
//
//   - every step succeeds  -> Commit, then the response is sent;
//   - any step fails        -> Rollback, so the request leaves no rows;
//   - the rollback fails    -> the caller gets a RollbackError warning that
//     writes may be partially durable, never a plain "it failed".
//
// Steps with external side effects (http.request, email.send) may appear
// anywhere outside an explicit transaction step. When one completes and a
// later step fails, the database writes still roll back and the effects are
// reported explicitly (PartialEffectsError) instead of being hidden. The
// response step commits first. Reads before the first write go straight to
// the pool and take no lock.
type Unit struct {
	db *tenant.DB

	tx *tenant.Tx
	// savepoints is the stack of open logical SAVEPOINTs (explicit
	// transaction steps and try steps). A savepoint created before the
	// transaction has started is "pending": it is issued the moment the
	// first write opens the transaction, so a try can roll back even when
	// its body performs the request's first write. Pipeline execution is
	// single-goroutine, so this slice needs no lock of its own.
	savepoints   []savepoint
	savepointSeq int

	// deferred runs after a successful commit: job.enqueue calls made
	// while the transaction was open, so a rolled-back request leaves no
	// job rows either.
	deferred []deferredJob

	// effects records side effects that cannot be rolled back
	// (http.request calls, sent emails) in execution order. When a later
	// step fails and the database writes roll back, these are reported to
	// the caller instead of being hidden.
	effects     []ExternalEffect
	effectsLock sync.Mutex

	started time.Time

	committed  atomic.Bool
	rolledBack atomic.Bool

	// rollbackTx / commitTx override the database calls; tests use them
	// to simulate cleanup failures.
	rollbackTx func(*tenant.Tx) error
	commitTx   func(*tenant.Tx) error
}

// ExternalEffect is one non-rollback-able side effect a request already
// produced when a later step failed.
type ExternalEffect struct {
	Type   string `json:"type"`             // "http.request" | "email.send"
	Label  string `json:"label"`            // the step's assign, or its type
	Target string `json:"target,omitempty"` // URL / recipient summary
}

type savepoint struct {
	name       string
	open       bool // a real SAVEPOINT has been issued on the transaction
	rolledBack bool // ROLLBACK TO happened (or is pending replay)
}

type deferredJob struct {
	label string
	run   func(context.Context) error
}

// WithUnit returns ctx carrying a new execution unit backed by db.
func WithUnit(ctx context.Context, db *tenant.DB) context.Context {
	return context.WithValue(ctx, unitKey{}, &Unit{db: db, started: time.Now()})
}

// UnitFrom returns the execution unit of ctx, or nil when the caller does
// not run under one (legacy job/cron paths and tests).
func UnitFrom(ctx context.Context) *Unit {
	u, _ := ctx.Value(unitKey{}).(*Unit)
	return u
}

// Started reports when the unit (request) began.
func (u *Unit) Started() time.Time { return u.started }

// Elapsed is how long the unit has been running.
func (u *Unit) Elapsed() time.Duration { return time.Since(u.started) }

// HasTx reports whether the request transaction has started.
func (u *Unit) HasTx() bool { return u.tx != nil }

// Pool returns the underlying database pool.
func (u *Unit) Pool() *tenant.DB { return u.db }

// ReadQuerier returns the Querier a read step should use: the open
// transaction when one exists, so reads see the request's own uncommitted
// writes; the pool otherwise (no lock is taken for read-only work).
func (u *Unit) ReadQuerier() tenant.Querier {
	if u.tx != nil {
		return u.tx
	}
	return u.db
}

// WriteQuerier starts the request transaction on the first write and
// returns the Querier every write of this request must use.
func (u *Unit) WriteQuerier(ctx context.Context) (tenant.Querier, error) {
	if u.tx == nil {
		tx, err := u.db.Begin(ctx)
		if err != nil {
			return nil, fmt.Errorf("begin request transaction: %w", err)
		}
		u.tx = tx
		// Replay the savepoints that were opened before the transaction
		// existed (a try/transaction step whose first write is failing).
		for i := range u.savepoints {
			sp := &u.savepoints[i]
			if _, err := tx.Exec(ctx, "SAVEPOINT "+sp.name); err != nil {
				return nil, err
			}
			sp.open = true
			if sp.rolledBack {
				if _, err := tx.Exec(ctx, "ROLLBACK TO "+sp.name); err != nil {
					return nil, err
				}
			}
		}
	}
	return u.tx, nil
}

// Savepoint opens a SAVEPOINT and returns its name. When the transaction
// has not started yet, the savepoint is recorded as pending and issued
// together with the first write's BEGIN; the returned name is still valid
// for RollbackTo/Release. Names are unique for the unit's lifetime, so
// releasing and re-opening savepoints can never collide.
func (u *Unit) Savepoint(ctx context.Context) (string, error) {
	u.savepointSeq++
	name := fmt.Sprintf("supacraft_sp_%d", u.savepointSeq)
	sp := savepoint{name: name}
	if u.tx != nil {
		if _, err := u.tx.Exec(ctx, "SAVEPOINT "+name); err != nil {
			u.savepointSeq--
			return "", err
		}
		sp.open = true
	}
	u.savepoints = append(u.savepoints, sp)
	return name, nil
}

// RollbackTo undoes the work since the named savepoint.
func (u *Unit) RollbackTo(ctx context.Context, name string) error {
	for i := range u.savepoints {
		sp := &u.savepoints[i]
		if sp.name != name {
			continue
		}
		sp.rolledBack = true
		if sp.open && u.tx != nil {
			if _, err := u.tx.Exec(ctx, "ROLLBACK TO "+name); err != nil {
				return err
			}
		}
		return nil
	}
	return fmt.Errorf("unknown savepoint %q", name)
}

// Release drops the named savepoint (after ROLLBACK TO it still exists and
// must be released). Pending savepoints are simply discarded.
func (u *Unit) Release(ctx context.Context, name string) {
	for i, sp := range u.savepoints {
		if sp.name != name {
			continue
		}
		if sp.open && u.tx != nil {
			if _, err := u.tx.Exec(ctx, "RELEASE "+name); err != nil {
				slog.Warn("pipeline unit: release savepoint failed", "savepoint", name, "err", err)
			}
		}
		u.savepoints = append(u.savepoints[:i], u.savepoints[i+1:]...)
		return
	}
}

// DeferJob registers a job enqueue to run after the unit commits. It is
// used by job.enqueue steps: the jobs-table row must appear exactly when
// the request's other writes appear.
func (u *Unit) DeferJob(label string, run func(context.Context) error) {
	u.deferred = append(u.deferred, deferredJob{label: label, run: run})
}

// RecordEffect notes that an external, non-rollback-able side effect
// completed successfully. Only fully completed effects are recorded — a
// timed-out HTTP call never appears here.
func (u *Unit) RecordEffect(e ExternalEffect) {
	u.effectsLock.Lock()
	defer u.effectsLock.Unlock()
	u.effects = append(u.effects, e)
}

// Effects returns the external side effects completed so far, in order.
func (u *Unit) Effects() []ExternalEffect {
	u.effectsLock.Lock()
	defer u.effectsLock.Unlock()
	out := make([]ExternalEffect, len(u.effects))
	copy(out, u.effects)
	return out
}

// HasExternalEffects reports whether any non-rollback-able effect ran.
func (u *Unit) HasExternalEffects() bool {
	u.effectsLock.Lock()
	defer u.effectsLock.Unlock()
	return len(u.effects) > 0
}

// Commit ends the request successfully. It is safe to call when no
// transaction ever started (a read-only request) or more than once.
func (u *Unit) Commit(ctx context.Context) error {
	if u.tx == nil || u.committed.Load() {
		return nil
	}
	commit := u.commitTx
	if commit == nil {
		commit = func(tx *tenant.Tx) error { return tx.Commit() }
	}
	if err := commit(u.tx); err != nil {
		return err
	}
	u.committed.Store(true)

	// Post-commit side effects. The request's data is durable now, so a
	// failure here must not masquerade as a rolled-back request: log it and
	// keep going.
	for _, d := range u.deferred {
		if err := d.run(ctx); err != nil {
			slog.Error("pipeline unit: post-commit job enqueue failed",
				"job", d.label, "err", err)
		}
	}
	u.deferred = nil
	return nil
}

// Rollback undoes every write of the request. When the rollback itself
// fails it returns a *RollbackError so the caller can warn that data may
// be partially written. A request with no open transaction simply returns
// cause unchanged.
func (u *Unit) Rollback(ctx context.Context, cause error) error {
	if u.tx == nil || u.committed.Load() {
		return cause
	}
	if !u.rolledBack.CompareAndSwap(false, true) {
		return cause
	}
	rollback := u.rollbackTx
	if rollback == nil {
		rollback = func(tx *tenant.Tx) error { return tx.Rollback() }
	}
	if err := rollback(u.tx); err != nil {
		// A failed Commit already ended the transaction; the driver
		// returns ErrTxDone here and has rolled the writes back itself.
		if errors.Is(err, sql.ErrTxDone) {
			return cause
		}
		return &RollbackError{Cause: cause, Err: err, Phase: "rollback"}
	}
	return cause
}

// Finalize closes the unit after pipeline execution: commit on success,
// rollback on failure. Bare context errors are normalized into the
// pipeline's typed errors. A failed cleanup becomes a *RollbackError;
// clean rollback after completed external effects becomes a
// *PartialEffectsError — neither is ever reported as an ordinary failure.
func (u *Unit) Finalize(ctx context.Context, runErr error) error {
	if runErr != nil {
		runErr = normalizeContextError(ctx, runErr)
		if rbErr := u.Rollback(ctx, runErr); IsRollbackFailure(rbErr) {
			return rbErr
		}
		if effects := u.Effects(); len(effects) > 0 && !errors.Is(runErr, context.Canceled) {
			return &PartialEffectsError{Cause: runErr, Effects: effects}
		}
		return runErr
	}
	if err := u.Commit(ctx); err != nil {
		return &RollbackError{Cause: err, Err: err, Phase: "commit"}
	}
	return nil
}

// normalizeContextError wraps an unwrapped context cancellation/deadline
// so every caller sees the typed pipeline errors.
func normalizeContextError(ctx context.Context, err error) error {
	if IsTimeout(err) || IsCanceled(err) {
		return err
	}
	switch ctx.Err() {
	case context.DeadlineExceeded:
		var elapsed int64
		if u := UnitFrom(ctx); u != nil {
			elapsed = u.Elapsed().Milliseconds()
		}
		return &StepTimeoutError{
			Step:       "(request)",
			ElapsedMS:  elapsed,
			ContextDdl: true,
		}
	case context.Canceled:
		return &CanceledError{Cause: context.Canceled}
	}
	return err
}
