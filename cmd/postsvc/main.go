// Command postsvc is the Kitex RPC microservice owning post CRUD and
// character-frequency analysis. It speaks Thrift over TTHeader, uses
// Kitex's default Netpoll network layer, and (when RPC_MUX=true) a
// single multiplexed connection per caller instead of one conn per call.
//
// It additionally hosts:
//   - a loopback-only internal HTTP API (internal/internalapi) for the
//     capabilities that have no Kitex IDL method: idempotent bulk imports
//     and the reanalysis job lifecycle;
//   - an in-process reanalysis runner (internal/jobs) that drives queued
//     jobs through queued -> running -> succeeded/failed with durable
//     recovery across restarts.
package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"Post_Analyzer_Webserver/config"
	"Post_Analyzer_Webserver/internal/bootstrap"
	"Post_Analyzer_Webserver/internal/cache"
	"Post_Analyzer_Webserver/internal/importstore"
	"Post_Analyzer_Webserver/internal/internalapi"
	"Post_Analyzer_Webserver/internal/jobs"
	"Post_Analyzer_Webserver/internal/logger"
	"Post_Analyzer_Webserver/internal/messaging/kafka"
	"Post_Analyzer_Webserver/internal/messaging/rocketmq"
	"Post_Analyzer_Webserver/internal/metrics"
	"Post_Analyzer_Webserver/internal/ml/triton"
	"Post_Analyzer_Webserver/internal/service"
	"Post_Analyzer_Webserver/internal/storage"
	post "Post_Analyzer_Webserver/kitex_gen/post/postservice"

	"github.com/cloudwego/kitex/pkg/utils"
	"github.com/cloudwego/kitex/server"
)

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
		metricsPort = "9011"
	}
	metrics.Serve("postsvc", metricsPort)

	store, err := bootstrap.InitStorage(cfg)
	if err != nil {
		logger.Error("failed to initialize storage", "error", err)
		os.Exit(1)
	}
	defer func() { _ = store.Close() }()

	postCache := cache.NewCache(cfg)
	svc := service.NewPostService(store, postCache)

	// --- Idempotent bulk-import store + reanalysis job store ----------
	importStore, jobStore, err := buildStores(cfg, store)
	if err != nil {
		logger.Error("failed to initialize import/job stores", "error", err)
		os.Exit(1)
	}
	defer func() { _ = importStore.Close() }()
	defer func() { _ = jobStore.Close() }()
	svc.WithImportStore(importStore)

	jobSvc := jobs.NewService(jobStore)
	runner := jobs.NewRunner(jobStore, &analysisAdapter{svc: svc})
	runner.PollInterval = cfg.Internal.JobPollInterval
	runner.HeartbeatInterval = cfg.Internal.JobHeartbeatInterval
	runner.ArtificialDelay = cfg.Internal.JobArtificialDelay

	// Root context cancelled on SIGINT/SIGTERM so the runner and both
	// servers drain together.
	rootCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go runner.Run(rootCtx)

	// --- Loopback internal HTTP API -----------------------------------
	internalSrv := &http.Server{
		Addr:              cfg.Internal.Addr,
		Handler:           internalapi.NewServer(svc, jobSvc).Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		logger.Info("internal HTTP API listening (loopback)", "addr", cfg.Internal.Addr)
		if sErr := internalSrv.ListenAndServe(); sErr != nil && !errors.Is(sErr, http.ErrServerClosed) {
			logger.Error("internal api stopped with error", "error", sErr)
			stop()
		}
	}()

	events := &EventPublisher{}
	if cfg.Messaging.KafkaEnabled {
		events.kafka = kafka.NewProducer(cfg.Messaging.KafkaBrokers, kafka.PostEventsTopic)
		defer func() { _ = events.kafka.Close() }()
		logger.Info("kafka producer enabled", "brokers", cfg.Messaging.KafkaBrokers, "topic", kafka.PostEventsTopic)
	}
	if cfg.Messaging.RocketMQEnabled {
		rmqProducer, err := rocketmq.NewProducer(cfg.Messaging.RocketMQNsAddrs)
		if err != nil {
			logger.Error("failed to start rocketmq producer", "error", err)
			os.Exit(1)
		}
		events.rocketmq = rmqProducer
		defer func() { _ = events.rocketmq.Close() }()
		logger.Info("rocketmq producer enabled", "name_servers", cfg.Messaging.RocketMQNsAddrs, "topic", rocketmq.NotificationsTopic)
	}
	if cfg.ML.Enabled {
		events.triton = triton.NewClient(cfg.ML.TritonURL)
		logger.Info("triton sentiment enrichment enabled", "url", cfg.ML.TritonURL, "model", triton.ModelName)
	}

	handler := NewPostServiceImpl(svc, events)

	addr := utils.NewNetAddr("tcp", cfg.RPC.PostServiceAddr)

	opts := []server.Option{
		server.WithServiceAddr(addr),
	}
	if cfg.RPC.MuxTransport {
		opts = append(opts, server.WithMuxTransport())
	}

	logger.Info("starting postsvc RPC server",
		"addr", cfg.RPC.PostServiceAddr,
		"transport", "TTHeader",
		"mux", cfg.RPC.MuxTransport,
		"storage", cfg.Database.Type,
	)

	// Run Kitex in a goroutine so signal handling stays in this goroutine.
	svr := post.NewServer(handler, opts...)
	serveErr := make(chan error, 1)
	go func() { serveErr <- svr.Run() }()

	select {
	case <-rootCtx.Done():
		logger.Info("shutdown signal received, draining")
	case err := <-serveErr:
		if err != nil {
			logger.Error("postsvc server stopped with error", "error", err)
		}
	}

	// Give in-flight work a bounded, graceful drain. The runner's
	// context is already cancelled; any job it held stays "running" on
	// disk and is recovered by the next process's ClaimNext sweep.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.Server.ShutdownTimeout)
	defer cancel()
	_ = internalSrv.Shutdown(shutdownCtx)
	if err := svr.Stop(); err != nil {
		logger.Error("kitex server stop error", "error", err)
	}
	logger.Info("postsvc stopped gracefully")
}

// buildStores constructs the import and reanalysis stores matching the
// configured backend. The Postgres branch reuses the storage layer's
// connection pool; the file branch keeps all state under DataDir next to
// the posts JSON file.
func buildStores(cfg *config.Config, store storage.Storage) (importstore.Store, jobs.Store, error) {
	if cfg.Database.Type == "postgres" {
		pg, ok := store.(*storage.PostgresStorage)
		if !ok {
			return nil, nil, fmt.Errorf("postgres storage type assertion failed")
		}
		db := pg.DB()

		imp, err := importstore.NewPostgresStore(db)
		if err != nil {
			return nil, nil, err
		}
		jobStore, err := jobs.NewPostgresStore(db)
		if err != nil {
			return nil, nil, err
		}
		applyStaleThreshold(jobStore, cfg.Internal.JobStaleThreshold)
		return imp, jobStore, nil
	}

	if err := os.MkdirAll(cfg.Internal.DataDir, 0755); err != nil {
		return nil, nil, fmt.Errorf("create data dir: %w", err)
	}
	imp, err := importstore.NewFileStore(cfg.Database.FilePath)
	if err != nil {
		return nil, nil, err
	}
	jobStore, err := jobs.NewFileStore(cfg.Internal.DataDir)
	if err != nil {
		return nil, nil, err
	}
	applyStaleThreshold(jobStore, cfg.Internal.JobStaleThreshold)
	return imp, jobStore, nil
}

// thresholdSetter is implemented by both durable job stores so the
// configured JOB_STALE_THRESHOLD reaches the recovery sweep without the
// wiring layer depending on concrete store types.
type thresholdSetter interface {
	SetStaleThreshold(time.Duration)
}

func applyStaleThreshold(store jobs.Store, d time.Duration) {
	if d <= 0 {
		return
	}
	if ts, ok := store.(thresholdSetter); ok {
		ts.SetStaleThreshold(d)
	}
}
