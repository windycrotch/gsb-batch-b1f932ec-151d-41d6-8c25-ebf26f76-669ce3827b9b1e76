package pipeline

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/attisvalentin/supacraft/internal/tenant"
)

// FailError is returned by a fail step. It stops the pipeline (rolling back
// an enclosing transaction) and becomes the HTTP response unless a try step
// catches it.
type FailError struct {
	Status  int
	Message string
	Data    map[string]any
}

func (e *FailError) Error() string { return e.Message }

// ExecuteFail stops the pipeline with a client-facing error.
func ExecuteFail(ctx context.Context, step *tenant.FunctionStep, pCtx *PipelineContext, deps *StepDeps) error {
	msg, err := ResolveString(step.Message, pCtx)
	if err != nil {
		return fmt.Errorf("fail: resolve message: %w", err)
	}
	data, err := ResolveMap(step.Data, pCtx)
	if err != nil {
		return fmt.Errorf("fail: resolve data: %w", err)
	}
	status := step.StatusCode
	if status < 400 || status > 599 {
		status = http.StatusBadRequest
	}
	text := fmt.Sprint(msg)
	if text == "" {
		text = http.StatusText(status)
	}
	return &FailError{Status: status, Message: text, Data: data}
}

// ExecuteTransaction runs its steps atomically: any error rolls back every
// database write made inside.
//
// Inside an explicit transaction step the behavior is unchanged: nested
// transaction steps (also via function.call) join the outer one, and
// external steps remain forbidden.
//
// Under a request unit the whole request is already one transaction, so
// the step becomes a SAVEPOINT: failing its body rolls back only those
// writes while the unit's transaction stays open, and the forbidden-step
// rules still apply.
func ExecuteTransaction(ctx context.Context, step *tenant.FunctionStep, pCtx *PipelineContext, deps *StepDeps) error {
	// Explicit transaction (or a nested one inside it): legacy path.
	if deps.InTransaction {
		return Execute(ctx, step.SubSteps, pCtx, deps)
	}
	if u := UnitFrom(ctx); u != nil {
		name, err := u.Savepoint(ctx)
		if err != nil {
			return fmt.Errorf("transaction: savepoint: %w", err)
		}
		// Writes inside the explicit transaction step must go through
		// the request transaction, not a separate one. Start it now (or
		// reuse it) and mark the deps as in-transaction so nested steps
		// keep using the same Querier and the forbidden-step rules apply.
		q, err := u.WriteQuerier(ctx)
		if err != nil {
			return err
		}
		txDeps := *deps
		txDeps.DBPool = q
		txDeps.InTransaction = true
		err = Execute(ctx, step.SubSteps, pCtx, &txDeps)
		if err != nil && !errors.Is(err, ErrResponseSent) {
			if rbErr := u.RollbackTo(ctx, name); rbErr != nil {
				return fmt.Errorf("transaction: rollback to savepoint: %w", rbErr)
			}
		}
		u.Release(ctx, name)
		return err
	}

	db, ok := deps.DBPool.(*tenant.DB)
	if !ok {
		return fmt.Errorf("transaction: no database connection")
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("transaction: begin: %w", err)
	}

	txDeps := *deps
	txDeps.DBPool = tx
	txDeps.InTransaction = true
	if err := Execute(ctx, step.SubSteps, pCtx, &txDeps); err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("transaction: commit: %w", err)
	}
	return nil
}

// ExecuteTry runs its steps; if one fails, it runs catch with the error in
// the variable named by "as" (default "error"). A response step inside try is
// not an error and is never caught.
func ExecuteTry(ctx context.Context, step *tenant.FunctionStep, pCtx *PipelineContext, deps *StepDeps) error {
	// Any open transaction (explicit transaction step, or the request
	// unit's own one) gets a savepoint so the failed body's writes are
	// undone while the rest of the work is kept. Under a unit the
	// savepoint may predate the transaction: it is issued lazily together
	// with the first write's BEGIN.
	var unitSavepoint string
	legacyInTx := deps.InTransaction
	if !legacyInTx {
		if u := UnitFrom(ctx); u != nil {
			name, err := u.Savepoint(ctx)
			if err != nil {
				return fmt.Errorf("try: savepoint: %w", err)
			}
			unitSavepoint = name
		}
	} else {
		if _, err := deps.DBPool.Exec(ctx, "SAVEPOINT supacraft_try"); err != nil {
			return fmt.Errorf("try: savepoint: %w", err)
		}
	}

	err := Execute(ctx, step.SubSteps, pCtx, deps)

	if legacyInTx && ctx.Err() == nil {
		if err != nil && !errors.Is(err, ErrResponseSent) {
			if _, rbErr := deps.DBPool.Exec(ctx, "ROLLBACK TO supacraft_try"); rbErr != nil {
				return fmt.Errorf("try: rollback to savepoint: %w", rbErr)
			}
		}
		if _, relErr := deps.DBPool.Exec(ctx, "RELEASE supacraft_try"); relErr != nil {
			return fmt.Errorf("try: release savepoint: %w", relErr)
		}
	}
	if unitSavepoint != "" {
		u := UnitFrom(ctx)
		if err != nil && !errors.Is(err, ErrResponseSent) {
			if rbErr := u.RollbackTo(ctx, unitSavepoint); rbErr != nil {
				return fmt.Errorf("try: rollback to savepoint: %w", rbErr)
			}
		}
		u.Release(ctx, unitSavepoint)
	}
	if err == nil || errors.Is(err, ErrResponseSent) || ctx.Err() != nil {
		return err
	}
	name := step.As
	if name == "" {
		name = "error"
	}
	pCtx.Set(name, caughtError(err))
	if len(step.Catch) == 0 {
		return nil
	}
	return Execute(ctx, step.Catch, pCtx, deps)
}

// caughtError describes err to catch steps. Only fail errors carry their own
// message; other failures can include SQL or upstream details, so their
// message is generic and the full text is in "detail" (for logs, not clients).
func caughtError(err error) map[string]any {
	var fail *FailError
	if errors.As(err, &fail) {
		return map[string]any{"message": fail.Message, "status": fail.Status, "data": fail.Data, "detail": fail.Message}
	}
	out := map[string]any{"message": "internal error", "status": http.StatusInternalServerError, "detail": err.Error()}
	if st := (*StepTimeoutError)(nil); errors.As(err, &st) {
		out["message"] = "request timed out"
		out["status"] = http.StatusGatewayTimeout
		out["code"] = CodeStepTimeout
	}
	return out
}

// stepsForbiddenInTx can't be undone by a rollback, or (response) would send
// a reply before the commit is known to succeed.
var stepsForbiddenInTx = map[string]bool{"http.request": true, "email.send": true, "response": true}

// StepAllowedInTransaction reports whether a step type may run inside an
// explicit transaction step.
func StepAllowedInTransaction(stepType string) bool { return !stepsForbiddenInTx[stepType] }

// assertExternalEffectAllowed enforces the explicit transaction-step
// rule: nothing non-rollback-able may run inside one. Outside an
// explicit transaction, http.request and email.send may run after the
// request's writes; the unit records them and, if a later step fails and
// the writes roll back, reports them explicitly as partial effects.
func assertExternalEffectAllowed(ctx context.Context, stepType string, deps *StepDeps) error {
	if deps.InTransaction {
		return fmt.Errorf("%s is not allowed inside a transaction; move it after the transaction step", stepType)
	}
	return nil
}

// recordExternalEffect marks a completed external side effect on the
// request unit when one exists, so a later failure can list it.
func recordExternalEffect(ctx context.Context, e ExternalEffect) {
	if u := UnitFrom(ctx); u != nil {
		u.RecordEffect(e)
	}
}
