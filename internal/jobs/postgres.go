package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"Post_Analyzer_Webserver/internal/models"

	"github.com/lib/pq"
)

// PostgresStore implements Store in PostgreSQL.
//
// State-machine legality is enforced twice: in Go (AssertTransition) and
// in the SQL itself — every mutating statement carries a
// `WHERE status IN (...)` predicate expressing the legal predecessor
// states and reports RowsAffected, so a transition out of a terminal
// state affects zero rows and becomes ErrConflict rather than silently
// overwriting a finished job.
type PostgresStore struct {
	db             *sql.DB
	staleThreshold time.Duration
}

// SetStaleThreshold overrides the recovery threshold. Must be called
// before the store is used by a runner.
func (s *PostgresStore) SetStaleThreshold(d time.Duration) { s.staleThreshold = d }

func (s *PostgresStore) thresholdSeconds() int {
	if s.staleThreshold > 0 {
		return int(s.staleThreshold.Seconds())
	}
	return int(StaleRunningThreshold.Seconds())
}

// NewPostgresStore ensures the jobs schema exists and returns the store.
func NewPostgresStore(db *sql.DB) (*PostgresStore, error) {
	s := &PostgresStore{db: db}
	if err := s.initSchema(); err != nil {
		return nil, fmt.Errorf("init jobs schema: %w", err)
	}
	return s, nil
}

func (s *PostgresStore) initSchema() error {
	_, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS reanalysis_jobs (
			job_id        VARCHAR(64) PRIMARY KEY,
			request_id    VARCHAR(128) NOT NULL UNIQUE,
			requested_by  VARCHAR(128) NOT NULL DEFAULT '',
			status        VARCHAR(16) NOT NULL,
			attempt       INTEGER NOT NULL DEFAULT 0,
			result        JSONB,
			error_reason  TEXT NOT NULL DEFAULT '',
			enqueued_at   TIMESTAMPTZ NOT NULL,
			running_at    TIMESTAMPTZ,
			finished_at   TIMESTAMPTZ,
			updated_at    TIMESTAMPTZ NOT NULL
		);
		CREATE INDEX IF NOT EXISTS idx_reanalysis_jobs_status_enqueued
			ON reanalysis_jobs(status, enqueued_at);
	`)
	return err
}

const jobColumns = `job_id, request_id, requested_by, status, attempt, result,
	error_reason, enqueued_at, running_at, finished_at, updated_at`

func scanJob(scanner interface{ Scan(...interface{}) error }) (*models.ReanalysisJob, error) {
	var (
		j                                        models.ReanalysisJob
		resultRaw                                []byte
		runningAt, finishedAt                    sql.NullTime
	)
	if err := scanner.Scan(
		&j.JobID, &j.RequestID, &j.RequestedBy, &j.Status, &j.Attempt, &resultRaw,
		&j.Error, &j.EnqueuedAt, &runningAt, &finishedAt, &j.UpdatedAt,
	); err != nil {
		return nil, err
	}
	if len(resultRaw) > 0 {
		j.Result = &models.AnalyticsResult{}
		if err := json.Unmarshal(resultRaw, j.Result); err != nil {
			return nil, fmt.Errorf("decode job result: %w", err)
		}
	}
	if runningAt.Valid {
		j.RunningAt = runningAt.Time
	}
	if finishedAt.Valid {
		j.FinishedAt = finishedAt.Time
	}
	return &j, nil
}

func (s *PostgresStore) CreateIfAbsent(ctx context.Context, job *models.ReanalysisJob) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO reanalysis_jobs
			(job_id, request_id, requested_by, status, attempt, enqueued_at, updated_at)
		VALUES ($1, $2, $3, $4, 0, $5, $5)`,
		job.JobID, job.RequestID, job.RequestedBy, models.JobStatusQueued, job.EnqueuedAt,
	)
	if err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" {
			return ErrDuplicate
		}
		return err
	}
	return nil
}

func (s *PostgresStore) Get(ctx context.Context, jobID string) (*models.ReanalysisJob, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+jobColumns+` FROM reanalysis_jobs WHERE job_id = $1`, jobID)
	job, err := scanJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return job, err
}

func (s *PostgresStore) GetByRequestID(ctx context.Context, requestID string) (*models.ReanalysisJob, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+jobColumns+` FROM reanalysis_jobs WHERE request_id = $1`, requestID)
	job, err := scanJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return job, err
}

// ClaimNext runs the recovery sweep and the claim in one transaction and
// uses SELECT ... FOR UPDATE SKIP LOCKED so multiple worker processes can
// poll concurrently without ever claiming the same job.
func (s *PostgresStore) ClaimNext(ctx context.Context) (*models.ReanalysisJob, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	// Recovery sweep: requeue stale running jobs. Only queued is a legal
	// predecessor edge from running, and terminal states are excluded by
	// the status predicate.
	if _, err := tx.ExecContext(ctx, `
		UPDATE reanalysis_jobs
		SET status = $1, running_at = NULL, updated_at = NOW()
		WHERE status = $2 AND updated_at < NOW() - $3 * INTERVAL '1 second'`,
		models.JobStatusQueued, models.JobStatusRunning,
		s.thresholdSeconds(),
	); err != nil {
		return nil, err
	}

	row := tx.QueryRowContext(ctx, `
		UPDATE reanalysis_jobs
		SET status = $1, attempt = attempt + 1, running_at = NOW(), updated_at = NOW()
		WHERE job_id = (
			SELECT job_id FROM reanalysis_jobs
			WHERE status = $2
			ORDER BY enqueued_at
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		)
		RETURNING `+jobColumns,
		models.JobStatusRunning, models.JobStatusQueued,
	)
	job, err := scanJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		if cErr := tx.Commit(); cErr != nil {
			return nil, cErr
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return job, nil
}

func (s *PostgresStore) Succeed(ctx context.Context, jobID string, result *models.AnalyticsResult) error {
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE reanalysis_jobs
		SET status = $1, result = $2, error_reason = '', finished_at = NOW(), updated_at = NOW()
		WHERE job_id = $3 AND status = $4`,
		models.JobStatusSucceeded, string(raw), jobID, models.JobStatusRunning,
	)
	if err != nil {
		return err
	}
	return requireOneRow(res)
}

func (s *PostgresStore) Fail(ctx context.Context, jobID, reason string) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE reanalysis_jobs
		SET status = $1, error_reason = $2, finished_at = NOW(), updated_at = NOW()
		WHERE job_id = $3 AND status = $4`,
		models.JobStatusFailed, reason, jobID, models.JobStatusRunning,
	)
	if err != nil {
		return err
	}
	return requireOneRow(res)
}

func (s *PostgresStore) Heartbeat(ctx context.Context, jobID string) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE reanalysis_jobs SET updated_at = NOW()
		WHERE job_id = $1 AND status = $2`,
		jobID, models.JobStatusRunning,
	)
	if err != nil {
		return err
	}
	// Zero rows just means the job already finished — not an error.
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	return nil
}

func (s *PostgresStore) List(ctx context.Context, limit int) ([]models.ReanalysisJob, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+jobColumns+` FROM reanalysis_jobs ORDER BY enqueued_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []models.ReanalysisJob
	for rows.Next() {
		job, sErr := scanJob(rows)
		if sErr != nil {
			return nil, sErr
		}
		out = append(out, *job)
	}
	return out, rows.Err()
}

func (s *PostgresStore) Close() error { return nil }

func requireOneRow(res sql.Result) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrConflict
	}
	return nil
}
