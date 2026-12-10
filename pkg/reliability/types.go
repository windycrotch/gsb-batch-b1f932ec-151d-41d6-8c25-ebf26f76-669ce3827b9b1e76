// Package reliability provides the durable, idempotent primitives that make the
// order and payment event chains converge under failure and concurrency:
//
//   - Transactional outbox: business state and the events that must be emitted
//     are committed in one database transaction. A relay dispatcher publishes
//     them with at-least-once semantics and retries until acknowledged, so a
//     congested or broken event channel can never slow down or lose the
//     business write path.
//   - Durable inbox / idempotency keys: repeated delivery of the same callback
//     or event is arbitrated by a primary key and a unique constraint.
//   - Guarded order state machine: an order can move from PENDING to a terminal
//     state (PAID / FAILED) exactly once; terminal states never regress.
//   - Replayable compensation queue: failed product (or any) handlers are
//     persisted as tasks with retries and an explicit replay entry point.
//     Handlers must be idempotent; the queue's claim protocol plus unique keys
//     guarantee that replay never produces duplicate effects.
//   - Lifecycle: workers track in-flight work and drain or persist within a
//     bounded shutdown window; every record is durable, so a restart resumes
//     exactly the work that was not finished.
//
// The package is storage-agnostic at the worker level: all persistence goes
// through GORM models/tables that work with both PostgreSQL (production) and
// pure-Go SQLite (local reproducible verification).
package reliability

import (
	"context"
	"time"
)

// Canonical order payment states. The legacy services historically stored the
// provider strings "Success"/"Failed"; the state machine below canonicalises
// them and treats any non-pending value as terminal.
const (
	StatusPending = "PENDING"
	StatusPaid    = "PAID"
	StatusFailed  = "FAILED"
)

// Canonical webhook / event outcome strings accepted by the state machine.
func CanonicalStatus(raw string) string {
	switch raw {
	case "PAID", "paid", "Success", "success", "SUCCEEDED", "succeeded", "payment.succeeded":
		return StatusPaid
	case "FAILED", "failed", "Failed", "FAIL", "payment.failed":
		return StatusFailed
	default:
		return raw
	}
}

// IsTerminal reports whether s is a final order status.
func IsTerminal(s string) bool {
	switch CanonicalStatus(s) {
	case StatusPaid, StatusFailed:
		return true
	default:
		return false
	}
}

// Outbox statuses.
const (
	OutboxPending    = "PENDING"
	OutboxProcessing = "PROCESSING"
	OutboxDone       = "DONE"
	OutboxDead       = "DEAD"
)

// Task statuses (compensation queue).
const (
	TaskPending = "PENDING"
	TaskRunning = "RUNNING"
	TaskDone    = "DONE"
	TaskFailed  = "FAILED" // exhausted automatic retries; still replayable
)

// Inbox statuses.
const (
	InboxClaimed = "CLAIMED"
	InboxDone    = "DONE"
	InboxFailed  = "FAILED"
)

// Event is the durable unit stored in the outbox.
type Event struct {
	AggregateType string
	AggregateID   string
	Topic         string
	Key           string
	Payload       []byte
}

// Sink delivers one outbox event to an external channel (Kafka, an HTTP relay,
// an in-memory fake, ...). Implementations MUST be safe for concurrent use.
// A nil error means the event was durably accepted by the channel.
type Sink interface {
	Publish(ctx context.Context, ev *Event) error
}

// Handler applies a compensation task. It MUST be idempotent: the same task
// may be applied more than once (at-least-once claim/replay, crash mid-apply).
type Handler func(ctx context.Context, task *Task) error

// Clock is injectable for tests; production uses time.Now.
type Clock interface {
	Now() time.Time
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now().UTC() }

// ExponentialBackoff returns the delay before attempt (1-based) is retried.
// It is capped at maxDelay and never returns zero for attempt >= 1.
func ExponentialBackoff(attempt int, base, maxDelay time.Duration) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := base << (attempt - 1)
	if d <= 0 || d > maxDelay {
		d = maxDelay
	}
	return d
}
