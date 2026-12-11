package jobs

import (
	"context"
	"errors"
	"time"

	"Post_Analyzer_Webserver/internal/logger"
	"Post_Analyzer_Webserver/internal/metrics"
	"Post_Analyzer_Webserver/internal/models"
)

// AnalysisRunner is the actual unit of work a reanalysis job performs.
// In production it is backed by PostService.AnalyzeCharacterFrequency;
// tests substitute a fake, and the worker can inject artificial delay.
type AnalysisRunner interface {
	RunAnalysis(ctx context.Context) (*models.AnalyticsResult, error)
}

// Service coordinates job submissions against the durable Store. It
// contains no execution logic — Runner (see runner.go) does the work.
type Service struct {
	store Store
}

// NewService wires a submission service over a job store.
func NewService(store Store) *Service {
	return &Service{store: store}
}

// Store exposes the underlying store for status queries and the runner.
func (s *Service) Store() Store { return s.store }

// Submit enqueues a reanalysis job idempotently.
//
// requestID is the caller's idempotency key (empty -> one is minted).
// Concurrent and repeated submissions with the same requestID resolve to
// exactly one job: the unique constraint in the store rejects the second
// insert, and this method returns the existing job instead of an error.
func (s *Service) Submit(ctx context.Context, requestID, requestedBy string) (*models.ReanalysisJob, bool, error) {
	if requestID == "" {
		requestID = NewRequestID()
	}
	job := &models.ReanalysisJob{
		JobID:       DeriveJobID(requestID),
		RequestID:   requestID,
		RequestedBy: requestedBy,
		Status:      models.JobStatusQueued,
		EnqueuedAt:  time.Now().UTC(),
		UpdatedAt:   time.Now().UTC(),
	}

	err := s.store.CreateIfAbsent(ctx, job)
	if err == nil {
		return job, false, nil
	}
	if !errors.Is(err, ErrDuplicate) {
		return nil, false, err
	}

	// Idempotent replay: return the previously created job unchanged.
	existing, gErr := s.store.GetByRequestID(ctx, requestID)
	if gErr != nil {
		return nil, false, gErr
	}
	return existing, true, nil
}

// GetStatus returns one job by its public id.
func (s *Service) GetStatus(ctx context.Context, jobID string) (*models.ReanalysisJob, error) {
	return s.store.Get(ctx, jobID)
}

// ListRecent returns recent jobs for the operations view.
func (s *Service) ListRecent(ctx context.Context, limit int) ([]models.ReanalysisJob, error) {
	return s.store.List(ctx, limit)
}

// Runner executes queued jobs in a background loop. It is intentionally
// in-process: the store (not a message broker) owns durability and
// deduplication, so a poll loop over the durable queue is enough and
// keeps the whole system runnable without external middleware.
type Runner struct {
	store    Store
	analysis AnalysisRunner
	// PollInterval is how long an idle worker waits between claims.
	PollInterval time.Duration
	// HeartbeatInterval refreshes a running job's liveness while it works.
	HeartbeatInterval time.Duration
	// ArtificialDelay, when > 0, is slept inside each job in small
	// increments. It exists so acceptance tests can demonstrate the
	// stop/restart recovery deterministically; production config leaves
	// it zero.
	ArtificialDelay time.Duration
}

// NewRunner constructs a worker over the given store.
func NewRunner(store Store, analysis AnalysisRunner) *Runner {
	return &Runner{
		store:             store,
		analysis:          analysis,
		PollInterval:      500 * time.Millisecond,
		HeartbeatInterval: 10 * time.Second,
	}
}

// Run loops until ctx is cancelled. It claims one job at a time — the
// store's ClaimNext already handles competing workers and recovery — so
// no two runners ever execute the same job concurrently.
func (r *Runner) Run(ctx context.Context) {
	logger.Info("reanalysis runner started",
		"poll_interval", r.PollInterval, "stale_threshold", StaleRunningThreshold)

	for {
		select {
		case <-ctx.Done():
			logger.Info("reanalysis runner stopping: context cancelled")
			return
		default:
		}

		job, err := r.store.ClaimNext(ctx)
		if err != nil {
			logger.ErrorContext(ctx, "reanalysis: claim failed", "error", err)
			if !sleep(ctx, r.PollInterval) {
				return
			}
			continue
		}
		if job == nil {
			if !sleep(ctx, r.PollInterval) {
				return
			}
			continue
		}
		// Attempt == 1 is the first queued->running edge; higher means
		// the recovery sweep requeued it (running->queued->running).
		if job.Attempt > 1 {
			metrics.RecordJobTransition(models.JobStatusRunning, models.JobStatusQueued)
		}
		metrics.RecordJobTransition(models.JobStatusQueued, models.JobStatusRunning)

		r.execute(ctx, job)
	}
}

// execute runs one claimed job and records its terminal state. A
// cancelled context (process shutdown) is *not* a failure: the job is
// left in running with a stale heartbeat so the next process's recovery
// sweep requeues it.
func (r *Runner) execute(ctx context.Context, job *models.ReanalysisJob) {
	logger.Info("reanalysis job running", "job_id", job.JobID, "attempt", job.Attempt)

	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Heartbeat while the analysis runs.
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		if r.HeartbeatInterval <= 0 {
			return
		}
		ticker := time.NewTicker(r.HeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-workCtx.Done():
				return
			case <-ticker.C:
				if err := r.store.Heartbeat(ctx, job.JobID); err != nil {
					logger.Warn("reanalysis heartbeat failed", "job_id", job.JobID, "error", err)
				}
			}
		}
	}()

	// Optional test knob: interruptible sleep so SIGTERM lands mid-job.
	if r.ArtificialDelay > 0 {
		if !sleep(workCtx, r.ArtificialDelay) {
			cancel()
			<-hbDone
			logger.Info("reanalysis job interrupted before completion; will be recovered",
				"job_id", job.JobID)
			return
		}
	}

	result, err := r.analysis.RunAnalysis(workCtx)
	cancel()
	<-hbDone

	// Shutdown arrived while the work was in flight. Leave the job for
	// recovery rather than writing a misleading terminal failure.
	if ctx.Err() != nil {
		logger.Info("reanalysis job not finalized due to shutdown; will be recovered",
			"job_id", job.JobID)
		return
	}

	if err != nil {
		reason := err.Error()
		if fErr := r.store.Fail(ctx, job.JobID, reason); fErr != nil {
			logger.Error("reanalysis: failed to persist job failure",
				"job_id", job.JobID, "error", fErr, "cause", reason)
			return
		}
		metrics.RecordJobTransition(models.JobStatusRunning, models.JobStatusFailed)
		metrics.RecordReanalysisJobProcessed("error")
		logger.Error("reanalysis job failed", "job_id", job.JobID, "error", reason)
		return
	}

	if err := r.store.Succeed(ctx, job.JobID, result); err != nil {
		logger.Error("reanalysis: failed to persist job success", "job_id", job.JobID, "error", err)
		return
	}
	metrics.RecordJobTransition(models.JobStatusRunning, models.JobStatusSucceeded)
	metrics.RecordReanalysisJobProcessed("success")
	logger.Info("reanalysis job succeeded",
		"job_id", job.JobID, "total_posts", result.TotalPosts)
}

// sleep waits for d but returns early with false when ctx is cancelled.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
