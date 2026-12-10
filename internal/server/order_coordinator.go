package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/smallfish06/krsec/pkg/broker"
)

// Order convergence errors. Handlers map them to explicit HTTP statuses so a
// rejected/conflicting operation never looks like a transport cut.
var (
	// ErrIdempotencyParameterMismatch is returned when an idempotency key
	// (account + client_order_id) is reused with a different request body.
	ErrIdempotencyParameterMismatch = errors.New("idempotency key reused with different order parameters")

	// ErrOrderTerminalState is returned when a modify/cancel arrives after the
	// gateway has observed the order reach a terminal state. The request is
	// refused locally and never reaches the broker, so a late write cannot
	// overwrite the earlier successful result.
	ErrOrderTerminalState = errors.New("order already reached a terminal state")
)

// Timing budgets. The outer shutdown budget is shutdownDrainTimeout (5s, see
// server.go). Order operations started before the drain get a shorter deadline
// so their handlers always answer explicitly before the HTTP drain budget
// expires and connections are torn down.
const (
	defaultOrderOpTimeout = 15 * time.Second
	// drainOperationBudget caps how long an order operation may run once the
	// server starts draining. It leaves margin for the response write and the
	// HTTP server's own drain polling inside the 5s shutdown budget.
	drainOperationBudget = 4 * time.Second
	// reconcileBudget bounds post-failure status reconciliation queries.
	reconcileBudget = 2 * time.Second
)

// drainPhase is the lifecycle gate for order mutations.
type drainPhase int32

const (
	phaseAccepting drainPhase = iota
	phaseDraining
	phaseClosed
)

func (p drainPhase) String() string {
	switch p {
	case phaseDraining:
		return "draining"
	case phaseClosed:
		return "unavailable"
	default:
		return "ok"
	}
}

// orderKey joins an account and an order identity into the coordinator's
// composite key. The NUL separator cannot appear in either identifier.
func orderKey(accountID, orderID string) string {
	return strings.TrimSpace(accountID) + "\x00" + strings.TrimSpace(orderID)
}

// keyedLocks provides one independent mutex per string key. Same-key
// operations serialize; different keys (different orders/accounts) run in
// parallel. Entries are retained for the process lifetime: the number of
// distinct order keys is bounded by the number of orders the gateway handles.
type keyedLocks struct {
	locks sync.Map // string -> *sync.Mutex
}

func (l *keyedLocks) Lock(key string) func() {
	v, _ := l.locks.LoadOrStore(key, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// orderState is the gateway's latest known state for one order key. It is only
// used for terminal-state gating; the broker remains the source of truth.
type orderState struct {
	key        string
	orderID    string
	clientKey  string
	status     broker.OrderStatus
	terminal   bool
	lastResult *broker.OrderResult
	updatedAt  time.Time
}

// idemEntry is one idempotency record for (account, client_order_id). The
// done channel is closed once the first submission reached a definite
// outcome (success, explicit failure, or reconciled success).
type idemEntry struct {
	fingerprint string
	done        chan struct{}

	status int
	result *broker.OrderResult
	err    error
}

// DispatchFunc performs the actual downstream broker call. The context is
// owned by the coordinator and outlives the initiating HTTP request so a
// caller disconnect/timeout cannot abandon a submission mid-flight.
type DispatchFunc func(ctx context.Context) (*broker.OrderResult, error)

// ReconcileFunc queries the broker for the real state after an ambiguous
// upstream failure (timeout, transport error, broker 5xx).
type ReconcileFunc func(ctx context.Context) (*broker.OrderResult, error)

// PlaceOutcome is the resolved result of an idempotent place request.
type PlaceOutcome struct {
	Status   int
	Result   *broker.OrderResult
	Err      error
	Replayed bool
}

// OrderCoordinator makes order submission, modification and cancellation
// converge:
//
//   - place requests with a client order id are deduplicated per account with
//     single-flight coalescing and a parameter fingerprint;
//   - modify/cancel operations on the same (account, order) are serialized by
//     a per-key mutex and refused once the order is known terminal;
//   - ambiguous upstream failures are reconciled against the broker or turned
//     into an explicit terminal failure;
//   - a lifecycle gate rejects new order mutations while draining/closed and
//     tracks in-flight operations for bounded shutdown.
type OrderCoordinator struct {
	logger    *slog.Logger
	opTimeout time.Duration

	// opsRootCtx is canceled only when the Server closes. Operation contexts
	// derive from it instead of the per-request context.
	opsRootCtx    context.Context
	cancelOpsRoot context.CancelFunc

	gate        sync.RWMutex
	phase       drainPhase
	wg          sync.WaitGroup
	active      atomic.Int64
	drainCtx    context.Context
	cancelDrain context.CancelFunc
	drainOnce   sync.Once

	mu      sync.Mutex
	idem    map[string]*idemEntry
	states  map[string]*orderState
	aliases map[string]string // orderKey -> canonical orderKey for replaced order ids
	locks   keyedLocks

	// Observation counters (also surfaced via structured logs / the verifier).
	PlaceDispatches atomic.Int64
	Replayed        atomic.Int64
	ConflictRejects atomic.Int64
	GateRejects     atomic.Int64
	Reconciled      atomic.Int64
}

func newOrderCoordinator(logger *slog.Logger, opTimeout time.Duration) *OrderCoordinator {
	if logger == nil {
		logger = slog.Default()
	}
	if opTimeout <= 0 {
		opTimeout = defaultOrderOpTimeout
	}
	root, cancel := context.WithCancel(context.Background())
	return &OrderCoordinator{
		logger:        logger,
		opTimeout:     opTimeout,
		opsRootCtx:    root,
		cancelOpsRoot: cancel,
		phase:         phaseAccepting,
		idem:          make(map[string]*idemEntry),
		states:        make(map[string]*orderState),
		aliases:       make(map[string]string),
	}
}

// Close cancels all coordinator-owned operation contexts. It is idempotent via
// the context.CancelFunc itself.
func (c *OrderCoordinator) Close() {
	c.cancelOpsRoot()
	if c.cancelDrain != nil {
		c.cancelDrain()
	}
}

// Phase returns the current lifecycle phase.
func (c *OrderCoordinator) Phase() drainPhase {
	c.gate.RLock()
	defer c.gate.RUnlock()
	return c.phase
}

// ActiveOrderOps reports how many order mutation handlers are currently in
// the gate (including requests waiting on a shared idempotency flight).
func (c *OrderCoordinator) ActiveOrderOps() int64 {
	return c.active.Load()
}

// Acquire enters the drain gate for an order mutation. On success the caller
// must invoke the returned release. During draining/closed it returns false
// and the handler must answer with an explicit 503 instead of proceeding.
func (c *OrderCoordinator) Acquire() (release func(), ok bool) {
	c.gate.RLock()
	if c.phase != phaseAccepting {
		c.gate.RUnlock()
		c.GateRejects.Add(1)
		return nil, false
	}
	c.wg.Add(1)
	c.active.Add(1)
	c.gate.RUnlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			c.active.Add(-1)
			c.wg.Done()
		})
	}, true
}

// BeginDrain flips the gate to draining and installs the bounded context that
// caps in-flight order operations. It is safe to call once; later calls return
// the existing drain context.
func (c *OrderCoordinator) BeginDrain(parent context.Context) context.Context {
	c.drainOnce.Do(func() {
		ctx, cancel := context.WithTimeout(parent, drainOperationBudget)
		c.gate.Lock()
		c.phase = phaseDraining
		c.drainCtx = ctx
		c.cancelDrain = cancel
		c.gate.Unlock()
		c.logger.Info("order drain started",
			"operation_budget", drainOperationBudget.String(),
			"active_order_ops", c.active.Load(),
		)
	})
	c.gate.RLock()
	defer c.gate.RUnlock()
	if c.drainCtx != nil {
		return c.drainCtx
	}
	return parent
}

// MarkClosed transitions the gate to closed after draining finished.
func (c *OrderCoordinator) MarkClosed() {
	c.gate.Lock()
	c.phase = phaseClosed
	c.gate.Unlock()
	c.logger.Info("order drain complete; new order requests are rejected")
}

// Wait blocks until every gated order mutation has released or ctx expires.
func (c *OrderCoordinator) Wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ForceCancel cancels every coordinator-owned operation context (including
// operations that started before the drain context was installed) and the
// drain-bounded contexts. It is used only after the drain budget expired.
func (c *OrderCoordinator) ForceCancel() {
	c.cancelOpsRoot()
	if c.cancelDrain != nil {
		c.cancelDrain()
	}
}

// operationContext builds the server-owned context for one downstream call:
// bounded by the normal operation timeout and, once draining, by the drain
// operation budget. It is deliberately not derived from the HTTP request
// context so a client disconnect cannot abort a submission the gateway still
// owns.
func (c *OrderCoordinator) operationContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(c.opsRootCtx, c.opTimeout)
	c.gate.RLock()
	drain := c.drainCtx
	c.gate.RUnlock()
	if drain != nil {
		stop := context.AfterFunc(drain, cancel)
		return ctx, func() {
			stop()
			cancel()
		}
	}
	return ctx, cancel
}

// reconcileContext bounds a post-failure lookup and additionally honors the
// drain deadline.
func (c *OrderCoordinator) reconcileContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(c.opsRootCtx, reconcileBudget)
	c.gate.RLock()
	drain := c.drainCtx
	c.gate.RUnlock()
	if drain != nil {
		stop := context.AfterFunc(drain, cancel)
		return ctx, func() {
			stop()
			cancel()
		}
	}
	return ctx, cancel
}

// Place executes a place-order under idempotency protection. When key is
// empty (caller did not supply a client order id or Idempotency-Key) the
// request is dispatched directly without a cache entry, preserving the
// historical behavior for non-idempotent callers.
func (c *OrderCoordinator) Place(
	waitCtx context.Context,
	accountID, key, fingerprint string,
	dispatch DispatchFunc,
	reconcile ReconcileFunc,
) PlaceOutcome {
	if strings.TrimSpace(key) == "" {
		return c.executePlace(accountID, "", fingerprint, dispatch, reconcile, nil)
	}
	composite := orderKey(accountID, key)

	c.mu.Lock()
	entry, exists := c.idem[composite]
	if exists {
		if entry.fingerprint != fingerprint {
			c.mu.Unlock()
			c.ConflictRejects.Add(1)
			c.logger.Warn("idempotency key reused with different parameters",
				"account", accountID, "client_order_id", key)
			return PlaceOutcome{Status: http.StatusConflict, Err: ErrIdempotencyParameterMismatch}
		}
		if !entry.isDone() {
			c.mu.Unlock()
			select {
			case <-entry.done:
			case <-waitCtx.Done():
				// The waiting caller gave up; the leader keeps the flight
				// alive and finalizes the record for retries.
				return PlaceOutcome{Status: http.StatusGatewayTimeout, Err: waitCtx.Err()}
			}
			c.mu.Lock()
		}
		out := PlaceOutcome{
			Status:   entry.status,
			Result:   entry.result,
			Err:      entry.err,
			Replayed: true,
		}
		c.mu.Unlock()
		c.Replayed.Add(1)
		return out
	}
	entry = &idemEntry{fingerprint: fingerprint, done: make(chan struct{})}
	c.idem[composite] = entry
	c.mu.Unlock()

	return c.executePlace(accountID, key, fingerprint, dispatch, reconcile, entry)
}

func (e *idemEntry) isDone() bool {
	select {
	case <-e.done:
		return true
	default:
		return false
	}
}

// finish records the terminal outcome of an idempotency entry and releases
// every waiter. Fields are written before the channel is closed.
func (c *OrderCoordinator) finish(entry *idemEntry, out PlaceOutcome) {
	if entry == nil {
		return
	}
	c.mu.Lock()
	entry.status = out.Status
	entry.result = out.Result
	entry.err = out.Err
	close(entry.done)
	c.mu.Unlock()
}

func (c *OrderCoordinator) executePlace(
	accountID, clientKey, _ string,
	dispatch DispatchFunc,
	reconcile ReconcileFunc,
	entry *idemEntry,
) PlaceOutcome {
	opCtx, cancel := c.operationContext()
	defer cancel()

	c.PlaceDispatches.Add(1)
	result, err := dispatch(opCtx)
	if err == nil && result != nil {
		c.rememberOrder(accountID, result, clientKey)
		out := PlaceOutcome{Status: http.StatusOK, Result: result}
		c.finish(entry, out)
		return out
	}

	if err != nil && isAmbiguousUpstreamError(err) && reconcile != nil {
		if found := c.tryReconcile(reconcile, err, accountID, clientKey); found != nil {
			c.rememberOrder(accountID, found, clientKey)
			out := PlaceOutcome{Status: http.StatusOK, Result: found}
			c.finish(entry, out)
			return out
		}
	}

	status := orderHTTPStatus(err)
	out := PlaceOutcome{Status: status, Err: err}
	c.logger.Warn("order placement ended with explicit failure",
		"account", accountID, "client_order_id", clientKey,
		"status", status, "error", err,
	)
	c.finish(entry, out)
	return out
}

// tryReconcile runs the broker lookup and returns the confirmed order when the
// upstream failure turned out to be a submitted order. Any lookup failure is
// logged and treated as "not confirmed" so the caller still gets an explicit
// failure rather than an ambiguous pending state.
func (c *OrderCoordinator) tryReconcile(reconcile ReconcileFunc, cause error, accountID, clientKey string) *broker.OrderResult {
	recCtx, cancel := c.reconcileContext()
	defer cancel()
	found, rerr := reconcile(recCtx)
	if rerr == nil && found != nil {
		c.Reconciled.Add(1)
		c.logger.Warn("ambiguous upstream failure reconciled to a confirmed order",
			"account", accountID, "client_order_id", clientKey,
			"order_id", found.OrderID, "status", found.Status, "dispatch_error", cause)
		return found
	}
	if rerr != nil && !errors.Is(rerr, broker.ErrOrderNotFound) {
		c.logger.Warn("order reconciliation lookup failed",
			"account", accountID, "client_order_id", clientKey, "lookup_error", rerr)
	}
	return nil
}

// Mutate serializes modify/cancel for one order and applies the terminal
// state guard. The dispatch closure performs the broker call; reconcile is
// used only after an ambiguous failure to converge the outcome.
func (c *OrderCoordinator) Mutate(
	_ context.Context,
	accountID, orderID string,
	dispatch DispatchFunc,
	reconcile ReconcileFunc,
) (*broker.OrderResult, error) {
	if strings.TrimSpace(orderID) == "" {
		return nil, errors.New("order_id is required")
	}
	pathKey := orderKey(accountID, orderID)
	canonical := c.resolveCanonical(pathKey)

	unlock := c.locks.Lock(canonical)
	defer unlock()

	c.mu.Lock()
	st := c.states[canonical]
	terminal := st != nil && st.terminal
	knownStatus := broker.OrderStatus("")
	if st != nil {
		knownStatus = st.status
	}
	c.mu.Unlock()

	if terminal {
		c.ConflictRejects.Add(1)
		return nil, fmt.Errorf("%w: order %s is already %s", ErrOrderTerminalState, orderID, knownStatus)
	}

	opCtx, cancel := c.operationContext()
	defer cancel()

	result, err := dispatch(opCtx)
	if err == nil {
		c.recordMutationSuccess(accountID, orderID, canonical, result)
		return result, nil
	}

	if isAmbiguousUpstreamError(err) && reconcile != nil {
		if found := c.tryReconcile(reconcile, err, accountID, orderID); found != nil {
			c.recordMutationSuccess(accountID, orderID, canonical, found)
			return found, nil
		}
	}
	return nil, err
}

func (c *OrderCoordinator) resolveCanonical(key string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if canon, ok := c.aliases[key]; ok && canon != "" {
		return canon
	}
	return key
}

// rememberOrder registers the state of a successfully placed order.
func (c *OrderCoordinator) rememberOrder(accountID string, r *broker.OrderResult, clientKey string) {
	if r == nil || strings.TrimSpace(r.OrderID) == "" {
		return
	}
	key := orderKey(accountID, r.OrderID)
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.states[key]
	if st == nil {
		st = &orderState{key: key}
		c.states[key] = st
	}
	st.orderID = r.OrderID
	st.clientKey = clientKey
	st.status = r.Status
	st.lastResult = r
	st.updatedAt = time.Now()
	if isTerminalOrderStatus(r.Status) {
		st.terminal = true
	}
}

// recordMutationSuccess updates the serialized order state after a successful
// modify/cancel, including broker replacements that return a new order id.
func (c *OrderCoordinator) recordMutationSuccess(accountID, pathOrderID, canonical string, r *broker.OrderResult) {
	c.mu.Lock()
	defer c.mu.Unlock()

	st := c.states[canonical]
	if st == nil {
		st = &orderState{key: canonical}
		c.states[canonical] = st
	}
	st.updatedAt = time.Now()
	c.aliases[orderKey(accountID, pathOrderID)] = canonical

	switch {
	case r != nil && r.OrderID != "":
		st.orderID = r.OrderID
		st.status = r.Status
		st.lastResult = r
		if r.OrderID != pathOrderID {
			c.aliases[orderKey(accountID, r.OrderID)] = canonical
		}
		if isTerminalOrderStatus(r.Status) {
			st.terminal = true
		}
	case r != nil:
		st.status = r.Status
		st.lastResult = r
		if isTerminalOrderStatus(r.Status) {
			st.terminal = true
		}
	default:
		// A cancel closure reports success with no result; cancellation is
		// terminal by definition.
		st.status = broker.OrderStatusCancelled
		st.terminal = true
	}
}

func isTerminalOrderStatus(status broker.OrderStatus) bool {
	switch status {
	case broker.OrderStatusFilled, broker.OrderStatusCancelled, broker.OrderStatusRejected:
		return true
	default:
		return false
	}
}

// isAmbiguousUpstreamError reports failures after which the broker may still
// have accepted the operation: deadline/transport errors and broker 5xx.
// Definitive rejections (4xx business errors, invalid request, not found) are
// not ambiguous.
func isAmbiguousUpstreamError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	if errors.Is(err, broker.ErrServerError) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return false
}

// orderHTTPStatus maps coordinator/dispatch errors to the status the HTTP
// layer returns to callers.
func orderHTTPStatus(err error) int {
	switch {
	case err == nil:
		return http.StatusOK
	case errors.Is(err, ErrIdempotencyParameterMismatch), errors.Is(err, ErrOrderTerminalState):
		return http.StatusConflict
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout
	case errors.Is(err, context.Canceled):
		return http.StatusServiceUnavailable
	default:
		return statusFromBrokerError(err, http.StatusInternalServerError)
	}
}

// fingerprintOrderRequest returns a stable hash of the business parameters of
// an order request after edge normalization. Account and client order id are
// excluded because they form the dedup key, not the parameter fingerprint.
func fingerprintOrderRequest(req broker.OrderRequest) string {
	canonical := struct {
		Symbol                string  `json:"symbol"`
		Market                string  `json:"market"`
		Side                  string  `json:"side"`
		Type                  string  `json:"type"`
		TimeInForce           string  `json:"time_in_force"`
		Quantity              int64   `json:"quantity"`
		QuantityDecimal       string  `json:"quantity_decimal"`
		Price                 float64 `json:"price"`
		OrderAmount           float64 `json:"order_amount"`
		OrderAmountDecimal    string  `json:"order_amount_decimal"`
		ConfirmHighValueOrder bool    `json:"confirm_high_value_order"`
	}{
		Symbol:                strings.TrimSpace(req.Symbol),
		Market:                strings.TrimSpace(req.Market),
		Side:                  string(req.Side),
		Type:                  string(req.Type),
		TimeInForce:           strings.TrimSpace(req.TimeInForce),
		Quantity:              req.Quantity,
		QuantityDecimal:       strings.TrimSpace(req.QuantityDecimal),
		Price:                 req.Price,
		OrderAmount:           req.OrderAmount,
		OrderAmountDecimal:    strings.TrimSpace(req.OrderAmountDecimal),
		ConfirmHighValueOrder: req.ConfirmHighValueOrder,
	}
	data, err := json.Marshal(canonical)
	if err != nil {
		// All fields are marshal-safe scalar types; this is unreachable.
		return fmt.Sprintf("unmarshalable:%T", req)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// clientOrderLocator is the optional broker capability to resolve an order by
// the client order id used as the idempotency key. Test simulators and brokers
// that support client order ids implement it.
type clientOrderLocator interface {
	FindOrderByClientOrderID(ctx context.Context, clientOrderID string) (*broker.OrderResult, error)
}

// orderReconcileFunc builds the reconciliation closure for modify/cancel by
// using the broker's optional order lookup capability.
func orderReconcileFunc(brk broker.Broker, orderID string) ReconcileFunc {
	getter, ok := brk.(orderGetter)
	if !ok {
		return nil
	}
	return func(ctx context.Context) (*broker.OrderResult, error) {
		return getter.GetOrder(ctx, orderID)
	}
}
