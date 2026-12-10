package tests

import (
	"context"
	"testing"
	"time"

	"github.com/rasadov/EcommerceAPI/order/internal"
	"github.com/rasadov/EcommerceAPI/order/models"
	"github.com/rasadov/EcommerceAPI/pkg/reliability"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestOrderService_PostOrderLatencyWithoutChannel proves the REAL order
// service write path (service -> transactional PutOrder with outbox rows)
// stays far under the 200ms P95 SLA. After the reliability rework PostOrder
// never touches the event channel: the producer is passed as nil here and no
// send happens on the request path, so channel congestion cannot influence
// the latency. The outbox relay (covered by
// TestOrderRepository_OutboxAndGuardedStatus) delivers the events separately.
func TestOrderService_PostOrderLatencyWithoutChannel(t *testing.T) {
	ctx := context.Background()
	db := openFileTestDB(t)
	repo, err := internal.NewPostgresRepository(db)
	require.NoError(t, err)
	defer repo.Close()

	// nil producer is safe: PostOrder no longer publishes inline.
	service := internal.NewOrderService(repo, nil)

	const n = 300
	hist := reliability.NewHistogram(n)
	for i := 0; i < n; i++ {
		start := time.Now()
		_, err := service.PostOrder(ctx, 1, 9.99, []*models.OrderedProduct{
			{ID: "latency-product", Name: "Latency Product", Price: 9.99, Quantity: 1},
		})
		hist.Observe(time.Since(start))
		require.NoError(t, err)
	}

	summary := hist.Summary()
	t.Logf("real order service PostOrder latency n=%d p50=%s p95=%s p99=%s mean=%s",
		summary.Count, summary.P50, summary.P95, summary.P99, summary.Mean)

	assert.Less(t, summary.P95, 200*time.Millisecond,
		"order API P95 must stay within 200ms even with durable outbox writes")
	assert.Less(t, summary.P99, 500*time.Millisecond, "P99 should also stay bounded")

	// Every order produced its outbox event (one per line) and the order row.
	var orderCount int64
	require.NoError(t, db.Model(&models.Order{}).Count(&orderCount).Error)
	assert.Equal(t, int64(n), orderCount)
	var outboxCount int64
	require.NoError(t, db.Model(&reliability.OutboxRecord{}).
		Where("topic = ?", "interaction_events").Count(&outboxCount).Error)
	assert.Equal(t, int64(n), outboxCount)
}
