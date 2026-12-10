package outbox

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hibiken/asynq"

	"github.com/arixbit/ginblade/internal/model"
)

type fakeStore struct {
	pending  []model.ExampleTask
	marked   []uint64
	recorded []uint64
	markErr  error
	listErr  error
}

func (f *fakeStore) ListPending(_ context.Context, _ time.Time, _ int) ([]model.ExampleTask, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.pending, nil
}

func (f *fakeStore) MarkEnqueued(_ context.Context, id uint64, _ time.Time) error {
	if f.markErr != nil {
		return f.markErr
	}
	f.marked = append(f.marked, id)
	return nil
}

func (f *fakeStore) RecordAttempt(_ context.Context, id uint64, attempts int, _ string) error {
	f.recorded = append(f.recorded, id)
	for i := range f.pending {
		if f.pending[i].ID == id {
			f.pending[i].Attempts = attempts
		}
	}
	return nil
}

type fakePublisher struct {
	available  bool
	pingErr    error
	delivered  map[string]int
	failNext   error
	conflictID string
}

func newFakePublisher() *fakePublisher {
	return &fakePublisher{available: true, delivered: map[string]int{}}
}

func (p *fakePublisher) Available() bool { return p.available }

func (p *fakePublisher) Ping(_ context.Context) error { return p.pingErr }

func (p *fakePublisher) Enqueue(_ context.Context, t *asynq.Task, opts ...asynq.Option) (*asynq.TaskInfo, error) {
	var taskID string
	for _, opt := range opts {
		if opt.Type() == asynq.TaskIDOpt {
			taskID, _ = opt.Value().(string)
		}
	}
	if taskID == p.conflictID {
		return nil, asynq.ErrTaskIDConflict
	}
	if p.failNext != nil {
		return nil, p.failNext
	}
	p.delivered[taskID]++
	return &asynq.TaskInfo{ID: taskID}, nil
}

func TestDeterministicTaskIDStable(t *testing.T) {
	entry := &model.ExampleTask{Caller: "c1", Name: "n1", TaskID: "uuid-1"}
	id1 := DeterministicTaskID(entry)
	id2 := DeterministicTaskID(entry)
	if id1 != id2 {
		t.Fatalf("task id not deterministic: %q vs %q", id1, id2)
	}
	other := &model.ExampleTask{Caller: "c1", Name: "n2", TaskID: "uuid-2"}
	if DeterministicTaskID(other) == id1 {
		t.Fatal("different rows must produce different task ids")
	}
}

func TestRelayPublishesPendingAndMarksEnqueued(t *testing.T) {
	store := &fakeStore{pending: []model.ExampleTask{
		{ID: 1, Caller: "c", Name: "a", TaskID: "t1", Status: model.OutboxStatusPending},
		{ID: 2, Caller: "c", Name: "b", TaskID: "t2", Status: model.OutboxStatusPending},
	}}
	pub := newFakePublisher()
	relay := NewRelay(store, pub, DefaultConfig(), "default")

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	relay.scanOnce(ctx)

	if len(store.marked) != 2 {
		t.Fatalf("marked %d rows, want 2", len(store.marked))
	}
	if len(pub.delivered) != 2 {
		t.Fatalf("delivered %d tasks, want 2", len(pub.delivered))
	}
}

func TestRelayTreatsTaskIDConflictAsSuccess(t *testing.T) {
	entry := model.ExampleTask{ID: 9, Caller: "c", Name: "a", TaskID: "t9", Status: model.OutboxStatusPending}
	store := &fakeStore{pending: []model.ExampleTask{entry}}
	pub := newFakePublisher()
	pub.conflictID = DeterministicTaskID(&entry)
	relay := NewRelay(store, pub, DefaultConfig(), "default")

	relay.scanOnce(context.Background())

	if len(store.marked) != 1 || store.marked[0] != 9 {
		t.Fatalf("conflict should still mark row enqueued, marked=%v", store.marked)
	}
	if len(pub.delivered) != 0 {
		t.Fatalf("conflict must not count as a new delivery, got %d", len(pub.delivered))
	}
}

func TestRelayKeepsRowPendingOnPublishFailure(t *testing.T) {
	entry := model.ExampleTask{ID: 3, Caller: "c", Name: "a", TaskID: "t3", Status: model.OutboxStatusPending}
	store := &fakeStore{pending: []model.ExampleTask{entry}}
	pub := newFakePublisher()
	pub.failNext = errors.New("connection refused")
	relay := NewRelay(store, pub, DefaultConfig(), "default")

	relay.scanOnce(context.Background())

	if len(store.marked) != 0 {
		t.Fatalf("failed publish must not mark enqueued, marked=%v", store.marked)
	}
	if len(store.recorded) != 1 || store.pending[0].Attempts != 1 {
		t.Fatalf("expected one recorded attempt, recorded=%v attempts=%d", store.recorded, store.pending[0].Attempts)
	}
}

func TestRelaySkipsScanWhenQueueUnavailable(t *testing.T) {
	store := &fakeStore{pending: []model.ExampleTask{{ID: 1, Status: model.OutboxStatusPending}}}
	pub := newFakePublisher()
	pub.pingErr = errors.New("redis down")
	relay := NewRelay(store, pub, DefaultConfig(), "default")

	relay.scanOnce(context.Background())

	if len(store.marked) != 0 || len(store.recorded) != 0 {
		t.Fatal("unavailable queue must leave all rows untouched")
	}
}

func TestRelayRunAndStop(t *testing.T) {
	store := &fakeStore{}
	pub := newFakePublisher()
	relay := NewRelay(store, pub, Config{Interval: 5 * time.Millisecond, PendingAge: time.Millisecond, BatchSize: 10}, "default")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		relay.Run(ctx)
		close(done)
	}()

	stopCtx, stopCancel := context.WithTimeout(context.Background(), time.Second)
	defer stopCancel()
	relay.Stop(stopCtx)
	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("relay did not stop within the timeout")
	}
}
