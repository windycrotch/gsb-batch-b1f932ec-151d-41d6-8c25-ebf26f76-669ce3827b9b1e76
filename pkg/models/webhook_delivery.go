package models

import (
	"time"

	"github.com/google/uuid"
)

// Delivery lifecycle states stored in WebhookDelivery.Status. They describe the
// scheduling state of the row itself, independently of the HTTP outcome columns
// (success/status_code), which stay untouched so the existing delivery-log
// filters and GUI badges keep working.
const (
	// DeliveryStateQueued: persisted and waiting for a worker (or an immediate
	// dispatch) to pick the row up. A queued row is durable: it survives restarts.
	DeliveryStateQueued = "queued"
	// DeliveryStateInFlight: a goroutine has claimed the row and the HTTP attempt
	// is running. At most one in-flight row may exist per (endpoint, payload).
	DeliveryStateInFlight = "in_flight"
	// DeliveryStateScheduled: the last HTTP attempt failed and a retry is scheduled
	// at NextRetryAt. The worker claims the row when the time arrives.
	DeliveryStateScheduled = "scheduled"
	// DeliveryStateSucceeded: the endpoint answered with a 2xx. Terminal.
	DeliveryStateSucceeded = "succeeded"
	// DeliveryStateDead: the attempt budget is spent, retries are disabled, or the
	// endpoint went inactive before the row could run. Terminal.
	DeliveryStateDead = "dead"
)

// WebhookDelivery represents a single delivery attempt for a webhook event.
// Full response details are stored for debugging and retry purposes.
type WebhookDelivery struct {
	ID           uuid.UUID  `gorm:"type:uuid;default:gen_random_uuid();primaryKey" json:"id"`
	EndpointID   uuid.UUID  `gorm:"type:uuid;not null;index" json:"endpoint_id"`
	AppID        uuid.UUID  `gorm:"type:uuid;not null;index" json:"app_id"`
	EventType    string     `gorm:"not null;index" json:"event_type"`
	Payload      string     `gorm:"type:text;not null" json:"payload"`           // JSON payload sent
	Attempt      int        `gorm:"not null;default:1" json:"attempt"`           // Attempt number (1-based)
	StatusCode   int        `json:"status_code"`                                 // HTTP response code (0 = no response)
	ResponseBody string     `gorm:"type:text" json:"response_body"`              // First 1KB of response
	LatencyMs    int64      `json:"latency_ms"`                                  // Round-trip time in milliseconds
	Success      bool       `gorm:"not null;default:false;index" json:"success"` // true = 2xx response
	ErrorMessage string     `json:"error_message"`                               // Network or timeout error
	NextRetryAt  *time.Time `gorm:"index" json:"next_retry_at"`                  // nil = no more retries
	// DeadLetter marks a delivery that will not be retried again: attempts exhausted,
	// retries disabled, or the payload could not be signed.
	DeadLetter bool `gorm:"column:dead_letter;not null;default:false" json:"dead_letter"`
	// Status is the durable scheduling state (see the DeliveryState* constants).
	// Rows are persisted in "queued" before any HTTP work starts, so a redelivery
	// can never be lost to a process restart and can be deduplicated across requests.
	Status string `gorm:"column:status;type:varchar(20);not null;default:'queued';index" json:"status"`
	// DedupKey identifies the event payload within an endpoint (sha256 of the
	// payload). The partial unique index idx_webhook_deliveries_active_dedup on
	// (endpoint_id, dedup_key) guarantees at most one active (queued, in_flight or
	// scheduled) row per endpoint+payload, which is what makes concurrent "retry"
	// clicks converge to a single delivery. No standalone index is declared here:
	// the composite index already leads with endpoint_id, so it serves these lookups.
	DedupKey  string    `gorm:"column:dedup_key;type:char(64);not null;default:''" json:"-"`
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt records the last lifecycle transition (queue, claim, completion).
	UpdatedAt time.Time `json:"updated_at"`

	// Relationship (for preloading, not always needed)
	Endpoint *WebhookEndpoint `gorm:"foreignKey:EndpointID" json:"endpoint,omitempty"`
}

// TableName specifies the table name for WebhookDelivery
func (WebhookDelivery) TableName() string {
	return "webhook_deliveries"
}
