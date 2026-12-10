package database

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"time"

	"github.com/sandesh-engineering/gatekeeper.git/internal/config"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func NewPostgres(cfg config.DatabaseConfig, log *slog.Logger, env string) (*gorm.DB, error) {
	dsn := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(cfg.User, cfg.Password),
		Host:   net.JoinHostPort(cfg.Host, fmt.Sprintf("%d", cfg.Port)),
		Path:   cfg.Name,
	}

	query := url.Values{}
	query.Set("sslmode", cfg.SSLMode)
	dsn.RawQuery = query.Encode()

	db, err := gorm.Open(postgres.Open(dsn.String()), &gorm.Config{
		Logger: newGormLogger(log, env),
	})
	if err != nil {
		return nil, fmt.Errorf("open postgres connection: %w", err)
	}

	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("get underlying sql database: %w", err)
	}

	sqlDB.SetMaxOpenConns(cfg.MaxOpenConns)
	sqlDB.SetMaxIdleConns(cfg.MaxIdleConns)
	sqlDB.SetConnMaxLifetime(cfg.ConnMaxLifetime)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := sqlDB.PingContext(ctx); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}

	return db, nil
}

/* Routes GORM logs through the app's slog logger instead of GORM's default colored stdout writer */
func newGormLogger(log *slog.Logger, env string) gormlogger.Interface {
	/* Log every query in development, only slow queries and errors elsewhere */
	level := gormlogger.Warn
	if env == "development" {
		level = gormlogger.Info
	}

	return formattedLogger{gormlogger.NewSlogLogger(log.With("component", "gorm"), gormlogger.Config{
		LogLevel:                  level,
		SlowThreshold:             200 * time.Millisecond,
		IgnoreRecordNotFoundError: true,
		/* Log SQL with placeholders so query values (credentials, tenant data) never reach the logs */
		ParameterizedQueries: true,
	})}
}

/*
GORM's slog adapter passes printf-style messages through unformatted ("... %v") and
attaches the raw args, which the JSON handler can't always encode. This wrapper formats
Info/Warn/Error messages first; SQL tracing is left to the adapter.
*/
type formattedLogger struct {
	gormlogger.Interface
}

func (l formattedLogger) LogMode(level gormlogger.LogLevel) gormlogger.Interface {
	return formattedLogger{l.Interface.LogMode(level)}
}

func (l formattedLogger) Info(ctx context.Context, msg string, data ...any) {
	l.Interface.Info(ctx, fmt.Sprintf(msg, data...))
}

func (l formattedLogger) Warn(ctx context.Context, msg string, data ...any) {
	l.Interface.Warn(ctx, fmt.Sprintf(msg, data...))
}

func (l formattedLogger) Error(ctx context.Context, msg string, data ...any) {
	l.Interface.Error(ctx, fmt.Sprintf(msg, data...))
}
