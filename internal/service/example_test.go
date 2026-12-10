package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/arixbit/ginblade/internal/dedup"
	"github.com/arixbit/ginblade/internal/errcode"
	"github.com/arixbit/ginblade/internal/model"
	"github.com/arixbit/ginblade/internal/repository"
	applog "github.com/arixbit/ginblade/pkg/log"
)

type mockExampleRepo struct {
	createFunc func(ctx context.Context, example *model.Example) error
	listFunc   func(ctx context.Context, limit, offset int) ([]model.Example, int64, error)
}

type mockExampleQueue struct {
	available   bool
	pingErr     error
	enqueueFunc func(ctx context.Context, t *asynq.Task, opts ...asynq.Option) (*asynq.TaskInfo, error)
}

type mockOutbox struct {
	mu            sync.Mutex
	entries       map[string]*model.ExampleTask
	createErr     error
	markErr       error
	recordErr     error
	createCalls   int
	markCalls     int
	nextExampleID uint64
}

type fakeLocker struct {
	mu      sync.Mutex
	locks   map[string]string
	results map[string][]byte
}

type stubRelay struct {
	publishErr error
	calls      int
}

func (m *mockExampleRepo) Create(ctx context.Context, example *model.Example) error {
	return m.createFunc(ctx, example)
}

func (m *mockExampleRepo) List(ctx context.Context, limit, offset int) ([]model.Example, int64, error) {
	return m.listFunc(ctx, limit, offset)
}

func (m *mockExampleQueue) Available() bool { return m.available }

func (m *mockExampleQueue) Ping(_ context.Context) error { return m.pingErr }

func (m *mockExampleQueue) Enqueue(ctx context.Context, t *asynq.Task, opts ...asynq.Option) (*asynq.TaskInfo, error) {
	return m.enqueueFunc(ctx, t, opts...)
}

func newMockOutbox() *mockOutbox {
	return &mockOutbox{
		entries:       make(map[string]*model.ExampleTask),
		nextExampleID: 100,
	}
}

func outboxKey(callerValue, name string) string { return callerValue + "|" + name }

func (m *mockOutbox) CreateWithExample(_ context.Context, example *model.Example, entry *model.ExampleTask) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.createErr != nil {
		return m.createErr
	}
	key := outboxKey(entry.Caller, entry.Name)
	if _, exists := m.entries[key]; exists {
		return repository.ErrDuplicateOutboxEntry
	}
	m.createCalls++
	example.ID = m.nextExampleID
	m.nextExampleID++
	entry.ExampleID = example.ID
	if entry.ID == 0 {
		entry.ID = uint64(len(m.entries) + 1)
	}
	copied := *entry
	m.entries[key] = &copied
	return nil
}

func (m *mockOutbox) FindByCallerAndName(_ context.Context, callerValue, name string) (*model.ExampleTask, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.entries[outboxKey(callerValue, name)]
	if !ok {
		return nil, gorm.ErrRecordNotFound
	}
	copied := *entry
	return &copied, nil
}

func (m *mockOutbox) MarkEnqueued(_ context.Context, id uint64, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.markCalls++
	if m.markErr != nil {
		return m.markErr
	}
	for _, entry := range m.entries {
		if entry.ID == id {
			entry.Status = model.OutboxStatusEnqueued
			now := time.Now()
			entry.EnqueuedAt = &now
		}
	}
	return nil
}

func (m *mockOutbox) RecordAttempt(_ context.Context, id uint64, attempts int, lastError string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.recordErr != nil {
		return m.recordErr
	}
	for _, entry := range m.entries {
		if entry.ID == id {
			entry.Attempts = attempts
			entry.LastError = lastError
		}
	}
	return nil
}

func newFakeLocker() *fakeLocker {
	return &fakeLocker{locks: map[string]string{}, results: map[string][]byte{}}
}

func (f *fakeLocker) TryAcquire(_ context.Context, key string, ttl time.Duration) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, held := f.locks[key]; held {
		return "", dedup.ErrLockBusy
	}
	token := key + ":token"
	f.locks[key] = token
	return token, nil
}

func (f *fakeLocker) Unlock(_ context.Context, key, token string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.locks[key] != token {
		return dedup.ErrLockNotHeld
	}
	delete(f.locks, key)
	return nil
}

func (f *fakeLocker) SaveResult(_ context.Context, key string, payload []byte, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	stored := make([]byte, len(payload))
	copy(stored, payload)
	f.results[key] = stored
	return nil
}

func (f *fakeLocker) LoadResult(_ context.Context, key string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	payload, ok := f.results[key]
	if !ok {
		return nil, nil
	}
	return payload, nil
}

func (r *stubRelay) PublishOne(_ context.Context, _ *model.ExampleTask) error {
	r.calls++
	return r.publishErr
}

func newEnqueueService(queue ExampleQueue, obx ExampleOutbox, locker dedup.Locker, relay TaskRelay) *ExampleService {
	svc := NewExampleService(&mockExampleRepo{}, queue)
	svc.WithOutbox(obx, relay)
	if locker != nil {
		svc.WithLocker(locker)
	}
	return svc
}

func workingQueue() *mockExampleQueue {
	return &mockExampleQueue{
		available: true,
		enqueueFunc: func(_ context.Context, _ *asynq.Task, _ ...asynq.Option) (*asynq.TaskInfo, error) {
			return &asynq.TaskInfo{}, nil
		},
	}
}

func init() {
	applog.SetLogger(zap.NewNop())
}

func TestCreateSuccess(t *testing.T) {
	repo := &mockExampleRepo{
		createFunc: func(_ context.Context, example *model.Example) error {
			example.ID = 1
			return nil
		},
	}
	svc := NewExampleService(repo)

	example, err := svc.Create(context.Background(), &CreateExampleReq{Name: "test"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if example.ID != 1 {
		t.Fatalf("expected ID 1, got %d", example.ID)
	}
	if example.Name != "test" {
		t.Fatalf("expected name test, got %q", example.Name)
	}
}

func TestEnqueueTaskSuccessCreatesRecordAndTask(t *testing.T) {
	queue := workingQueue()
	obx := newMockOutbox()
	relay := &stubRelay{}
	svc := newEnqueueService(queue, obx, newFakeLocker(), relay)

	res, err := svc.EnqueueTask(context.Background(), &EnqueueExampleTaskReq{Name: "test"})
	if err != nil {
		t.Fatalf("EnqueueTask: %v", err)
	}
	if !res.Queued {
		t.Fatal("expected queued response")
	}
	if res.TaskID == "" {
		t.Fatal("expected non-empty task id")
	}
	if res.ExampleID == 0 {
		t.Fatal("expected example id to be assigned in the same flow")
	}
	if relay.calls != 1 {
		t.Fatalf("expected one publish, got %d", relay.calls)
	}
	entry, err := obx.FindByCallerAndName(context.Background(), "anonymous", "test")
	if err != nil {
		t.Fatalf("outbox row missing: %v", err)
	}
	if entry.Status != model.OutboxStatusEnqueued {
		t.Fatalf("outbox status = %q, want enqueued", entry.Status)
	}
}

func TestEnqueueTaskQueueUnavailableNoClient(t *testing.T) {
	svc := NewExampleService(&mockExampleRepo{})

	_, err := svc.EnqueueTask(context.Background(), &EnqueueExampleTaskReq{Name: "test"})
	assertQueueUnavailable(t, err)
}

func TestEnqueueTaskQueueUnavailableRedisDown(t *testing.T) {
	queue := &mockExampleQueue{available: true, pingErr: errors.New("connection refused")}
	svc := newEnqueueService(queue, newMockOutbox(), newFakeLocker(), &stubRelay{})

	_, err := svc.EnqueueTask(context.Background(), &EnqueueExampleTaskReq{Name: "test"})
	assertQueueUnavailable(t, err)
}

func TestEnqueueTaskDuplicateReturnsFirstResult(t *testing.T) {
	queue := workingQueue()
	obx := newMockOutbox()
	relay := &stubRelay{}
	svc := newEnqueueService(queue, obx, newFakeLocker(), relay)

	first, err := svc.EnqueueTask(context.Background(), &EnqueueExampleTaskReq{Name: "dup"})
	if err != nil {
		t.Fatalf("first EnqueueTask: %v", err)
	}
	second, err := svc.EnqueueTask(context.Background(), &EnqueueExampleTaskReq{Name: "dup"})
	if err != nil {
		t.Fatalf("second EnqueueTask: %v", err)
	}
	if second.TaskID != first.TaskID || second.ExampleID != first.ExampleID {
		t.Fatalf("duplicate result = %+v, want same identifiers as %+v", second, first)
	}
	if !second.Deduplicated {
		t.Fatal("expected duplicate response to be flagged deduplicated")
	}
	if relay.calls != 1 {
		t.Fatalf("expected exactly one publish for duplicate submissions, got %d", relay.calls)
	}
	if obx.createCalls != 1 {
		t.Fatalf("expected one outbox insert, got %d", obx.createCalls)
	}
}

func TestEnqueueTaskPublishFailureLeavesRecoverablePendingRow(t *testing.T) {
	queue := workingQueue()
	obx := newMockOutbox()
	relay := &stubRelay{publishErr: errors.New("connection reset by peer")}
	queue.pingErr = nil
	// Ping is called twice (pre-check and after the failure).
	svc := newEnqueueService(queue, obx, newFakeLocker(), relay)

	_, err := svc.EnqueueTask(context.Background(), &EnqueueExampleTaskReq{Name: "flaky"})
	if err == nil {
		t.Fatal("expected error when publish fails")
	}
	var ec errcode.Error
	if !errors.As(err, &ec) {
		t.Fatalf("expected errcode.Error, got %T", err)
	}
	if ec.Code() != errcode.QueueUnavailable.Code() && ec.Code() != errcode.QueueError.Code() {
		t.Fatalf("unexpected error code %d", ec.Code())
	}
	entry, lookupErr := obx.FindByCallerAndName(context.Background(), "anonymous", "flaky")
	if lookupErr != nil {
		t.Fatalf("expected pending row to survive, got %v", lookupErr)
	}
	if entry.Status != model.OutboxStatusPending {
		t.Fatalf("status = %q, want pending for relay recovery", entry.Status)
	}
	if entry.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1", entry.Attempts)
	}
}

func TestEnqueueTaskDuplicateInsertRaceReplaysExisting(t *testing.T) {
	queue := workingQueue()
	obx := newMockOutbox()
	// Simulate two requests racing past the Redis lock: the second insert
	// hits the database unique index.
	obx.createErr = repository.ErrDuplicateOutboxEntry
	preExisting := &model.ExampleTask{
		ID:        7,
		ExampleID: 77,
		Caller:    "anonymous",
		Name:      "race",
		TaskID:    "stable-task-id",
		Status:    model.OutboxStatusEnqueued,
	}
	obx.entries[outboxKey("anonymous", "race")] = preExisting
	relay := &stubRelay{}
	svc := newEnqueueService(queue, obx, newFakeLocker(), relay)

	res, err := svc.EnqueueTask(context.Background(), &EnqueueExampleTaskReq{Name: "race"})
	if err != nil {
		t.Fatalf("EnqueueTask: %v", err)
	}
	if res.TaskID != "stable-task-id" || !res.Deduplicated || relay.calls != 0 {
		t.Fatalf("unexpected replay result: %+v relayCalls=%d", res, relay.calls)
	}
}

func TestEnqueueTaskReplayReconcilesPendingRow(t *testing.T) {
	queue := workingQueue()
	obx := newMockOutbox()
	relay := &stubRelay{}
	// A crashed leader left a pending row. A resubmission must publish it
	// synchronously before returning queued=true.
	obx.entries[outboxKey("anonymous", "orphan")] = &model.ExampleTask{
		ID:        11,
		ExampleID: 110,
		Caller:    "anonymous",
		Name:      "orphan",
		TaskID:    "orphan-task",
		Status:    model.OutboxStatusPending,
	}
	svc := newEnqueueService(queue, obx, newFakeLocker(), relay)

	res, err := svc.EnqueueTask(context.Background(), &EnqueueExampleTaskReq{Name: "orphan"})
	if err != nil {
		t.Fatalf("EnqueueTask: %v", err)
	}
	if relay.calls != 1 {
		t.Fatalf("expected one reconcile publish, got %d", relay.calls)
	}
	if !res.Queued || res.TaskID != "orphan-task" {
		t.Fatalf("unexpected reconcile response: %+v", res)
	}
	entry, _ := obx.FindByCallerAndName(context.Background(), "anonymous", "orphan")
	if entry.Status != model.OutboxStatusEnqueued {
		t.Fatalf("pending row should be reconciled to enqueued, got %q", entry.Status)
	}
}

func TestEnqueueTaskReplayPendingFailsWhenQueueDown(t *testing.T) {
	queue := workingQueue()
	queue.pingErr = errors.New("connection refused")
	obx := newMockOutbox()
	relay := &stubRelay{publishErr: errors.New("connection refused")}
	obx.entries[outboxKey("anonymous", "down")] = &model.ExampleTask{
		ID: 12, ExampleID: 120, Caller: "anonymous", Name: "down",
		TaskID: "down-task", Status: model.OutboxStatusPending,
	}
	svc := newEnqueueService(queue, obx, newFakeLocker(), relay)

	_, err := svc.EnqueueTask(context.Background(), &EnqueueExampleTaskReq{Name: "down"})
	assertQueueUnavailable(t, err)
	entry, _ := obx.FindByCallerAndName(context.Background(), "anonymous", "down")
	if entry.Status != model.OutboxStatusPending {
		t.Fatalf("row must stay pending when reconcile publish fails, got %q", entry.Status)
	}
}

func TestEnqueueTaskMissingOutboxWiringFailsLoudly(t *testing.T) {
	queue := workingQueue()
	svc := NewExampleService(&mockExampleRepo{}, queue) // no outbox/relay

	_, err := svc.EnqueueTask(context.Background(), &EnqueueExampleTaskReq{Name: "x"})
	var ec errcode.Error
	if !errors.As(err, &ec) || ec.Code() != errcode.InternalError.Code() {
		t.Fatalf("expected internal error for missing wiring, got %v", err)
	}
}

func TestCreateDatabaseError(t *testing.T) {
	repo := &mockExampleRepo{
		createFunc: func(_ context.Context, _ *model.Example) error {
			return errors.New("connection refused")
		},
	}
	svc := NewExampleService(repo)

	_, err := svc.Create(context.Background(), &CreateExampleReq{Name: "test"})
	if err == nil {
		t.Fatal("expected error")
	}

	var ec errcode.Error
	if !errors.As(err, &ec) {
		t.Fatalf("expected errcode.Error, got %T", err)
	}
	if ec.Code() != errcode.DatabaseError.Code() {
		t.Fatalf("expected code %d, got %d", errcode.DatabaseError.Code(), ec.Code())
	}
}

func TestListSuccess(t *testing.T) {
	examples := []model.Example{
		{ID: 1, Name: "a"},
		{ID: 2, Name: "b"},
	}
	repo := &mockExampleRepo{
		listFunc: func(_ context.Context, _, _ int) ([]model.Example, int64, error) {
			return examples, 2, nil
		},
	}
	svc := NewExampleService(repo)

	res, err := svc.List(context.Background(), &ListExamplesReq{Limit: 10, Offset: 0})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if res.Total != 2 {
		t.Fatalf("expected total 2, got %d", res.Total)
	}
	if len(res.Examples) != 2 {
		t.Fatalf("expected 2 examples, got %d", len(res.Examples))
	}
}

func TestListDefaultLimit(t *testing.T) {
	var capturedLimit int
	repo := &mockExampleRepo{
		listFunc: func(_ context.Context, limit, _ int) ([]model.Example, int64, error) {
			capturedLimit = limit
			return nil, 0, nil
		},
	}
	svc := NewExampleService(repo)

	_, err := svc.List(context.Background(), &ListExamplesReq{Limit: 0})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if capturedLimit != 20 {
		t.Fatalf("expected default limit 20, got %d", capturedLimit)
	}
}

func TestListDatabaseError(t *testing.T) {
	repo := &mockExampleRepo{
		listFunc: func(_ context.Context, _, _ int) ([]model.Example, int64, error) {
			return nil, 0, errors.New("timeout")
		},
	}
	svc := NewExampleService(repo)

	_, err := svc.List(context.Background(), &ListExamplesReq{Limit: 10})
	if err == nil {
		t.Fatal("expected error")
	}

	var ec errcode.Error
	if !errors.As(err, &ec) {
		t.Fatalf("expected errcode.Error, got %T", err)
	}
	if ec.Code() != errcode.DatabaseError.Code() {
		t.Fatalf("expected database error code, got %d", ec.Code())
	}
}

func assertQueueUnavailable(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected error")
	}
	var ec errcode.Error
	if !errors.As(err, &ec) {
		t.Fatalf("expected errcode.Error, got %T", err)
	}
	if ec.Code() != errcode.QueueUnavailable.Code() {
		t.Fatalf("expected queue unavailable code, got %d", ec.Code())
	}
}
