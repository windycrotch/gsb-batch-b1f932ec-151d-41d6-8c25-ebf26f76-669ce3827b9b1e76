package permits

import "time"

type PermitStatus string

const (
	PermitStatusActive   PermitStatus = "active"
	PermitStatusReleased PermitStatus = "released"
	PermitStatusExpired  PermitStatus = "expired"
)

type Permit struct {
	ID             string       `json:"id"` /* UUID: unique across instances, not guessable */
	ProductID      string       `json:"product_id"`
	TenantID       string       `json:"tenant_id"`
	Resource       string       `json:"resource"`
	IdempotencyKey string       `json:"idempotency_key,omitempty"`
	Status         PermitStatus `json:"status" enums:"active,released,expired"`

	CreatedAt     time.Time  `json:"created_at"` /* Renewals can't extend past CreatedAt + MaxPermitTTL */
	ExpiresAt     time.Time  `json:"expires_at"`
	RenewalCount  int        `json:"renewal_count"`
	LastRenewedAt *time.Time `json:"last_renewed_at,omitempty"` /* nil = never renewed */
}

/*
UsageKey identifies one capacity counter. Limits are hierarchical, so one acquire checks three:

	{Resource}                      -> GlobalLimit
	{Resource, ProductID}           -> product limit
	{Resource, ProductID, TenantID} -> tenant limit
*/
type UsageKey struct {
	Resource  string
	ProductID string
	TenantID  string
}

/* One limit the repository must enforce: the counter at key must stay below limit */
type limitCheck struct {
	scope string /* "global", "product" or "tenant", used in the error cause */
	key   UsageKey
	limit int
}

type ResourceUsage struct {
	ActivePermits int
	Waiters       int /* Checked against MaxWaiters when waiting is enabled */
}

type AcquisitionOutcome string

const (
	AcquisitionGranted     AcquisitionOutcome = "granted"
	AcquisitionRejected    AcquisitionOutcome = "rejected"
	AcquisitionWaitTimeout AcquisitionOutcome = "wait_timeout"
)

/*
AcquisitionRecord describes one acquire decision. It is meant for logs/metrics, so it is
deliberately not stored on memoryRepository: an in-memory list would grow without bound.
*/
type AcquisitionRecord struct {
	ProductID      string
	TenantID       string
	Resource       string
	IdempotencyKey string
	PermitID       string /* Set only when granted */
	Outcome        AcquisitionOutcome
	ReasonCode     string /* Set only when rejected, e.g. "tenant_limit_reached" */
	WaitDuration   time.Duration
	OccurredAt     time.Time
}

/* Filters for listing permits; empty fields match everything */
type PermitFilter struct {
	Resource  string
	ProductID string
	TenantID  string
	Status    PermitStatus
	Cursor    string /* Where the previous page stopped; "" = first page */
	Limit     int    /* Page size */
}

/* One page of permits. NextCursor is "" when there are no more pages */
type PermitPage struct {
	Permits    []Permit `json:"permits"`
	NextCursor string   `json:"next_cursor" example:"1792"` // Pass as ?cursor= to get the next page; empty = last page
}

func (f PermitFilter) matches(p Permit) bool {
	return (f.Resource == "" || p.Resource == f.Resource) &&
		(f.ProductID == "" || p.ProductID == f.ProductID) &&
		(f.TenantID == "" || p.TenantID == f.TenantID) &&
		(f.Status == "" || p.Status == f.Status)
}

/* The three capacity counters a permit occupies, same order as the acquire checks */
func (p Permit) usageKeys() []UsageKey {
	return []UsageKey{
		{Resource: p.Resource},
		{Resource: p.Resource, ProductID: p.ProductID},
		{Resource: p.Resource, ProductID: p.ProductID, TenantID: p.TenantID},
	}
}
