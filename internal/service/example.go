package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/arixbit/ginblade/internal/caller"
	"github.com/arixbit/ginblade/internal/dedup"
	"github.com/arixbit/ginblade/internal/errcode"
	"github.com/arixbit/ginblade/internal/model"
	"github.com/arixbit/ginblade/internal/repository"
	applog "github.com/arixbit/ginblade/pkg/log"
)

// IdempotencyWindow is the period during which a repeated submission with the
// same caller identity and name is treated as a duplicate of the first one.
const IdempotencyWindow = 2 * time.Second

// followerWaitBounds caps how long a duplicate request waits for the first
// request to publish its result before falling back to the database.
const followerWaitBounds = 1500 * time.Millisecond

// followerPollInterval is the interval between result-cache polls.
const followerPollInterval = 10 * time.Millisecond

// ExampleRepository is the persistence dependency used by ExampleService.
type ExampleRepository interface {
	Create(ctx context.Context, example *model.Example) error
	List(ctx context.Context, limit, offset int) ([]model.Example, int64, error)
}

// ExampleOutbox is the transactional outbox dependency used by EnqueueTask.
type ExampleOutbox interface {
	CreateWithExample(ctx context.Context, example *model.Example, entry *model.ExampleTask) error
	FindByCallerAndName(ctx context.Context, callerValue, name string) (*model.ExampleTask, error)
	MarkEnqueued(ctx context.Context, id uint64, now time.Time) error
	RecordAttempt(ctx context.Context, id uint64, attempts int, lastError string) error
}

// ExampleQueue is the async task queue boundary used by ExampleService.
type ExampleQueue interface {
	Available() bool
	Ping(ctx context.Context) error
	Enqueue(ctx context.Context, t *asynq.Task, opts ...asynq.Option) (*asynq.TaskInfo, error)
}

// TaskRelay delivers a pending outbox row to the queue. The service shares the
// relay's idempotent delivery implementation so synchronous and recovery
// paths behave identically.
type TaskRelay interface {
	PublishOne(ctx context.Context, entry *model.ExampleTask) error
}

// ExampleService handles the example application flow.
type ExampleService struct {
	repo   ExampleRepository
	outbox ExampleOutbox
	queue  ExampleQueue
	locker dedup.Locker
	relay  TaskRelay
	now    func() time.Time
}

// NewExampleService creates an ExampleService with the given repository.
// Queue, outbox, and dedup locker are optional dependencies so existing
// synchronous callers and unit tests keep working without Redis.
func NewExampleService(repo ExampleRepository, queue ...ExampleQueue) *ExampleService {
	var q ExampleQueue
	if len(queue) > 0 {
		q = queue[0]
	}
	return &ExampleService{
		repo:  repo,
		queue: q,
		now:   time.Now,
	}
}

// WithOutbox attaches the transactional outbox and its idempotent delivery
// relay. Returns the receiver for fluent wiring.
func (s *ExampleService) WithOutbox(outbox ExampleOutbox, relay TaskRelay) *ExampleService {
	s.outbox = outbox
	s.relay = relay
	return s
}

// WithLocker attaches the Redis-backed idempotency locker.
func (s *ExampleService) WithLocker(locker dedup.Locker) *ExampleService {
	s.locker = locker
	return s
}

// CreateExampleReq is the request body for creating an example.
type CreateExampleReq struct {
	Name string `json:"name" binding:"required"`
}

// Create creates a new example.
func (s *ExampleService) Create(ctx context.Context, req *CreateExampleReq) (*model.Example, error) {
	example := model.Example{Name: req.Name}
	if err := s.repo.Create(ctx, &example); err != nil {
		applog.FromContext(ctx).Error("failed to create example", zap.Error(err))
		return nil, errcode.DatabaseError
	}
	return &example, nil
}

// EnqueueExampleTaskReq is the request body for publishing an example task.
type EnqueueExampleTaskReq struct {
	Name string `json:"name" binding:"required"`
}

// EnqueueExampleTaskRes is the response for publishing an example task. It is
// stable across retries: duplicate requests return the same identifiers.
type EnqueueExampleTaskRes struct {
	Queued       bool   `json:"queued"`
	ExampleID    uint64 `json:"example_id"`
	TaskID       string `json:"task_id"`
	Deduplicated bool   `json:"deduplicated"`
}

// EnqueueTask atomically creates the example record, binds it to an async
// task through the transactional outbox, and publishes the task. Repeated
// submissions with the same caller and name inside IdempotencyWindow return
// the first request's result instead of creating another task.
func (s *ExampleService) EnqueueTask(ctx context.Context, req *EnqueueExampleTaskReq) (*EnqueueExampleTaskRes, error) {
	if s.queue == nil || !s.queue.Available() {
		return nil, errcode.QueueUnavailable
	}
	// A live liveness check turns "client configured but Redis down" into an
	// explicit unavailable error instead of a misleading queued=true.
	if err := s.queue.Ping(ctx); err != nil {
		applog.FromContext(ctx).Error("task queue liveness check failed", zap.Error(err))
		return nil, errcode.QueueUnavailable
	}
	// The transactional flow is only coherent with an outbox and a relay.
	// Missing either is a wiring bug and must fail loudly instead of
	// panicking or producing a half-finished request.
	if s.outbox == nil || s.relay == nil {
		applog.FromContext(ctx).Error("example task flow missing outbox wiring")
		return nil, errcode.InternalError
	}

	callerValue := caller.FromContext(ctx)
	dedupKey := callerValue + "|" + req.Name

	// Redis serializes concurrent duplicates. When the locker is absent the
	// database unique index still guarantees a single task.
	if s.locker != nil {
		if res, handled := s.followExisting(ctx, dedupKey); handled {
			return res, nil
		}
		token, err := s.locker.TryAcquire(ctx, dedupKey, IdempotencyWindow)
		switch {
		case err == nil:
			defer s.releaseLock(ctx, dedupKey, token)
		case errors.Is(err, dedup.ErrLockBusy):
			if res, ok := s.waitForLeader(ctx, dedupKey); ok {
				return res, nil
			}
			// Leader did not publish a result in time. Continue into the
			// database guard path, which either finds its committed row or
			// takes over.
		default:
			applog.FromContext(ctx).Warn("acquire idempotency lock failed, falling back to database guard", zap.Error(err))
		}
	}

	// Final correctness guard for every path: a committed (caller, name) row
	// means the first request won, regardless of lock state.
	existing, err := s.outbox.FindByCallerAndName(ctx, callerValue, req.Name)
	if err == nil {
		if ensureErr := s.ensureEnqueued(ctx, existing); ensureErr != nil {
			return nil, ensureErr
		}
		return s.responseFromEntry(existing, true), nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		applog.FromContext(ctx).Error("lookup existing example task failed", zap.Error(err))
		return nil, errcode.DatabaseError
	}

	return s.createAndPublish(ctx, req, callerValue, dedupKey)
}

// ensureEnqueued confirms a previously committed row is actually published.
// Replay requests (duplicates, lock-expiry takeovers, post-restart
// resubmissions) call this so queued=true always reflects a confirmed queue
// publish. PublishOne is idempotent: a TaskID conflict means another path
// already delivered the same deterministic task.
func (s *ExampleService) ensureEnqueued(ctx context.Context, entry *model.ExampleTask) error {
	if entry.Status == model.OutboxStatusEnqueued {
		return nil
	}
	if err := s.relay.PublishOne(ctx, entry); err != nil {
		if recordErr := s.outbox.RecordAttempt(ctx, entry.ID, entry.Attempts+1, err.Error()); recordErr != nil {
			applog.FromContext(ctx).Error("record outbox attempt failed", zap.Error(recordErr))
		}
		if isConnectivityError(err) && s.queue.Ping(ctx) != nil {
			applog.FromContext(ctx).Error("queue unavailable while reconciling pending row", zap.Error(err))
			return errcode.QueueUnavailable
		}
		applog.FromContext(ctx).Error("reconcile publish failed; relay will retry", zap.Error(err))
		return errcode.QueueError
	}
	if err := s.outbox.MarkEnqueued(ctx, entry.ID, s.now()); err != nil {
		applog.FromContext(ctx).Error("mark reconciled row enqueued failed", zap.Error(err))
	}
	entry.Status = model.OutboxStatusEnqueued
	return nil
}

func (s *ExampleService) releaseLock(ctx context.Context, dedupKey, token string) {
	// Detach from the request deadline: releasing the lock must survive the
	// response being written.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := s.locker.Unlock(cleanupCtx, dedupKey, token); err != nil && !errors.Is(err, dedup.ErrLockNotHeld) {
		applog.FromContext(ctx).Warn("release idempotency lock", zap.Error(err))
	}
}

// followExisting handles a request arriving after the leader already cached
// its result. The second return value is false when no cached result exists
// and the caller should proceed to acquire the lock.
func (s *ExampleService) followExisting(ctx context.Context, dedupKey string) (*EnqueueExampleTaskRes, bool) {
	payload, err := s.locker.LoadResult(ctx, dedupKey)
	if err != nil {
		applog.FromContext(ctx).Warn("load idempotency result failed", zap.Error(err))
		return nil, false
	}
	if len(payload) == 0 {
		return nil, false
	}
	res := decodeResult(payload)
	if res == nil {
		return nil, false
	}
	res.Deduplicated = true
	return res, true
}

// waitForLeader polls for the in-flight leader's result. It returns false
// only when no result appears within the wait bound, letting the follower
// take over through the database guard path.
func (s *ExampleService) waitForLeader(ctx context.Context, dedupKey string) (*EnqueueExampleTaskRes, bool) {
	deadline := s.now().Add(followerWaitBounds)
	ticker := time.NewTicker(followerPollInterval)
	defer ticker.Stop()

	for s.now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, false
		case <-ticker.C:
		}
		payload, err := s.locker.LoadResult(ctx, dedupKey)
		if err != nil {
			applog.FromContext(ctx).Warn("poll idempotency result failed", zap.Error(err))
			continue
		}
		if len(payload) > 0 {
			if res := decodeResult(payload); res != nil {
				res.Deduplicated = true
				return res, true
			}
		}
	}
	return nil, false
}

// createAndPublish runs the leader flow: one transaction for example + outbox,
// then an idempotent synchronous publish, then cache the response for
// followers.
func (s *ExampleService) createAndPublish(ctx context.Context, req *EnqueueExampleTaskReq, callerValue, dedupKey string) (*EnqueueExampleTaskRes, error) {
	entry := &model.ExampleTask{
		Caller: callerValue,
		Name:   req.Name,
		TaskID: uuid.NewString(),
		Status: model.OutboxStatusPending,
	}
	example := &model.Example{Name: req.Name}

	if err := s.outbox.CreateWithExample(ctx, example, entry); err != nil {
		if repository.IsDuplicateEntry(err) {
			// Another request won the unique-index race between our existence
			// check and insert. Replay its committed row instead of failing.
			existing, lookupErr := s.outbox.FindByCallerAndName(ctx, callerValue, req.Name)
			if lookupErr != nil {
				applog.FromContext(ctx).Error("lookup duplicate example task failed", zap.Error(lookupErr))
				return nil, errcode.DatabaseError
			}
			if ensureErr := s.ensureEnqueued(ctx, existing); ensureErr != nil {
				return nil, ensureErr
			}
			return s.responseFromEntry(existing, true), nil
		}
		applog.FromContext(ctx).Error("create example with outbox failed", zap.Error(err))
		return nil, errcode.DatabaseError
	}

	// The transaction committed: an example row and its pending outbox row
	// now exist together. Publish synchronously; on failure the row stays
	// pending and the relay guarantees eventual delivery, so the request can
	// never report success for a task that does not exist.
	res, err := s.publishPending(ctx, entry, example)
	if err != nil {
		return nil, err
	}

	s.cacheResult(ctx, dedupKey, res)
	return res, nil
}

// publishPending delivers the freshly committed row and marks it enqueued on
// success. A TaskID conflict means the relay (or a previous attempt) already
// delivered it, which is success. Persistent Redis failures surface as an
// explicit unavailable error; the pending row remains recoverable after
// restart.
func (s *ExampleService) publishPending(ctx context.Context, entry *model.ExampleTask, example *model.Example) (*EnqueueExampleTaskRes, error) {
	if err := s.ensureEnqueued(ctx, entry); err != nil {
		return nil, err
	}
	return &EnqueueExampleTaskRes{
		Queued:    true,
		ExampleID: example.ID,
		TaskID:    entry.TaskID,
	}, nil
}

func (s *ExampleService) cacheResult(ctx context.Context, dedupKey string, res *EnqueueExampleTaskRes) {
	if s.locker == nil {
		return
	}
	payload, err := json.Marshal(res)
	if err != nil {
		applog.FromContext(ctx).Warn("marshal idempotency result", zap.Error(err))
		return
	}
	// Keep the result slightly longer than the lock window so followers
	// arriving at the edge of the window still observe a consistent answer.
	cacheCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := s.locker.SaveResult(cacheCtx, dedupKey, payload, IdempotencyWindow+time.Second); err != nil {
		applog.FromContext(ctx).Warn("save idempotency result", zap.Error(err))
	}
}

func (s *ExampleService) responseFromEntry(entry *model.ExampleTask, deduplicated bool) *EnqueueExampleTaskRes {
	return &EnqueueExampleTaskRes{
		Queued:       true,
		ExampleID:    entry.ExampleID,
		TaskID:       entry.TaskID,
		Deduplicated: deduplicated,
	}
}

func decodeResult(payload []byte) *EnqueueExampleTaskRes {
	var res EnqueueExampleTaskRes
	if err := json.Unmarshal(payload, &res); err != nil {
		return nil
	}
	if res.TaskID == "" {
		return nil
	}
	return &res
}

// isConnectivityError reports whether err indicates the Redis connection
// itself failed rather than an application-level queue rejection.
func isConnectivityError(err error) bool {
	if err == nil {
		return false
	}
	var netErr interface{ Timeout() bool }
	if errors.As(err, &netErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{
		"connection refused",
		"connection reset",
		"i/o timeout",
		"no such host",
		"eof",
		"context deadline exceeded",
		"redis is down",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// ListExamplesReq is the request query for listing examples.
type ListExamplesReq struct {
	Limit  int `form:"limit" binding:"omitempty,min=1,max=100"`
	Offset int `form:"offset" binding:"omitempty,min=0"`
}

// ListExamplesRes is the response for listing examples.
type ListExamplesRes struct {
	Examples []model.Example `json:"examples"`
	Total    int64           `json:"total"`
}

// List returns a paginated list of examples.
func (s *ExampleService) List(ctx context.Context, req *ListExamplesReq) (*ListExamplesRes, error) {
	if req.Limit == 0 {
		req.Limit = 20
	}
	examples, total, err := s.repo.List(ctx, req.Limit, req.Offset)
	if err != nil {
		applog.FromContext(ctx).Error("failed to list examples", zap.Error(err))
		return nil, errcode.DatabaseError
	}

	return &ListExamplesRes{Examples: examples, Total: total}, nil
}
