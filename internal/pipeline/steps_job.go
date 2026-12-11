package pipeline

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/attisvalentin/supacraft/internal/tenant"
)

// ExecuteJobEnqueue queues a PRIVATE function to run in the background with
// args. Inside a transaction step the job is queued only if it commits.
// Under a request unit, when the request transaction is already open the
// enqueue runs after the unit commits, so a request that later fails and
// rolls back leaves no job behind.
func ExecuteJobEnqueue(ctx context.Context, step *tenant.FunctionStep, pCtx *PipelineContext, deps *StepDeps) error {
	fn, ok := deps.Functions[step.FunctionID]
	if !ok {
		return fmt.Errorf("job.enqueue: function %q not found", step.FunctionID)
	}
	if !strings.EqualFold(fn.Route.Method, "PRIVATE") {
		return fmt.Errorf("job.enqueue: function %q must be PRIVATE", step.FunctionID)
	}
	args := map[string]any{}
	if step.Args != nil {
		resolved, err := ResolveMap(step.Args, pCtx)
		if err != nil {
			return fmt.Errorf("job.enqueue: resolve args: %w", err)
		}
		args = resolved
	}
	seconds, err := resolveCount(step.Delay, "delay", pCtx)
	if err != nil {
		return fmt.Errorf("job.enqueue: %w", err)
	}
	if seconds > tenant.MaxJobDelaySeconds {
		return fmt.Errorf("job.enqueue: delay is longer than 30 days")
	}
	delay := time.Duration(max(seconds, 0)) * time.Second
	maxAttempts := step.MaxAttempts

	// The id is fixed now (so the step can assign it), the row is written
	// later when it is safe.
	id := uuid.NewString()
	if !deps.InTransaction {
		if u := UnitFrom(ctx); u != nil && u.HasTx() {
			u.DeferJob(step.FunctionID, func(runCtx context.Context) error {
				_, enqErr := tenant.EnqueueJobWithID(runCtx, u.Pool(), deps.Config.DBName, id,
					step.FunctionID, args, delay, maxAttempts)
				return enqErr
			})
			if step.Assign != "" {
				pCtx.Set(step.Assign, map[string]any{"id": id})
			}
			return nil
		}
	}

	id, err = tenant.EnqueueJob(ctx, deps.DBPool, deps.Config.DBName, step.FunctionID, args, delay, maxAttempts)
	if err != nil {
		return fmt.Errorf("job.enqueue: %w", err)
	}
	if step.Assign != "" {
		pCtx.Set(step.Assign, map[string]any{"id": id})
	}
	return nil
}
