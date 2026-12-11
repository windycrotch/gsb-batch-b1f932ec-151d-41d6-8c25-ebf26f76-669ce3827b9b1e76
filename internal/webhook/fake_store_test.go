package webhook

import (
	"sort"
	"sync"
	"time"

	"github.com/gjovanovicst/auth_api/pkg/models"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// fakeStore is an in-memory deliveryStore used by the service tests. It mirrors
// the invariants the PostgreSQL repository enforces:
//   - at most one active row (queued/in_flight/scheduled) per (endpoint, dedup key);
//   - claim/complete/abandon transitions are conditional on the current status,
//     so two goroutines can never drive the same row twice.
type fakeStore struct {
	mu         sync.Mutex
	endpoints  map[uuid.UUID]*models.WebhookEndpoint
	deliveries map[uuid.UUID]*models.WebhookDelivery
	audits     []models.ActivityLog
	seq        int
}

// Compile-time assertion that the in-memory fake implements the full store.
var _ deliveryStore = (*fakeStore)(nil)

func newFakeStore() *fakeStore {
	return &fakeStore{
		endpoints:  make(map[uuid.UUID]*models.WebhookEndpoint),
		deliveries: make(map[uuid.UUID]*models.WebhookDelivery),
	}
}

func (f *fakeStore) now() time.Time {
	f.seq++
	return time.Now().UTC().Add(time.Duration(f.seq) * time.Nanosecond)
}

// ---- endpoints ----

func (f *fakeStore) CreateEndpoint(ep *models.WebhookEndpoint) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := *ep
	f.endpoints[ep.ID] = &cp
	return nil
}

func (f *fakeStore) GetEndpointByID(id uuid.UUID) (*models.WebhookEndpoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ep, ok := f.endpoints[id]
	if !ok || ep.DeletedAt != nil {
		return nil, gorm.ErrRecordNotFound
	}
	cp := *ep
	return &cp, nil
}

func (f *fakeStore) GetActiveEndpointsForEvent(appID uuid.UUID, eventType string) ([]models.WebhookEndpoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []models.WebhookEndpoint
	for _, ep := range f.endpoints {
		if ep.AppID == appID && ep.EventType == eventType && ep.IsActive && ep.DeletedAt == nil {
			out = append(out, *ep)
		}
	}
	return out, nil
}

func (f *fakeStore) UpdateEndpointActive(id uuid.UUID, isActive bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	ep, ok := f.endpoints[id]
	if !ok {
		return gorm.ErrRecordNotFound
	}
	ep.IsActive = isActive
	return nil
}

func (f *fakeStore) SoftDeleteEndpoint(id uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	ep, ok := f.endpoints[id]
	if !ok {
		return gorm.ErrRecordNotFound
	}
	now := f.now()
	ep.DeletedAt = &now
	return nil
}

func (f *fakeStore) SetEndpointSecret(id uuid.UUID, encrypted []byte, keyVersion int16) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	ep, ok := f.endpoints[id]
	if !ok {
		return gorm.ErrRecordNotFound
	}
	ep.SecretEnc = append([]byte(nil), encrypted...)
	ep.SecretKeyVersion = keyVersion
	ep.Secret = ""
	return nil
}

func (f *fakeStore) ListEndpointsWithPlaintextSecret() ([]models.WebhookEndpoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []models.WebhookEndpoint
	for _, ep := range f.endpoints {
		if ep.Secret != "" && len(ep.SecretEnc) == 0 {
			out = append(out, *ep)
		}
	}
	return out, nil
}

func (f *fakeStore) ListEndpointsByApp(appID uuid.UUID, _, _ int) ([]models.WebhookEndpoint, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []models.WebhookEndpoint
	for _, ep := range f.endpoints {
		if ep.AppID == appID && ep.DeletedAt == nil {
			out = append(out, *ep)
		}
	}
	return out, int64(len(out)), nil
}

func (f *fakeStore) ListAllEndpoints(_, _ int) ([]models.WebhookEndpoint, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []models.WebhookEndpoint
	for _, ep := range f.endpoints {
		if ep.DeletedAt == nil {
			out = append(out, *ep)
		}
	}
	return out, int64(len(out)), nil
}

func (f *fakeStore) CountPlaintextEndpoints() (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for _, ep := range f.endpoints {
		if ep.Secret != "" && len(ep.SecretEnc) == 0 {
			n++
		}
	}
	return n, nil
}

func (f *fakeStore) CountEncryptedEndpoints() (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for _, ep := range f.endpoints {
		if len(ep.SecretEnc) > 0 {
			n++
		}
	}
	return n, nil
}

// ---- deliveries ----

func active(status string) bool {
	return status == models.DeliveryStateQueued ||
		status == models.DeliveryStateInFlight ||
		status == models.DeliveryStateScheduled
}

func (f *fakeStore) InsertQueuedDelivery(d *models.WebhookDelivery) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, existing := range f.deliveries {
		if existing.EndpointID == d.EndpointID && existing.DedupKey == d.DedupKey && active(existing.Status) {
			return ErrDuplicateActiveDelivery
		}
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = f.now()
	}
	d.UpdatedAt = f.now()
	d.Status = models.DeliveryStateQueued
	cp := *d
	f.deliveries[d.ID] = &cp
	return nil
}

func (f *fakeStore) ClaimDelivery(id uuid.UUID) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.deliveries[id]
	if !ok || (d.Status != models.DeliveryStateQueued && d.Status != models.DeliveryStateScheduled) {
		return false, nil
	}
	d.Status = models.DeliveryStateInFlight
	d.UpdatedAt = f.now()
	return true, nil
}

func (f *fakeStore) ListDueDeliveries(now time.Time, limit int) ([]models.WebhookDelivery, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	type candidate struct {
		at time.Time
		id uuid.UUID
	}
	var candidates []candidate
	for _, d := range f.deliveries {
		if d.Status == models.DeliveryStateQueued ||
			(d.Status == models.DeliveryStateScheduled && d.NextRetryAt != nil && !d.NextRetryAt.After(now)) {
			candidates = append(candidates, candidate{d.CreatedAt, d.ID})
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].at.Before(candidates[j].at) })
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}

	out := make([]models.WebhookDelivery, 0, len(candidates))
	for _, c := range candidates {
		out = append(out, *f.deliveries[c.id])
	}
	return out, nil
}

func (f *fakeStore) CompleteDelivery(d *models.WebhookDelivery) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	existing, ok := f.deliveries[d.ID]
	if !ok || existing.Status != models.DeliveryStateInFlight {
		return gorm.ErrRecordNotFound
	}
	d.UpdatedAt = f.now()
	cp := *d
	f.deliveries[d.ID] = &cp
	return nil
}

func (f *fakeStore) AbandonDelivery(d *models.WebhookDelivery) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	existing, ok := f.deliveries[d.ID]
	if !ok || (existing.Status != models.DeliveryStateQueued && existing.Status != models.DeliveryStateInFlight) {
		return gorm.ErrRecordNotFound
	}
	d.UpdatedAt = f.now()
	cp := *d
	f.deliveries[d.ID] = &cp
	return nil
}

func (f *fakeStore) RequeueInFlight() (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for _, d := range f.deliveries {
		if d.Status == models.DeliveryStateInFlight {
			d.Status = models.DeliveryStateQueued
			d.NextRetryAt = nil
			d.UpdatedAt = f.now()
			n++
		}
	}
	return n, nil
}

func (f *fakeStore) GetDeliveryByID(id uuid.UUID) (*models.WebhookDelivery, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.deliveries[id]
	if !ok {
		return nil, gorm.ErrRecordNotFound
	}
	cp := *d
	return &cp, nil
}

func (f *fakeStore) ListDeliveries(_ DeliveryFilter, _, _ int) ([]models.WebhookDelivery, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]models.WebhookDelivery, 0, len(f.deliveries))
	for _, d := range f.deliveries {
		out = append(out, *d)
	}
	return out, int64(len(out)), nil
}

func (f *fakeStore) ListTerminalFailures(endpointID uuid.UUID, limit int) ([]models.WebhookDelivery, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []models.WebhookDelivery
	for _, d := range f.deliveries {
		if d.EndpointID == endpointID && d.Status == models.DeliveryStateDead {
			out = append(out, *d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *fakeStore) CountTerminalFailures(endpointID uuid.UUID) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for _, d := range f.deliveries {
		if d.EndpointID == endpointID && d.Status == models.DeliveryStateDead {
			n++
		}
	}
	return n, nil
}

func (f *fakeStore) CreateActivityLog(entry *models.ActivityLog) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.audits = append(f.audits, *entry)
	return nil
}

// ---- test inspection helpers ----

// snapshotDeliveries returns copies of all delivery rows for assertions.
func (f *fakeStore) snapshotDeliveries() []models.WebhookDelivery {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]models.WebhookDelivery, 0, len(f.deliveries))
	for _, d := range f.deliveries {
		out = append(out, *d)
	}
	return out
}

// auditCount returns how many redelivery audit entries were written.
func (f *fakeStore) auditCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.audits)
}

// activeCountPerPayload reports how many active rows exist for each dedup key.
// The single-flight contract requires every value to be at most 1.
func (f *fakeStore) activeCountPerPayload(endpointID uuid.UUID) map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	counts := make(map[string]int)
	for _, d := range f.deliveries {
		if d.EndpointID == endpointID && active(d.Status) {
			counts[d.DedupKey]++
		}
	}
	return counts
}

func (f *fakeStore) countByStatus(endpointID uuid.UUID, status string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, d := range f.deliveries {
		if d.EndpointID == endpointID && d.Status == status {
			n++
		}
	}
	return n
}
