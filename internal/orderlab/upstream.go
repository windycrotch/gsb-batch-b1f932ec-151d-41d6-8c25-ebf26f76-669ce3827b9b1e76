// Package orderlab provides a deterministic in-process simulated broker
// upstream for repeatable order-convergence verification. It implements the
// stable broker.Broker interface plus the optional order lookup capabilities
// the gateway uses for failure reconciliation, and records every downstream
// operation with timestamps and counters so dispatch counts and per-order
// serialization can be asserted.
package orderlab

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/smallfish06/krsec/pkg/broker"
)

// PlaceMode controls how the simulated PlaceOrder behaves.
type PlaceMode int32

const (
	// ModeNormal applies Latency and then commits the order.
	ModeNormal PlaceMode = iota
	// ModeReject applies Latency and then returns a definitive upstream
	// business rejection (nothing is committed).
	ModeReject
	// ModeLostResponse commits the order immediately (the broker accepted
	// it) but delays the response past the caller's deadline, then returns
	// the context error. This models "request reached the broker, response
	// was lost / caller timed out".
	ModeLostResponse
	// ModeStall blocks until the caller context is canceled and never
	// commits, modeling a stuck connection before broker processing.
	ModeStall
)

// Event is one recorded upstream order operation interval.
type Event struct {
	Kind    string    `json:"kind"`
	OrderID string    `json:"order_id"`
	Start   time.Time `json:"start"`
	End     time.Time `json:"end"`
	Err     string    `json:"err,omitempty"`
}

// Order is the simulator's authoritative order record.
type Order struct {
	ID        string              `json:"order_id"`
	ClientID  string              `json:"client_order_id,omitempty"`
	Account   string              `json:"account_id"`
	Request   broker.OrderRequest `json:"request"`
	Result    broker.OrderResult  `json:"result"`
	CreatedAt time.Time           `json:"created_at"`
	UpdatedAt time.Time           `json:"updated_at"`
}

// Upstream is the simulated broker side of the gateway.
type Upstream struct {
	// NameValue is returned by Name.
	NameValue string
	// Latency is the simulated upstream round-trip for order operations and
	// queries (the performance budget uses 20ms).
	Latency time.Duration
	// PlaceDelay overrides the delay used by PlaceOrder (e.g. a long fault
	// delay) without changing query latency. Zero means Latency.
	PlaceDelay time.Duration

	// Counters are the authoritative "how many times did the broker see the
	// operation" numbers.
	PlaceCalls  atomic.Int64
	ModifyCalls atomic.Int64
	CancelCalls atomic.Int64
	GetCalls    atomic.Int64
	FindCalls   atomic.Int64

	placeMode atomic.Int32

	mu          sync.Mutex
	orders      map[string]*Order
	clientIndex map[string]string // client order id -> order id
	seq         int64
	events      []Event

	// OnPlaceStart, when set, is invoked once PlaceOrder has been counted and
	// is about to enter its simulated delay. Tests use it to wait until the
	// request is genuinely in flight.
	OnPlaceStart func()
}

// New creates an Upstream with the given simulated latency.
func New(latency time.Duration) *Upstream {
	return &Upstream{
		NameValue:   "ORDERLAB",
		Latency:     latency,
		orders:      make(map[string]*Order),
		clientIndex: make(map[string]string),
	}
}

// SetPlaceMode atomically changes the PlaceOrder fault mode.
func (u *Upstream) SetPlaceMode(m PlaceMode) {
	u.placeMode.Store(int32(m))
}

// PlaceMode returns the current fault mode.
func (u *Upstream) GetPlaceMode() PlaceMode {
	return PlaceMode(u.placeMode.Load())
}

// Events returns a copy of the recorded operation intervals, oldest first.
func (u *Upstream) Events() []Event {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]Event, len(u.events))
	copy(out, u.events)
	return out
}

// Order returns a copy of the simulated order, or broker.ErrOrderNotFound.
func (u *Upstream) Order(orderID string) (*Order, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	o, ok := u.orders[orderID]
	if !ok {
		return nil, broker.ErrOrderNotFound
	}
	cp := *o
	return &cp, nil
}

// OrderCount returns the number of committed orders.
func (u *Upstream) OrderCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.orders)
}

// SeedOrder inserts an already-accepted order directly, bypassing PlaceOrder
// latency/faults. It returns the generated order id.
func (u *Upstream) SeedOrder(accountID, clientID, symbol string, quantity int64, price float64) string {
	return u.commit(broker.OrderRequest{
		AccountID:     accountID,
		ClientOrderID: clientID,
		Symbol:        symbol,
		Market:        "KRX",
		Side:          broker.OrderSideBuy,
		Type:          broker.OrderTypeLimit,
		Quantity:      quantity,
		Price:         price,
	})
}

func (u *Upstream) Name() string { return u.NameValue }

func (u *Upstream) Authenticate(context.Context, broker.Credentials) (*broker.Token, error) {
	return &broker.Token{AccessToken: "orderlab-token", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func (u *Upstream) GetQuote(context.Context, string, string) (*broker.Quote, error) {
	return &broker.Quote{Symbol: "005930", Price: 70000, Timestamp: time.Now().UTC()}, nil
}

func (u *Upstream) GetOHLCV(context.Context, string, string, broker.OHLCVOpts) ([]broker.OHLCV, error) {
	return nil, broker.ErrNotSupported
}

func (u *Upstream) GetBalance(context.Context, string) (*broker.Balance, error) {
	return &broker.Balance{AccountID: "lab", Cash: 1_000_000}, nil
}

func (u *Upstream) GetPositions(context.Context, string) ([]broker.Position, error) {
	return nil, nil
}

func (u *Upstream) wait(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (u *Upstream) recordStart(kind, orderID string) func(error) {
	start := time.Now()
	return func(err error) {
		var errText string
		if err != nil {
			errText = err.Error()
		}
		u.mu.Lock()
		u.events = append(u.events, Event{
			Kind: kind, OrderID: orderID, Start: start, End: time.Now(), Err: errText,
		})
		u.mu.Unlock()
	}
}

func (u *Upstream) placeDelay() time.Duration {
	if u.PlaceDelay > 0 {
		return u.PlaceDelay
	}
	return u.Latency
}

// PlaceOrder implements broker.Broker with the configured fault mode.
func (u *Upstream) PlaceOrder(ctx context.Context, req broker.OrderRequest) (*broker.OrderResult, error) {
	u.PlaceCalls.Add(1)
	if u.OnPlaceStart != nil {
		u.OnPlaceStart()
	}
	finish := u.recordStart("place", req.ClientOrderID)
	mode := u.GetPlaceMode()
	delay := u.placeDelay()

	switch mode {
	case ModeReject:
		if err := u.wait(ctx, delay); err != nil {
			finish(err)
			return nil, err
		}
		finish(broker.ErrUpstreamBadRequest)
		return nil, fmt.Errorf("orderlab rejected order: %w", broker.ErrUpstreamBadRequest)

	case ModeLostResponse:
		// Broker commits before the response is lost.
		oid := u.commit(req)
		if err := u.wait(ctx, delay); err != nil {
			finish(err)
			return nil, err
		}
		res := u.resultCopy(oid)
		finish(nil)
		return &res, nil

	case ModeStall:
		err := u.wait(ctx, delay)
		finish(err)
		return nil, err

	default: // ModeNormal
		if err := u.wait(ctx, delay); err != nil {
			finish(err)
			return nil, err
		}
		oid := u.commit(req)
		res := u.resultCopy(oid)
		finish(nil)
		return &res, nil
	}
}

func (u *Upstream) commit(req broker.OrderRequest) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.seq++
	oid := fmt.Sprintf("LAB-%06d", u.seq)
	now := time.Now().UTC()
	status := broker.OrderStatusPending
	if req.Type == broker.OrderTypeMarket {
		status = broker.OrderStatusFilled
	}
	result := broker.OrderResult{
		OrderID:       oid,
		ClientOrderID: req.ClientOrderID,
		Status:        status,
		Message:       "accepted by orderlab",
		Timestamp:     now,
		RemainingQty:  req.Quantity,
	}
	u.orders[oid] = &Order{
		ID:        oid,
		ClientID:  req.ClientOrderID,
		Account:   req.AccountID,
		Request:   req,
		Result:    result,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if req.ClientOrderID != "" {
		u.clientIndex[req.ClientOrderID] = oid
	}
	return oid
}

func (u *Upstream) resultCopy(orderID string) broker.OrderResult {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.orders[orderID].Result
}

// ModifyOrder implements broker.Broker.
func (u *Upstream) ModifyOrder(ctx context.Context, orderID string, req broker.ModifyOrderRequest) (*broker.OrderResult, error) {
	u.ModifyCalls.Add(1)
	finish := u.recordStart("modify", orderID)
	if err := u.wait(ctx, u.Latency); err != nil {
		finish(err)
		return nil, err
	}

	u.mu.Lock()
	o, ok := u.orders[orderID]
	if !ok {
		u.mu.Unlock()
		finish(broker.ErrOrderNotFound)
		return nil, broker.ErrOrderNotFound
	}
	if req.Quantity > 0 {
		o.Request.Quantity = req.Quantity
		o.Result.RemainingQty = req.Quantity
	}
	if req.QuantityDecimal != "" {
		o.Request.QuantityDecimal = req.QuantityDecimal
	}
	if req.Price > 0 {
		o.Request.Price = req.Price
	}
	o.Result.Message = "modified by orderlab"
	o.Result.Timestamp = time.Now().UTC()
	o.UpdatedAt = o.Result.Timestamp
	res := o.Result
	u.mu.Unlock()

	finish(nil)
	return &res, nil
}

// CancelOrder implements broker.Broker.
func (u *Upstream) CancelOrder(ctx context.Context, orderID string) error {
	u.CancelCalls.Add(1)
	finish := u.recordStart("cancel", orderID)
	if err := u.wait(ctx, u.Latency); err != nil {
		finish(err)
		return err
	}

	u.mu.Lock()
	o, ok := u.orders[orderID]
	if !ok {
		u.mu.Unlock()
		finish(broker.ErrOrderNotFound)
		return broker.ErrOrderNotFound
	}
	o.Result.Status = broker.OrderStatusCancelled
	o.Result.Message = "cancelled by orderlab"
	o.Result.Timestamp = time.Now().UTC()
	o.UpdatedAt = o.Result.Timestamp
	u.mu.Unlock()

	finish(nil)
	return nil
}

// GetOrder implements the optional orderGetter capability with simulated
// query latency.
func (u *Upstream) GetOrder(ctx context.Context, orderID string) (*broker.OrderResult, error) {
	u.GetCalls.Add(1)
	finish := u.recordStart("get", orderID)
	if err := u.wait(ctx, u.Latency); err != nil {
		finish(err)
		return nil, err
	}
	u.mu.Lock()
	o, ok := u.orders[orderID]
	if !ok {
		u.mu.Unlock()
		finish(broker.ErrOrderNotFound)
		return nil, broker.ErrOrderNotFound
	}
	res := o.Result
	u.mu.Unlock()

	finish(nil)
	return &res, nil
}

// FindOrderByClientOrderID implements clientOrderLocator for reconciliation.
func (u *Upstream) FindOrderByClientOrderID(ctx context.Context, clientOrderID string) (*broker.OrderResult, error) {
	u.FindCalls.Add(1)
	finish := u.recordStart("find", clientOrderID)
	if err := u.wait(ctx, u.Latency); err != nil {
		finish(err)
		return nil, err
	}
	u.mu.Lock()
	oid, ok := u.clientIndex[clientOrderID]
	if !ok {
		u.mu.Unlock()
		finish(broker.ErrOrderNotFound)
		return nil, broker.ErrOrderNotFound
	}
	res := u.orders[oid].Result
	u.mu.Unlock()

	finish(nil)
	return &res, nil
}

// MaxOverlap returns the maximum number of recorded operation intervals that
// overlapped at any instant for the given order id (empty = all events). It
// is the direct serialization assertion: per-order modify/cancel intervals
// must never overlap.
func MaxOverlap(events []Event, orderID string) int {
	type point struct {
		t     time.Time
		delta int
	}
	points := make([]point, 0, len(events)*2)
	for _, ev := range events {
		if orderID != "" && ev.OrderID != orderID {
			continue
		}
		points = append(points, point{ev.Start, +1}, point{ev.End, -1})
	}
	// Sort by time; at equal timestamps process -1 before +1 so intervals
	// that touch at an endpoint are not counted as overlapping.
	for i := 0; i < len(points); i++ {
		for j := i + 1; j < len(points); j++ {
			if points[j].t.Before(points[i].t) ||
				(points[j].t.Equal(points[i].t) && points[j].delta < points[i].delta) {
				points[i], points[j] = points[j], points[i]
			}
		}
	}
	cur, max := 0, 0
	for _, p := range points {
		cur += p.delta
		if cur > max {
			max = cur
		}
	}
	return max
}

// Percentile returns the p-th percentile (0..100) of durations using
// nearest-rank ordering after sorting a copy.
func Percentile(values []time.Duration, p float64) time.Duration {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), values...)
	// insertion sort is fine for the sample sizes used by the verifier
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && sorted[j] < sorted[j-1]; j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}
	idx := int(float64(len(sorted)-1)*p/100.0 + 0.5)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// ErrUnsupported is a convenience alias for tests that need a non-ambiguous
// broker failure not in the sentinel set.
var ErrUnsupported = errors.New("orderlab: unsupported")
