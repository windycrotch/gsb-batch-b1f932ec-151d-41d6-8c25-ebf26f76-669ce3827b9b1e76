package permits

import (
	"context"
	"slices"
	"strconv"
	"sync"
	"time"
)

/*
PermitRepository is what the service depends on. Any storage (memory today, Postgres/Redis later)
can be plugged in by implementing these methods with the same behavior.
ctx is first so storages that do I/O can stop on cancellation or timeout; memory ignores it.
*/
type PermitRepository interface {
	listPermits(ctx context.Context, filter PermitFilter) (PermitPage, error)
	getPermit(ctx context.Context, id string) (Permit, error)
	acquirePermit(ctx context.Context, permit Permit, checks []limitCheck) (Permit, error)

	removePermit(ctx context.Context, id string) (Permit, error)

	/* Applies extendLease atomically with reading the permit */
	renewPermit(ctx context.Context, id string, now time.Time, ttl, maxLifetime time.Duration) (Permit, error)

	getCurrentResourceUsage(ctx context.Context, key UsageKey) int

	/* Waiter slots per resource, so at most MaxWaiters requests wait at once */
	tryAddWaiter(ctx context.Context, resource string, maxWaiters int) bool
	removeWaiter(ctx context.Context, resource string)
}

type memoryRepository struct {
	mux              sync.Mutex
	permits          map[string]Permit         /* Permit.ID ==> permit */
	idempotentPermit map[idempotencyKey]string /* (product, idempotency key) ==> Permit.ID */
	usage            map[UsageKey]ResourceUsage
}

/* Idempotency keys are only unique within a product, so the product is part of the key */
type idempotencyKey struct {
	ProductID      string
	IdempotencyKey string
}

/* Maps must be created with make before writing to them, otherwise Go panics */
func NewMemoryRepository() PermitRepository {
	return &memoryRepository{
		permits:          make(map[string]Permit),
		idempotentPermit: make(map[idempotencyKey]string),
		usage:            make(map[UsageKey]ResourceUsage),
	}
}

/* Newest first. The cursor is simply the offset into that order */
func (mem *memoryRepository) listPermits(ctx context.Context, filter PermitFilter) (PermitPage, error) {
	mem.mux.Lock()
	matched := make([]Permit, 0)
	for _, permit := range mem.permits {
		if filter.matches(permit) {
			matched = append(matched, permit)
		}
	}
	mem.mux.Unlock()

	slices.SortFunc(matched, func(a, b Permit) int { return b.CreatedAt.Compare(a.CreatedAt) })

	offset, _ := strconv.Atoi(filter.Cursor) /* Validated as numeric by the handler; "" = 0 */
	start := min(offset, len(matched))
	end := min(start+filter.Limit, len(matched))

	page := PermitPage{Permits: matched[start:end]}
	if end < len(matched) {
		page.NextCursor = strconv.Itoa(end)
	}

	return page, nil
}

func (mem *memoryRepository) getPermit(ctx context.Context, id string) (Permit, error) {
	mem.mux.Lock()
	defer mem.mux.Unlock()

	permit, ok := mem.permits[id]
	if !ok {
		return Permit{}, errPermitNotFound()
	}

	return permit, nil
}

/*
Checks every limit and stores the permit as one step, so no other request can slip in between.
A retry with the same (product, idempotency key) gets the original permit back and changes nothing,
even when the limits are full now.
*/
func (mem *memoryRepository) acquirePermit(ctx context.Context, permit Permit, checks []limitCheck) (Permit, error) {
	/* Held until return: the check and the create below must not be interleaved with another request */
	mem.mux.Lock()
	defer mem.mux.Unlock()

	/* Checking if the permit already exists and if does then return that permit instead */
	key := idempotencyKey{ProductID: permit.ProductID, IdempotencyKey: permit.IdempotencyKey}
	if existingID, exists := mem.idempotentPermit[key]; exists {
		return mem.permits[existingID], nil
	}

	/* Reading the map directly: calling getCurrentResourceUsage would lock again and deadlock */
	for _, check := range checks {
		if usage := mem.usage[check.key].ActivePermits; usage >= check.limit {
			return Permit{}, errCapacityExceeded(permit.Resource, check, usage)
		}
	}

	/* Creating the permit */
	mem.permits[permit.ID] = permit
	mem.idempotentPermit[key] = permit.ID

	for _, usageKey := range permit.usageKeys() {
		usage := mem.usage[usageKey]
		usage.ActivePermits++
		mem.usage[usageKey] = usage
	}

	return permit, nil
}

func (mem *memoryRepository) removePermit(ctx context.Context, id string) (Permit, error) {
	mem.mux.Lock()
	defer mem.mux.Unlock()

	/* Check if the permit exists */
	permit, ok := mem.permits[id]

	if !ok {
		return Permit{}, errPermitNotFound()
	}

	/* Already released: success again, but the slot was freed the first time */
	if permit.Status != PermitStatusActive {
		return permit, nil
	}

	for _, usageKey := range permit.usageKeys() {
		usage := mem.usage[usageKey]
		usage.ActivePermits--
		mem.usage[usageKey] = usage
	}

	permit.Status = PermitStatusReleased
	mem.permits[id] = permit

	return permit, nil
}

func (mem *memoryRepository) renewPermit(ctx context.Context, id string, now time.Time, ttl, maxLifetime time.Duration) (Permit, error) {
	mem.mux.Lock()
	defer mem.mux.Unlock()

	permit, ok := mem.permits[id]
	if !ok {
		return Permit{}, errPermitNotFound()
	}

	renewed, err := extendLease(permit, now, ttl, maxLifetime)
	if err != nil {
		return Permit{}, err
	}

	mem.permits[id] = renewed

	return renewed, nil
}

func (mem *memoryRepository) getCurrentResourceUsage(ctx context.Context, key UsageKey) int {
	/* Reads need the lock too, otherwise they can run while acquirePermit writes the map */
	mem.mux.Lock()
	defer mem.mux.Unlock()

	return mem.usage[key].ActivePermits
}

/* Takes a waiter slot for the resource if one is free. The count lives on the resource-level key */
func (mem *memoryRepository) tryAddWaiter(ctx context.Context, resource string, maxWaiters int) bool {
	mem.mux.Lock()
	defer mem.mux.Unlock()

	key := UsageKey{Resource: resource}
	usage := mem.usage[key]
	if usage.Waiters >= maxWaiters {
		return false
	}

	usage.Waiters++
	mem.usage[key] = usage

	return true
}

/* Gives back a slot taken by tryAddWaiter; called once the wait ends for any reason */
func (mem *memoryRepository) removeWaiter(ctx context.Context, resource string) {
	mem.mux.Lock()
	defer mem.mux.Unlock()

	key := UsageKey{Resource: resource}
	usage := mem.usage[key]
	usage.Waiters--
	mem.usage[key] = usage
}
