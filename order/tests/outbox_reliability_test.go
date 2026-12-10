package tests

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/rasadov/EcommerceAPI/order/internal"
	"github.com/rasadov/EcommerceAPI/order/models"
	"github.com/rasadov/EcommerceAPI/pkg/reliability"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// openFileTestDB opens a durable file-backed SQLite with a single connection
// (deterministic write serialization for the concurrency assertions).
func openFileTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "order-reliable.db") +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

type testRecordingSink struct {
	mu     sync.Mutex
	events []*reliability.Event
}

func (s *testRecordingSink) Publish(_ context.Context, ev *reliability.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *ev
	cp.Payload = append([]byte(nil), ev.Payload...)
	s.events = append(s.events, &cp)
	return nil
}

func (s *testRecordingSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.events)
}

// TestOrderRepository_OutboxAndGuardedStatus verifies the REAL order
// repository wiring: PutOrder atomically writes purchase outbox events with
// the historical recommender wire format, the relay delivers them, and the
// payment-status update is a one-way guarded transition under concurrency.
func TestOrderRepository_OutboxAndGuardedStatus(t *testing.T) {
	ctx := context.Background()
	db := openFileTestDB(t)
	repo, err := internal.NewPostgresRepository(db)
	require.NoError(t, err)
	defer repo.Close()

	service := internal.NewOrderService(repo, nil)
	order, err := service.PostOrder(ctx, 42, 199.98, []*models.OrderedProduct{
		{ID: "prod-a", Name: "A", Price: 99.99, Quantity: 1},
		{ID: "prod-b", Name: "B", Price: 99.99, Quantity: 1},
	})
	require.NoError(t, err)
	require.NotZero(t, order.ID)

	// Two outbox rows, one per product, in the interaction_events topic.
	store := reliability.NewStore(db)
	var outboxRows []reliability.OutboxRecord
	require.NoError(t, db.Where("topic = ?", "interaction_events").Order("id ASC").Find(&outboxRows).Error)
	require.Len(t, outboxRows, 2)
	expectedProductIDs := []string{"prod-a", "prod-b"}
	for i, row := range outboxRows {
		assert.Equal(t, reliability.OutboxPending, row.Status)
		var event models.Event
		require.NoError(t, json.Unmarshal(row.Payload, &event))
		assert.Equal(t, "purchase", event.Type)
		assert.Equal(t, 42, event.EventData.AccountId)
		assert.Equal(t, expectedProductIDs[i], event.EventData.ProductId)
	}
	// Wire format compatibility with the recommender contract.
	assert.Contains(t, string(outboxRows[0].Payload), `"user_id":42`)
	assert.Contains(t, string(outboxRows[0].Payload), `"product_id":"prod-a"`)

	// Relay the outbox through a recording sink.
	sink := &testRecordingSink{}
	dispatcher := reliability.NewOutboxDispatcher(store, sink, reliability.NewMetrics(),
		reliability.WithOutboxPollInterval(2*time.Millisecond),
	)
	lc := reliability.NewLifecycle(ctx)
	lc.Go(func(context.Context) { dispatcher.Run(lc) })
	require.Eventually(t, func() bool { return sink.count() == 2 }, 10*time.Second, 5*time.Millisecond)
	require.Eventually(t, func() bool {
		c, _ := dispatcher.CountByStatus(ctx)
		return c[reliability.OutboxDone] == 2
	}, 10*time.Second, 5*time.Millisecond)
	report := lc.Shutdown(ctx, 2*time.Second)
	assert.True(t, report.Drained)

	// Guarded status transition under 50 concurrent identical + conflicting
	// callbacks through the real repository method.
	const n = 50
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			status := reliability.StatusPaid
			if i%5 == 0 {
				status = reliability.StatusFailed
			}
			_ = repo.UpdateOrderPaymentStatus(ctx, uint64(order.ID), status)
		}(i)
	}
	close(start)
	wg.Wait()

	var saved models.Order
	require.NoError(t, db.First(&saved, order.ID).Error)
	assert.Contains(t, []string{reliability.StatusPaid, reliability.StatusFailed}, saved.PaymentStatus,
		"exactly one terminal value wins the guarded update")

	// Repeated opposite transitions must never regress.
	for i := 0; i < 20; i++ {
		_ = repo.UpdateOrderPaymentStatus(ctx, uint64(order.ID), reliability.StatusFailed)
		_ = repo.UpdateOrderPaymentStatus(ctx, uint64(order.ID), reliability.StatusPaid)
	}
	require.NoError(t, db.First(&saved, order.ID).Error)
	finalStatus := saved.PaymentStatus
	_ = repo.UpdateOrderPaymentStatus(ctx, uint64(order.ID), reliability.StatusPaid)
	_ = repo.UpdateOrderPaymentStatus(ctx, uint64(order.ID), reliability.StatusFailed)
	require.NoError(t, db.First(&saved, order.ID).Error)
	assert.Equal(t, finalStatus, saved.PaymentStatus, "terminal order status never regresses")

	// Updating a missing order remains a non-error (historical contract).
	assert.NoError(t, repo.UpdateOrderPaymentStatus(ctx, 999999, reliability.StatusPaid))
}
