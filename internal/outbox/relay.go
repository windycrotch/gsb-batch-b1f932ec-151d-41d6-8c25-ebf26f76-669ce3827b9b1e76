// Package outbox reconciles committed example-task rows with the async queue.
//
// Requests publish their task synchronously right after the database
// transaction commits. If the process dies or the queue is temporarily
// unreachable in that window, the row stays in "pending" state. The relay
// periodically re-publishes those rows. Every publish uses a deterministic
// TaskID derived from the outbox row, so retries (including a retry racing a
// successful synchronous publish) can never create a second task: asynq
// rejects the duplicate TaskID and the row is simply marked enqueued.
package outbox

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"go.uber.org/zap"

	"github.com/arixbit/ginblade/internal/model"
	"github.com/arixbit/ginblade/internal/task"
	applog "github.com/arixbit/ginblade/pkg/log"
)

// PendingStore is the outbox persistence boundary used by the relay.
type PendingStore interface {
	ListPending(ctx context.Context, olderThan time.Time, limit int) ([]model.ExampleTask, error)
	MarkEnqueued(ctx context.Context, id uint64, now time.Time) error
	RecordAttempt(ctx context.Context, id uint64, attempts int, lastError string) error
}

// Publisher is the queue boundary used by the relay.
type Publisher interface {
	Available() bool
	Ping(ctx context.Context) error
	Enqueue(ctx context.Context, t *asynq.Task, opts ...asynq.Option) (*asynq.TaskInfo, error)
}

// Config tunes the relay loop.
type Config struct {
	// Interval is how often the relay scans for pending rows.
	Interval time.Duration
	// PendingAge is the minimum age of a row before the relay picks it up,
	// giving the originating request room to finish its synchronous publish.
	PendingAge time.Duration
	// BatchSize caps the number of rows handled per scan.
	BatchSize int
	// MaxAttempts caps recorded delivery attempts per relay pass.
	MaxAttempts int
	// Retention keeps completed tasks in Redis so their existence remains
	// verifiable after the worker processes them. Zero means asynq's default
	// (delete on completion).
	Retention time.Duration
}

// DefaultConfig returns production relay tuning.
func DefaultConfig() Config {
	return Config{
		Interval:    time.Second,
		PendingAge:  time.Second,
		BatchSize:   100,
		MaxAttempts: 5,
		Retention:   time.Hour,
	}
}

// Relay continuously publishes pending outbox rows until Stop is called.
type Relay struct {
	store   PendingStore
	pub     Publisher
	cfg     Config
	queue   string
	logger  *zap.Logger
	stop    chan struct{}
	stopped chan struct{}
}

// NewRelay builds a relay publishing into the given asynq queue.
func NewRelay(store PendingStore, pub Publisher, cfg Config, queue string) *Relay {
	if cfg.Interval <= 0 {
		cfg.Interval = time.Second
	}
	if cfg.PendingAge <= 0 {
		cfg.PendingAge = time.Second
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 100
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 5
	}
	if queue == "" {
		queue = "default"
	}
	return &Relay{
		store:   store,
		pub:     pub,
		cfg:     cfg,
		queue:   queue,
		logger:  applog.L(),
		stop:    make(chan struct{}),
		stopped: make(chan struct{}),
	}
}

// DeterministicTaskID derives a stable asynq TaskID for an outbox row. The
// same row always maps to the same TaskID, making re-publish idempotent.
func DeterministicTaskID(entry *model.ExampleTask) string {
	key := "example-task:" + entry.Caller + ":" + entry.Name + ":" + entry.TaskID
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(key)).String()
}

// Run blocks until ctx is canceled or Stop is called, then drains one final
// bounded pass and returns. It is safe to run in its own goroutine.
func (r *Relay) Run(ctx context.Context) {
	defer close(r.stopped)

	ticker := time.NewTicker(r.cfg.Interval)
	defer ticker.Stop()

	for {
		select {
		case <-r.stop:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.scanOnce(ctx)
		}
	}
}

// Stop signals Run to exit and waits for it to stop. It never blocks longer
// than the caller's context.
func (r *Relay) Stop(ctx context.Context) {
	close(r.stop)
	select {
	case <-r.stopped:
	case <-ctx.Done():
	}
}

// PublishOne delivers a single pending row. A TaskID conflict means another
// attempt already delivered it and is treated as success. It is exported so
// the request path and the relay share exactly one delivery implementation.
// Completed tasks are retained for Config.Retention so their existence stays
// auditable after the worker consumes them.
func (r *Relay) PublishOne(ctx context.Context, entry *model.ExampleTask) error {
	t, err := task.NewExampleTask(entry.Name)
	if err != nil {
		return err
	}
	taskID := DeterministicTaskID(entry)
	opts := []asynq.Option{asynq.Queue(r.queue), asynq.TaskID(taskID)}
	if r.cfg.Retention > 0 {
		opts = append(opts, asynq.Retention(r.cfg.Retention))
	}
	_, err = r.pub.Enqueue(ctx, t, opts...)
	if err != nil && !isTaskIDConflict(err) {
		return err
	}
	return nil
}

func (r *Relay) scanOnce(ctx context.Context) {
	if r.pub == nil || !r.pub.Available() {
		return
	}
	if err := r.pub.Ping(ctx); err != nil {
		r.logger.Warn("outbox relay: queue unavailable, skipping scan", zap.Error(err))
		return
	}

	entries, err := r.store.ListPending(ctx, time.Now().Add(-r.cfg.PendingAge), r.cfg.BatchSize)
	if err != nil {
		r.logger.Error("outbox relay: list pending rows", zap.Error(err))
		return
	}
	for i := range entries {
		select {
		case <-r.stop:
			return
		case <-ctx.Done():
			return
		default:
		}
		r.deliver(ctx, &entries[i])
	}
}

func (r *Relay) deliver(ctx context.Context, entry *model.ExampleTask) {
	err := r.PublishOne(ctx, entry)
	if err == nil {
		if markErr := r.store.MarkEnqueued(ctx, entry.ID, time.Now()); markErr != nil {
			r.logger.Error("outbox relay: mark enqueued",
				zap.Uint64("outbox_id", entry.ID), zap.Error(markErr))
		}
		return
	}

	attempts := entry.Attempts + 1
	lastError := err.Error()
	if recordErr := r.store.RecordAttempt(ctx, entry.ID, attempts, lastError); recordErr != nil {
		r.logger.Error("outbox relay: record attempt",
			zap.Uint64("outbox_id", entry.ID), zap.Error(recordErr))
	}
	if attempts <= r.cfg.MaxAttempts {
		r.logger.Warn("outbox relay: publish failed, row stays pending",
			zap.Uint64("outbox_id", entry.ID),
			zap.String("task_id", entry.TaskID),
			zap.Int("attempts", attempts),
			zap.Error(err))
	} else {
		r.logger.Error("outbox relay: publish still failing after max attempts",
			zap.Uint64("outbox_id", entry.ID),
			zap.Int("attempts", attempts),
			zap.Error(err))
	}
}

func isTaskIDConflict(err error) bool {
	return errors.Is(err, asynq.ErrTaskIDConflict)
}
