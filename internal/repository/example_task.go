package repository

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"github.com/arixbit/ginblade/internal/model"
)

// ErrDuplicateOutboxEntry means an outbox row already exists for the same
// caller and name. Services translate this into an idempotent replay instead
// of creating another task.
var ErrDuplicateOutboxEntry = errors.New("repository: duplicate example task entry")

// ExampleTaskOutbox persists the transactional outbox rows binding examples to
// their async tasks.
type ExampleTaskOutbox struct {
	db *gorm.DB
}

// NewExampleTaskOutbox creates an ExampleTaskOutbox.
func NewExampleTaskOutbox(db *gorm.DB) *ExampleTaskOutbox {
	return &ExampleTaskOutbox{db: db}
}

// CreateWithExample inserts the example and its outbox row in the caller's
// transaction (or a new one when ctx carries none). Both rows commit or
// roll back together, so a task can never exist without its example.
// ErrDuplicateOutboxEntry is returned when the (caller, name) pair already
// exists; the transaction is rolled back and nothing is written.
func (r *ExampleTaskOutbox) CreateWithExample(ctx context.Context, example *model.Example, entry *model.ExampleTask) error {
	return InTx(ctx, r.db, func(txCtx context.Context) error {
		tx := dbFromContext(txCtx, r.db)
		if err := tx.WithContext(txCtx).Create(example).Error; err != nil {
			return err
		}
		entry.ExampleID = example.ID
		if err := tx.WithContext(txCtx).Create(entry).Error; err != nil {
			if isDuplicateKeyError(err) {
				return ErrDuplicateOutboxEntry
			}
			return err
		}
		return nil
	})
}

// FindByCallerAndName returns the outbox row for the (caller, name) pair. It
// returns gorm.ErrRecordNotFound when no row exists.
func (r *ExampleTaskOutbox) FindByCallerAndName(ctx context.Context, caller, name string) (*model.ExampleTask, error) {
	var entry model.ExampleTask
	err := dbFromContext(ctx, r.db).WithContext(ctx).
		Where("caller = ? AND name = ?", caller, name).
		First(&entry).Error
	if err != nil {
		return nil, err
	}
	return &entry, nil
}

// FindByID returns the outbox row by primary key.
func (r *ExampleTaskOutbox) FindByID(ctx context.Context, id uint64) (*model.ExampleTask, error) {
	var entry model.ExampleTask
	err := dbFromContext(ctx, r.db).WithContext(ctx).First(&entry, id).Error
	if err != nil {
		return nil, err
	}
	return &entry, nil
}

// MarkEnqueued flips a pending row to enqueued and records the confirmation
// time. Rows already enqueued are left untouched, which makes repeated
// confirmations (e.g. after a TaskID conflict) idempotent.
func (r *ExampleTaskOutbox) MarkEnqueued(ctx context.Context, id uint64, now time.Time) error {
	return dbFromContext(ctx, r.db).WithContext(ctx).
		Model(&model.ExampleTask{}).
		Where("id = ? AND status = ?", id, model.OutboxStatusPending).
		Updates(map[string]any{
			"status":      model.OutboxStatusEnqueued,
			"enqueued_at": now,
			"last_error":  "",
		}).Error
}

// RecordAttempt stores the latest delivery attempt outcome. Attempts always
// increment; last_error is cleared on success. Pending rows keep their status
// until MarkEnqueued confirms the publish.
func (r *ExampleTaskOutbox) RecordAttempt(ctx context.Context, id uint64, attempts int, lastError string) error {
	return dbFromContext(ctx, r.db).WithContext(ctx).
		Model(&model.ExampleTask{}).
		Where("id = ?", id).
		Updates(map[string]any{
			"attempts":   attempts,
			"last_error": lastError,
		}).Error
}

// ListPending returns pending rows that are old enough to be retried, ordered
// oldest first so crashed requests are recovered before newer ones. The age
// threshold lets the originating request finish its synchronous publish
// without racing the relay.
func (r *ExampleTaskOutbox) ListPending(ctx context.Context, olderThan time.Time, limit int) ([]model.ExampleTask, error) {
	var entries []model.ExampleTask
	err := dbFromContext(ctx, r.db).WithContext(ctx).
		Where("status = ? AND updated_at < ?", model.OutboxStatusPending, olderThan).
		Order("id ASC").
		Limit(limit).
		Find(&entries).Error
	if err != nil {
		return nil, err
	}
	return entries, nil
}

// CountByStatus reports how many outbox rows currently have the given status.
func (r *ExampleTaskOutbox) CountByStatus(ctx context.Context, status string) (int64, error) {
	var total int64
	err := dbFromContext(ctx, r.db).WithContext(ctx).
		Model(&model.ExampleTask{}).
		Where("status = ?", status).
		Count(&total).Error
	return total, err
}

// IsDuplicateEntry reports whether err marks a duplicate (caller, name) insert.
func IsDuplicateEntry(err error) bool {
	return errors.Is(err, ErrDuplicateOutboxEntry)
}
