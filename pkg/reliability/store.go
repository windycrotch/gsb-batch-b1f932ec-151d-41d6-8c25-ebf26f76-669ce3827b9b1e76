package reliability

import (
	"context"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"
)

// OutboxRecord is the transactional outbox table. Rows are inserted in the same
// database transaction as the business change that produced the event.
type OutboxRecord struct {
	ID            int64      `gorm:"primaryKey;autoIncrement" json:"id"`
	AggregateType string     `gorm:"size:64;not null;index:idx_outbox_agg" json:"aggregate_type"`
	AggregateID   string     `gorm:"size:64;not null;index:idx_outbox_agg" json:"aggregate_id"`
	Topic         string     `gorm:"size:128;not null;index:idx_outbox_topic" json:"topic"`
	Key           string     `gorm:"size:191" json:"key"`
	Payload       []byte     `gorm:"type:blob;not null" json:"payload"`
	Status        string     `gorm:"size:16;not null;default:PENDING;index:idx_outbox_dispatch" json:"status"`
	Attempts      int        `gorm:"not null;default:0" json:"attempts"`
	MaxAttempts   int        `gorm:"not null;default:0" json:"max_attempts"` // 0 = retry forever
	LastError     string     `gorm:"type:text" json:"last_error,omitempty"`
	AvailableAt   time.Time  `gorm:"not null;index:idx_outbox_dispatch" json:"available_at"`
	LockedBy      string     `gorm:"size:64" json:"locked_by,omitempty"`
	LockedUntil   *time.Time `json:"locked_until,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
	DispatchedAt  *time.Time `json:"dispatched_at,omitempty"`
}

func (OutboxRecord) TableName() string { return "reliability_outbox" }

// InboxRecord is the durable idempotency ledger for inbound callbacks/events.
// The primary key is the caller-supplied idempotency key (payment id, event
// fingerprint, ...).
type InboxRecord struct {
	Key         string     `gorm:"primaryKey;size:191" json:"key"`
	Kind        string     `gorm:"size:32;not null;index" json:"kind"`
	PayloadHash string     `gorm:"size:64" json:"payload_hash"`
	Status      string     `gorm:"size:16;not null;default:CLAIMED;index" json:"status"`
	ResultRef   string     `gorm:"size:191" json:"result_ref,omitempty"`
	Attempts    int        `gorm:"not null;default:0" json:"attempts"`
	LastError   string     `gorm:"type:text" json:"last_error,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
}

func (InboxRecord) TableName() string { return "reliability_inbox" }

// Task is a durable, replayable compensation task (e.g. applying a product
// create/update/delete event to the payment channel). EventKey is unique so
// the same inbound event is never enqueued twice.
type Task struct {
	ID          int64      `gorm:"primaryKey;autoIncrement" json:"id"`
	EventKey    string     `gorm:"size:191;not null;uniqueIndex:uk_comp_task_event_key" json:"event_key"`
	EventType   string     `gorm:"size:64;not null" json:"event_type"`
	Payload     []byte     `gorm:"type:blob;not null" json:"payload"`
	Status      string     `gorm:"size:16;not null;default:PENDING;index:idx_comp_dispatch" json:"status"`
	Attempts    int        `gorm:"not null;default:0" json:"attempts"`
	MaxAttempts int        `gorm:"not null;default:0" json:"max_attempts"` // 0 = retry forever
	LastError   string     `gorm:"type:text" json:"last_error,omitempty"`
	AvailableAt time.Time  `gorm:"not null;index:idx_comp_dispatch" json:"available_at"`
	LockedBy    string     `gorm:"size:64" json:"locked_by,omitempty"`
	LockedUntil *time.Time `json:"locked_until,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
}

func (Task) TableName() string { return "reliability_compensation_tasks" }

// OrderStateRecord is the guarded order state table used by the local
// reference harness. The production order service keeps the same state
// machine on its own orders.payment_status column via a conditional UPDATE.
type OrderStateRecord struct {
	OrderID     uint64    `gorm:"primaryKey" json:"order_id"`
	Status      string    `gorm:"size:20;not null;default:PENDING;index" json:"status"`
	LastEventID string    `gorm:"size:191" json:"last_event_id,omitempty"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func (OrderStateRecord) TableName() string { return "reliability_order_state" }

// TransactionRecord is the idempotent transaction ledger used by the
// reference harness (the payment service has its own models.Transaction with
// a unique index on payment_id backed by the same guarantee).
type TransactionRecord struct {
	ID         int64     `gorm:"primaryKey;autoIncrement" json:"id"`
	PaymentID  string    `gorm:"size:191;not null;uniqueIndex:uk_txn_payment_id" json:"payment_id"`
	OrderID    uint64    `gorm:"not null;index" json:"order_id"`
	UserID     uint64    `json:"user_id"`
	CustomerID string    `gorm:"size:191" json:"customer_id"`
	Amount     int64     `json:"amount"`
	Currency   string    `gorm:"size:16" json:"currency"`
	Status     string    `gorm:"size:20;not null" json:"status"`
	EventKey   string    `gorm:"size:191" json:"event_key,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

func (TransactionRecord) TableName() string { return "reliability_transactions" }

// Store bundles the GORM handle and the clock used by all workers.
type Store struct {
	DB    *gorm.DB
	Clock Clock
}

// NewStore wraps db.
func NewStore(db *gorm.DB) *Store {
	return &Store{DB: db, Clock: systemClock{}}
}

// Migrate creates all reliability tables and indexes. It is safe to call on
// both PostgreSQL and SQLite.
func Migrate(db *gorm.DB) error {
	return db.AutoMigrate(
		&OutboxRecord{},
		&InboxRecord{},
		&Task{},
		&OrderStateRecord{},
		&TransactionRecord{},
	)
}

// WithTx runs fn inside a transaction.
func (s *Store) WithTx(ctx context.Context, fn func(tx *gorm.DB) error) error {
	return s.DB.WithContext(ctx).Transaction(fn)
}

// IsDuplicateKey reports whether err is a unique-constraint violation from
// either PostgreSQL or SQLite (the two databases used by this codebase).
func IsDuplicateKey(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "duplicate key value violates unique constraint") ||
		strings.Contains(msg, "UNIQUE constraint failed") ||
		strings.Contains(msg, "Duplicate entry")
}

// ClaimResult is the outcome of an inbox claim.
type ClaimResult struct {
	Claimed  bool
	Existing *InboxRecord
}

// ClaimInbox atomically arbitrates a key. When the key is new it inserts a
// CLAIMED row and returns Claimed=true. When it already exists it returns the
// existing row and Claimed=false; callers then wait on / inspect the outcome.
func (s *Store) ClaimInbox(ctx context.Context, key, kind, hash string) (*ClaimResult, error) {
	now := s.Clock.Now()
	rec := &InboxRecord{
		Key:         key,
		Kind:        kind,
		PayloadHash: hash,
		Status:      InboxClaimed,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	err := s.DB.WithContext(ctx).Create(rec).Error
	if err == nil {
		return &ClaimResult{Claimed: true}, nil
	}
	if !IsDuplicateKey(err) {
		return nil, err
	}
	var existing InboxRecord
	if gerr := s.DB.WithContext(ctx).First(&existing, "key = ?", key).Error; gerr != nil {
		return nil, gerr
	}
	return &ClaimResult{Claimed: false, Existing: &existing}, nil
}

// CompleteInbox marks a claimed key DONE with a result reference.
func (s *Store) CompleteInbox(ctx context.Context, key, resultRef string) error {
	now := s.Clock.Now()
	return s.DB.WithContext(ctx).Model(&InboxRecord{}).Where("key = ?", key).
		Updates(map[string]any{
			"status":       InboxDone,
			"result_ref":   resultRef,
			"last_error":   "",
			"updated_at":   now,
			"completed_at": now,
		}).Error
}

// FailInbox marks a claimed key FAILED with the error.
func (s *Store) FailInbox(ctx context.Context, key, cause string) error {
	return s.DB.WithContext(ctx).Model(&InboxRecord{}).Where("key = ?", key).
		Updates(map[string]any{
			"status":     InboxFailed,
			"last_error": cause,
			"updated_at": s.Clock.Now(),
		}).Error
}

// WaitInboxOutcome polls an existing inbox row until it reaches a terminal
// state or the deadline passes. It is used by concurrent duplicate callers
// that lost the claim race.
func (s *Store) WaitInboxOutcome(ctx context.Context, key string, pollInterval time.Duration) (*InboxRecord, error) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		var rec InboxRecord
		err := s.DB.WithContext(ctx).First(&rec, "key = ?", key).Error
		if err == nil && (rec.Status == InboxDone || rec.Status == InboxFailed) {
			return &rec, nil
		}
		select {
		case <-ctx.Done():
			return &rec, ctx.Err()
		case <-ticker.C:
		}
	}
}

// EnqueueTask inserts a compensation task. A duplicate EventKey is a no-op
// returning the existing task (the event was already durably recorded).
func (s *Store) EnqueueTask(ctx context.Context, evKey, evType string, payload []byte, maxAttempts int) (*Task, bool, error) {
	now := s.Clock.Now()
	task := &Task{
		EventKey:    evKey,
		EventType:   evType,
		Payload:     payload,
		Status:      TaskPending,
		MaxAttempts: maxAttempts,
		AvailableAt: now,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	err := s.DB.WithContext(ctx).Create(task).Error
	if err == nil {
		return task, true, nil
	}
	if !IsDuplicateKey(err) {
		return nil, false, err
	}
	var existing Task
	if gerr := s.DB.WithContext(ctx).First(&existing, "event_key = ?", evKey).Error; gerr != nil {
		return nil, false, gerr
	}
	return &existing, false, nil
}

// RequeueStaleTasks returns compensation tasks left in RUNNING with an
// expired lease (or no lease) back to PENDING. Called at worker startup so a
// crashed/killed process's in-flight work is recovered. The cutoff is
// normally time.Now(): at startup the previous process is gone.
func (s *Store) RequeueStaleTasks(ctx context.Context, cutoff time.Time) (int64, error) {
	res := s.DB.WithContext(ctx).Model(&Task{}).
		Where("status = ? AND (locked_until IS NULL OR locked_until < ?)", TaskRunning, cutoff).
		Updates(map[string]any{
			"status":       TaskPending,
			"locked_by":    "",
			"locked_until": nil,
			"available_at": s.Clock.Now(),
			"updated_at":   s.Clock.Now(),
		})
	if res.Error != nil {
		return 0, res.Error
	}
	return res.RowsAffected, nil
}

// RequeueInterruptedTasks reclaims EVERY task left RUNNING at startup. In this
// architecture each queue has one worker per process and a restart means the
// previous owner is dead; the idempotent handler contract makes re-applying
// safe. Lease-based expiry (RequeueStaleTasks) remains available for
// multi-owner deployments.
func (s *Store) RequeueInterruptedTasks(ctx context.Context) (int64, error) {
	res := s.DB.WithContext(ctx).Model(&Task{}).Where("status = ?", TaskRunning).
		Updates(map[string]any{
			"status":       TaskPending,
			"locked_by":    "",
			"locked_until": nil,
			"available_at": s.Clock.Now(),
			"updated_at":   s.Clock.Now(),
		})
	if res.Error != nil {
		return 0, res.Error
	}
	return res.RowsAffected, nil
}

// RequeueStaleOutbox returns outbox rows left in PROCESSING with an expired
// lease back to PENDING.
func (s *Store) RequeueStaleOutbox(ctx context.Context, cutoff time.Time) (int64, error) {
	res := s.DB.WithContext(ctx).Model(&OutboxRecord{}).
		Where("status = ? AND (locked_until IS NULL OR locked_until < ?)", OutboxProcessing, cutoff).
		Updates(map[string]any{
			"status":       OutboxPending,
			"locked_by":    "",
			"locked_until": nil,
			"available_at": s.Clock.Now(),
			"updated_at":   s.Clock.Now(),
		})
	if res.Error != nil {
		return 0, res.Error
	}
	return res.RowsAffected, nil
}

// RequeueInterruptedOutbox reclaims every outbox row left PROCESSING at
// startup (see RequeueInterruptedTasks).
func (s *Store) RequeueInterruptedOutbox(ctx context.Context) (int64, error) {
	res := s.DB.WithContext(ctx).Model(&OutboxRecord{}).Where("status = ?", OutboxProcessing).
		Updates(map[string]any{
			"status":       OutboxPending,
			"locked_by":    "",
			"locked_until": nil,
			"available_at": s.Clock.Now(),
			"updated_at":   s.Clock.Now(),
		})
	if res.Error != nil {
		return 0, res.Error
	}
	return res.RowsAffected, nil
}
