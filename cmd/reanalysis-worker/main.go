// Command reanalysis-worker runs queued reanalysis jobs against the
// durable job store owned by postsvc (internal/jobs).
//
// It replaces the previous RabbitMQ-competing-consumer design: the job
// store itself now provides durability, exactly-once submission (unique
// request id), and cross-worker mutual exclusion (SELECT ... FOR UPDATE
// SKIP LOCKED on Postgres; an advisory file lock on file storage). Any
// number of worker processes can therefore run concurrently without
// double-executing a job.
//
// A worker that is killed mid-job writes no terminal state; the job
// remains "running" with a stale heartbeat and is requeued by the next
// ClaimNext recovery sweep (StaleRunningThreshold), then picked up by
// this or another process after restart.
package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"Post_Analyzer_Webserver/config"
	"Post_Analyzer_Webserver/internal/jobs"
	"Post_Analyzer_Webserver/internal/logger"
	"Post_Analyzer_Webserver/internal/metrics"
	"Post_Analyzer_Webserver/internal/models"
	"Post_Analyzer_Webserver/internal/rpcclient"

	_ "github.com/lib/pq"
)

// rpcAnalysisRunner adapts the postsvc RPC client to the
// jobs.AnalysisRunner interface. The worker talks to postsvc over RPC
// exactly like the old design, rather than opening the database to read
// posts itself.
type rpcAnalysisRunner struct {
	client rpcclient.PostClient
}

func (r *rpcAnalysisRunner) RunAnalysis(ctx context.Context) (*models.AnalyticsResult, error) {
	return r.client.AnalyzeCharacterFrequency(ctx)
}

func main() {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to load configuration: %v\n", err)
		os.Exit(1)
	}
	if err := logger.Init(&cfg.Logging); err != nil {
		fmt.Fprintf(os.Stderr, "failed to initialize logger: %v\n", err)
		os.Exit(1)
	}

	metricsPort := os.Getenv("METRICS_PORT")
	if metricsPort == "" {
		metricsPort = "9102"
	}
	metrics.Serve("reanalysis-worker", metricsPort)

	postClient, err := rpcclient.NewPostClient(cfg.RPC.PostServiceAddr, cfg.RPC.MuxTransport)
	if err != nil {
		logger.Error("failed to create postsvc RPC client", "error", err)
		os.Exit(1)
	}

	jobStore, db, err := openJobStore(cfg)
	if err != nil {
		logger.Error("failed to open job store", "error", err)
		os.Exit(1)
	}
	defer func() { _ = jobStore.Close() }()
	if db != nil {
		defer func() { _ = db.Close() }()
	}

	runner := jobs.NewRunner(jobStore, &rpcAnalysisRunner{client: postClient})
	runner.PollInterval = cfg.Internal.JobPollInterval
	runner.HeartbeatInterval = cfg.Internal.JobHeartbeatInterval
	runner.ArtificialDelay = cfg.Internal.JobArtificialDelay

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	logger.Info("reanalysis-worker starting",
		"storage", cfg.Database.Type,
		"poll_interval", cfg.Internal.JobPollInterval,
		"stale_threshold", jobs.StaleRunningThreshold,
	)
	runner.Run(ctx)
	logger.Info("reanalysis-worker stopped gracefully")
}

// openJobStore builds a store matching the configured backend. On file
// storage the worker shares the same data directory as postsvc; the
// cross-process file lock keeps both safe. The returned *sql.DB is nil
// for the file backend and non-nil for Postgres so main can close it.
func openJobStore(cfg *config.Config) (jobs.Store, *sql.DB, error) {
	if cfg.Database.Type == "postgres" {
		dsn := fmt.Sprintf(
			"host=%s port=%s user=%s password=%s dbname=%s sslmode=%s",
			cfg.Database.Host, cfg.Database.Port, cfg.Database.User,
			cfg.Database.Password, cfg.Database.DBName, cfg.Database.SSLMode,
		)
		db, err := sql.Open("postgres", dsn)
		if err != nil {
			return nil, nil, fmt.Errorf("open postgres: %w", err)
		}
		db.SetMaxOpenConns(cfg.Database.MaxConns)
		if err := db.Ping(); err != nil {
			_ = db.Close()
			return nil, nil, fmt.Errorf("ping postgres: %w", err)
		}
		store, err := jobs.NewPostgresStore(db)
		if err != nil {
			_ = db.Close()
			return nil, nil, err
		}
		if cfg.Internal.JobStaleThreshold > 0 {
			store.SetStaleThreshold(cfg.Internal.JobStaleThreshold)
		}
		return store, db, nil
	}

	store, err := jobs.NewFileStore(cfg.Internal.DataDir)
	if err != nil {
		return nil, nil, err
	}
	if cfg.Internal.JobStaleThreshold > 0 {
		store.SetStaleThreshold(cfg.Internal.JobStaleThreshold)
	}
	return store, nil, nil
}
