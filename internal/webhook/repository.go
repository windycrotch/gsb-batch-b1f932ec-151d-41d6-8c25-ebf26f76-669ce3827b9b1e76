package webhook

import (
	"errors"
	"time"

	"github.com/gjovanovicst/auth_api/pkg/models"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Repository handles all database operations for webhook endpoints and deliveries.
type Repository struct {
	db *gorm.DB
}

// NewRepository creates a new webhook repository.
func NewRepository(db *gorm.DB) *Repository {
	return &Repository{db: db}
}

// ============================================================================
// Endpoint operations
// ============================================================================

// CreateEndpoint persists a new webhook endpoint.
func (r *Repository) CreateEndpoint(ep *models.WebhookEndpoint) error {
	return r.db.Create(ep).Error
}

// GetEndpointByID returns a webhook endpoint by its primary key.
func (r *Repository) GetEndpointByID(id uuid.UUID) (*models.WebhookEndpoint, error) {
	var ep models.WebhookEndpoint
	if err := r.db.Where("id = ? AND deleted_at IS NULL", id).First(&ep).Error; err != nil {
		return nil, err
	}
	return &ep, nil
}

// GetEndpointByAppAndEvent returns the endpoint for a specific (appID, eventType) pair.
func (r *Repository) GetEndpointByAppAndEvent(appID uuid.UUID, eventType string) (*models.WebhookEndpoint, error) {
	var ep models.WebhookEndpoint
	if err := r.db.Where("app_id = ? AND event_type = ? AND deleted_at IS NULL", appID, eventType).First(&ep).Error; err != nil {
		return nil, err
	}
	return &ep, nil
}

// ListEndpointsByApp returns all (non-deleted) webhook endpoints for an application.
func (r *Repository) ListEndpointsByApp(appID uuid.UUID, page, pageSize int) ([]models.WebhookEndpoint, int64, error) {
	var endpoints []models.WebhookEndpoint
	var total int64

	query := r.db.Model(&models.WebhookEndpoint{}).Where("app_id = ? AND deleted_at IS NULL", appID)
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	offset := (page - 1) * pageSize
	if err := query.Order("created_at DESC").Offset(offset).Limit(pageSize).Find(&endpoints).Error; err != nil {
		return nil, 0, err
	}
	return endpoints, total, nil
}

// ListAllEndpoints returns all non-deleted webhook endpoints (admin use).
func (r *Repository) ListAllEndpoints(page, pageSize int) ([]models.WebhookEndpoint, int64, error) {
	var endpoints []models.WebhookEndpoint
	var total int64

	query := r.db.Model(&models.WebhookEndpoint{}).Where("deleted_at IS NULL")
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	offset := (page - 1) * pageSize
	if err := query.Order("created_at DESC").Offset(offset).Limit(pageSize).Find(&endpoints).Error; err != nil {
		return nil, 0, err
	}
	return endpoints, total, nil
}

// GetActiveEndpointsForEvent returns all active (non-deleted, is_active=true) endpoints
// for a given appID and eventType. Used by the dispatch path.
func (r *Repository) GetActiveEndpointsForEvent(appID uuid.UUID, eventType string) ([]models.WebhookEndpoint, error) {
	var endpoints []models.WebhookEndpoint
	if err := r.db.Where("app_id = ? AND event_type = ? AND is_active = true AND deleted_at IS NULL", appID, eventType).
		Find(&endpoints).Error; err != nil {
		return nil, err
	}
	return endpoints, nil
}

// UpdateEndpointActive sets the is_active flag on an endpoint.
func (r *Repository) UpdateEndpointActive(id uuid.UUID, isActive bool) error {
	return r.db.Model(&models.WebhookEndpoint{}).Where("id = ?", id).Update("is_active", isActive).Error
}

// SoftDeleteEndpoint sets deleted_at on an endpoint.
func (r *Repository) SoftDeleteEndpoint(id uuid.UUID) error {
	now := time.Now().UTC()
	return r.db.Model(&models.WebhookEndpoint{}).Where("id = ?", id).Update("deleted_at", now).Error
}

// ListEndpointsWithPlaintextSecret returns every endpoint whose signing secret has not
// been migrated to encrypted storage yet. Soft-deleted rows are included on purpose: a
// backup of the table must not leak their secrets either.
func (r *Repository) ListEndpointsWithPlaintextSecret() ([]models.WebhookEndpoint, error) {
	var endpoints []models.WebhookEndpoint
	err := r.db.
		Where("secret <> '' AND (secret_enc IS NULL OR length(secret_enc) = 0)").
		Find(&endpoints).Error
	return endpoints, err
}

// CountPlaintextEndpoints returns how many endpoints still store a legacy plaintext secret.
func (r *Repository) CountPlaintextEndpoints() (int64, error) {
	var total int64
	err := r.db.Model(&models.WebhookEndpoint{}).
		Where("secret <> '' AND (secret_enc IS NULL OR length(secret_enc) = 0)").
		Count(&total).Error
	return total, err
}

// CountEncryptedEndpoints returns how many endpoints already store an encrypted secret.
func (r *Repository) CountEncryptedEndpoints() (int64, error) {
	var total int64
	err := r.db.Model(&models.WebhookEndpoint{}).
		Where("secret_enc IS NOT NULL AND length(secret_enc) > 0").
		Count(&total).Error
	return total, err
}

// SetEndpointSecret stores the encrypted secret and clears the legacy plaintext column
// in the same statement, so a row is never left with both representations.
func (r *Repository) SetEndpointSecret(id uuid.UUID, encrypted []byte, keyVersion int16) error {
	return r.db.Model(&models.WebhookEndpoint{}).
		Where("id = ?", id).
		Updates(map[string]interface{}{
			"secret_enc":         encrypted,
			"secret_key_version": keyVersion,
			"secret":             "",
		}).Error
}

// ============================================================================
// Delivery operations
// ============================================================================

// InsertQueuedDelivery persists a new row in the queued state. A violation of
// the partial unique index on (endpoint_id, dedup_key) is translated into
// ErrDuplicateActiveDelivery so callers can collapse concurrent redelivery
// requests into a no-op instead of surfacing a 500.
func (r *Repository) InsertQueuedDelivery(d *models.WebhookDelivery) error {
	d.Status = models.DeliveryStateQueued
	if err := r.db.Create(d).Error; err != nil {
		if isDuplicateKeyError(err) {
			return ErrDuplicateActiveDelivery
		}
		return err
	}
	return nil
}

// ListDueDeliveries returns the active rows that are ready to run without
// changing their state. Ownership is transferred later, per row, through
// ClaimDelivery — keeping the read and the claim separate means a slow poll
// never holds rows hostage and two workers cannot double-run a delivery.
func (r *Repository) ListDueDeliveries(now time.Time, limit int) ([]models.WebhookDelivery, error) {
	var due []models.WebhookDelivery
	err := r.db.
		Where("status = ? OR (status = ? AND next_retry_at IS NOT NULL AND next_retry_at <= ?)",
			models.DeliveryStateQueued, models.DeliveryStateScheduled, now).
		Order("created_at ASC").
		Limit(limit).
		Find(&due).Error
	if err != nil {
		return nil, err
	}
	return due, nil
}

// ClaimDelivery atomically claims one specific row. The conditional UPDATE only
// matches a row still in an active state, so a second claimant (another process,
// the worker, or a repeated immediate dispatch) gets RowsAffected == 0.
func (r *Repository) ClaimDelivery(id uuid.UUID) (bool, error) {
	res := r.db.Model(&models.WebhookDelivery{}).
		Where("id = ? AND status IN ?", id, []string{models.DeliveryStateQueued, models.DeliveryStateScheduled}).
		Updates(map[string]interface{}{
			"status":     models.DeliveryStateInFlight,
			"updated_at": time.Now().UTC(),
		})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

// CompleteDelivery writes the HTTP outcome of an in-flight row. The target
// lifecycle state is computed by the service and passed in on d.Status; this
// method only persists it, conditionally on the row still being in_flight. If
// shutdown already requeued the row, RowsAffected is zero and the late
// completion is discarded so the requeued copy stays authoritative.
func (r *Repository) CompleteDelivery(d *models.WebhookDelivery) error {
	d.UpdatedAt = time.Now().UTC()

	res := r.db.Model(&models.WebhookDelivery{}).
		Where("id = ? AND status = ?", d.ID, models.DeliveryStateInFlight).
		Select("status", "status_code", "response_body", "latency_ms", "success",
			"error_message", "next_retry_at", "dead_letter", "attempt", "updated_at").
		Updates(d)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		// The row was requeued by shutdown while the HTTP call was still running.
		// Nothing to persist: the requeued row carries the next legitimate attempt.
		return gorm.ErrRecordNotFound
	}
	return nil
}

// RequeueInFlight returns every in-flight row to a worker-claimable state. It
// runs at startup (to recover rows a previous process left behind) and at the
// end of shutdown (to recover attempts that did not finish in the drain window).
func (r *Repository) RequeueInFlight() (int64, error) {
	now := time.Now().UTC()
	res := r.db.Model(&models.WebhookDelivery{}).
		Where("status = ?", models.DeliveryStateInFlight).
		Updates(map[string]interface{}{
			"status":        models.DeliveryStateQueued,
			"next_retry_at": nil,
			"updated_at":    now,
		})
	return res.RowsAffected, res.Error
}

// AbandonDelivery retires an active row to the dead state. The WHERE clause
// accepts both queued and in_flight rows so a queued attempt whose endpoint went
// inactive can be retired without claiming it first.
func (r *Repository) AbandonDelivery(d *models.WebhookDelivery) error {
	d.UpdatedAt = time.Now().UTC()
	d.Status = models.DeliveryStateDead
	d.DeadLetter = true
	d.Success = false
	d.NextRetryAt = nil

	res := r.db.Model(&models.WebhookDelivery{}).
		Where("id = ? AND status IN ?", d.ID, []string{models.DeliveryStateQueued, models.DeliveryStateInFlight}).
		Select("status", "success", "dead_letter", "next_retry_at", "error_message", "updated_at").
		Updates(d)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// GetDeliveryByID returns a single delivery attempt by primary key.
func (r *Repository) GetDeliveryByID(id uuid.UUID) (*models.WebhookDelivery, error) {
	var delivery models.WebhookDelivery
	if err := r.db.First(&delivery, "id = ?", id).Error; err != nil {
		return nil, err
	}
	return &delivery, nil
}

// ListDeliveries returns delivery attempts matching the filter, newest first.
func (r *Repository) ListDeliveries(filter DeliveryFilter, page, pageSize int) ([]models.WebhookDelivery, int64, error) {
	var deliveries []models.WebhookDelivery
	var total int64

	countQuery := filter.apply(r.db.Model(&models.WebhookDelivery{}))
	if err := countQuery.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	offset := (page - 1) * pageSize
	dataQuery := filter.apply(r.db.Model(&models.WebhookDelivery{}))
	if err := dataQuery.Order("created_at DESC").Offset(offset).Limit(pageSize).Find(&deliveries).Error; err != nil {
		return nil, 0, err
	}

	return deliveries, total, nil
}

// ListTerminalFailures returns failed attempts that will not run again: rows in
// the dead state. Results are newest first so the caller can keep the latest
// payload for each event. Active rows (queued/in_flight/scheduled) are excluded,
// so a redelivery that is already pending never gets enqueued twice.
func (r *Repository) ListTerminalFailures(endpointID uuid.UUID, limit int) ([]models.WebhookDelivery, error) {
	var deliveries []models.WebhookDelivery
	if err := r.db.
		Where("endpoint_id = ? AND status = ?", endpointID, models.DeliveryStateDead).
		Order("created_at DESC").
		Limit(limit).
		Find(&deliveries).Error; err != nil {
		return nil, err
	}
	return deliveries, nil
}

// CountTerminalFailures counts the attempts that will not run again for an endpoint.
func (r *Repository) CountTerminalFailures(endpointID uuid.UUID) (int64, error) {
	var total int64
	err := r.db.Model(&models.WebhookDelivery{}).
		Where("endpoint_id = ? AND status = ?", endpointID, models.DeliveryStateDead).
		Count(&total).Error
	return total, err
}

// CreateActivityLog persists an audit trail entry.
func (r *Repository) CreateActivityLog(entry *models.ActivityLog) error {
	return r.db.Create(entry).Error
}

// isDuplicateKeyError reports whether err is a PostgreSQL unique-violation
// (SQLSTATE 23505), including the wrapped driver error GORM returns.
func isDuplicateKeyError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) && pgErr.SQLState() == "23505" {
		return true
	}
	// Fallback for driver versions that do not expose the typed error through As.
	msg := err.Error()
	return contains(msg, "23505") || contains(msg, "duplicate key")
}
