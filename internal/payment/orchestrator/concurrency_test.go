package orchestrator

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	channelrouter "gorixpay/internal/channel/router"
	identitymodel "gorixpay/internal/identity/model"
	paymentmodel "gorixpay/internal/payment/model"
	paymentservice "gorixpay/internal/payment/service"
	"gorixpay/internal/platform/config"
	"gorixpay/internal/platform/database"
	pluginpayment "gorixpay/internal/plugin/payment"

	"gorm.io/gorm"
)

// countingPlugin records how often the channel was really entered.
type countingPlugin struct {
	calls atomic.Int32
	delay time.Duration
	err   error
}

func (plugin *countingPlugin) Metadata() pluginpayment.Metadata {
	return pluginpayment.Metadata{Code: "mock", Name: "mock", Capabilities: []pluginpayment.Capability{pluginpayment.CapabilityPayment}}
}

func (plugin *countingPlugin) CreatePayment(context.Context, pluginpayment.CreateRequest) (pluginpayment.Action, error) {
	plugin.calls.Add(1)
	if plugin.delay > 0 {
		time.Sleep(plugin.delay)
	}
	if plugin.err != nil {
		return pluginpayment.Action{}, plugin.err
	}
	return pluginpayment.Action{Type: pluginpayment.ActionQRCode, URL: "https://pay.example/code"}, nil
}

// Fifty concurrent starts of one order must enter the channel at most once;
// every loser gets either the reused action or the retryable
// ErrOrderNotStartable, never a duplicate channel call.
func TestStartConcurrentClaimsEnterChannelOnce(t *testing.T) {
	db, order := setup(t, "orchestrator-stress")
	plugin := &countingPlugin{delay: 30 * time.Millisecond}
	registry := pluginpayment.NewRegistry()
	if err := registry.Register(plugin); err != nil {
		t.Fatal(err)
	}
	service := New(db, channelrouter.New(db, registry, func(int) (int, error) { return 0, nil }), time.Now)

	const workers = 50
	var wg sync.WaitGroup
	errs := make([]error, workers)
	actions := make([]pluginpayment.Action, workers)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			<-start
			result, err := service.Start(context.Background(), order.TradeNo)
			errs[index] = err
			actions[index] = result.Action
		}(i)
	}
	close(start)
	wg.Wait()

	succeeded := 0
	for i, err := range errs {
		switch {
		case err == nil:
			succeeded++
			if actions[i].Type != pluginpayment.ActionQRCode || actions[i].URL != "https://pay.example/code" {
				t.Fatalf("worker %d reused a wrong action: %+v", i, actions[i])
			}
		case errors.Is(err, ErrOrderNotStartable):
			// retryable refusal, allowed
		default:
			t.Fatalf("worker %d unexpected error: %v", i, err)
		}
	}
	if succeeded == 0 {
		t.Fatal("no start succeeded")
	}
	if calls := plugin.calls.Load(); calls != 1 {
		t.Fatalf("channel entered %d times, want 1", calls)
	}
	var updated paymentmodel.Order
	if err := db.First(&updated, "id = ?", order.ID).Error; err != nil {
		t.Fatal(err)
	}
	if updated.Status != paymentmodel.StatusProcessing {
		t.Fatalf("status=%s, want processing", updated.Status)
	}
}

// A start retried after a successful one replays the stored action instead of
// calling the channel again.
func TestStartReplaysStoredActionForStartedOrder(t *testing.T) {
	db, order := setup(t, "orchestrator-replay")
	plugin := &countingPlugin{}
	registry := pluginpayment.NewRegistry()
	if err := registry.Register(plugin); err != nil {
		t.Fatal(err)
	}
	service := New(db, channelrouter.New(db, registry, func(int) (int, error) { return 0, nil }), time.Now)
	first, err := service.Start(context.Background(), order.TradeNo)
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.Start(context.Background(), order.TradeNo)
	if err != nil {
		t.Fatalf("replay failed: %v", err)
	}
	if second.Action != first.Action || second.Channel.ID != first.Channel.ID {
		t.Fatalf("replay=%+v, want %+v", second, first)
	}
	if calls := plugin.calls.Load(); calls != 1 {
		t.Fatalf("channel entered %d times, want 1", calls)
	}
}

// A channel failure returns the order to pending and a later retry succeeds.
func TestStartFailureReturnsToPendingAndRetrySucceeds(t *testing.T) {
	db, order := setup(t, "orchestrator-retry")
	plugin := &countingPlugin{err: errors.New("upstream down")}
	registry := pluginpayment.NewRegistry()
	if err := registry.Register(plugin); err != nil {
		t.Fatal(err)
	}
	service := New(db, channelrouter.New(db, registry, func(int) (int, error) { return 0, nil }), time.Now)
	if _, err := service.Start(context.Background(), order.TradeNo); err == nil {
		t.Fatal("expected plugin failure")
	}
	var updated paymentmodel.Order
	if err := db.First(&updated, "id = ?", order.ID).Error; err != nil {
		t.Fatal(err)
	}
	if updated.Status != paymentmodel.StatusPending {
		t.Fatalf("status=%s, want pending after channel failure", updated.Status)
	}
	plugin.err = nil
	result, err := service.Start(context.Background(), order.TradeNo)
	if err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if result.Action.Type != pluginpayment.ActionQRCode {
		t.Fatalf("action=%+v", result.Action)
	}
}

// A claim abandoned mid-flight (the process died before recording the plugin
// outcome) must not strand the order in processing: once the claim is stale,
// Start fails the orphaned attempt, returns the order to pending and claims
// it again.
func TestStartRecoversStaleClaim(t *testing.T) {
	db, order := setup(t, "orchestrator-stale")
	plugin := &countingPlugin{}
	registry := pluginpayment.NewRegistry()
	if err := registry.Register(plugin); err != nil {
		t.Fatal(err)
	}
	service := New(db, channelrouter.New(db, registry, func(int) (int, error) { return 0, nil }), time.Now).WithClaimTTL(time.Minute)

	// Simulate the crashed starter: order processing, attempt stuck creating.
	stale := service.now().UTC().Add(-2 * time.Minute)
	if err := db.Model(&paymentmodel.Order{}).Where("id = ?", order.ID).
		Updates(map[string]any{"status": paymentmodel.StatusProcessing, "updated_at": stale}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&paymentmodel.Attempt{
		ID: "attempt-stale", OrderID: order.ID, AttemptNo: 1,
		Status: paymentmodel.AttemptCreating, CreatedAt: stale, UpdatedAt: stale,
	}).Error; err != nil {
		t.Fatal(err)
	}

	result, err := service.Start(context.Background(), order.TradeNo)
	if err != nil {
		t.Fatalf("stale claim not recovered: %v", err)
	}
	if result.Action.Type != pluginpayment.ActionQRCode {
		t.Fatalf("action=%+v", result.Action)
	}
	var updated paymentmodel.Order
	if err := db.First(&updated, "id = ?", order.ID).Error; err != nil {
		t.Fatal(err)
	}
	if updated.Status != paymentmodel.StatusProcessing {
		t.Fatalf("status=%s, want processing", updated.Status)
	}
	var orphaned paymentmodel.Attempt
	if err := db.First(&orphaned, "id = ?", "attempt-stale").Error; err != nil {
		t.Fatal(err)
	}
	if orphaned.Status != paymentmodel.AttemptFailed {
		t.Fatalf("orphaned attempt status=%s, want failed", orphaned.Status)
	}
	if calls := plugin.calls.Load(); calls != 1 {
		t.Fatalf("channel entered %d times, want 1", calls)
	}
}

// A fresh "creating" claim is still owned by a live starter: Start refuses
// with the retryable error instead of recycling the claim underneath it.
func TestStartDoesNotRecycleLiveClaim(t *testing.T) {
	db, order := setup(t, "orchestrator-live")
	plugin := &countingPlugin{}
	registry := pluginpayment.NewRegistry()
	if err := registry.Register(plugin); err != nil {
		t.Fatal(err)
	}
	service := New(db, channelrouter.New(db, registry, func(int) (int, error) { return 0, nil }), time.Now).WithClaimTTL(time.Minute)

	now := service.now().UTC()
	if err := db.Model(&paymentmodel.Order{}).Where("id = ?", order.ID).
		Updates(map[string]any{"status": paymentmodel.StatusProcessing, "updated_at": now}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&paymentmodel.Attempt{
		ID: "attempt-live", OrderID: order.ID, AttemptNo: 1,
		Status: paymentmodel.AttemptCreating, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}

	if _, err := service.Start(context.Background(), order.TradeNo); !errors.Is(err, ErrOrderNotStartable) {
		t.Fatalf("err=%v, want ErrOrderNotStartable", err)
	}
	if calls := plugin.calls.Load(); calls != 0 {
		t.Fatalf("channel entered %d times, want 0", calls)
	}
}

// A payment started before a restart keeps its action: a brand new service
// reading the same database replays the stored attempt without entering the
// channel again.
func TestStartAfterRestartReplaysStoredAction(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "restart.db")
	open := func() *gorm.DB {
		db, _, err := database.Open(context.Background(), config.DatabaseConfig{Driver: "sqlite", DSN: dsn})
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	if err := db.AutoMigrate(&identitymodel.Merchant{}, &paymentmodel.Order{}, &paymentmodel.Attempt{}, &channelrouter.Channel{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&identitymodel.Merchant{ID: "merchant-1", DisplayName: "merchant", Status: identitymodel.StatusActive}).Error; err != nil {
		t.Fatal(err)
	}
	order, _, err := paymentservice.New(db, time.Now).Create(context.Background(), paymentservice.CreateCommand{
		MerchantID: "merchant-1", OutTradeNo: "ORDER-RESTART", PaymentType: "alipay", Name: "test", Amount: 100,
		NotifyURL: "https://merchant.example/notify",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&channelrouter.Channel{ID: "channel-1", Name: "mock", PluginCode: "mock", PaymentType: "alipay", Priority: 1, Weight: 100, Status: channelrouter.StatusActive}).Error; err != nil {
		t.Fatal(err)
	}
	plugin := &countingPlugin{}
	registry := pluginpayment.NewRegistry()
	if err := registry.Register(plugin); err != nil {
		t.Fatal(err)
	}
	first, err := New(db, channelrouter.New(db, registry, func(int) (int, error) { return 0, nil }), time.Now).Start(context.Background(), order.TradeNo)
	if err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := db.DB(); err == nil {
		_ = sqlDB.Close()
	}

	// "Restart": new connection, new service, new plugin registry.
	restarted := open()
	if sqlDB, err := restarted.DB(); err == nil {
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	restartedPlugin := &countingPlugin{}
	restartedRegistry := pluginpayment.NewRegistry()
	if err := restartedRegistry.Register(restartedPlugin); err != nil {
		t.Fatal(err)
	}
	second, err := New(restarted, channelrouter.New(restarted, restartedRegistry, func(int) (int, error) { return 0, nil }), time.Now).Start(context.Background(), order.TradeNo)
	if err != nil {
		t.Fatalf("start after restart failed: %v", err)
	}
	if second.Action != first.Action {
		t.Fatalf("action after restart=%+v, want %+v", second.Action, first.Action)
	}
	if calls := restartedPlugin.calls.Load(); calls != 0 {
		t.Fatalf("channel entered %d times after restart, want 0", calls)
	}
}
