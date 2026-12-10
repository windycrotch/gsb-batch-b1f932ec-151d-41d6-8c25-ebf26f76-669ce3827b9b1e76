package harness

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/rasadov/EcommerceAPI/pkg/reliability"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ---- Event shapes (wire-compatible with payment/models.ProductEvent and
// order/models.Event; the extra event_id is optional and backward compatible).

// ProductEventData mirrors payment/models.ProductEventData.
type ProductEventData struct {
	ProductID   *string  `json:"product_id"`
	Name        *string  `json:"name"`
	Description *string  `json:"description"`
	Price       *float64 `json:"price"`
	AccountID   *int     `json:"accountID,omitempty"`
}

// ProductEvent mirrors payment/models.ProductEvent.
type ProductEvent struct {
	Type    string           `json:"type"`
	Data    ProductEventData `json:"data"`
	EventID string           `json:"event_id,omitempty"`
}

// PurchaseEvent is the order -> recommender event (order/models.Event).
type PurchaseEvent struct {
	Type      string            `json:"type"`
	EventData PurchaseEventData `json:"data"`
}

// PurchaseEventData mirrors order/models.EventData.
type PurchaseEventData struct {
	AccountID int    `json:"accountId"`
	ProductID string `json:"productId"`
}

// OrderStatusEvent is the payment -> order relay payload.
type OrderStatusEvent struct {
	OrderID uint64 `json:"order_id"`
	Status  string `json:"status"`
}

// ProductEventKey returns a deterministic idempotency key for an event.
// Identical events (same type/product/content) collapse to one key; distinct
// content (e.g. two different price updates) gets distinct keys.
func ProductEventKey(ev ProductEvent) string {
	raw, _ := json.Marshal(ev)
	sum := sha256.Sum256(raw)
	pid := ""
	if ev.Data.ProductID != nil {
		pid = *ev.Data.ProductID
	}
	return fmt.Sprintf("pe:%s:%s:%s", ev.Type, pid, hex.EncodeToString(sum[:])[:12])
}

func strPtr(s string) *string     { return &s }
func pricePtr(p float64) *float64 { return &p }

// NewProductEvent is a test helper.
func NewProductEvent(typ, productID, name string, price float64) ProductEvent {
	return ProductEvent{
		Type: typ,
		Data: ProductEventData{
			ProductID:   strPtr(productID),
			Name:        strPtr(name),
			Price:       pricePtr(price),
			Description: strPtr("reference product"),
		},
	}
}

// ---- Product sync (payment service side) ---------------------------------

// ProductSyncer applies product events to the fake payment channel and the
// local product table. Its Handle method is a reliability.Handler and is
// idempotent under replay.
type ProductSyncer struct {
	db      *gorm.DB
	channel *FakeProductChannel
	metrics *reliability.Metrics
	applies atomic.Int64
}

// NewProductSyncer creates the syncer.
func NewProductSyncer(db *gorm.DB, channel *FakeProductChannel, metrics *reliability.Metrics) *ProductSyncer {
	return &ProductSyncer{db: db, channel: channel, metrics: metrics}
}

// ApplyCount returns how many times the handler body ran (including replays).
func (s *ProductSyncer) ApplyCount() int64 { return s.applies.Load() }

// Handle implements reliability.Handler.
func (s *ProductSyncer) Handle(ctx context.Context, task *reliability.Task) error {
	var ev ProductEvent
	if err := json.Unmarshal(task.Payload, &ev); err != nil {
		return fmt.Errorf("unmarshal product event: %w", err)
	}
	if ev.Data.ProductID == nil {
		return errors.New("product event missing product_id")
	}
	pid := *ev.Data.ProductID
	s.applies.Add(1)

	switch ev.Type {
	case "product_created", "product_updated":
		name := ""
		if ev.Data.Name != nil {
			name = *ev.Data.Name
		}
		price := int64(0)
		if ev.Data.Price != nil {
			price = int64(*ev.Data.Price*100 + 0.5) // dollars -> cents
		}
		cp, err := s.channel.EnsureProduct(ctx, pid, name, price)
		if err != nil {
			return fmt.Errorf("channel upsert product %s: %w", pid, err)
		}
		now := time.Now().UTC()
		rec := LocalProduct{
			ProductID:     pid,
			DodoProductID: cp.ChannelID,
			Name:          name,
			Price:         price,
			Currency:      "USD",
			Status:        "active",
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		if err := s.db.WithContext(ctx).Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "product_id"}},
			DoUpdates: clause.AssignmentColumns([]string{
				"dodo_product_id", "name", "price", "currency", "status", "updated_at",
			}),
		}).Create(&rec).Error; err != nil {
			return fmt.Errorf("upsert local product %s: %w", pid, err)
		}
		return nil

	case "product_deleted":
		if err := s.channel.ArchiveProduct(ctx, pid); err != nil {
			return fmt.Errorf("channel archive product %s: %w", pid, err)
		}
		if err := s.db.WithContext(ctx).Where("product_id = ?", pid).Delete(&LocalProduct{}).Error; err != nil {
			return fmt.Errorf("delete local product %s: %w", pid, err)
		}
		return nil

	default:
		return fmt.Errorf("unknown product event type %q", ev.Type)
	}
}

// ReconcileReport describes channel vs local consistency.
type ReconcileReport struct {
	InSync           bool
	LocalCount       int
	ChannelActive    int
	MissingInChannel []string
	MissingInLocal   []string
	PriceMismatch    []string
}

// Reconcile compares the local product table with the active channel
// products and returns the drift (empty when converged).
func (s *ProductSyncer) Reconcile(ctx context.Context) (*ReconcileReport, error) {
	var local []LocalProduct
	if err := s.db.WithContext(ctx).Find(&local).Error; err != nil {
		return nil, err
	}
	channel := s.channel.ActiveProducts()
	rep := &ReconcileReport{LocalCount: len(local), ChannelActive: len(channel)}

	localByID := map[string]LocalProduct{}
	for _, p := range local {
		localByID[p.ProductID] = p
		if cp, ok := channel[p.ProductID]; !ok {
			rep.MissingInChannel = append(rep.MissingInChannel, p.ProductID)
		} else if cp.Price != p.Price {
			rep.PriceMismatch = append(rep.PriceMismatch, fmt.Sprintf("%s(local=%d,channel=%d)", p.ProductID, p.Price, cp.Price))
		}
	}
	for pid := range channel {
		if _, ok := localByID[pid]; !ok {
			rep.MissingInLocal = append(rep.MissingInLocal, pid)
		}
	}
	rep.InSync = len(rep.MissingInChannel) == 0 &&
		len(rep.MissingInLocal) == 0 && len(rep.PriceMismatch) == 0
	return rep, nil
}

// ---- Payment callback pipeline (payment service side) --------------------

// Callback is the normalized payment webhook input.
type Callback struct {
	PaymentID  string `json:"payment_id"`
	OrderID    uint64 `json:"order_id"`
	UserID     uint64 `json:"user_id"`
	CustomerID string `json:"customer_id"`
	Amount     int64  `json:"amount"`
	Currency   string `json:"currency"`
	Status     string `json:"status"` // provider string or canonical
}

func canonicalCallbackHash(cb Callback) string {
	cb.Status = reliability.CanonicalStatus(cb.Status)
	raw, _ := json.Marshal(cb)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:16]
}

// PaymentPipeline implements idempotent webhook intake: inbox arbitration,
// unique transaction ledger, and a durable order-status outbox event.
type PaymentPipeline struct {
	store   *reliability.Store
	metrics *reliability.Metrics
}

// NewPaymentPipeline creates the pipeline.
func NewPaymentPipeline(store *reliability.Store, metrics *reliability.Metrics) *PaymentPipeline {
	return &PaymentPipeline{store: store, metrics: metrics}
}

var errTransactionDuplicate = errors.New("transaction duplicate")

// Handle applies one callback idempotently. Repeated identical callbacks
// return the same stored transaction and are counted as duplicates.
func (p *PaymentPipeline) Handle(ctx context.Context, cb Callback) (*reliability.TransactionRecord, error) {
	canonical := reliability.CanonicalStatus(cb.Status)
	cb.Status = canonical

	// Fast path: the transaction already exists (any earlier delivery).
	var existing reliability.TransactionRecord
	err := p.store.DB.WithContext(ctx).First(&existing, "payment_id = ?", cb.PaymentID).Error
	if err == nil {
		p.metrics.Duplicates.Add(1)
		return &existing, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}

	key := cb.PaymentID
	claim, err := p.store.ClaimInbox(ctx, key, "payment_callback", canonicalCallbackHash(cb))
	if err != nil {
		return nil, err
	}
	if !claim.Claimed {
		// Concurrent duplicate: wait for the winner to finish, then return
		// the durable transaction (idempotent response).
		rec, waitErr := p.store.WaitInboxOutcome(ctx, key, 2*time.Millisecond)
		if waitErr != nil && (rec == nil || rec.Status != reliability.InboxDone) {
			return nil, fmt.Errorf("waiting for in-flight callback %s: %w", key, waitErr)
		}
		if rec != nil && rec.Status == reliability.InboxFailed {
			return nil, fmt.Errorf("callback %s previously failed: %s", key, rec.LastError)
		}
		var tx reliability.TransactionRecord
		if e := p.store.DB.WithContext(ctx).First(&tx, "payment_id = ?", key).Error; e == nil {
			p.metrics.Duplicates.Add(1)
			return &tx, nil
		}
	}

	now := p.store.Clock.Now()
	txn := &reliability.TransactionRecord{
		PaymentID:  cb.PaymentID,
		OrderID:    cb.OrderID,
		UserID:     cb.UserID,
		CustomerID: cb.CustomerID,
		Amount:     cb.Amount,
		Currency:   cb.Currency,
		Status:     canonical,
		EventKey:   key,
		CreatedAt:  now,
	}

	err = p.store.WithTx(ctx, func(tx *gorm.DB) error {
		if e := tx.Create(txn).Error; e != nil {
			if reliability.IsDuplicateKey(e) {
				return errTransactionDuplicate
			}
			return e
		}
		payload, _ := json.Marshal(OrderStatusEvent{OrderID: cb.OrderID, Status: canonical})
		_, e := reliability.AddEventTx(tx, p.store.Clock, &reliability.Event{
			AggregateType: "order",
			AggregateID:   fmt.Sprintf("%d", cb.OrderID),
			Topic:         "order_status_update",
			Key:           key,
			Payload:       payload,
		}, 0)
		return e
	})
	if errors.Is(err, errTransactionDuplicate) {
		_ = p.store.CompleteInbox(context.Background(), key, key)
		var tx reliability.TransactionRecord
		if e := p.store.DB.WithContext(ctx).First(&tx, "payment_id = ?", key).Error; e != nil {
			return nil, e
		}
		p.metrics.Duplicates.Add(1)
		return &tx, nil
	}
	if err != nil {
		_ = p.store.FailInbox(context.Background(), key, err.Error())
		return nil, err
	}
	if err := p.store.CompleteInbox(ctx, key, key); err != nil {
		return nil, err
	}
	p.metrics.Processed.Add(1)
	return txn, nil
}

// ServeHTTP adapts the pipeline to an HTTP webhook endpoint.
func (p *PaymentPipeline) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var cb Callback
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cb); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	tx, err := p.Handle(ctx, cb)
	if err != nil {
		http.Error(w, "callback processing failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(tx)
}

// ---- Order API (order service side) --------------------------------------

// OrderLine is one requested product line.
type OrderLine struct {
	ProductID string  `json:"product_id"`
	Quantity  uint32  `json:"quantity"`
	Price     float64 `json:"price"`
}

// PlaceOrderRequest is the order creation input.
type PlaceOrderRequest struct {
	AccountID  uint64      `json:"account_id"`
	TotalPrice float64     `json:"total_price"`
	Products   []OrderLine `json:"products"`
}

// OrderAPI is the order service write path with the transactional outbox.
// The request path only touches the local database; the event channel is
// never on the critical path.
type OrderAPI struct {
	db      *gorm.DB
	store   *reliability.Store
	metrics *reliability.Metrics
}

// NewOrderAPI creates the order API.
func NewOrderAPI(db *gorm.DB, store *reliability.Store, metrics *reliability.Metrics) *OrderAPI {
	return &OrderAPI{db: db, store: store, metrics: metrics}
}

// PlaceOrder persists the order, its lines, the PENDING state and one
// purchase outbox event per line in a single transaction. It records the
// handler latency for P95 reporting.
func (a *OrderAPI) PlaceOrder(ctx context.Context, req PlaceOrderRequest) (*OrderRecord, error) {
	start := time.Now()
	defer func() { a.metrics.ObserveOrderLatency(time.Since(start)) }()

	now := a.store.Clock.Now()
	order := &OrderRecord{
		AccountID:  req.AccountID,
		TotalPrice: req.TotalPrice,
		Status:     reliability.StatusPending,
		CreatedAt:  now,
	}
	err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(order).Error; err != nil {
			return err
		}
		state := &reliability.OrderStateRecord{OrderID: order.ID, Status: reliability.StatusPending, UpdatedAt: now}
		if err := tx.Create(state).Error; err != nil && !reliability.IsDuplicateKey(err) {
			return err
		}
		for _, line := range req.Products {
			if err := tx.Create(&OrderItemRecord{
				OrderID:   order.ID,
				ProductID: line.ProductID,
				Quantity:  line.Quantity,
			}).Error; err != nil {
				return err
			}
			payload, _ := json.Marshal(PurchaseEvent{
				Type: "purchase",
				EventData: PurchaseEventData{
					AccountID: int(req.AccountID),
					ProductID: line.ProductID,
				},
			})
			if _, err := reliability.AddEventTx(tx, a.store.Clock, &reliability.Event{
				AggregateType: "order",
				AggregateID:   fmt.Sprintf("%d", order.ID),
				Topic:         "interaction_events",
				Key:           fmt.Sprintf("%d:%s", order.ID, line.ProductID),
				Payload:       payload,
			}, 0); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return order, nil
}

// CountOrders returns the number of persisted orders.
func (a *OrderAPI) CountOrders(ctx context.Context) (int64, error) {
	var n int64
	err := a.db.WithContext(ctx).Model(&OrderRecord{}).Count(&n).Error
	return n, err
}
