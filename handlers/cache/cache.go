package cache

import (
	"context"
	"log/slog"

	"github.com/honestbank/event-driver/event"
	"github.com/honestbank/event-driver/handlers"
	"github.com/honestbank/event-driver/handlers/options"
	"github.com/honestbank/event-driver/storage"
	"github.com/honestbank/event-driver/utils/keyguard"
)

// cache persists the input in a storage, and let user decide what to do in case of a cache hit.
//
// Idempotency is enforced per cache key: the lookup, the downstream call and
// the marker commit run inside a per-key critical section. The "processed"
// marker is only persisted after the downstream handler returns successfully,
// so a failed or timed-out downstream leaves no marker behind and a later
// retry can still be processed. Concurrent duplicate messages for the same key
// are serialized; the first one commits the marker and the others observe the
// cache hit and are resolved by the configured ConflictResolver.
type cache struct {
	cacheKeyExtractor KeyExtractor
	conflictResolver  ConflictResolver
	logger            *slog.Logger
	storage           storage.EventStore
	guard             *keyguard.Guard
}

func New(storage storage.EventStore, opts ...options.Option) *cache {
	cfg := options.DefaultOptions()
	for _, opt := range opts {
		opt(&cfg)
	}

	return &cache{
		cacheKeyExtractor: GetMessageKey(),
		conflictResolver:  SkipOnConflict(),
		logger: slog.New(slog.NewJSONHandler(cfg.GetLogWriter(), &slog.HandlerOptions{Level: cfg.GetLogLevel()})).
			With(slog.String("handler", "cache")),
		storage: storage,
		guard:   keyguard.New(),
	}
}

func (c *cache) WithKeyExtractor(keyExtractor KeyExtractor) *cache {
	c.cacheKeyExtractor = keyExtractor

	return c
}

func (c *cache) WithConflictResolver(conflictResolver ConflictResolver) *cache {
	c.conflictResolver = conflictResolver

	return c
}

func (c *cache) Process(ctx context.Context, in *event.Message, next handlers.CallNext) error {
	logger := c.logger.With(slog.String("key", in.GetKey()), slog.String("source", in.GetSource()))
	key, err := c.cacheKeyExtractor.Extract(in)
	if err != nil {
		logger.Error("failed to extract cache key", slog.Any("error", err))

		return err
	}
	logger = logger.With(slog.String("cache_key", key))

	source := in.GetSource()
	// The storage record is addressed by (key, source); the guard key must use
	// the same composite identity so that concurrent duplicates of one record
	// serialize while unrelated records stay parallel.
	guardKey := key + "\x00" + source

	c.guard.Lock(guardKey)
	defer c.guard.Unlock(guardKey)

	message, err := c.storage.LookUp(ctx, key, source)
	if err != nil {
		logger.Error("failed to look up message", slog.Any("error", err))

		return err
	}
	// cache hit
	if message != nil {
		logger.Info("cache hit")

		return c.conflictResolver.Resolve(ctx, message, next)
	}
	logger.Debug("cache not hit")

	// Run the downstream pipeline BEFORE committing the idempotency marker.
	// If the downstream fails (or the pipeline times out), no "processed"
	// record is left behind and the order can be retried successfully.
	if err := next.Call(ctx, in); err != nil {
		logger.Error("downstream processing failed; idempotency marker not committed", slog.Any("error", err))

		return err
	}

	// Commit the marker only after the business effect succeeded.
	err = c.storage.Persist(ctx, key, source, in.GetContent())
	if err != nil {
		logger.Error("failed to persist message", slog.Any("error", err))

		return err
	}
	logger.Debug("cache marker committed")

	return nil
}
