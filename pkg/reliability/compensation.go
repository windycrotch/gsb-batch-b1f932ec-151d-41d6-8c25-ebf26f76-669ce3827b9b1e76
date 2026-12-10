package reliability

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"
)

// Compensator runs durable compensation tasks. Each task carries an event type
// and opaque payload; handlers are registered per event type and must be
// idempotent.
type Compensator struct {
	store        *Store
	handlers     map[string]Handler
	metrics      *Metrics
	logger       Logger
	workerID     string
	batchSize    int
	concurrency  int
	pollInterval time.Duration
	lease        time.Duration
	baseBackoff  time.Duration
	maxBackoff   time.Duration
	kick         chan struct{}
}

// CompensatorOption configures a Compensator.
type CompensatorOption func(*Compensator)

// WithCompensatorConcurrency sets the number of concurrent task workers.
func WithCompensatorConcurrency(n int) CompensatorOption {
	return func(c *Compensator) {
		if n > 0 {
			c.concurrency = n
		}
	}
}

// WithCompensatorPollInterval sets the polling interval.
func WithCompensatorPollInterval(d time.Duration) CompensatorOption {
	return func(c *Compensator) {
		if d > 0 {
			c.pollInterval = d
		}
	}
}

// WithCompensatorLease sets the claim lease.
func WithCompensatorLease(d time.Duration) CompensatorOption {
	return func(c *Compensator) {
		if d > 0 {
			c.lease = d
		}
	}
}

// WithCompensatorLogger injects a logger.
func WithCompensatorLogger(l Logger) CompensatorOption {
	return func(c *Compensator) {
		if l != nil {
			c.logger = l
		}
	}
}

// NewCompensator creates a compensator. handler is the default handler used for
// every task unless a per-type handler is registered via RegisterHandler.
func NewCompensator(store *Store, defaultHandler Handler, metrics *Metrics, opts ...CompensatorOption) *Compensator {
	c := &Compensator{
		store:        store,
		handlers:     make(map[string]Handler),
		metrics:      metrics,
		logger:       stdLogger{},
		workerID:     fmt.Sprintf("comp-%d", time.Now().UnixNano()),
		batchSize:    16,
		concurrency:  4,
		pollInterval: 10 * time.Millisecond,
		lease:        30 * time.Second,
		baseBackoff:  20 * time.Millisecond,
		maxBackoff:   2 * time.Second,
		kick:         make(chan struct{}, 1),
	}
	if defaultHandler != nil {
		c.handlers["*"] = defaultHandler
	}
	for _, opt := range opts {
		opt(c)
	}
	if metrics == nil {
		c.metrics = NewMetrics()
	}
	return c
}

// RegisterHandler registers a handler for a specific event type.
func (c *Compensator) RegisterHandler(eventType string, h Handler) {
	c.handlers[eventType] = h
}

// Kick triggers an immediate scan.
func (c *Compensator) Kick() {
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

// Enqueue is a convenience wrapper around Store.EnqueueTask plus a kick.
func (c *Compensator) Enqueue(ctx context.Context, eventKey, eventType string, payload []byte, maxAttempts int) (*Task, bool, error) {
	task, created, err := c.store.EnqueueTask(ctx, eventKey, eventType, payload, maxAttempts)
	if err != nil {
		return nil, false, err
	}
	if created {
		c.metrics.Received.Add(1)
		c.Kick()
	}
	return task, created, nil
}

// ClaimDueTasks atomically claims due PENDING tasks.
func (s *Store) ClaimDueTasks(ctx context.Context, workerID string, batch int, lease time.Duration) ([]*Task, error) {
	now := s.Clock.Now()
	var candidates []*Task
	if err := s.DB.WithContext(ctx).
		Where("status = ? AND available_at <= ?", TaskPending, now).
		Order("id ASC").Limit(batch).
		Find(&candidates).Error; err != nil {
		return nil, err
	}
	claimed := make([]*Task, 0, len(candidates))
	for _, task := range candidates {
		res := s.DB.WithContext(ctx).Model(&Task{}).
			Where("id = ? AND status = ?", task.ID, TaskPending).
			Updates(map[string]any{
				"status":       TaskRunning,
				"locked_by":    workerID,
				"locked_until": now.Add(lease),
				"updated_at":   now,
			})
		if res.Error != nil {
			return claimed, res.Error
		}
		if res.RowsAffected == 1 {
			task.Status = TaskRunning
			claimed = append(claimed, task)
		}
	}
	return claimed, nil
}

var compWorkerSeq atomic.Int64

// Run starts the compensation loop and blocks until the lifecycle stops it.
func (c *Compensator) Run(lc *Lifecycle) {
	ctx := lc.Root()

	if n, err := c.store.RequeueInterruptedTasks(ctx); err != nil {
		c.logger.Printf("reliability compensation: requeue interrupted claims failed: %v", err)
	} else if n > 0 {
		c.metrics.Recovered.Add(n)
		c.logger.Printf("reliability compensation: recovered %d interrupted claimed records", n)
	}

	sem := make(chan struct{}, c.concurrency)
	ticker := time.NewTicker(c.pollInterval)
	defer ticker.Stop()

	c.dispatchOnce(lc, sem)
	for {
		select {
		case <-lc.Stop():
			return
		case <-lc.Root().Done():
			return
		case <-ticker.C:
			c.dispatchOnce(lc, sem)
		case <-c.kick:
			c.dispatchOnce(lc, sem)
		}
	}
}

func (c *Compensator) dispatchOnce(lc *Lifecycle, sem chan struct{}) {
	tasks, err := c.store.ClaimDueTasks(lc.Root(), c.workerID+fmt.Sprintf("-%d", compWorkerSeq.Add(1)), c.batchSize, c.lease)
	if err != nil {
		c.logger.Printf("reliability compensation: claim failed: %v", err)
		return
	}
	for _, task := range tasks {
		select {
		case sem <- struct{}{}:
		case <-lc.Stop():
			_ = c.releaseTaskClaim(task.ID)
			continue
		}
		releaseTrack := lc.Track()
		go func(task *Task) {
			defer releaseTrack()
			defer func() { <-sem }()
			c.processOne(lc, task)
		}(task)
	}
}

func (c *Compensator) handlerFor(eventType string) Handler {
	if h, ok := c.handlers[eventType]; ok {
		return h
	}
	return c.handlers["*"]
}

func (c *Compensator) processOne(lc *Lifecycle, task *Task) {
	handler := c.handlerFor(task.EventType)
	if handler == nil {
		c.failTask(task, fmt.Errorf("no handler registered for event type %q", task.EventType))
		return
	}

	ctx := lc.Drain()
	// The task pointer carries the claimed Attempts value from the claim read.
	err := handler(ctx, task)
	if err != nil {
		c.metrics.Failed.Add(1)
		c.scheduleTaskRetry(task, err)
		return
	}

	now := c.store.Clock.Now()
	if err := c.store.DB.WithContext(context.Background()).Model(&Task{}).Where("id = ?", task.ID).
		Updates(map[string]any{
			"status":       TaskDone,
			"locked_by":    "",
			"locked_until": nil,
			"last_error":   "",
			"updated_at":   now,
			"completed_at": now,
		}).Error; err != nil {
		c.logger.Printf("reliability compensation: mark done id=%d failed: %v", task.ID, err)
		c.scheduleTaskRetry(task, err)
		return
	}
	c.metrics.Processed.Add(1)
}

func (c *Compensator) scheduleTaskRetry(task *Task, cause error) {
	attempts := task.Attempts + 1
	now := c.store.Clock.Now()
	if task.MaxAttempts > 0 && attempts >= task.MaxAttempts {
		_ = c.store.DB.WithContext(context.Background()).Model(&Task{}).Where("id = ?", task.ID).
			Updates(map[string]any{
				"status":       TaskFailed,
				"attempts":     attempts,
				"last_error":   truncate(cause.Error(), 500),
				"locked_by":    "",
				"locked_until": nil,
				"updated_at":   now,
			}).Error
		c.logger.Printf("reliability compensation: task %d (%s) failed permanently after %d attempts: %v",
			task.ID, task.EventKey, attempts, cause)
		return
	}
	delay := ExponentialBackoff(attempts, c.baseBackoff, c.maxBackoff)
	_ = c.store.DB.WithContext(context.Background()).Model(&Task{}).Where("id = ?", task.ID).
		Updates(map[string]any{
			"status":       TaskPending,
			"attempts":     attempts,
			"last_error":   truncate(cause.Error(), 500),
			"available_at": now.Add(delay),
			"locked_by":    "",
			"locked_until": nil,
			"updated_at":   now,
		}).Error
	c.metrics.Retried.Add(1)
}

func (c *Compensator) failTask(task *Task, cause error) {
	_ = c.store.DB.WithContext(context.Background()).Model(&Task{}).Where("id = ?", task.ID).
		Updates(map[string]any{
			"status":     TaskFailed,
			"last_error": truncate(cause.Error(), 500),
			"updated_at": c.store.Clock.Now(),
		}).Error
}

func (c *Compensator) releaseTaskClaim(id int64) error {
	return c.store.DB.WithContext(context.Background()).Model(&Task{}).Where("id = ?", id).
		Updates(map[string]any{
			"status":       TaskPending,
			"locked_by":    "",
			"locked_until": nil,
			"available_at": c.store.Clock.Now(),
			"updated_at":   c.store.Clock.Now(),
		}).Error
}

// Replay resets FAILED/PENDING/RUNNING tasks to PENDING immediately. It is the
// explicit, operator-facing compensation replay entry point. When ids are
// supplied, those exact tasks are reset regardless of their current status
// (including DONE), which is used to prove that re-applying an event is safe
// because every handler is idempotent.
func (c *Compensator) Replay(ctx context.Context, ids ...int64) (int64, error) {
	q := c.store.DB.WithContext(ctx).Model(&Task{})
	if len(ids) > 0 {
		q = q.Where("id IN ?", ids)
	} else {
		q = q.Where("status IN ?", []string{TaskFailed, TaskPending, TaskRunning})
	}
	res := q.Updates(map[string]any{
		"status":       TaskPending,
		"available_at": c.store.Clock.Now(),
		"locked_by":    "",
		"locked_until": nil,
		"last_error":   "",
		"updated_at":   c.store.Clock.Now(),
	})
	if res.Error != nil {
		return 0, res.Error
	}
	c.metrics.Replayed.Add(res.RowsAffected)
	c.Kick()
	return res.RowsAffected, nil
}

// ReplayByEventKey resets the task with the given event key.
func (c *Compensator) ReplayByEventKey(ctx context.Context, eventKey string) error {
	res := c.store.DB.WithContext(ctx).Model(&Task{}).Where("event_key = ?", eventKey).
		Updates(map[string]any{
			"status":       TaskPending,
			"available_at": c.store.Clock.Now(),
			"locked_by":    "",
			"locked_until": nil,
			"last_error":   "",
			"updated_at":   c.store.Clock.Now(),
		})
	if res.Error != nil {
		return res.Error
	}
	c.metrics.Replayed.Add(res.RowsAffected)
	c.Kick()
	return nil
}

// WaitForDrain blocks until all tasks reach a terminal state or ctx expires.
// It is a test/verification helper.
func (c *Compensator) WaitForDrain(ctx context.Context, poll time.Duration) error {
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		var pending, running, failed int64
		if err := c.store.DB.WithContext(ctx).Model(&Task{}).
			Where("status IN ?", []string{TaskPending, TaskRunning}).Count(&pending).Error; err != nil {
			return err
		}
		_ = c.store.DB.WithContext(ctx).Model(&Task{}).Where("status = ?", TaskRunning).Count(&running).Error
		_ = c.store.DB.WithContext(ctx).Model(&Task{}).Where("status = ?", TaskFailed).Count(&failed).Error
		if pending == 0 && running == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// CountByStatus returns task counts grouped by status.
func (c *Compensator) CountByStatus(ctx context.Context) (map[string]int64, error) {
	return CountRecordsByStatus(ctx, c.store.DB, &Task{})
}
