package model

import "time"

// Outbox task lifecycle states stored in example_tasks.
const (
	// OutboxStatusPending means the row is committed but the async task has
	// not been confirmed as published to the queue.
	OutboxStatusPending = "pending"
	// OutboxStatusEnqueued means the async task was confirmed published.
	OutboxStatusEnqueued = "enqueued"
)

// ExampleTask is the transactional outbox row that binds an Example record to
// its async task. The example row and its outbox row are always inserted in
// the same database transaction, so a task can never exist without its
// example and vice versa. Pending rows are retried by the outbox relay until
// the queue publish is confirmed.
type ExampleTask struct {
	ID         uint64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	ExampleID  uint64     `gorm:"column:example_id;not null;index:idx_example_tasks_example_id" json:"example_id"`
	Caller     string     `gorm:"column:caller;type:varchar(255);not null;index:idx_example_tasks_caller_name,unique" json:"caller"`
	Name       string     `gorm:"column:name;type:varchar(255);not null;index:idx_example_tasks_caller_name,unique" json:"name"`
	TaskID     string     `gorm:"column:task_id;type:varchar(64);not null;uniqueIndex:idx_example_tasks_task_id" json:"task_id"`
	Status     string     `gorm:"column:status;type:varchar(32);not null;index:idx_example_tasks_status" json:"status"`
	Attempts   int        `gorm:"column:attempts;not null;default:0" json:"attempts"`
	LastError  string     `gorm:"column:last_error;type:text" json:"last_error,omitempty"`
	EnqueuedAt *time.Time `gorm:"column:enqueued_at" json:"enqueued_at,omitempty"`
	CreatedAt  time.Time  `gorm:"column:created_at;type:timestamp;default:CURRENT_TIMESTAMP;not null" json:"created_at"`
	UpdatedAt  time.Time  `gorm:"column:updated_at;type:timestamp;default:CURRENT_TIMESTAMP;not null" json:"updated_at"`
}

// TableName returns the database table name for ExampleTask.
func (ExampleTask) TableName() string {
	return "example_tasks"
}
