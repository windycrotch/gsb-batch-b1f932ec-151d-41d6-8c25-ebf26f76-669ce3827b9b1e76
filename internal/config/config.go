package config

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/joho/godotenv"
)

type Config struct {
	App      AppConfig      `validate:"required"`
	Database DatabaseConfig `validate:"required"`
	Redis    RedisConfig    `validate:"required"`
	Permits  PermitsConfig  `validate:"required"`
}

type PermitsConfig struct {
	/* How often the lease reaper sweeps expired permits; 0/absent uses the built-in default */
	ReaperInterval time.Duration `validate:"gte=0"`
}

type AppConfig struct {
	Env  string `validate:"required,oneof=development test production"`
	Port int    `validate:"required,min=1,max=65535"`
}

type DatabaseConfig struct {
	Host            string        `validate:"required"`
	Port            int           `validate:"required,min=1,max=65535"`
	User            string        `validate:"required"`
	Password        string        `validate:"required"`
	Name            string        `validate:"required"`
	SSLMode         string        `validate:"required,oneof=disable allow prefer require verify-ca verify-full"`
	MaxOpenConns    int           `validate:"required,gt=0"`
	MaxIdleConns    int           `validate:"gte=0,ltefield=MaxOpenConns"`
	ConnMaxLifetime time.Duration `validate:"gt=0"`
}

type RedisConfig struct {
	Host     string `validate:"required"`
	Port     int    `validate:"required,min=1,max=65535"`
	Password string
	DB       int `validate:"gte=0"`
}

// Load reads environment variables and constructs the application
// configuration.
//
// It loads values from a local .env file when available. Environment
// variables supplied by the operating system are also supported.
//
// Load returns an error if a required variable is missing, a value
// cannot be parsed or configuration validation fails.
//
// Example:
//
//	cfg, err := config.Load()
//	if err != nil {
//	    log.Fatal(err)
//	}
//
//	fmt.Println(cfg.App.Port)
func Load() (*Config, error) {
	if err := godotenv.Load(); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("load .env: %w", err)
	}

	cfg := &Config{}

	var err error

	cfg.App.Env = getString("APP_ENV", "development")

	cfg.App.Port, err = getInt("APP_PORT", "8080")
	if err != nil {
		return nil, err
	}

	cfg.Database.Host = os.Getenv("DB_HOST")

	cfg.Database.Port, err = getInt("DB_PORT", "5432")
	if err != nil {
		return nil, err
	}

	cfg.Database.User = os.Getenv("DB_USER")
	cfg.Database.Password = os.Getenv("DB_PASSWORD")
	cfg.Database.Name = os.Getenv("DB_NAME")
	cfg.Database.SSLMode = getString("DB_SSLMODE", "disable")

	cfg.Database.MaxOpenConns, err = getInt("DB_MAX_OPEN_CONNS", "25")
	if err != nil {
		return nil, err
	}

	cfg.Database.MaxIdleConns, err = getInt("DB_MAX_IDLE_CONNS", "10")
	if err != nil {
		return nil, err
	}

	cfg.Database.ConnMaxLifetime, err = getDuration(
		"DB_CONN_MAX_LIFETIME",
		"5m",
	)
	if err != nil {
		return nil, err
	}

	cfg.Redis.Host = os.Getenv("REDIS_HOST")

	cfg.Redis.Port, err = getInt("REDIS_PORT", "6379")
	if err != nil {
		return nil, err
	}

	cfg.Redis.Password = os.Getenv("REDIS_PASSWORD")

	cfg.Redis.DB, err = getInt("REDIS_DB", "0")
	if err != nil {
		return nil, err
	}

	/* Optional; zero means the permits package falls back to its default sweep interval */
	cfg.Permits.ReaperInterval, err = getDuration("PERMIT_REAPER_INTERVAL", "0s")
	if err != nil {
		return nil, err
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	return cfg, nil
}

func getString(key, fallback string) string {
	value, exists := os.LookupEnv(key)
	if !exists {
		return fallback
	}

	return value
}

func getInt(key, fallback string) (int, error) {
	value := getString(key, fallback)

	parsed, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("%s must be a valid integer: %w", key, err)
	}

	return parsed, nil
}

func getDuration(key, fallback string) (time.Duration, error) {
	value := getString(key, fallback)

	parsed, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf(
			"%s must be a valid duration: %w",
			key,
			err,
		)
	}

	return parsed, nil
}
