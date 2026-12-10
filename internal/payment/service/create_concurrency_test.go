package service

import (
	"context"
	"sync"
	"testing"
	"time"

	identitymodel "gorixpay/internal/identity/model"
	paymentmodel "gorixpay/internal/payment/model"
	"gorixpay/internal/platform/config"
	"gorixpay/internal/platform/database"
)

// Two hundred concurrent identical creates must produce exactly one order row
// and one trade number; every caller observes that same order.
func TestCreateConcurrentIdenticalCommandsConvergeToOneOrder(t *testing.T) {
	db, _, err := database.Open(context.Background(), config.DatabaseConfig{Driver: "sqlite", DSN: "file:create-stress?mode=memory&cache=shared"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&identitymodel.Merchant{}, &paymentmodel.Order{}, &paymentmodel.Attempt{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&identitymodel.Merchant{ID: "merchant-1", DisplayName: "merchant", Status: identitymodel.StatusActive}).Error; err != nil {
		t.Fatal(err)
	}
	service := New(db, time.Now)
	command := CreateCommand{
		MerchantID: "merchant-1", OutTradeNo: "OTN-STRESS", PaymentType: "alipay", Name: "goods", Amount: 100,
		NotifyURL: "https://merchant.example/notify", ReturnURL: "https://merchant.example/return", ClientIP: "127.0.0.1",
	}

	const workers = 200
	var wg sync.WaitGroup
	errs := make([]error, workers)
	tradeNos := make([]string, workers)
	latencies := make([]time.Duration, workers)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			<-start
			begin := time.Now()
			order, _, err := service.Create(context.Background(), command)
			latencies[index] = time.Since(begin)
			errs[index] = err
			tradeNos[index] = order.TradeNo
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d error: %v", i, err)
		}
		if tradeNos[i] == "" || tradeNos[i] != tradeNos[0] {
			t.Fatalf("worker %d trade_no=%q, want %q", i, tradeNos[i], tradeNos[0])
		}
	}
	var count int64
	if err := db.Model(&paymentmodel.Order{}).
		Where("merchant_id = ? AND out_trade_no = ?", "merchant-1", "OTN-STRESS").
		Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("orders=%d, want 1", count)
	}

	sorted := append([]time.Duration{}, latencies...)
	for i := 0; i < len(sorted); i++ {
		for j := i + 1; j < len(sorted); j++ {
			if sorted[j] < sorted[i] {
				sorted[i], sorted[j] = sorted[j], sorted[i]
			}
		}
	}
	if p95 := sorted[int(float64(len(sorted))*0.95)-1]; p95 > 300*time.Millisecond {
		t.Fatalf("P95=%v exceeds 300ms", p95)
	}

	// A repeat with a different business field is rejected, not silently
	// served the old order.
	conflicting := command
	conflicting.Amount = 200
	if _, _, err := service.Create(context.Background(), conflicting); err != ErrIdempotencyConflict {
		t.Fatalf("conflict err=%v, want ErrIdempotencyConflict", err)
	}
}
