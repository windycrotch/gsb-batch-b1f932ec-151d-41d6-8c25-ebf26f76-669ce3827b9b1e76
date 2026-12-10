package agentpg

import (
	"context"
	"time"
)

// defaultRescueConfig returns the default rescue configuration.
func defaultRescueConfig() *RunRescueConfig {
	return &RunRescueConfig{
		RescueInterval:    DefaultRescueInterval,
		RescueTimeout:     DefaultRescueTimeout,
		MaxRescueAttempts: DefaultMaxRescueAttempts,
	}
}

// normalizeRescueConfig fills in zero-valued fields with defaults while
// preserving any explicitly provided values (e.g. a short test interval).
func normalizeRescueConfig(config *RunRescueConfig) *RunRescueConfig {
	if config == nil {
		return defaultRescueConfig()
	}
	if config.RescueInterval <= 0 {
		config.RescueInterval = DefaultRescueInterval
	}
	if config.RescueTimeout <= 0 {
		config.RescueTimeout = DefaultRescueTimeout
	}
	if config.MaxRescueAttempts <= 0 {
		config.MaxRescueAttempts = DefaultMaxRescueAttempts
	}
	return config
}

// rescuer monitors and rescues stuck runs.
// It runs only on the leader instance to prevent duplicate rescue attempts.
//
// Convergence contract (shared with CancelRun and Client.Stop):
//   - GetStuckRuns only returns rows that are still in a non-terminal state;
//   - RescueRun is a compare-and-swap at the SQL boundary and the
//     terminal-stickiness trigger makes cancelled/completed/failed rows
//     impossible to reactivate;
//   - runs that have exhausted MaxRescueAttempts are finalized as 'failed'
//     exactly once and then stop appearing in the stuck set.
type rescuer[TTx any] struct {
	client *Client[TTx]
}

func newRescuer[TTx any](c *Client[TTx]) *rescuer[TTx] {
	return &rescuer[TTx]{
		client: c,
	}
}

func (r *rescuer[TTx]) run(ctx context.Context) {
	config := normalizeRescueConfig(r.client.config.RunRescueConfig)

	ticker := time.NewTicker(config.RescueInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.rescueStuckRuns(ctx, config)
		}
	}
}

// rescueStuckRuns processes up to 100 stuck runs in a single round.
// It is safe to call directly from tests and is invoked by the leader loop.
func (r *rescuer[TTx]) rescueStuckRuns(ctx context.Context, config *RunRescueConfig) {
	config = normalizeRescueConfig(config)

	store := r.client.driver.Store()
	log := r.client.log()

	// Only run on leader to prevent duplicate rescue attempts.
	isLeader, err := store.IsLeader(ctx, r.client.instanceID)
	if err != nil {
		log.Error("failed to check leader status", "error", err)
		return
	}
	if !isLeader {
		return
	}

	// Get stuck runs eligible for rescue, plus cap-exhausted runs that must be
	// moved to the stable failed terminal state. Limit is 100 per round.
	runs, err := store.GetStuckRuns(ctx, config.RescueTimeout, config.MaxRescueAttempts, 100)
	if err != nil {
		log.Error("failed to get stuck runs", "error", err)
		return
	}

	if len(runs) == 0 {
		return
	}

	log.Info("found stuck runs to process", "count", len(runs))

	rescued := 0
	finalized := 0
	for _, run := range runs {
		// Shutdown/cancellation of the client context aborts the round; the SQL
		// guards guarantee nothing half-rescued can be reactivated later.
		if err := ctx.Err(); err != nil {
			return
		}

		// Cap reached: stabilize the run in the failed terminal state and never
		// reset it again. The snapshot's RescueAttempts is authoritative for
		// this sequential leader-only round (only this rescuer increments it).
		// The state write is compare-and-swap protected at the SQL boundary
		// (guarded UPDATE + terminal-stickiness trigger), so a concurrent
		// cancel/completion wins and is never overwritten.
		if run.RescueAttempts >= config.MaxRescueAttempts {
			log.Warn("run exceeded max rescue attempts, marking as failed",
				"run_id", run.ID,
				"agent_id", run.AgentID,
				"rescue_attempts", run.RescueAttempts,
				"max_rescue_attempts", config.MaxRescueAttempts,
			)
			if err := store.UpdateRunState(ctx, run.ID, "failed", map[string]any{
				"error_type":    "rescue_failed",
				"error_message": "run exceeded maximum rescue attempts",
				"finalized_at":  time.Now(),
			}); err != nil {
				log.Error("failed to mark run as failed", "error", err, "run_id", run.ID)
				continue
			}
			r.client.broadcastRun(run.ID)
			finalized++
			continue
		}

		// Rescue the run: conditional reset to pending. The store operation is a
		// compare-and-swap (and the terminal-stickiness trigger is the backstop
		// for every driver): a run cancelled/finalized after GetStuckRuns was
		// fetched matches zero rows and is never re-activated.
		log.Info("rescuing stuck run",
			"run_id", run.ID,
			"agent_id", run.AgentID,
			"state", run.State,
			"rescue_attempts", run.RescueAttempts+1,
			"claimed_by", run.ClaimedByInstanceID,
		)

		if err := store.RescueRun(ctx, run.ID); err != nil {
			log.Error("failed to rescue run", "error", err, "run_id", run.ID)
			continue
		}
		rescued++
	}

	// Wake the workers once per round (the trigger channel is coalescing, so
	// signaling per run would add no value). Both mode workers are signaled
	// because a rescued run may be batch or streaming.
	if rescued > 0 {
		if r.client.runWorker != nil {
			r.client.runWorker.trigger()
		}
		if r.client.streamingWorker != nil {
			r.client.streamingWorker.trigger()
		}
	}

	if finalized > 0 {
		log.Info("rescue round complete", "rescued", rescued, "finalized_failed", finalized)
	}
}
