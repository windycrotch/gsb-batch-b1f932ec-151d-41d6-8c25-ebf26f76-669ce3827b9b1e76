package tests

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/dodopayments/dodopayments-go"
	"github.com/glebarez/sqlite"
	"github.com/rasadov/EcommerceAPI/payment/internal"
	"github.com/rasadov/EcommerceAPI/payment/models"
	"github.com/rasadov/EcommerceAPI/pkg/reliability"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openPaymentFileDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "payment-reliable.db") +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

type paymentTestSink struct {
	mu      sync.Mutex
	keys    []string
	payload [][]byte
}

func (s *paymentTestSink) Publish(_ context.Context, ev *reliability.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys = append(s.keys, ev.Key)
	s.payload = append(s.payload, append([]byte(nil), ev.Payload...))
	return nil
}

func (s *paymentTestSink) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.keys)
}

func paymentStrPtr(s string) *string     { return &s }
func paymentPricePtr(p float64) *float64 { return &p }

// TestReliableWebhookLedger_ConcurrentIdempotency drives the REAL payment
// WebhookLedger (inbox arbitration + unique transaction + outbox event) with
// 50 concurrent identical callbacks plus sequential replays.
func TestReliableWebhookLedger_ConcurrentIdempotency(t *testing.T) {
	ctx := context.Background()
	db := openPaymentFileDB(t)
	repo, err := internal.NewPostgresRepository(db)
	require.NoError(t, err)
	defer repo.Close()

	store := reliability.NewStore(db)
	metrics := reliability.NewMetrics()
	ledger := internal.NewWebhookLedger(store, metrics)

	sink := &paymentTestSink{}
	dispatcher := reliability.NewOutboxDispatcher(store, sink, metrics,
		reliability.WithOutboxPollInterval(2*time.Millisecond))
	lc := reliability.NewLifecycle(ctx)
	lc.Go(func(context.Context) { dispatcher.Run(lc) })

	const n = 50
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			txn := &models.Transaction{
				OrderId: 101, UserId: 9, CustomerId: "cus-9",
				PaymentId: "PAY-LED-CONC", TotalPrice: 19999, Currency: "USD",
				Status: models.Success.String(),
			}
			_ = ledger.Record(ctx, txn)
		}()
	}
	close(start)
	wg.Wait()

	// Sequential replays of the same callback.
	for i := 0; i < 10; i++ {
		txn := &models.Transaction{
			OrderId: 101, UserId: 9, CustomerId: "cus-9",
			PaymentId: "PAY-LED-CONC", TotalPrice: 19999, Currency: "USD",
			Status: models.Success.String(),
		}
		require.NoError(t, ledger.Record(ctx, txn))
	}

	var txCount int64
	require.NoError(t, db.Model(&models.Transaction{}).Where("payment_id = ?", "PAY-LED-CONC").Count(&txCount).Error)
	assert.Equal(t, int64(1), txCount)

	require.Eventually(t, func() bool { return sink.len() == 1 }, 10*time.Second, 5*time.Millisecond)
	assert.Equal(t, "PAY-LED-CONC", sink.keys[0])
	var statusPayload map[string]any
	require.NoError(t, json.Unmarshal(sink.payload[0], &statusPayload))
	assert.EqualValues(t, 101, statusPayload["order_id"])
	assert.Equal(t, reliability.StatusPaid, statusPayload["status"])

	require.Eventually(t, func() bool {
		c, _ := dispatcher.CountByStatus(ctx)
		return c[reliability.OutboxDone] == 1
	}, 10*time.Second, 5*time.Millisecond)

	report := lc.Shutdown(ctx, 2*time.Second)
	assert.True(t, report.Drained)
	assert.Equal(t, int64(n+10-1), metrics.Snapshot().Duplicates)
}

// TestReliableProductApplier_ReplayIdempotent exercises the REAL
// ProductEventApplier + real SQLite repository + compensation worker. The
// provider create is expected exactly once; two explicit DONE-task replays
// must take the local-mapping reconciliation path (Update) and never create a
// second channel product or local row.
func TestReliableProductApplier_ReplayIdempotent(t *testing.T) {
	ctx := context.Background()
	db := openPaymentFileDB(t)
	repo, err := internal.NewPostgresRepository(db)
	require.NoError(t, err)
	defer repo.Close()

	mockClient := new(MockPaymentClient)
	dodoProduct := &dodopayments.Product{
		ProductID: "dodo-p-rel-1",
		Price: dodopayments.Price{
			FixedPrice: 999,
			Currency:   dodopayments.CurrencyUsd,
		},
	}
	mockClient.On("CreateProduct", mock.Anything, "Reliable Camera", int64(999),
		dodopayments.CurrencyUsd, dodopayments.TaxCategoryDigitalProducts, "", "P-REL-1").
		Return(dodoProduct, nil).Once()
	// Two explicit replays find the local mapping and reconcile via Update.
	mockClient.On("UpdateProduct", mock.Anything, "dodo-p-rel-1", "Reliable Camera", int64(999)).
		Return(nil).Times(2)

	applier := internal.NewProductEventApplier(mockClient, repo)
	store := reliability.NewStore(db)
	comp := reliability.NewCompensator(store, applier.Handle, reliability.NewMetrics(),
		reliability.WithCompensatorPollInterval(2*time.Millisecond),
		reliability.WithCompensatorConcurrency(1),
	)
	lc := reliability.NewLifecycle(ctx)
	lc.Go(func(context.Context) { comp.Run(lc) })

	ev := models.ProductEvent{
		Type: "product_created",
		Data: models.ProductEventData{
			ProductID: paymentStrPtr("P-REL-1"),
			Name:      paymentStrPtr("Reliable Camera"),
			Price:     paymentPricePtr(9.99),
		},
	}
	payload, err := json.Marshal(ev)
	require.NoError(t, err)
	task, _, err := comp.Enqueue(ctx, "pe:P-REL-1:v1", ev.Type, payload, 0)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		var got reliability.Task
		if e := db.First(&got, task.ID).Error; e != nil {
			return false
		}
		return got.Status == reliability.TaskDone
	}, 10*time.Second, 5*time.Millisecond)

	// Replay the DONE task twice, waiting for each replay to settle before
	// issuing the next so each apply is observed independently.
	replayAndSettle := func() {
		_, err := comp.Replay(ctx, task.ID)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			var got reliability.Task
			if e := db.First(&got, task.ID).Error; e != nil {
				return false
			}
			return got.Status == reliability.TaskDone
		}, 10*time.Second, 5*time.Millisecond)
	}
	replayAndSettle()
	replayAndSettle()

	var localCount int64
	require.NoError(t, db.Model(&models.Product{}).Where("product_id = ?", "P-REL-1").Count(&localCount).Error)
	assert.Equal(t, int64(1), localCount)
	var saved models.Product
	require.NoError(t, db.Where("product_id = ?", "P-REL-1").First(&saved).Error)
	assert.Equal(t, "dodo-p-rel-1", saved.DodoProductID)
	assert.Equal(t, int64(999), saved.Price)

	mockClient.AssertExpectations(t)

	report := lc.Shutdown(ctx, 2*time.Second)
	assert.True(t, report.Drained)
}
