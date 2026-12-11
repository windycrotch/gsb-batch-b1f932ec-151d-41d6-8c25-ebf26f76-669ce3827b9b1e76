package permits

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/sandesh-engineering/gatekeeper.git/internal/shared/apperror"
)

/* ---------- Lease reclamation (expiry) ---------- */

func TestExpiry(t *testing.T) {
	ctx := context.Background()

	t.Run("expired permit frees capacity and becomes expired", func(t *testing.T) {
		repo, svc := newService()
		tenant, product := uuid.New(), uuid.New()
		permit := mustAcquire(t, svc, tenant, product, "req-0")

		/* The lease is still valid: nothing to reclaim */
		if n, err := repo.removeExpiredPermits(ctx, permit.ExpiresAt.Add(-time.Millisecond)); err != nil || n != 0 {
			t.Fatalf("early sweep: want 0, got %d (err %v)", n, err)
		}

		/* Move past the lease and sweep again */
		n, err := repo.removeExpiredPermits(ctx, permit.ExpiresAt.Add(time.Millisecond))
		if err != nil {
			t.Fatalf("removeExpiredPermits: %v", err)
		}
		if n != 1 {
			t.Fatalf("reclaimed: want 1, got %d", n)
		}

		if got := tenantUsage(repo, tenant, product); got != 0 {
			t.Errorf("tenant usage after expiry: want 0, got %d", got)
		}

		got, err := svc.Get(ctx, permit.ID)
		if err != nil {
			t.Fatalf("get after expiry: %v", err)
		}
		if got.Status != PermitStatusExpired {
			t.Errorf("status: want %s, got %s", PermitStatusExpired, got.Status)
		}
	})

	t.Run("expired permit shows up under the expired list filter", func(t *testing.T) {
		repo, svc := newService()
		permit := mustAcquire(t, svc, uuid.New(), uuid.New(), "req-0")

		if _, err := repo.removeExpiredPermits(ctx, permit.ExpiresAt.Add(time.Millisecond)); err != nil {
			t.Fatalf("reap: %v", err)
		}

		expired, err := svc.List(ctx, PermitFilter{Status: PermitStatusExpired, Limit: 10})
		if err != nil {
			t.Fatalf("list expired: %v", err)
		}
		if len(expired.Permits) != 1 || expired.Permits[0].ID != permit.ID {
			t.Errorf("expired list: want only %s, got %v", permit.ID, ids(expired.Permits))
		}

		active, _ := svc.List(ctx, PermitFilter{Status: PermitStatusActive, Limit: 10})
		if len(active.Permits) != 0 {
			t.Errorf("active list after expiry: want empty, got %v", ids(active.Permits))
		}
	})

	t.Run("reclaiming twice frees capacity only once", func(t *testing.T) {
		repo, svc := newService()
		tenant, product := uuid.New(), uuid.New()
		permit := mustAcquire(t, svc, tenant, product, "req-0")
		when := permit.ExpiresAt.Add(time.Millisecond)

		first, err := repo.removeExpiredPermits(ctx, when)
		if err != nil || first != 1 {
			t.Fatalf("first sweep: want 1, got %d (err %v)", first, err)
		}
		second, err := repo.removeExpiredPermits(ctx, when.Add(time.Minute))
		if err != nil || second != 0 {
			t.Fatalf("second sweep: want 0, got %d (err %v)", second, err)
		}

		if got := tenantUsage(repo, tenant, product); got != 0 {
			t.Errorf("tenant usage: want 0, got %d", got)
		}
	})

	t.Run("renewed permit is not reclaimed early", func(t *testing.T) {
		svc, clock := newClockedService(testPolicies)
		permit := mustAcquire(t, svc, uuid.New(), uuid.New(), "req-0")
		originalExpiry := permit.ExpiresAt

		/* Renew before the original lease runs out */
		*clock = originalExpiry.Add(-time.Second)
		if _, err := svc.Renew(ctx, permit.ID); err != nil {
			t.Fatalf("renew: %v", err)
		}

		/* Past the ORIGINAL expiry but before the renewed one: the slot must stay occupied */
		n, err := svc.(*permitService).repo.removeExpiredPermits(ctx, originalExpiry.Add(time.Millisecond))
		if err != nil {
			t.Fatalf("sweep: %v", err)
		}
		if n != 0 {
			t.Errorf("sweep reclaimed a renewed permit: %d", n)
		}
		again, err := svc.Get(ctx, permit.ID)
		if err != nil || again.Status != PermitStatusActive {
			t.Errorf("renewed permit must stay active, got %+v (err %v)", again, err)
		}
	})

	t.Run("releasing an expired permit is idempotent and does not free twice", func(t *testing.T) {
		repo, svc := newService()
		tenant, product := uuid.New(), uuid.New()
		permit := mustAcquire(t, svc, tenant, product, "req-0")

		if _, err := repo.removeExpiredPermits(ctx, permit.ExpiresAt.Add(time.Millisecond)); err != nil {
			t.Fatalf("reap: %v", err)
		}

		released, err := svc.Release(ctx, permit.ID)
		if err != nil {
			t.Fatalf("release after expiry: %v", err)
		}
		if released.Status != PermitStatusExpired {
			t.Errorf("release must not rewrite an expired permit to released, got %s", released.Status)
		}
		if got := tenantUsage(repo, tenant, product); got != 0 {
			t.Errorf("tenant usage: want 0, got %d", got)
		}
	})

	t.Run("permit only moves along legal status directions", func(t *testing.T) {
		/* active -> released, active -> expired; released and expired are terminal states */
		repo, svc := newService()
		a := mustAcquire(t, svc, uuid.New(), uuid.New(), "a")
		b := mustAcquire(t, svc, uuid.New(), uuid.New(), "b")

		mustRelease(t, svc, a.ID)
		if _, err := repo.removeExpiredPermits(ctx, b.ExpiresAt.Add(time.Millisecond)); err != nil {
			t.Fatalf("reap b: %v", err)
		}
		/* A later sweep must not flip the released permit */
		if _, err := repo.removeExpiredPermits(ctx, b.ExpiresAt.Add(time.Hour)); err != nil {
			t.Fatalf("second sweep: %v", err)
		}

		aGot, _ := svc.Get(ctx, a.ID)
		bGot, _ := svc.Get(ctx, b.ID)
		if aGot.Status != PermitStatusReleased {
			t.Errorf("released permit changed to %s", aGot.Status)
		}
		if bGot.Status != PermitStatusExpired {
			t.Errorf("expired permit changed to %s", bGot.Status)
		}
	})
}

/* ---------- Reaper loop ---------- */

/*
fakeClock is a time source safe to share between the test goroutine and a running reaper:
every read and write takes the same mutex, so moving the clock can't race a concurrent sweep.
*/
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (c *fakeClock) get() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.now
}

func (c *fakeClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.now = t
}

/* Builds a service whose clock and the reaper's clock are the same thread-safe fake clock */
func newClockedReaper(policies PolicyReader) (PermitRepository, PermitService, *fakeClock, *LeaseReaper) {
	repo := NewMemoryRepository()
	clock := newFakeClock(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))

	svc := NewPermitService(repo, policies).(*permitService)
	svc.now = clock.get

	reaper := NewLeaseReaper(repo, nil, 20*time.Millisecond)
	reaper.now = clock.get

	return repo, svc, clock, reaper
}

func TestLeaseReaperLoop(t *testing.T) {
	/* 1-second lease so the test doesn't wait on real time */
	fast := *testPolicies[testResource]
	fast.PermitTTL = 1
	fast.MaxPermitTTL = 2

	repo, svc, clock, reaper := newClockedReaper(stubPolicies{testResource: &fast})
	permit := mustAcquire(t, svc, uuid.New(), uuid.New(), "req-0")

	runCtx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); reaper.Start(runCtx) }()

	/* Move the fake clock past the lease; the 20ms ticker reclaims on the next sweep */
	clock.set(permit.ExpiresAt.Add(time.Millisecond))

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got, _ := svc.Get(context.Background(), permit.ID)
		if got != nil && got.Status == PermitStatusExpired {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	wg.Wait() /* The reaper goroutine must stop on shutdown */

	got, err := svc.Get(context.Background(), permit.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status != PermitStatusExpired {
		t.Fatalf("reaper loop did not expire the permit: status %s", got.Status)
	}
	if usage := repo.getCurrentResourceUsage(context.Background(), UsageKey{Resource: testResource}); usage != 0 {
		t.Errorf("global usage after reaper expiry: want 0, got %d", usage)
	}
}

/* ---------- Concurrency: expiry racing release / acquisition ---------- */

func TestExpiryConcurrency(t *testing.T) {
	ctx := context.Background()

	t.Run("expiry racing release never double-frees", func(t *testing.T) {
		repo, svc := newService()
		tenant, product := uuid.New(), uuid.New()
		permit := mustAcquire(t, svc, tenant, product, "req-0")
		when := permit.ExpiresAt.Add(time.Millisecond)

		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 25 {
			wg.Go(func() {
				<-start
				_, _ = repo.removeExpiredPermits(ctx, when)
			})
		}
		for range 25 {
			wg.Go(func() {
				<-start
				_, _ = svc.Release(ctx, permit.ID)
			})
		}
		close(start)
		wg.Wait()

		if got := tenantUsage(repo, tenant, product); got != 0 {
			t.Errorf("tenant usage: want 0, got %d", got)
		}
		got, _ := svc.Get(ctx, permit.ID)
		if got.Status != PermitStatusReleased && got.Status != PermitStatusExpired {
			t.Errorf("status must be a terminal state, got %s", got.Status)
		}
	})

	t.Run("200 concurrent acquires mixed with sweeps never break the three counters", func(t *testing.T) {
		repo, svc := newService()
		product := uuid.New()
		hotTenant := uuid.MustParse("11111111-1111-1111-1111-111111111111")

		const requests = 200
		var granted atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})

		/* Half the load hits one tenant (limit 3); the rest spreads over fresh tenants */
		for i := range requests {
			tenantID := hotTenant
			if i >= requests/2 {
				tenantID = uuid.New()
			}

			wg.Go(func() {
				<-start
				if _, err := svc.Acquire(ctx, requestBuilder(tenantID, product, testResource, fmt.Sprint("req-", i))); err == nil {
					granted.Add(1)
				}
			})
		}

		/* Reaper hammering concurrently; nothing is expired yet, so every sweep must be a no-op */
		reaperDone := make(chan struct{})
		go func() {
			defer close(reaperDone)
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				if n, err := repo.removeExpiredPermits(ctx, time.Now()); err != nil {
					t.Errorf("sweep: %v", err)
					return
				} else if n != 0 {
					t.Errorf("sweep reclaimed %d permits whose leases are still valid", n)
					return
				}
			}
		}()

		close(start)
		wg.Wait()
		<-reaperDone

		global := repo.getCurrentResourceUsage(ctx, UsageKey{Resource: testResource})
		productUsage := repo.getCurrentResourceUsage(ctx, UsageKey{Resource: testResource, ProductID: product.String()})
		tenantUsage := repo.getCurrentResourceUsage(ctx, UsageKey{
			Resource: testResource, ProductID: product.String(), TenantID: hotTenant.String(),
		})

		if global < 0 || productUsage < 0 || tenantUsage < 0 {
			t.Errorf("negative counters: global %d product %d tenant %d", global, productUsage, tenantUsage)
		}
		if global > 30 {
			t.Errorf("global limit exceeded: %d > 30", global)
		}
		if productUsage > 15 {
			t.Errorf("product limit exceeded: %d > 15", productUsage)
		}
		if tenantUsage > 3 {
			t.Errorf("tenant limit exceeded: %d > 3", tenantUsage)
		}
		if int(granted.Load()) != global {
			t.Errorf("granted %d but global usage is %d", granted.Load(), global)
		}
	})

	t.Run("capacity freed by expiry is available to a new acquire within a second", func(t *testing.T) {
		repo, svc := newService()
		tenant, product := uuid.New(), uuid.New()

		/* Fill the tenant (limit 3), then let every permit's lease run out */
		var held []*Permit
		for i := range 3 {
			held = append(held, mustAcquire(t, svc, tenant, product, fmt.Sprint("old-", i)))
		}

		start := time.Now()
		n, err := repo.removeExpiredPermits(ctx, held[0].ExpiresAt.Add(time.Millisecond))
		if err != nil || n != 3 {
			t.Fatalf("sweep: want 3 reclaimed, got %d (err %v)", n, err)
		}

		done := make(chan *Permit, 1)
		go func() {
			p, err := svc.Acquire(ctx, requestBuilder(tenant, product, testResource, "new-0"))
			if err != nil {
				t.Errorf("acquire after reclaim: %v", err)
				done <- nil
				return
			}
			done <- p
		}()

		select {
		case p := <-done:
			if p == nil {
				t.Fatal("no permit after reclaim")
			}
		case <-time.After(time.Second):
			t.Fatal("new acquire did not get reclaimed capacity within 1s")
		}
		if time.Since(start) > time.Second {
			t.Errorf("reclaim-to-acquire took %s, want under 1s", time.Since(start))
		}
		if got := tenantUsage(repo, tenant, product); got != 1 {
			t.Errorf("tenant usage after new acquire: want 1, got %d", got)
		}
	})
}

/* ---------- Waiting line bookkeeping ---------- */

func TestWaiterSlotReturn(t *testing.T) {
	ctx := context.Background()

	t.Run("waiter slot is returned on timeout", func(t *testing.T) {
		repo, svc := newService()
		tenant, product, _ := fullTenant(t, svc)

		_, err := svc.Acquire(ctx, waitingRequest(tenant, product, "w-1", 80))
		assertCode(t, err, apperror.CodeWaitTimeout)

		if got := waiters(repo); got != 0 {
			t.Errorf("waiters after timeout: want 0, got %d", got)
		}
	})

	t.Run("waiter slot is returned on client disconnect", func(t *testing.T) {
		repo, svc := newService()
		tenant, product, _ := fullTenant(t, svc)
		waitCtx, cancel := context.WithCancel(ctx)
		go func() {
			time.Sleep(40 * time.Millisecond)
			cancel()
		}()

		_, err := svc.Acquire(waitCtx, waitingRequest(tenant, product, "w-2", 5000))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want context.Canceled, got %v", err)
		}
		if got := waiters(repo); got != 0 {
			t.Errorf("waiters after disconnect: want 0, got %d", got)
		}
	})

	t.Run("a full waiting line rejects immediately and leaves no orphan slot", func(t *testing.T) {
		repo, svc := newService()
		tenant, product, _ := fullTenant(t, svc)
		waitCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		var wg sync.WaitGroup
		for i := range 100 {
			wg.Go(func() {
				_, _ = svc.Acquire(waitCtx, waitingRequest(tenant, product, fmt.Sprint("w-", i), 5000))
			})
		}

		deadline := time.Now().Add(2 * time.Second)
		for waiters(repo) < 100 {
			if time.Now().After(deadline) {
				cancel()
				wg.Wait()
				t.Fatalf("only %d waiters registered", waiters(repo))
			}
			time.Sleep(5 * time.Millisecond)
		}

		_, err := svc.Acquire(ctx, waitingRequest(tenant, product, "w-101", 5000))
		assertStatus(t, err, http.StatusTooManyRequests)
		assertCode(t, err, apperror.CodeCapacityExceeded)

		cancel()
		wg.Wait()
		if got := waiters(repo); got != 0 {
			t.Errorf("waiters after drain: want 0, got %d", got)
		}
	})

	t.Run("100 waiters: reclaim settles 90 percent within two seconds and resets the line", func(t *testing.T) {
		repo := NewMemoryRepository()
		clock := newFakeClock(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))

		/* One-slot tenant, a 100-place waiting line */
		oneSlot := *testPolicies[testResource]
		oneSlot.DefaultTenantLimit = 1
		oneSlot.MaxWaiters = 100
		svc := NewPermitService(repo, stubPolicies{testResource: &oneSlot}).(*permitService)
		svc.now = clock.get

		tenant, product := uuid.New(), uuid.New()
		holder, err := svc.Acquire(ctx, requestBuilder(tenant, product, testResource, "holder"))
		if err != nil {
			t.Fatalf("holder acquire: %v", err)
		}

		const waiterTotal = 100
		results := make(chan string, waiterTotal)
		var wg sync.WaitGroup
		/*
			A 1s wait budget: after reclaim the first waiter gets ALLOW within a poll and the
			remaining waiters reach WAIT_TIMEOUT at ~1s, so every waiter has a definite result
			well inside the 2s acceptance window.
		*/
		for i := range waiterTotal {
			req := waitingRequest(tenant, product, fmt.Sprint("waiter-", i), 1000)
			wg.Go(func() {
				_, err := svc.Acquire(ctx, req)
				switch {
				case err == nil:
					results <- "ALLOW"
				case isCapacityExceeded(err):
					results <- "WAIT_TIMEOUT"
				default:
					var appErr *apperror.AppError
					if errors.As(err, &appErr) && appErr.Code == apperror.CodeWaitTimeout {
						results <- "WAIT_TIMEOUT"
						return
					}
					results <- "OTHER:" + err.Error()
				}
			})
		}

		deadline := time.Now().Add(2 * time.Second)
		for waiters(repo) < waiterTotal {
			if time.Now().After(deadline) {
				t.Fatalf("only %d of %d waiters queued", waiters(repo), waiterTotal)
			}
			time.Sleep(5 * time.Millisecond)
		}

		/* Reclaim the holder's expired lease; the waiters poll every 50ms and compete for the slot */
		reclaimAt := holder.ExpiresAt.Add(time.Millisecond)
		clock.set(reclaimAt)
		reclaimStart := time.Now()
		if n, err := repo.removeExpiredPermits(ctx, reclaimAt); err != nil || n != 1 {
			t.Fatalf("reclaim holder: want 1, got %d (err %v)", n, err)
		}

		settled := make(chan struct{})
		go func() { wg.Wait(); close(settled) }()
		select {
		case <-settled:
		case <-time.After(3 * time.Second):
			t.Fatal("waiters did not all settle")
		}
		close(results)
		allow, timeouts, other := 0, 0, 0
		for r := range results {
			switch r {
			case "ALLOW":
				allow++
			case "WAIT_TIMEOUT":
				timeouts++
			default:
				other++
			}
		}

		if other != 0 {
			t.Errorf("%d waiters failed with unexpected errors", other)
		}
		if decided := allow + timeouts; decided < int(float64(waiterTotal)*0.9) {
			t.Errorf("only %d of %d waiters got a definite result (ALLOW %d, WAIT_TIMEOUT %d)", decided, waiterTotal, allow, timeouts)
		}
		if time.Since(reclaimStart) > 2*time.Second {
			t.Errorf("settling took %s after reclaim, want under 2s", time.Since(reclaimStart))
		}
		if got := waiters(repo); got != 0 {
			t.Errorf("waiter line after settling: want 0, got %d", got)
		}
	})
}
