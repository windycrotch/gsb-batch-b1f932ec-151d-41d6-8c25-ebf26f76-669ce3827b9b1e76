package joiner

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/honestbank/event-driver/event"
	"github.com/honestbank/event-driver/handlers"
	"github.com/honestbank/event-driver/handlers/options"
	"github.com/honestbank/event-driver/storage"
	"github.com/honestbank/event-driver/utils/keyguard"
)

// joiner implements handlers.Handler that joins the events with the same key
// when the sources match the criteria given by Condition.
// The output is of JSON format `{"source1":"content1","source2":"content2",...}`.
//
// The join decision and the downstream dispatch for a key are serialized by a
// per-key guard, and a key is marked completed only after the downstream call
// succeeds. Consequently concurrent or duplicate source events for the same
// order can never produce more than one successful joined dispatch, while a
// failed or timed-out dispatch leaves no completed state and a later event can
// complete the order normally.
type joiner struct {
	condition Condition
	storage   storage.EventStore
	logger    *slog.Logger
	guard     *keyguard.Guard
}

func New(condition Condition, storage storage.EventStore, opts ...options.Option) *joiner {
	cfg := options.DefaultOptions()
	for _, opt := range opts {
		opt(&cfg)
	}

	return &joiner{
		condition: condition,
		storage:   storage,
		logger: slog.New(slog.NewJSONHandler(cfg.GetLogWriter(), &slog.HandlerOptions{Level: cfg.GetLogLevel()})).
			With(slog.String("handler", "joiner")),
		guard: keyguard.New(),
	}
}

func (j *joiner) Process(ctx context.Context, in *event.Message, next handlers.CallNext) error {
	logger := j.logger.With(slog.String("key", in.GetKey()), slog.String("source", in.GetSource()))
	key := in.GetKey()

	// persist input message by key & source. Persisting by (key, source) is
	// idempotent for duplicate deliveries and is done before taking the join
	// guard so the source is durably (in-store) recorded even if the join
	// critical section is still occupied by another delivery.
	err := j.storage.Persist(ctx, key, in.GetSource(), in.GetContent())
	if err != nil {
		logger.Error("failed to persist message", slog.Any("error", err))

		return err
	}

	// Serialize the evaluate -> join -> dispatch sequence per order key so
	// that concurrent duplicate/out-of-order deliveries cannot both decide
	// that the sources are complete and both dispatch a joined message.
	j.guard.Lock(key)
	defer j.guard.Unlock(key)

	// A previous delivery for this key already joined and dispatched
	// successfully: duplicates (or late re-deliveries) must not trigger a
	// second business effect.
	if j.guard.IsDone(key) {
		logger.Debug("order already joined and processed; skipping duplicate event")

		return nil
	}

	// validate sources
	messages, err := j.storage.LookUpByKey(ctx, key)
	if err != nil {
		logger.Error("failed to look up by key", slog.Any("error", err))

		return err
	}
	persistedSources := make([]string, 0, len(messages))
	for _, message := range messages {
		persistedSources = append(persistedSources, message.GetSource())
	}
	if !j.condition.Evaluate(persistedSources) {
		logger.Debug("got message, but condition isn't met yet")

		return nil
	}

	// join sources. Every source currently present in the store is included,
	// so a joined message always carries the content of all arrived sources;
	// the condition above guarantees the required sources are all present.
	contentBySource := make(map[string]interface{})
	for _, message := range messages {
		var mapTypedContent map[string]interface{}
		err = json.Unmarshal([]byte(message.GetContent()), &mapTypedContent)
		if err == nil {
			logger.Debug(fmt.Sprintf("content of of source %s is a map, putting it as is in the joint message", message.GetSource()))
			contentBySource[message.GetSource()] = mapTypedContent
		} else {
			logger.Debug(fmt.Sprintf("content of of source %s is not a map, putting it as a string in the joint message", message.GetSource()))
			contentBySource[message.GetSource()] = message.GetContent()
		}
	}
	jointContent, err := json.Marshal(contentBySource)
	if err != nil {
		logger.Error("failed to serialize joint message", slog.Any("error", err))

		return err
	}

	jointEvent := event.NewMessage(key, "composed-event", string(jointContent))
	logger.Info("joined message")
	logger.Debug("joint event", slog.String("content", string(jointContent)))

	// Dispatch while holding the key guard. If the downstream returns an error
	// (including a pipeline timeout), the key is NOT marked done, so a retry
	// or a later arriving source can join and dispatch again exactly once.
	if err := next.Call(ctx, jointEvent); err != nil {
		logger.Error("failed to pass joined message to next handler", slog.Any("error", err))

		return err
	}

	j.guard.MarkDone(key)

	return nil
}
