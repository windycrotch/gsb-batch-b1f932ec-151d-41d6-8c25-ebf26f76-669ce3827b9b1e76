package harness

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"time"

	"github.com/rasadov/EcommerceAPI/pkg/reliability"
	"gorm.io/gorm"
)

// Runtime is one assembled local instance of the order+payment reliable
// chains. A Runtime can be shut down and a new one opened against the same
// directory to simulate a process restart (durable SQLite + channel JSON).
type Runtime struct {
	Dir string

	DB    *gorm.DB
	Store *reliability.Store
	Stats *reliability.Metrics

	Channel  *FakeProductChannel
	Bus      *FakeEventBus
	Relay    *OrderStatusRelay
	States   *reliability.OrderStateStore
	Orders   *OrderAPI
	Payments *PaymentPipeline
	Syncer   *ProductSyncer

	Outbox      *reliability.OutboxDispatcher
	Compensator *reliability.Compensator
	LC          *reliability.Lifecycle

	CallbackServer *httptest.Server
}

// RuntimeOption customises a Runtime.
type RuntimeOption func(*runtimeConfig)

type runtimeConfig struct {
	pollInterval    time.Duration
	concurrency     int
	taskMaxAttempts int
}

// WithFastPolling uses short poll intervals for tests/demo.
func WithFastPolling(d time.Duration) RuntimeOption {
	return func(c *runtimeConfig) { c.pollInterval = d }
}

// WithWorkerConcurrency sets dispatcher/compensator concurrency.
func WithWorkerConcurrency(n int) RuntimeOption {
	return func(c *runtimeConfig) { c.concurrency = n }
}

// WithTaskMaxAttempts sets the compensation max attempts (0 = forever).
func WithTaskMaxAttempts(n int) RuntimeOption {
	return func(c *runtimeConfig) { c.taskMaxAttempts = n }
}

// NewRuntime opens (or creates) the durable system in dir and wires all
// components. Workers are NOT started until Start is called.
func NewRuntime(ctx context.Context, dir string, opts ...RuntimeOption) (*Runtime, error) {
	cfg := runtimeConfig{pollInterval: 5 * time.Millisecond, concurrency: 8, taskMaxAttempts: 0}
	for _, o := range opts {
		o(&cfg)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	db, err := OpenDB(DBPath(dir, "system"))
	if err != nil {
		return nil, err
	}
	if err := MigrateAll(db); err != nil {
		_ = CloseDB(db)
		return nil, err
	}

	store := reliability.NewStore(db)
	stats := reliability.NewMetrics()

	channel, err := NewFakeProductChannel(dir)
	if err != nil {
		_ = CloseDB(db)
		return nil, err
	}
	bus := NewFakeEventBus()
	states := reliability.NewOrderStateStore(store)
	relay := NewOrderStatusRelay(states)

	router := NewRoutingSink()
	router.Route("interaction_events", bus)
	router.Route("order_status_update", relay)

	outbox := reliability.NewOutboxDispatcher(store, router, stats,
		reliability.WithOutboxPollInterval(cfg.pollInterval),
		reliability.WithOutboxConcurrency(cfg.concurrency),
		reliability.WithOutboxLease(2*time.Second),
	)
	syncer := NewProductSyncer(db, channel, stats)
	comp := reliability.NewCompensator(store, syncer.Handle, stats,
		reliability.WithCompensatorPollInterval(cfg.pollInterval),
		reliability.WithCompensatorConcurrency(cfg.concurrency),
		reliability.WithCompensatorLease(2*time.Second),
	)
	payments := NewPaymentPipeline(store, stats)
	orders := NewOrderAPI(db, store, stats)

	lc := reliability.NewLifecycle(ctx)

	rt := &Runtime{
		Dir:         dir,
		DB:          db,
		Store:       store,
		Stats:       stats,
		Channel:     channel,
		Bus:         bus,
		Relay:       relay,
		States:      states,
		Orders:      orders,
		Payments:    payments,
		Syncer:      syncer,
		Outbox:      outbox,
		Compensator: comp,
		LC:          lc,
	}

	mux := http.NewServeMux()
	mux.Handle("/webhook/payment", payments)
	rt.CallbackServer = httptest.NewServer(mux)
	return rt, nil
}

// Start launches the outbox relay and compensation workers.
func (r *Runtime) Start() {
	r.LC.Go(func(context.Context) { r.Outbox.Run(r.LC) })
	r.LC.Go(func(context.Context) { r.Compensator.Run(r.LC) })
}

// Shutdown gracefully drains workers within timeout and stops the HTTP test
// server. It does NOT close the database; call CloseDB when the runtime is
// discarded (or before reopening the same directory as a restart).
func (r *Runtime) Shutdown(timeout time.Duration) reliability.ShutdownReport {
	rep := r.LC.Shutdown(context.Background(), timeout)
	if r.CallbackServer != nil {
		r.CallbackServer.Close()
	}
	return rep
}

// HardStop cancels workers immediately (crash simulation).
func (r *Runtime) HardStop() {
	r.LC.HardStop()
	if r.CallbackServer != nil {
		r.CallbackServer.Close()
	}
}

// CloseDB closes the underlying database handle.
func (r *Runtime) CloseDB() error { return CloseDB(r.DB) }

// CloseDB closes a gorm handle's underlying sql.DB.
func CloseDB(db *gorm.DB) error {
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// WaitOutboxDrain waits until every outbox row is DONE or DEAD.
func (r *Runtime) WaitOutboxDrain(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for time.Now().Before(deadline) {
		counts, err := r.Outbox.CountByStatus(ctx)
		if err == nil && counts[reliability.OutboxPending] == 0 &&
			counts[reliability.OutboxProcessing] == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return context.DeadlineExceeded
}

// WaitTasksDrain waits until no PENDING/RUNNING compensation tasks remain.
func (r *Runtime) WaitTasksDrain(ctx context.Context, timeout time.Duration) error {
	ctx2, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return r.Compensator.WaitForDrain(ctx2, 2*time.Millisecond)
}

// DataFilePath returns a file inside the runtime dir.
func DataFilePath(dir, name string) string { return filepath.Join(dir, name) }
