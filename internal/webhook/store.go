package webhook

import (
	"time"

	"github.com/gjovanovicst/auth_api/pkg/models"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// deliveryStore is the persistence surface the Service uses. The concrete
// implementation is *Repository (PostgreSQL); tests substitute an in-memory
// fake so the concurrency, shutdown and dedup contracts can be exercised
// without a database.
type deliveryStore interface {
	CreateEndpoint(ep *models.WebhookEndpoint) error
	GetEndpointByID(id uuid.UUID) (*models.WebhookEndpoint, error)
	GetActiveEndpointsForEvent(appID uuid.UUID, eventType string) ([]models.WebhookEndpoint, error)
	UpdateEndpointActive(id uuid.UUID, isActive bool) error
	SoftDeleteEndpoint(id uuid.UUID) error
	SetEndpointSecret(id uuid.UUID, encrypted []byte, keyVersion int16) error
	ListEndpointsWithPlaintextSecret() ([]models.WebhookEndpoint, error)
	ListEndpointsByApp(appID uuid.UUID, page, pageSize int) ([]models.WebhookEndpoint, int64, error)
	ListAllEndpoints(page, pageSize int) ([]models.WebhookEndpoint, int64, error)
	CountPlaintextEndpoints() (int64, error)
	CountEncryptedEndpoints() (int64, error)
	ListDeliveries(filter DeliveryFilter, page, pageSize int) ([]models.WebhookDelivery, int64, error)
	GetDeliveryByID(id uuid.UUID) (*models.WebhookDelivery, error)

	// InsertQueuedDelivery persists a brand-new row in the queued state. It must
	// return ErrDuplicateActiveDelivery when the single-flight unique index
	// (endpoint + payload while the row is active) rejects the insert, so the
	// service can treat the request as a no-op instead of a failure.
	InsertQueuedDelivery(d *models.WebhookDelivery) error

	// ListDueDeliveries returns up to limit active rows that are ready to run —
	// queued rows, or scheduled rows whose NextRetryAt has arrived — oldest first.
	// It is a read-only view: the actual ownership transfer happens in
	// ClaimDelivery inside the delivery goroutine, so two workers listing the same
	// row still cannot both run it.
	ListDueDeliveries(now time.Time, limit int) ([]models.WebhookDelivery, error)

	// ClaimDelivery atomically moves one specific active row into in_flight. It
	// returns false when the row is no longer claimable (already claimed, or in a
	// terminal state), which is the authoritative single-flight check for an
	// immediate dispatch racing the worker or another process.
	ClaimDelivery(id uuid.UUID) (bool, error)

	// CompleteDelivery persists the HTTP outcome of an in-flight row using the
	// target status already set on d by the service (succeeded, scheduled or
	// dead). It must only touch rows still in_flight, so a shutdown requeue and a
	// late HTTP completion cannot overwrite each other; it returns
	// gorm.ErrRecordNotFound when the row was no longer in_flight.
	CompleteDelivery(d *models.WebhookDelivery) error

	// RequeueInFlight moves every in-flight row back to the queued state and
	// clears its retry time, so the worker picks it up promptly on the next tick
	// or after a restart. Used during shutdown and at startup to recover attempts
	// interrupted mid-flight.
	RequeueInFlight() (int64, error)

	// AbandonDelivery moves an active (queued or in_flight) row straight to the
	// dead state because its endpoint was disabled or deleted. No further retry
	// is scheduled. Returns gorm.ErrRecordNotFound when the row had already
	// reached a terminal state elsewhere.
	AbandonDelivery(d *models.WebhookDelivery) error

	ListTerminalFailures(endpointID uuid.UUID, limit int) ([]models.WebhookDelivery, error)
	CountTerminalFailures(endpointID uuid.UUID) (int64, error)
	CreateActivityLog(entry *models.ActivityLog) error
}

// ErrDuplicateActiveDelivery is returned when an insert violates the single-flight
// guarantee: an active (queued/in_flight/scheduled) delivery already exists for
// the same endpoint and payload.
var ErrDuplicateActiveDelivery = gorm.ErrDuplicatedKey

// Compile-time assertion that the PostgreSQL repository implements the full store.
var _ deliveryStore = (*Repository)(nil)
