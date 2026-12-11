package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	_ "net/http/pprof"
	"os"
	"time"

	"github.com/sandesh-engineering/gatekeeper.git/internal/config"
	"github.com/sandesh-engineering/gatekeeper.git/internal/database"
	"github.com/sandesh-engineering/gatekeeper.git/internal/modules/health"
	"github.com/sandesh-engineering/gatekeeper.git/internal/server"
	"github.com/sandesh-engineering/gatekeeper.git/internal/shared/bootstrap"
	"github.com/sandesh-engineering/gatekeeper.git/internal/shared/logger"
	"github.com/sandesh-engineering/gatekeeper.git/internal/shared/shutdown"
)

const shutdownTimeout = 10 * time.Second

// @title Gatekeeper API
// @version 1.0
// @description Internal distributed admission control service.
// @BasePath /api/v1
func main() {
	go http.ListenAndServe("localhost:6060", nil)

	/* Initialize the config validation*/
	cfg, err := config.Load()
	if err != nil {
		slog.Error("Error loading env configuration!", "error", err)
		os.Exit(1)
	}

	/* Instantiate the logger */
	log := logger.NewAppLogger(cfg.App.Env)

	log.Info("Starting gatekeeper",
		"port", cfg.App.Port,
		"environment", cfg.App.Env,
	)

	/* Database connection */
	db, err := database.NewPostgres(cfg.Database, log, cfg.App.Env)
	if err != nil {
		log.Error("Database connection failed", "error", err)
		os.Exit(1)
	}

	sqlDB, err := db.DB()
	if err != nil {
		log.Error("Failed to get underlying sql database", "error", err)
		os.Exit(1)
	}

	log.Info("Connected to postgres",
		"host", cfg.Database.Host,
		"database", cfg.Database.Name,
	)

	/* Redis connection: shared permit state */
	redisClient, err := database.NewRedis(cfg.Redis)
	if err != nil {
		log.Error("Redis connection failed", "error", err)
		os.Exit(1)
	}

	log.Info("Connected to redis",
		"host", cfg.Redis.Host,
		"db", cfg.Redis.DB,
	)

	/* Router initialization */
	handlers := bootstrap.NewHandlers(log, db, redisClient, cfg.Permits.ReaperInterval)
	router := server.NewAppRouter(log, cfg.App.Env, handlers, health.Checks{
		"postgres": sqlDB.PingContext,
		"redis":    func(ctx context.Context) error { return redisClient.Ping(ctx).Err() },
	})

	/*
		The reaper owns lease recovery. Its context is cancelled by the first shutdown hook,
		before Redis is closed, so no sweep keeps running against a closing client.
	*/
	reaperCtx, stopReaper := context.WithCancel(context.Background())
	go handlers.Reaper.Start(reaperCtx)

	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.App.Port),
		Handler:           router,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	/* Blocks until a shutdown signal, then drains HTTP and closes resources in order */
	err = shutdown.Serve(log, srv, shutdownTimeout,
		shutdown.Hook{
			/* First: stop reclaiming while in-flight requests drain and release their waiter slots */
			Name:  "lease-reaper",
			Close: func(context.Context) error { stopReaper(); return nil },
		},
		shutdown.Hook{
			Name:  "postgres",
			Close: func(context.Context) error { return sqlDB.Close() },
		},
		shutdown.Hook{
			Name:  "redis",
			Close: func(context.Context) error { return redisClient.Close() },
		},
	)
	if err != nil {
		log.Error("Gatekeeper stopped with errors", "error", err)
		os.Exit(1)
	}

	log.Info("Gatekeeper stopped")
}
