package permits

import (
	"context"
	"slices"
	"strconv"
	"sync"
	"time"
)

/*
PermitRepository is what the service depends on. Any storage (memory today, Redis in production)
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

	/*
		Bounded waiting. A waiter holds a unique token on its resource for the whole wait, so the
		same request gives its slot back exactly once even if removal runs more than once.
		tryAddWaiter takes a slot when fewer than maxWaiters requests are waiting; otherwise false.
	*/
	tryAddWaiter(ctx context.Context, resource string, token string, maxWaiters int, ttl time.Duration) bool
	removeWaiter(ctx context.Context, resource string, token string)

	/*
		removeExpiredPermits moves every active permit whose lease has run out to expired and frees
		each one's capacity exactly once. It is the crash-recovery path: a caller that died before
		releasing must not keep holding its slots. The transition is atomic in every storage so it
		cannot double-free against a concurrent release, and a renewed permit (expires_at in the
		future) is never touched.
	*/
	removeExpiredPermits(ctx context.Context, now time.Time) (int, error)
}

type memoryRepository struct {
	mux              sync.Mutex
	permits          map[string]Permit         /* Permit.ID ==> permit */
	idempotentPermit map[idempotencyKey]string /* (product, idempotency key) ==> Permit.ID */
	usage            map[UsageKey]ResourceUsage
	waiters          map[string]map[string]struct{} /* resource ==> set of waiter tokens */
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
		waiters:          make(map[string]map[string]struct{}),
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

	/*
		Already finished (released or expired): success again, but the slot was freed the first
		time. An expired permit answers its release idempotently without changing anything.
	*/
	if permit.Status != PermitStatusActive {
		return permit, nil
	}

	mem.freeCapacityLocked(permit)
	permit.Status = PermitStatusReleased
	mem.permits[id] = permit

	return permit, nil
}

/*
removeExpiredPermits is the lease-recovery path: every still-active permit whose lease has run
out becomes expired and gives its slots back. It runs under the same lock as release/renewal,
so one permit can only ever be reclaimed once, and a permit renewed before the sweep starts
(its expires_at moved into the future) is skipped.
*/
func (mem *memoryRepository) removeExpiredPermits(ctx context.Context, now time.Time) (int, error) {
	mem.mux.Lock()
	defer mem.mux.Unlock()

	reclaimed := 0
	for id, permit := range mem.permits {
		if permit.Status != PermitStatusActive || now.Before(permit.ExpiresAt) {
			continue
		}

		mem.freeCapacityLocked(permit)
		permit.Status = PermitStatusExpired
		mem.permits[id] = permit
		reclaimed++
	}

	return reclaimed, nil
}

/* Decrements the three counters of an active permit. Callers must hold mem.mux. */
func (mem *memoryRepository) freeCapacityLocked(permit Permit) {
	for _, usageKey := range permit.usageKeys() {
		usage := mem.usage[usageKey]
		if usage.ActivePermits > 0 {
			usage.ActivePermits--
		}
		mem.usage[usageKey] = usage
	}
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

/*
Takes a waiter slot for the resource if one is free. ttl is only meaningful for storages that
need crash cleanup (Redis); an in-process waiter disappears with the process itself.
*/
func (mem *memoryRepository) tryAddWaiter(ctx context.Context, resource string, token string, maxWaiters int, _ time.Duration) bool {
	mem.mux.Lock()
	defer mem.mux.Unlock()

	tokens := mem.waiters[resource]
	if tokens == nil {
		tokens = make(map[string]struct{})
		mem.waiters[resource] = tokens
	}
	if len(tokens) >= maxWaiters {
		return false
	}

	tokens[token] = struct{}{}

	return true
}

/* Gives back a slot taken by tryAddWaiter; a missing token changes nothing, so it can't go negative */
func (mem *memoryRepository) removeWaiter(ctx context.Context, resource string, token string) {
	mem.mux.Lock()
	defer mem.mux.Unlock()

	if tokens := mem.waiters[resource]; tokens != nil {
		delete(tokens, token)
		if len(tokens) == 0 {
			delete(mem.waiters, resource)
		}
	}
}

/* How many requests are currently waiting on a resource; test helper, callers are in this package */
func (mem *memoryRepository) waiterCount(resource string) int {
	mem.mux.Lock()
	defer mem.mux.Unlock()

	return len(mem.waiters[resource])
}
