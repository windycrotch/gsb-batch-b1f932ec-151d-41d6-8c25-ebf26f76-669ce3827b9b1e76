package harness

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rasadov/EcommerceAPI/pkg/reliability"
)

// ErrChannelDown is returned by the fake payment channel while its "outage"
// switch is on, simulating a failing DodoPayments API.
var ErrChannelDown = errors.New("fake payment channel is unavailable")

// ChannelProduct is the payment-channel side representation of a product.
type ChannelProduct struct {
	ExternalID string `json:"external_id"`
	ChannelID  string `json:"channel_id"`
	Name       string `json:"name"`
	Price      int64  `json:"price"`
	Archived   bool   `json:"archived"`
}

type channelSnapshot struct {
	Products map[string]*ChannelProduct `json:"products"`
}

// FakeProductChannel stands in for the DodoPayments product registry.
//
// Its Ensure/Update/Archive operations are idempotent keyed by the merchant
// product id (ExternalID): repeated Ensure calls for the same external id
// never create a second channel product. State is mirrored to a JSON file so
// a Runtime restart observes the same durable external channel that a real
// payment provider would retain.
type FakeProductChannel struct {
	mu           sync.Mutex
	statePath    string
	products     map[string]*ChannelProduct
	createCalls  []string // external ids for which a provider CREATE was actually attempted
	updateCalls  []string
	archiveCalls []string

	down           atomic.Bool
	failCreateLeft atomic.Int32
	delay          time.Duration
}

// NewFakeProductChannel loads (or creates) the channel state file at dir.
func NewFakeProductChannel(dir string) (*FakeProductChannel, error) {
	c := &FakeProductChannel{
		statePath: filepath.Join(dir, "payment-channel-state.json"),
		products:  map[string]*ChannelProduct{},
	}
	if data, err := os.ReadFile(c.statePath); err == nil {
		var snap channelSnapshot
		if err := json.Unmarshal(data, &snap); err != nil {
			return nil, fmtWrap("load channel state", err)
		}
		if snap.Products != nil {
			c.products = snap.Products
		}
	} else if !os.IsNotExist(err) {
		return nil, fmtWrap("read channel state", err)
	}
	return c, nil
}

// SetDown toggles the simulated provider outage.
func (c *FakeProductChannel) SetDown(down bool) { c.down.Store(down) }

// FailNextCreates makes the next n create attempts fail (transient faults).
func (c *FakeProductChannel) FailNextCreates(n int32) { c.failCreateLeft.Store(n) }

// SetDelay injects latency into every channel call.
func (c *FakeProductChannel) SetDelay(d time.Duration) { c.delay = d }

func (c *FakeProductChannel) wait(ctx context.Context) error {
	if c.delay > 0 {
		select {
		case <-time.After(c.delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if c.down.Load() {
		return ErrChannelDown
	}
	return nil
}

func (c *FakeProductChannel) persistLocked() error {
	snap := channelSnapshot{Products: c.products}
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	tmp := c.statePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, c.statePath)
}

// EnsureProduct upserts a product keyed by ExternalID and returns the channel
// product. It models an idempotent provider registration contract.
func (c *FakeProductChannel) EnsureProduct(ctx context.Context, externalID, name string, price int64) (*ChannelProduct, error) {
	if err := c.wait(ctx); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if n := c.failCreateLeft.Add(-1); n >= 0 {
		return nil, errors.New("simulated transient create failure")
	}

	if existing, ok := c.products[externalID]; ok {
		existing.Name = name
		existing.Price = price
		existing.Archived = false
		_ = c.persistLocked()
		return existing, nil
	}
	cp := &ChannelProduct{
		ExternalID: externalID,
		ChannelID:  "dodo-" + externalID,
		Name:       name,
		Price:      price,
	}
	c.products[externalID] = cp
	c.createCalls = append(c.createCalls, externalID)
	if err := c.persistLocked(); err != nil {
		return nil, err
	}
	return cp, nil
}

// UpdateProduct applies name/price to an existing channel product; it is
// idempotent and upserts if the product is missing.
func (c *FakeProductChannel) UpdateProduct(ctx context.Context, externalID, name string, price int64) error {
	if err := c.wait(ctx); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.updateCalls = append(c.updateCalls, externalID)
	if p, ok := c.products[externalID]; ok {
		p.Name = name
		p.Price = price
		p.Archived = false
	} else {
		c.products[externalID] = &ChannelProduct{ExternalID: externalID, ChannelID: "dodo-" + externalID, Name: name, Price: price}
		c.createCalls = append(c.createCalls, externalID)
	}
	return c.persistLocked()
}

// ArchiveProduct archives a channel product. Archiving an already-archived or
// missing product is a successful no-op (idempotent delete).
func (c *FakeProductChannel) ArchiveProduct(ctx context.Context, externalID string) error {
	if err := c.wait(ctx); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.archiveCalls = append(c.archiveCalls, externalID)
	if p, ok := c.products[externalID]; ok {
		p.Archived = true
	}
	return c.persistLocked()
}

// Snapshot returns a copy of the channel products.
func (c *FakeProductChannel) Snapshot() map[string]ChannelProduct {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]ChannelProduct, len(c.products))
	for k, v := range c.products {
		out[k] = *v
	}
	return out
}

// ActiveProducts returns non-archived channel products.
func (c *FakeProductChannel) ActiveProducts() map[string]ChannelProduct {
	snap := c.Snapshot()
	out := map[string]ChannelProduct{}
	for k, p := range snap {
		if !p.Archived {
			out[k] = p
		}
	}
	return out
}

// CreateCallCount returns the number of actual provider create attempts for
// an external id (0 means never created).
func (c *FakeProductChannel) CreateCallCount(externalID string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, id := range c.createCalls {
		if id == externalID {
			n++
		}
	}
	return n
}

// ArchiveCallCount returns the number of archive calls for an external id.
func (c *FakeProductChannel) ArchiveCallCount(externalID string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, id := range c.archiveCalls {
		if id == externalID {
			n++
		}
	}
	return n
}

// Delivery is one event accepted by the fake bus.
type Delivery struct {
	Topic   string
	Key     string
	Payload []byte
	Seq     int64
}

// FakeEventBus stands in for Kafka + the recommender consumer. It records
// deliveries and supports stall/delay/failure injection.
type FakeEventBus struct {
	mu         sync.Mutex
	deliveries []Delivery
	seq        atomic.Int64

	stall    atomic.Bool
	delay    time.Duration
	failLeft atomic.Int32
}

// NewFakeEventBus creates a bus.
func NewFakeEventBus() *FakeEventBus { return &FakeEventBus{} }

// SetStall makes Publish block until Unstall or ctx cancellation, modelling
// a congested event channel / slow downstream.
func (b *FakeEventBus) SetStall(stall bool) { b.stall.Store(stall) }

// SetDelay injects per-publish latency.
func (b *FakeEventBus) SetDelay(d time.Duration) { b.delay = d }

// FailNext makes the next n publishes fail.
func (b *FakeEventBus) FailNext(n int32) { b.failLeft.Store(n) }

// Publish implements reliability.Sink.
func (b *FakeEventBus) Publish(ctx context.Context, ev *reliability.Event) error {
	if b.delay > 0 {
		select {
		case <-time.After(b.delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if b.stall.Load() {
		// Congestion: block while stalled, but always honour shutdown ctx.
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for b.stall.Load() {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
			}
		}
	}
	if n := b.failLeft.Add(-1); n >= 0 {
		return errors.New("simulated bus publish failure")
	}
	b.mu.Lock()
	b.deliveries = append(b.deliveries, Delivery{
		Topic: ev.Topic, Key: ev.Key, Payload: append([]byte(nil), ev.Payload...), Seq: b.seq.Add(1),
	})
	b.mu.Unlock()
	return nil
}

// Deliveries returns a copy of all accepted deliveries.
func (b *FakeEventBus) Deliveries() []Delivery {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]Delivery, len(b.deliveries))
	copy(out, b.deliveries)
	return out
}

// CountByTopic returns delivery counts per topic.
func (b *FakeEventBus) CountByTopic() map[string]int64 {
	out := map[string]int64{}
	for _, d := range b.Deliveries() {
		out[d.Topic]++
	}
	return out
}

// RoutingSink routes outbox events by topic to inner sinks.
type RoutingSink struct {
	mu     sync.Mutex
	routes map[string]reliability.Sink
}

// NewRoutingSink creates a router.
func NewRoutingSink() *RoutingSink {
	return &RoutingSink{routes: map[string]reliability.Sink{}}
}

// Route registers a sink for a topic.
func (r *RoutingSink) Route(topic string, sink reliability.Sink) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes[topic] = sink
}

// Publish implements reliability.Sink.
func (r *RoutingSink) Publish(ctx context.Context, ev *reliability.Event) error {
	r.mu.Lock()
	sink := r.routes[ev.Topic]
	r.mu.Unlock()
	if sink == nil {
		return fmtError("no sink routed for topic " + ev.Topic)
	}
	return sink.Publish(ctx, ev)
}

// OrderStatusRelay is the payment->order status relay: it consumes the
// payment outbox's order_status_update events and applies the guarded CAS on
// the order state store (the local stand-in for the order gRPC service).
type OrderStatusRelay struct {
	states     *reliability.OrderStateStore
	calls      atomic.Int64
	wins       atomic.Int64
	lastStatus atomic.Int64 // encoded for observability
}

// NewOrderStatusRelay creates the relay.
func NewOrderStatusRelay(states *reliability.OrderStateStore) *OrderStatusRelay {
	return &OrderStatusRelay{states: states}
}

type orderStatusPayload struct {
	OrderID uint64 `json:"order_id"`
	Status  string `json:"status"`
}

// Publish implements reliability.Sink.
func (r *OrderStatusRelay) Publish(ctx context.Context, ev *reliability.Event) error {
	var p orderStatusPayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return err
	}
	r.calls.Add(1)
	changed, _, err := r.states.Transition(ctx, p.OrderID, p.Status, ev.Key)
	if err != nil {
		return err
	}
	if changed {
		r.wins.Add(1)
	}
	return nil
}

// Calls returns relay invocation count.
func (r *OrderStatusRelay) Calls() int64 { return r.calls.Load() }

// Wins returns the number of CAS-winning transitions.
func (r *OrderStatusRelay) Wins() int64 { return r.wins.Load() }

// BlockingBaselineBus models the anti-pattern: a synchronous send onto a
// rendezvous channel consumed by a slow worker. Every Publish costs roughly
// consumerDelay while the consumer is busy, reproducing channel-congestion
// latency on the request path.
type BlockingBaselineBus struct {
	ch            chan *reliability.Event
	consumerDelay time.Duration
	accepted      atomic.Int64
	stop          chan struct{}
	wg            sync.WaitGroup
}

// NewBlockingBaselineBus starts a slow single consumer.
func NewBlockingBaselineBus(buffer int, consumerDelay time.Duration) *BlockingBaselineBus {
	b := &BlockingBaselineBus{
		ch:            make(chan *reliability.Event, buffer),
		consumerDelay: consumerDelay,
		stop:          make(chan struct{}),
	}
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		for {
			select {
			case ev := <-b.ch:
				if ev == nil {
					return
				}
				time.Sleep(consumerDelay)
				b.accepted.Add(1)
			case <-b.stop:
				return
			}
		}
	}()
	return b
}

// Publish performs a blocking send (the legacy request-path behaviour).
func (b *BlockingBaselineBus) Publish(ctx context.Context, ev *reliability.Event) error {
	select {
	case b.ch <- ev:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close stops the consumer.
func (b *BlockingBaselineBus) Close() {
	close(b.stop)
	b.wg.Wait()
}

func fmtWrap(msg string, err error) error {
	if err == nil {
		return nil
	}
	return &harnessError{msg: msg + ": " + err.Error()}
}

func fmtError(msg string) error { return &harnessError{msg: msg} }

type harnessError struct{ msg string }

func (e *harnessError) Error() string { return e.msg }
