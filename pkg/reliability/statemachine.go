package reliability

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
)

// ErrOrderNotFound is returned when an order has no state row.
var ErrOrderNotFound = errors.New("order state not found")

// ErrIllegalTransition is returned (optionally wrapped) when a transition is
// rejected because the order is already terminal. Callers that treat
// duplicate callbacks as success should use Transition's changed=false result
// instead of treating this as a hard failure.
var ErrIllegalTransition = errors.New("illegal order status transition: order is already terminal")

// PendingStates are the values considered "awaiting payment". The production
// orders table historically leaves payment_status as ” until the first
// callback; the reference state table uses PENDING.
var PendingStates = []string{"", StatusPending, "pending", "PENDING"}

// OrderStateStore implements the one-way order payment state machine with a
// conditional UPDATE (compare-and-set) so that N concurrent callbacks can
// never produce more than one terminal transition and can never roll a
// terminal state backwards.
type OrderStateStore struct {
	store *Store
}

// NewOrderStateStore creates the state store.
func NewOrderStateStore(store *Store) *OrderStateStore {
	return &OrderStateStore{store: store}
}

// EnsurePending creates the state row for a newly placed order if absent.
func (o *OrderStateStore) EnsurePending(ctx context.Context, orderID uint64) error {
	now := o.store.Clock.Now()
	rec := &OrderStateRecord{OrderID: orderID, Status: StatusPending, UpdatedAt: now}
	err := o.store.DB.WithContext(ctx).Create(rec).Error
	if err == nil || IsDuplicateKey(err) {
		return nil
	}
	return err
}

// Get returns the current state.
func (o *OrderStateStore) Get(ctx context.Context, orderID uint64) (*OrderStateRecord, error) {
	var rec OrderStateRecord
	err := o.store.DB.WithContext(ctx).First(&rec, "order_id = ?", orderID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrOrderNotFound
	}
	return &rec, err
}

// Transition attempts the guarded PENDING -> target transition.
//
// It returns changed=true exactly when this call won the transition (this
// callback is the one that drives the order to its terminal state). When the
// order was already terminal it returns changed=false and the current state,
// with no error: duplicate/reordered callbacks are idempotent no-ops.
//
// target is canonicalised via CanonicalStatus. A non-terminal target is
// rejected with ErrIllegalTransition because the only allowed destinations
// are PAID and FAILED.
func (o *OrderStateStore) Transition(ctx context.Context, orderID uint64, target, eventKey string) (changed bool, current *OrderStateRecord, err error) {
	canonical := CanonicalStatus(target)
	if canonical != StatusPaid && canonical != StatusFailed {
		return false, nil, fmt.Errorf("unsupported terminal status %q", target)
	}
	now := o.store.Clock.Now()

	res := o.store.DB.WithContext(ctx).Model(&OrderStateRecord{}).
		Where("order_id = ? AND status IN ?", orderID, PendingStates).
		Updates(map[string]any{
			"status":        canonical,
			"last_event_id": eventKey,
			"updated_at":    now,
		})
	if res.Error != nil {
		return false, nil, res.Error
	}

	cur, gerr := o.Get(ctx, orderID)
	if gerr != nil {
		return false, nil, gerr
	}
	if res.RowsAffected == 1 {
		return true, cur, nil
	}
	// RowsAffected==0: either the order was already terminal (normal
	// duplicate) or the row is missing.
	if IsTerminal(cur.Status) {
		return false, cur, nil
	}
	return false, cur, ErrIllegalTransition
}

// TransitionTx is the transaction-aware variant used when the state change
// must commit atomically with a transaction row and an outbox event.
func (o *OrderStateStore) TransitionTx(tx *gorm.DB, now time.Time, orderID uint64, target, eventKey string) (changed bool, status string, err error) {
	canonical := CanonicalStatus(target)
	if canonical != StatusPaid && canonical != StatusFailed {
		return false, "", fmt.Errorf("unsupported terminal status %q", target)
	}
	res := tx.Model(&OrderStateRecord{}).
		Where("order_id = ? AND status IN ?", orderID, PendingStates).
		Updates(map[string]any{
			"status":        canonical,
			"last_event_id": eventKey,
			"updated_at":    now,
		})
	if res.Error != nil {
		return false, "", res.Error
	}
	var rec OrderStateRecord
	if err := tx.First(&rec, "order_id = ?", orderID).Error; err != nil {
		return false, "", err
	}
	if res.RowsAffected == 1 {
		return true, canonical, nil
	}
	return false, rec.Status, nil
}

// CountByStatus returns order state counts.
func (o *OrderStateStore) CountByStatus(ctx context.Context) (map[string]int64, error) {
	return CountRecordsByStatus(ctx, o.store.DB, &OrderStateRecord{})
}
