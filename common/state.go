package common

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

type StateConfiguration struct {
	Database *DatabaseConfiguration
	Redis    *RedisConfiguration
	DataPath string
}

func NewStateConfiguration() *StateConfiguration {
	return &StateConfiguration{
		Database: &DatabaseConfiguration{},
		Redis:    &RedisConfiguration{},
		DataPath: ".data",
	}
}

type State struct {
	Database     *gorm.DB
	Redis        *redis.Client
	RedisContext *context.Context
	Storage      Storage
}

func NewState(config *StateConfiguration) (*State, error) {
	db, err := CreateDatabaseSession(config.Database)
	if err != nil {
		return nil, err
	}

	// Make sure the submission schema exists even when the deployment has not
	// run external migrations. The migration is additive and idempotent.
	if err := MigrateSubmissionSchema(db); err != nil {
		return nil, err
	}

	storage := NewFileStorage(config.DataPath)

	if fileStorage, ok := storage.(*FileStorage); ok {
		if err := fileStorage.EnsureBaseDir(); err != nil {
			return nil, err
		}
	}

	if err := storage.EnsureDefaultAvatar(); err != nil {
		return nil, err
	}

	ctx := context.Background()

	// Redis backs the leaderboard paths. The beatmap submission flow itself
	// only needs Postgres and the file store, so a missing Redis must not stop
	// the HTTP service from starting.
	rdb, redisErr := CreateRedisSession(ctx, config.Redis)
	if redisErr != nil {
		CreateLogger("state", WARNING).Warningf(
			"Redis unavailable (%s); leaderboard features will be disabled",
			redisErr,
		)
		rdb = nil
	}

	return &State{
		Database:     db,
		Storage:      storage,
		Redis:        rdb,
		RedisContext: &ctx,
	}, nil
}

// RedisAvailable reports whether the Redis client is connected.
func (state *State) RedisAvailable() bool {
	return state.Redis != nil
}

// redisPingTimeout is the bounded handshake used at startup so a filtered
// localhost port cannot stall process boot.
const redisPingTimeout = 2 * time.Second
