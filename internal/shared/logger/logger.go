package logger

import (
	"log/slog"
	"os"
	"strings"
)

/* Version is set at build time: go build -ldflags "-X github.com/sandesh-engineering/gatekeeper.git/internal/shared/logger.Version=$(git rev-parse --short HEAD)" */
var Version = "dev"

/*
NewAppLogger returns a JSON logger. Every line carries service, env, version and instance,
so events from several Gatekeeper instances/deploys can be told apart and filtered.
*/
func NewAppLogger(app_env string) *slog.Logger {
	opts := &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}

	switch strings.ToLower(app_env) {
	case "development", "qa":
		opts.Level = slog.LevelDebug
	case "production":
		opts.Level = slog.LevelInfo
	}

	instance, err := os.Hostname()
	if err != nil {
		instance = "unknown"
	}

	return slog.New(slog.NewJSONHandler(os.Stdout, opts)).With(
		"service", "gatekeeper",
		"env", app_env,
		"version", Version,
		"instance", instance,
	)
}
