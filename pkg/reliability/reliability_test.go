package reliability_test

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/rasadov/EcommerceAPI/pkg/reliability"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func newTestStore(t *testing.T) (*reliability.Store, *gorm.DB) {
	t.Helper()
	dir := t.TempDir()
	dsn := filepath.Join(dir, "core.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, reliability.Migrate(db))
	return reliability.NewStore(db), db
}

// countingSink records deliveries and can fail/stall.
type countingSink struct {
	mu        sync.Mutex
	delivered []string
	failFirst atomic.Int32
	delay     time.Duration
}

func newCountingSink(failFirst int32) *countingSink {
	s := &countingSink{}
	s.failFirst.Store(failFirst)
	return s
}

func (s *countingSink) Publish(ctx context.Context, ev *reliability.Event) error {
	if s.delay > 0 {
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if n := s.failFirst.Add(-1); n >= 0 {
		return fmt.Errorf("channel temporarily unavailable")
	}
	s.mu.Lock()
	s.delivered = append(s.delivered, ev.Key)
	s.mu.Unlock()
	return nil
}

func (s *countingSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.delivered)
}

func TestOrderStateMachine_ConcurrentTransitionsExactlyOnce(t *testing.T) {
	store, _ := newTestStore(t)
	states := reliability.NewOrderStateStore(store)
	ctx := context.Background()
	require.NoError(t, states.EnsurePending(ctx, 42))

	const n = 50
	var wins atomic.Int64
	winnerStatus := make(chan string, 1)
	var wg sync.WaitGroup
	errs := make(chan error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			target := reliability.StatusPaid
			if i%7 == 0 {
				target = reliability.StatusFailed // conflicting terminal callback
			}
			changed, cur, err := states.Transition(ctx, 42, target, fmt.Sprintf("cb-%d", i))
			if err != nil {
				errs <- err
				return
			}
			if changed {
				wins.Add(1)
				winnerStatus <- cur.Status
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	final, err := states.Get(ctx, 42)
	require.NoError(t, err)
	assert.Contains(t, []string{reliability.StatusPaid, reliability.StatusFailed}, final.Status)
	assert.Equal(t, int64(1), wins.Load(), "exactly one concurrent CAS wins")
	select {
	case ws := <-winnerStatus:
		assert.Equal(t, final.Status, ws, "the sole winner recorded the final state")
	default:
		t.Fatal("no winner recorded")
	}

	// A later conflicting transition must never regress.
	changed, _, err := states.Transition(ctx, 42, reliability.StatusFailed, "late")
	require.NoError(t, err)
	assert.False(t, changed)
	final2, _ := states.Get(ctx, 42)
	assert.Equal(t, final.Status, final2.Status)
}

func TestInbox_ConcurrentClaimSingleWinner(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	const n = 50
	var winners atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, err := store.ClaimInbox(ctx, "pay-xyz", "payment_callback", "hash")
			require.NoError(t, err)
			if res.Claimed {
				winners.Add(1)
				require.NoError(t, store.CompleteInbox(ctx, "pay-xyz", "tx-1"))
			} else {
				rec, err := store.WaitInboxOutcome(ctx, "pay-xyz", time.Millisecond)
				require.NoError(t, err)
				assert.Equal(t, reliability.InboxDone, rec.Status)
			}
		}()
	}
	close(start)
	wg.Wait()
	assert.Equal(t, int64(1), winners.Load())

	rec, err := store.ClaimInbox(ctx, "pay-xyz", "payment_callback", "hash")
	require.NoError(t, err)
	assert.False(t, rec.Claimed)
	assert.Equal(t, reliability.InboxDone, rec.Existing.Status)
}

func TestOutbox_DeliversWithRetryAndReplay(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	sink := newCountingSink(3)
	metrics := reliability.NewMetrics()
	d := reliability.NewOutboxDispatcher(store, sink, metrics,
		reliability.WithOutboxPollInterval(2*time.Millisecond),
		reliability.WithOutboxConcurrency(2),
	)
	lc := reliability.NewLifecycle(ctx)
	lc.Go(func(context.Context) { d.Run(lc) })

	_, err := d.AddEvent(ctx, &reliability.Event{Topic: "t", Key: "k1", Payload: []byte("a")})
	require.NoError(t, err)

	require.Eventually(t, func() bool { return sink.count() == 1 }, 5*time.Second, 5*time.Millisecond)
	require.Eventually(t, func() bool {
		return metrics.Snapshot().Published == 1
	}, 5*time.Second, 5*time.Millisecond)
	snap := metrics.Snapshot()
	assert.Equal(t, int64(1), snap.Published)
	assert.GreaterOrEqual(t, snap.Retried, int64(1))

	require.Eventually(t, func() bool {
		counts, err := d.CountByStatus(ctx)
		return err == nil && counts[reliability.OutboxDone] == 1
	}, 5*time.Second, 5*time.Millisecond)
	counts, err := d.CountByStatus(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(1), counts[reliability.OutboxDone])

	rep := lc.Shutdown(ctx, 2*time.Second)
	assert.True(t, rep.Drained, "outbox shutdown drained: %+v", rep)
}

func TestCompensator_IdempotentReplay(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	var applies atomic.Int32
	h := func(ctx context.Context, task *reliability.Task) error {
		applies.Add(1)
		return nil
	}
	metrics := reliability.NewMetrics()
	c := reliability.NewCompensator(store, h, metrics,
		reliability.WithCompensatorPollInterval(2*time.Millisecond),
		reliability.WithCompensatorConcurrency(1),
	)
	lc := reliability.NewLifecycle(ctx)
	lc.Go(func(context.Context) { c.Run(lc) })

	task, created, err := c.Enqueue(ctx, "evt-1", "product_created", []byte("{}"), 0)
	require.NoError(t, err)
	assert.True(t, created)
	_, created2, err := c.Enqueue(ctx, "evt-1", "product_created", []byte("{}"), 0)
	require.NoError(t, err)
	assert.False(t, created2, "duplicate event key is not enqueued twice")

	require.Eventually(t, func() bool {
		counts, _ := c.CountByStatus(ctx)
		return counts[reliability.TaskDone] == 1
	}, 5*time.Second, 5*time.Millisecond)

	// Explicit replay of the DONE task: handler runs again, but the handler
	// (and in the real system the channel upsert) is idempotent.
	n, err := c.Replay(ctx, task.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
	require.Eventually(t, func() bool {
		counts, _ := c.CountByStatus(ctx)
		return counts[reliability.TaskDone] == 1
	}, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, int32(2), applies.Load())

	rep := lc.Shutdown(ctx, 2*time.Second)
	assert.True(t, rep.Drained)
}

func TestLifecycle_ShutdownWithinDeadline(t *testing.T) {
	lc := reliability.NewLifecycle(context.Background())
	for i := 0; i < 10; i++ {
		lc.Go(func(ctx context.Context) {
			select {
			case <-time.After(20 * time.Millisecond):
			case <-ctx.Done():
			}
		})
	}
	rep := lc.Shutdown(context.Background(), time.Second)
	assert.True(t, rep.Drained)
	assert.Less(t, rep.Elapsed, 5*time.Second)
}

func TestBackoff_CappedAndMonotonic(t *testing.T) {
	assert.Equal(t, 10*time.Millisecond, reliability.ExponentialBackoff(1, 10*time.Millisecond, time.Second))
	assert.Equal(t, 80*time.Millisecond, reliability.ExponentialBackoff(4, 10*time.Millisecond, time.Second))
	assert.Equal(t, time.Second, reliability.ExponentialBackoff(20, 10*time.Millisecond, time.Second))
}
