package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/dodopayments/dodopayments-go"
	order "github.com/rasadov/EcommerceAPI/order/client"
	"github.com/rasadov/EcommerceAPI/payment/models"
	"github.com/rasadov/EcommerceAPI/pkg/reliability"
	"gorm.io/gorm"
)

// OrderStatusSink relays payment outbox order_status_update events to the
// order service gRPC API. The order side applies the guarded PENDING ->
// PAID/FAILED CAS, so duplicate relay deliveries are harmless.
type OrderStatusSink struct {
	orderClient *order.Client
}

// NewOrderStatusSink creates the relay sink.
func NewOrderStatusSink(orderClient *order.Client) *OrderStatusSink {
	return &OrderStatusSink{orderClient: orderClient}
}

type orderStatusPayload struct {
	OrderID uint64 `json:"order_id"`
	Status  string `json:"status"`
}

// Publish implements reliability.Sink.
func (s *OrderStatusSink) Publish(ctx context.Context, ev *reliability.Event) error {
	var payload orderStatusPayload
	if err := json.Unmarshal(ev.Payload, &payload); err != nil {
		return err
	}
	return s.orderClient.UpdateOrderStatus(ctx, payload.OrderID, payload.Status)
}

// ProductEventApplier applies durable product compensation tasks to the
// payment channel and the local product registry. Every method is safe to
// re-run: creates check the local unique product_id mapping first, updates
// resolve the provider product id from the local mapping, and deletes are
// idempotent.
type ProductEventApplier struct {
	client PaymentClient
	repo   Repository
}

// NewProductEventApplier creates the applier.
func NewProductEventApplier(client PaymentClient, repo Repository) *ProductEventApplier {
	return &ProductEventApplier{client: client, repo: repo}
}

// Handle implements reliability.Handler.
func (a *ProductEventApplier) Handle(ctx context.Context, task *reliability.Task) error {
	var event models.ProductEvent
	if err := json.Unmarshal(task.Payload, &event); err != nil {
		return fmt.Errorf("unmarshal product event: %w", err)
	}
	switch event.Type {
	case "product_created":
		return a.createProduct(ctx, event)
	case "product_updated":
		return a.updateProduct(ctx, event)
	case "product_deleted":
		return a.deleteProduct(ctx, event)
	default:
		return fmt.Errorf("unknown product event type %q", event.Type)
	}
}

func (a *ProductEventApplier) createProduct(ctx context.Context, event models.ProductEvent) error {
	if event.Data.ProductID == nil || event.Data.Name == nil || event.Data.Price == nil {
		return errors.New("invalid product_created event: missing required fields")
	}
	productID := *event.Data.ProductID
	name := *event.Data.Name
	price := int64(*event.Data.Price * 100)

	// Idempotent create: a local mapping means this event was already applied
	// (or the provider call + local save completed). Reconcile instead of
	// registering a second channel product.
	existing, err := a.repo.GetProductByProductID(ctx, productID)
	if err == nil && existing != nil {
		log.Printf("product %s already registered as %s; reconciling update", productID, existing.DodoProductID)
		return a.client.UpdateProduct(ctx, existing.DodoProductID, name, price)
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}

	channelProduct, err := a.client.CreateProduct(ctx, name, price,
		dodopayments.CurrencyUsd, dodopayments.TaxCategoryDigitalProducts, "", productID)
	if err != nil {
		return err
	}
	return a.repo.SaveProduct(ctx, &models.Product{
		ProductID:     productID,
		DodoProductID: channelProduct.ProductID,
		Price:         channelProduct.Price.FixedPrice,
		Currency:      string(channelProduct.Price.Currency),
	})
}

func (a *ProductEventApplier) updateProduct(ctx context.Context, event models.ProductEvent) error {
	if event.Data.ProductID == nil {
		return errors.New("invalid product_updated event: missing product id")
	}
	productID := *event.Data.ProductID
	name := ""
	if event.Data.Name != nil {
		name = *event.Data.Name
	}
	price := int64(0)
	if event.Data.Price != nil {
		price = int64(*event.Data.Price*100 + 0.5)
	}

	local, err := a.repo.GetProductByProductID(ctx, productID)
	if err != nil {
		// Not registered yet (create event may still be pending): the
		// compensation retry will apply the ordered events; surface the error
		// so the task is retried rather than lost.
		return fmt.Errorf("local product %s missing for update: %w", productID, err)
	}
	if err := a.client.UpdateProduct(ctx, local.DodoProductID, name, price); err != nil {
		return err
	}
	// The local payment product mapping stores price (not name); persist a
	// price change so local records stay aligned with the channel.
	if local.Price != price {
		local.Price = price
		return a.repo.UpdateProduct(ctx, local)
	}
	return nil
}

func (a *ProductEventApplier) deleteProduct(ctx context.Context, event models.ProductEvent) error {
	if event.Data.ProductID == nil {
		return errors.New("invalid product_deleted event: missing product id")
	}
	productID := *event.Data.ProductID

	local, err := a.repo.GetProductByProductID(ctx, productID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// Local record already gone: the delete compensation already
		// converged; nothing more to do.
		return nil
	}
	if err != nil {
		return err
	}
	if err := a.client.ArchiveProduct(ctx, local.DodoProductID); err != nil {
		return err
	}
	return a.repo.DeleteProduct(ctx, productID)
}

// WebhookLedger durably records payment callbacks with inbox arbitration, a
// unique transaction row and an order-status outbox event committed together.
type WebhookLedger struct {
	store   *reliability.Store
	metrics *reliability.Metrics
}

// NewWebhookLedger creates the ledger.
func NewWebhookLedger(store *reliability.Store, metrics *reliability.Metrics) *WebhookLedger {
	return &WebhookLedger{store: store, metrics: metrics}
}

// Record applies one parsed callback idempotently. Repeated callbacks with
// the same PaymentId return nil without inserting a second transaction or
// enqueuing a second status event.
func (l *WebhookLedger) Record(ctx context.Context, txn *models.Transaction) error {
	key := txn.PaymentId
	if key == "" {
		return errors.New("webhook transaction missing payment_id")
	}
	canonical := reliability.CanonicalStatus(txn.Status)
	txn.Status = canonical

	// Fast path: the transaction is already durable.
	var existing models.Transaction
	err := l.store.DB.WithContext(ctx).First(&existing, "payment_id = ?", key).Error
	if err == nil {
		l.metrics.Duplicates.Add(1)
		return nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}

	claim, err := l.store.ClaimInbox(ctx, key, "payment_callback", "")
	if err != nil {
		return err
	}
	if !claim.Claimed {
		rec, waitErr := l.store.WaitInboxOutcome(ctx, key, 5*time.Millisecond)
		if waitErr != nil && (rec == nil || rec.Status != reliability.InboxDone) {
			return fmt.Errorf("waiting for concurrent callback %s: %w", key, waitErr)
		}
		if rec != nil && rec.Status == reliability.InboxFailed {
			return fmt.Errorf("callback %s previously failed: %s", key, rec.LastError)
		}
		var prior models.Transaction
		if e := l.store.DB.WithContext(ctx).First(&prior, "payment_id = ?", key).Error; e == nil {
			l.metrics.Duplicates.Add(1)
			return nil
		}
	}

	now := l.store.Clock.Now()
	txn.CreatedAt = now
	err = l.store.WithTx(ctx, func(tx *gorm.DB) error {
		if e := tx.Create(txn).Error; e != nil {
			if reliability.IsDuplicateKey(e) {
				return errDuplicateLedgerTxn
			}
			return e
		}
		payload, _ := json.Marshal(orderStatusPayload{OrderID: txn.OrderId, Status: canonical})
		_, e := reliability.AddEventTx(tx, l.store.Clock, &reliability.Event{
			AggregateType: "order",
			AggregateID:   fmt.Sprintf("%d", txn.OrderId),
			Topic:         "order_status_update",
			Key:           key,
			Payload:       payload,
		}, 0)
		return e
	})
	if errors.Is(err, errDuplicateLedgerTxn) {
		_ = l.store.CompleteInbox(context.Background(), key, key)
		l.metrics.Duplicates.Add(1)
		return nil
	}
	if err != nil {
		_ = l.store.FailInbox(context.Background(), key, err.Error())
		return err
	}
	if err := l.store.CompleteInbox(ctx, key, key); err != nil {
		return err
	}
	l.metrics.Processed.Add(1)
	return nil
}

var errDuplicateLedgerTxn = errors.New("duplicate ledger transaction")

// ReliableStack wires the durable payment chains and their lifecycle.
type ReliableStack struct {
	db          *gorm.DB
	store       *reliability.Store
	metrics     *reliability.Metrics
	lc          *reliability.Lifecycle
	orderClient *order.Client
	client      PaymentClient

	Outbox      *reliability.OutboxDispatcher
	Compensator *reliability.Compensator
	Ledger      *WebhookLedger
}

// NewReliableStack assembles the stack against an already-migrated database.
func NewReliableStack(ctx context.Context, db *gorm.DB, client PaymentClient, repo Repository, orderURL string) (*ReliableStack, error) {
	store := reliability.NewStore(db)
	metrics := reliability.NewMetrics()

	orderClient, err := order.NewClient(orderURL)
	if err != nil {
		return nil, fmt.Errorf("create order client: %w", err)
	}

	outbox := reliability.NewOutboxDispatcher(store, NewOrderStatusSink(orderClient), metrics,
		reliability.WithOutboxPollInterval(100*time.Millisecond),
		reliability.WithOutboxConcurrency(4),
	)
	applier := NewProductEventApplier(client, repo)
	compensator := reliability.NewCompensator(store, applier.Handle, metrics,
		reliability.WithCompensatorPollInterval(50*time.Millisecond),
		reliability.WithCompensatorConcurrency(4),
	)
	lc := reliability.NewLifecycle(ctx)

	return &ReliableStack{
		db:          db,
		store:       store,
		metrics:     metrics,
		lc:          lc,
		orderClient: orderClient,
		client:      client,
		Outbox:      outbox,
		Compensator: compensator,
		Ledger:      NewWebhookLedger(store, metrics),
	}, nil
}

// Start launches the outbox relay and compensation workers.
func (s *ReliableStack) Start() {
	s.lc.Go(func(context.Context) { s.Outbox.Run(s.lc) })
	s.lc.Go(func(context.Context) { s.Compensator.Run(s.lc) })
}

// Shutdown drains workers within timeout and closes the order gRPC client.
func (s *ReliableStack) Shutdown(timeout time.Duration) reliability.ShutdownReport {
	report := s.lc.Shutdown(context.Background(), timeout)
	s.orderClient.Close()
	return report
}

// Metrics exposes the stack counters for observability.
func (s *ReliableStack) Metrics() *reliability.Metrics { return s.metrics }

// WebhookHandler returns the durable idempotent payment webhook HTTP handler.
func (s *ReliableStack) WebhookHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		parser, ok := s.client.(webhookParser)
		if !ok {
			http.Error(w, "webhook parser unavailable", http.StatusInternalServerError)
			return
		}
		txn, err := parser.ParseWebhook(r)
		if err != nil {
			log.Printf("payment webhook rejected: %v", err)
			http.Error(w, "invalid webhook: "+err.Error(), http.StatusBadRequest)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		if err := s.Ledger.Record(ctx, txn); err != nil {
			log.Printf("durable webhook record failed payment_id=%s order=%d: %v", txn.PaymentId, txn.OrderId, err)
			http.Error(w, "webhook processing failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":     "recorded",
			"payment_id": txn.PaymentId,
			"order_id":   txn.OrderId,
		})
	}
}
