package integration

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/redis/go-redis/v9"
	"github.com/sandesh-engineering/gatekeeper.git/internal/modules/permits"
	"github.com/sandesh-engineering/gatekeeper.git/internal/modules/policy"
	"github.com/sandesh-engineering/gatekeeper.git/internal/shared/apperror"
)

// The default policy from newPolicy: tenant limit 3, product limit 15, global limit 30, ttl 120s, max lifetime 600s.
const resource = "pdf-parsing"

func acquireRequest(tenant, product uuid.UUID, key string) permits.AcquireRequest {
	return permits.AcquireRequest{TenantId: tenant, ProductId: product, Resource: resource, IdempotencyKey: key}
}

// usage reads a capacity counter straight from Redis, the same key layout the repository writes.
// Pass no ids for the global counter, the product for the product counter, product + tenant for the tenant counter.
func usage(t *testing.T, client *redis.Client, field string, ids ...uuid.UUID) int {
	t.Helper()

	key := "usage:" + resource
	for _, id := range ids {
		key += ":" + id.String()
	}

	n, err := client.HGet(context.Background(), key, field).Int()
	if errors.Is(err, redis.Nil) {
		return 0
	}
	if err != nil {
		t.Fatalf("read %s %s: %v", key, field, err)
	}

	return n
}

func activePermits(t *testing.T, client *redis.Client, ids ...uuid.UUID) int {
	t.Helper()
	return usage(t, client, "active_permits", ids...)
}

// waiterCount reads the waiting-line size. Waiters live in a dedicated set (one token per
// waiting request) rather than in the usage hash, so they can't be decremented twice.
func waiterCount(t *testing.T, client *redis.Client) int {
	t.Helper()

	n, err := client.SCard(context.Background(), "waiters:"+resource).Result()
	if err != nil {
		t.Fatalf("read waiters set: %v", err)
	}

	return int(n)
}

// Real Redis repository + real policy service on Postgres, the same wiring as bootstrap.
// One container of each for the whole group; every subtest wipes both first.
func TestPermitService(t *testing.T) {
	ctx := context.Background()

	db := setupPostgres(t)
	if err := db.AutoMigrate(&policy.Policy{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
	})
	client := SetupRedis(t)

	policies := policy.NewPolicyService(policy.NewPolicyRepository(db))
	svc := permits.NewPermitService(permits.NewRedisRepository(client), policies)

	// reset empties both stores and creates the resource's policy, changed by mutators if a test needs other limits.
	reset := func(t *testing.T, mutate ...func(*policy.Policy)) {
		t.Helper()
		if err := client.FlushDB(ctx).Err(); err != nil {
			t.Fatalf("flush redis: %v", err)
		}
		if err := db.Exec("TRUNCATE TABLE policies").Error; err != nil {
			t.Fatalf("truncate: %v", err)
		}
		if _, err := policies.CreatePolicy(ctx, newPolicy(mutate...)); err != nil {
			t.Fatalf("seed policy: %v", err)
		}
	}

	mustAcquire := func(t *testing.T, tenant, product uuid.UUID, key string) *permits.Permit {
		t.Helper()
		p, err := svc.Acquire(ctx, acquireRequest(tenant, product, key))
		if err != nil {
			t.Fatalf("setup: acquire %q: %v", key, err)
		}
		return p
	}

	mustRelease := func(t *testing.T, id string) {
		t.Helper()
		if _, err := svc.Release(ctx, id); err != nil {
			t.Fatalf("setup: release %s: %v", id, err)
		}
	}

	t.Run("Acquire", func(t *testing.T) {
		t.Run("grants a permit and counts it at every level", func(t *testing.T) {
			reset(t)
			tenant, product := uuid.New(), uuid.New()

			before := time.Now()
			p, err := svc.Acquire(ctx, acquireRequest(tenant, product, "req-0"))
			if err != nil {
				t.Fatalf("acquire: %v", err)
			}

			if p.ID == "" || p.Status != permits.PermitStatusActive {
				t.Errorf("want an active permit with an id, got %+v", p)
			}
			if p.ExpiresAt.Before(before.Add(120*time.Second)) || p.ExpiresAt.After(time.Now().Add(120*time.Second)) {
				t.Errorf("expires_at %s is not created_at + 120s", p.ExpiresAt)
			}

			stored, err := svc.Get(ctx, p.ID)
			if err != nil || stored.ID != p.ID {
				t.Fatalf("get after acquire: want %s, got %v (err %v)", p.ID, stored, err)
			}

			for _, ids := range [][]uuid.UUID{{}, {product}, {product, tenant}} {
				if got := activePermits(t, client, ids...); got != 1 {
					t.Errorf("usage %v: want 1, got %d", ids, got)
				}
			}
		})

		t.Run("unknown resource is not found", func(t *testing.T) {
			reset(t)

			req := acquireRequest(uuid.New(), uuid.New(), "req-0")
			req.Resource = "does-not-exist"
			_, err := svc.Acquire(ctx, req)

			requireAppError(t, err, http.StatusNotFound, apperror.CodeNotFound)
		})

		t.Run("rejects when a limit is full", func(t *testing.T) {
			tests := []struct {
				name   string
				mutate func(*policy.Policy)
				fill   func(t *testing.T) (tenant, product uuid.UUID) // fills a limit, returns who asks next
			}{
				{
					name:   "tenant limit",
					mutate: func(p *policy.Policy) {},
					fill: func(t *testing.T) (uuid.UUID, uuid.UUID) {
						tenant, product := uuid.New(), uuid.New()
						for i := range 3 {
							mustAcquire(t, tenant, product, fmt.Sprint("req-", i))
						}
						return tenant, product
					},
				},
				{
					name:   "product limit",
					mutate: func(p *policy.Policy) { p.DefaultProductLimit = 2; p.DefaultTenantLimit = 1 },
					fill: func(t *testing.T) (uuid.UUID, uuid.UUID) {
						product := uuid.New()
						mustAcquire(t, uuid.New(), product, "a")
						mustAcquire(t, uuid.New(), product, "b")
						return uuid.New(), product // a new tenant has room, the product doesn't
					},
				},
				{
					name:   "global limit",
					mutate: func(p *policy.Policy) { p.GlobalLimit = 2; p.DefaultProductLimit = 1; p.DefaultTenantLimit = 1 },
					fill: func(t *testing.T) (uuid.UUID, uuid.UUID) {
						mustAcquire(t, uuid.New(), uuid.New(), "a")
						mustAcquire(t, uuid.New(), uuid.New(), "b")
						return uuid.New(), uuid.New() // a new product and tenant have room, the resource doesn't
					},
				},
			}

			for _, tc := range tests {
				t.Run(tc.name, func(t *testing.T) {
					reset(t, tc.mutate)
					tenant, product := tc.fill(t)
					globalBefore := activePermits(t, client)

					_, err := svc.Acquire(ctx, acquireRequest(tenant, product, "one-too-many"))

					requireAppError(t, err, http.StatusTooManyRequests, apperror.CodeCapacityExceeded)
					if got := activePermits(t, client); got != globalBefore {
						t.Errorf("a rejected acquire changed global usage: %d -> %d", globalBefore, got)
					}
				})
			}
		})

		t.Run("retry with the same idempotency key returns the original permit", func(t *testing.T) {
			reset(t)
			tenant, product := uuid.New(), uuid.New()
			first := mustAcquire(t, tenant, product, "same-key")

			second, err := svc.Acquire(ctx, acquireRequest(tenant, product, "same-key"))

			if err != nil {
				t.Fatalf("retry: %v", err)
			}
			if second.ID != first.ID {
				t.Errorf("retry returned a new permit: first %s, second %s", first.ID, second.ID)
			}
			if got := activePermits(t, client, product, tenant); got != 1 {
				t.Errorf("tenant usage: want 1, got %d", got)
			}
		})

		t.Run("same idempotency key in another product is a new permit", func(t *testing.T) {
			reset(t)
			tenant := uuid.New()
			first := mustAcquire(t, tenant, uuid.New(), "same-key")

			second := mustAcquire(t, tenant, uuid.New(), "same-key")

			if second.ID == first.ID {
				t.Errorf("want a separate permit per product, got %s twice", first.ID)
			}
		})

		t.Run("concurrent requests never exceed the tenant limit", func(t *testing.T) {
			reset(t)
			tenant, product := uuid.New(), uuid.New()

			const requests = 50
			var granted atomic.Int32
			var wg sync.WaitGroup
			start := make(chan struct{})

			for i := range requests {
				wg.Go(func() {
					<-start
					if _, err := svc.Acquire(ctx, acquireRequest(tenant, product, fmt.Sprint("req-", i))); err == nil {
						granted.Add(1)
					}
				})
			}
			close(start)
			wg.Wait()

			if got := granted.Load(); got != 3 {
				t.Errorf("granted permits: want 3, got %d", got)
			}
			if got := activePermits(t, client, product, tenant); got != 3 {
				t.Errorf("tenant usage: want 3, got %d", got)
			}
		})

		t.Run("concurrent retries with one idempotency key create one permit", func(t *testing.T) {
			reset(t)
			tenant, product := uuid.New(), uuid.New()

			const requests = 20
			ids := make([]string, requests)
			var wg sync.WaitGroup
			start := make(chan struct{})

			for i := range requests {
				wg.Go(func() {
					<-start
					if p, err := svc.Acquire(ctx, acquireRequest(tenant, product, "same-key")); err == nil {
						ids[i] = p.ID
					}
				})
			}
			close(start)
			wg.Wait()

			if slices.Contains(ids, "") || len(slices.Compact(slices.Sorted(slices.Values(ids)))) != 1 {
				t.Errorf("want every request to get the same permit, got %v", ids)
			}
			if got := activePermits(t, client, product, tenant); got != 1 {
				t.Errorf("tenant usage: want 1, got %d", got)
			}
		})
	})

	t.Run("Waiting", func(t *testing.T) {
		oneSlot := func(p *policy.Policy) { p.DefaultTenantLimit = 1 }

		t.Run("waits and gets a slot freed during the wait", func(t *testing.T) {
			reset(t, oneSlot)
			tenant, product := uuid.New(), uuid.New()
			first := mustAcquire(t, tenant, product, "req-0")

			var wg sync.WaitGroup
			wg.Go(func() {
				time.Sleep(100 * time.Millisecond)
				if _, err := svc.Release(ctx, first.ID); err != nil {
					t.Errorf("release during wait: %v", err)
				}
			})

			req := acquireRequest(tenant, product, "req-1")
			req.WaitTimeoutMs = 2000
			p, err := svc.Acquire(ctx, req)
			wg.Wait()

			if err != nil {
				t.Fatalf("want a permit after waiting, got %v", err)
			}
			if p.ID == first.ID {
				t.Errorf("want a new permit, got the released one")
			}
			if got := waiterCount(t, client); got != 0 {
				t.Errorf("waiters after the wait: want 0, got %d", got)
			}
		})

		t.Run("wait times out when no slot frees up", func(t *testing.T) {
			reset(t, oneSlot)
			tenant, product := uuid.New(), uuid.New()
			mustAcquire(t, tenant, product, "req-0")

			req := acquireRequest(tenant, product, "req-1")
			req.WaitTimeoutMs = 150
			start := time.Now()
			_, err := svc.Acquire(ctx, req)
			elapsed := time.Since(start)

			requireAppError(t, err, http.StatusTooManyRequests, apperror.CodeWaitTimeout)
			if elapsed < 150*time.Millisecond {
				t.Errorf("returned after %s, want at least the 150ms wait", elapsed)
			}
			if got := waiterCount(t, client); got != 0 {
				t.Errorf("waiters after timeout: want 0, got %d", got)
			}
		})

		t.Run("full waiting line rejects new waiters immediately", func(t *testing.T) {
			reset(t, oneSlot, func(p *policy.Policy) { p.MaxWaiters = 2 })
			tenant, product := uuid.New(), uuid.New()
			mustAcquire(t, tenant, product, "req-0")

			waitCtx, cancelWaiters := context.WithCancel(ctx)
			defer cancelWaiters()
			var wg sync.WaitGroup
			for i := range 2 {
				wg.Go(func() {
					req := acquireRequest(tenant, product, fmt.Sprint("waiter-", i))
					req.WaitTimeoutMs = 5000
					_, _ = svc.Acquire(waitCtx, req)
				})
			}

			deadline := time.Now().Add(2 * time.Second)
			for waiterCount(t, client) < 2 {
				if time.Now().After(deadline) {
					cancelWaiters()
					wg.Wait()
					t.Fatalf("setup: waiters never reached 2")
				}
				time.Sleep(5 * time.Millisecond)
			}

			req := acquireRequest(tenant, product, "waiter-3")
			req.WaitTimeoutMs = 5000
			start := time.Now()
			_, err := svc.Acquire(ctx, req)
			elapsed := time.Since(start)

			requireAppError(t, err, http.StatusTooManyRequests, apperror.CodeCapacityExceeded)
			if elapsed > 500*time.Millisecond {
				t.Errorf("returned after %s, want an immediate rejection", elapsed)
			}

			cancelWaiters()
			wg.Wait()
			if got := waiterCount(t, client); got != 0 {
				t.Errorf("waiters after cancelling all: want 0, got %d", got)
			}
		})
	})

	t.Run("Release", func(t *testing.T) {
		t.Run("unknown permit is not found", func(t *testing.T) {
			reset(t)

			_, err := svc.Release(ctx, uuid.New().String())

			requireAppError(t, err, http.StatusNotFound, apperror.CodeNotFound)
		})

		t.Run("frees capacity at every level", func(t *testing.T) {
			reset(t)
			tenant, product := uuid.New(), uuid.New()
			first := mustAcquire(t, tenant, product, "req-0")
			mustAcquire(t, tenant, product, "req-1")
			mustAcquire(t, tenant, product, "req-2")

			released, err := svc.Release(ctx, first.ID)

			if err != nil {
				t.Fatalf("release: %v", err)
			}
			if released.Status != permits.PermitStatusReleased {
				t.Errorf("status: want %s, got %s", permits.PermitStatusReleased, released.Status)
			}
			stored, _ := svc.Get(ctx, first.ID)
			if stored == nil || stored.Status != permits.PermitStatusReleased {
				t.Errorf("stored permit is not released: %+v", stored)
			}
			for _, ids := range [][]uuid.UUID{{}, {product}, {product, tenant}} {
				if got := activePermits(t, client, ids...); got != 2 {
					t.Errorf("usage %v: want 2, got %d", ids, got)
				}
			}
			if _, err := svc.Acquire(ctx, acquireRequest(tenant, product, "req-3")); err != nil {
				t.Errorf("acquire after release: want success, got %v", err)
			}
		})

		t.Run("releasing twice frees capacity only once", func(t *testing.T) {
			reset(t)
			tenant, product := uuid.New(), uuid.New()
			p := mustAcquire(t, tenant, product, "req-0")
			mustRelease(t, p.ID)

			again, err := svc.Release(ctx, p.ID)

			if err != nil {
				t.Fatalf("second release: %v", err)
			}
			if again.Status != permits.PermitStatusReleased {
				t.Errorf("status: want %s, got %s", permits.PermitStatusReleased, again.Status)
			}
			if got := activePermits(t, client, product, tenant); got != 0 {
				t.Errorf("tenant usage: want 0, got %d", got)
			}
		})

		t.Run("concurrent releases of one permit never make usage negative", func(t *testing.T) {
			reset(t)
			tenant, product := uuid.New(), uuid.New()
			p := mustAcquire(t, tenant, product, "req-0")

			var failed atomic.Int32
			var wg sync.WaitGroup
			start := make(chan struct{})
			for range 50 {
				wg.Go(func() {
					<-start
					if _, err := svc.Release(ctx, p.ID); err != nil {
						failed.Add(1)
					}
				})
			}
			close(start)
			wg.Wait()

			if got := failed.Load(); got != 0 {
				t.Errorf("failed releases: want 0, got %d", got)
			}
			for _, ids := range [][]uuid.UUID{{}, {product}, {product, tenant}} {
				if got := activePermits(t, client, ids...); got != 0 {
					t.Errorf("usage %v: want 0, got %d", ids, got)
				}
			}
		})
	})

	t.Run("Renew", func(t *testing.T) {
		t.Run("unknown permit is not found", func(t *testing.T) {
			reset(t)

			_, err := svc.Renew(ctx, uuid.New().String())

			requireAppError(t, err, http.StatusNotFound, apperror.CodeNotFound)
		})

		t.Run("extends the lease to now + ttl and keeps it in redis", func(t *testing.T) {
			reset(t)
			tenant, product := uuid.New(), uuid.New()
			p := mustAcquire(t, tenant, product, "req-0")

			before := time.Now()
			renewed, err := svc.Renew(ctx, p.ID)
			after := time.Now()

			if err != nil {
				t.Fatalf("renew: %v", err)
			}
			if renewed.ExpiresAt.Before(before.Add(120*time.Second)) || renewed.ExpiresAt.After(after.Add(120*time.Second)) {
				t.Errorf("expires_at %s is not now + 120s", renewed.ExpiresAt)
			}
			if renewed.RenewalCount != 1 || renewed.LastRenewedAt == nil {
				t.Errorf("want renewal_count 1 and last_renewed_at set, got %d %v", renewed.RenewalCount, renewed.LastRenewedAt)
			}

			stored, err := svc.Get(ctx, p.ID)
			if err != nil || !stored.ExpiresAt.Equal(renewed.ExpiresAt) || stored.RenewalCount != 1 {
				t.Errorf("stored permit not renewed: %+v (err %v)", stored, err)
			}

			// The record must outlive the new lease, or a renewed permit could vanish mid-operation
			ttl, err := client.PTTL(ctx, "permit:"+p.ID).Result()
			if err != nil || ttl < 120*time.Second {
				t.Errorf("permit key ttl: want at least the 120s lease, got %s (err %v)", ttl, err)
			}

			if got := activePermits(t, client, product, tenant); got != 1 {
				t.Errorf("renewal must not take capacity: tenant usage %d", got)
			}
		})

		t.Run("policy without renewal refuses", func(t *testing.T) {
			reset(t, func(p *policy.Policy) { p.AllowRenewal = false })
			p := mustAcquire(t, uuid.New(), uuid.New(), "req-0")

			_, err := svc.Renew(ctx, p.ID)

			requireAppError(t, err, http.StatusConflict, apperror.CodeRenewalNotAllowed)
		})

		t.Run("released permit can't be renewed", func(t *testing.T) {
			reset(t)
			p := mustAcquire(t, uuid.New(), uuid.New(), "req-0")
			mustRelease(t, p.ID)

			_, err := svc.Renew(ctx, p.ID)

			requireAppError(t, err, http.StatusConflict, apperror.CodePermitNotActive)
		})

		t.Run("lease already at max lifetime can't be extended", func(t *testing.T) {
			// ttl == max lifetime: expires_at already sits on created_at + max lifetime
			reset(t, func(p *policy.Policy) { p.PermitTTL = 1; p.MaxPermitTTL = 1 })
			p := mustAcquire(t, uuid.New(), uuid.New(), "req-0")

			_, err := svc.Renew(ctx, p.ID)

			requireAppError(t, err, http.StatusConflict, apperror.CodeMaxLifetimeReached)
		})

		t.Run("expired lease can't be renewed", func(t *testing.T) {
			// No fake clock across the package boundary: a 1s lease and a real wait
			reset(t, func(p *policy.Policy) { p.PermitTTL = 1 })
			p := mustAcquire(t, uuid.New(), uuid.New(), "req-0")

			time.Sleep(time.Until(p.ExpiresAt) + 50*time.Millisecond)
			_, err := svc.Renew(ctx, p.ID)

			requireAppError(t, err, http.StatusConflict, apperror.CodePermitExpired)
		})

		t.Run("concurrent renew and release: released permit stays released", func(t *testing.T) {
			reset(t)
			tenant, product := uuid.New(), uuid.New()
			p := mustAcquire(t, tenant, product, "req-0")

			var wg sync.WaitGroup
			start := make(chan struct{})
			for range 20 {
				wg.Go(func() {
					<-start
					_, _ = svc.Renew(ctx, p.ID) // losers get CONFLICT / PERMIT_NOT_ACTIVE, both fine
				})
			}
			wg.Go(func() {
				<-start
				if _, err := svc.Release(ctx, p.ID); err != nil {
					t.Errorf("release: %v", err)
				}
			})
			close(start)
			wg.Wait()

			got, err := svc.Get(ctx, p.ID)
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			if got.Status != permits.PermitStatusReleased {
				t.Errorf("status: want %s, got %s (a renewal overwrote the release)", permits.PermitStatusReleased, got.Status)
			}
			if n := activePermits(t, client, product, tenant); n != 0 {
				t.Errorf("tenant usage: want 0, got %d", n)
			}
		})
	})

	t.Run("Expiry", func(t *testing.T) {
		// The reaper is wired through the same exported surface main uses.
		newReaper := func() *permits.LeaseReaper {
			return permits.NewLeaseReaper(permits.NewRedisRepository(client), nil, time.Second)
		}

		t.Run("reclaim frees capacity at every level and marks the permit expired", func(t *testing.T) {
			reset(t, func(p *policy.Policy) { p.PermitTTL = 1 })
			tenant, product := uuid.New(), uuid.New()
			p := mustAcquire(t, tenant, product, "req-0")

			// A sweep before the lease is due must change nothing.
			if n := newReaper().RunOnce(ctx); n != 0 {
				t.Fatalf("early sweep reclaimed %d permits", n)
			}
			if got := activePermits(t, client, product, tenant); got != 1 {
				t.Fatalf("early sweep changed usage: %d", got)
			}

			time.Sleep(time.Until(p.ExpiresAt) + 50*time.Millisecond)
			if n := newReaper().RunOnce(ctx); n != 1 {
				t.Fatalf("sweep: want 1 reclaimed, got %d", n)
			}

			got, err := svc.Get(ctx, p.ID)
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			if got.Status != permits.PermitStatusExpired {
				t.Errorf("status: want %s, got %s", permits.PermitStatusExpired, got.Status)
			}
			for _, ids := range [][]uuid.UUID{{}, {product}, {product, tenant}} {
				if got := activePermits(t, client, ids...); got != 0 {
					t.Errorf("usage %v: want 0, got %d", ids, got)
				}
			}

			// A second sweep is a no-op: capacity is returned exactly once.
			if n := newReaper().RunOnce(ctx); n != 0 {
				t.Errorf("second sweep reclaimed %d permits", n)
			}
		})

		t.Run("a new acquire takes the reclaimed slot within a second", func(t *testing.T) {
			reset(t, func(p *policy.Policy) { p.PermitTTL = 1; p.DefaultTenantLimit = 1 })
			tenant, product := uuid.New(), uuid.New()
			p := mustAcquire(t, tenant, product, "req-0")

			time.Sleep(time.Until(p.ExpiresAt) + 50*time.Millisecond)
			if n := newReaper().RunOnce(ctx); n != 1 {
				t.Fatalf("sweep: want 1, got %d", n)
			}

			start := time.Now()
			replacement, err := svc.Acquire(ctx, acquireRequest(tenant, product, "req-1"))
			if err != nil {
				t.Fatalf("acquire after reclaim: %v", err)
			}
			if time.Since(start) > time.Second {
				t.Errorf("reclaim-to-acquire took %s, want under 1s", time.Since(start))
			}
			if replacement.ID == p.ID {
				t.Error("want a new permit, got the expired one")
			}
			if got := activePermits(t, client, product, tenant); got != 1 {
				t.Errorf("tenant usage: want 1, got %d", got)
			}
		})

		t.Run("release and expiry racing never double-free", func(t *testing.T) {
			reset(t, func(p *policy.Policy) { p.PermitTTL = 1 })
			tenant, product := uuid.New(), uuid.New()
			p := mustAcquire(t, tenant, product, "req-0")

			time.Sleep(time.Until(p.ExpiresAt) + 25*time.Millisecond)

			reaper := newReaper()
			var wg sync.WaitGroup
			start := make(chan struct{})
			for range 20 {
				wg.Go(func() {
					<-start
					reaper.RunOnce(ctx)
				})
			}
			for range 20 {
				wg.Go(func() {
					<-start
					_, _ = svc.Release(ctx, p.ID)
				})
			}
			close(start)
			wg.Wait()

			for _, ids := range [][]uuid.UUID{{}, {product}, {product, tenant}} {
				if got := activePermits(t, client, ids...); got != 0 {
					t.Errorf("usage %v: want 0, got %d", ids, got)
				}
			}
			got, _ := svc.Get(ctx, p.ID)
			if got.Status != permits.PermitStatusReleased && got.Status != permits.PermitStatusExpired {
				t.Errorf("status must be terminal, got %s", got.Status)
			}
		})

		t.Run("renewal pushes the lease past the reaper and keeps the slot", func(t *testing.T) {
			reset(t, func(p *policy.Policy) { p.PermitTTL = 1; p.MaxPermitTTL = 30 })
			tenant, product := uuid.New(), uuid.New()
			p := mustAcquire(t, tenant, product, "req-0")
			originalExpiry := p.ExpiresAt

			time.Sleep(time.Until(originalExpiry) - 100*time.Millisecond)
			if _, err := svc.Renew(ctx, p.ID); err != nil {
				t.Fatalf("renew: %v", err)
			}

			time.Sleep(time.Until(originalExpiry).Abs() + 100*time.Millisecond)
			if n := newReaper().RunOnce(ctx); n != 0 {
				t.Errorf("sweep reclaimed a renewed permit: %d", n)
			}
			got, _ := svc.Get(ctx, p.ID)
			if got.Status != permits.PermitStatusActive {
				t.Errorf("renewed permit must stay active, got %s", got.Status)
			}
			if got := activePermits(t, client, product, tenant); got != 1 {
				t.Errorf("tenant usage: want 1, got %d", got)
			}
		})

		t.Run("reaper loop reclaims without an explicit sweep", func(t *testing.T) {
			reset(t, func(p *policy.Policy) { p.PermitTTL = 1 })
			tenant, product := uuid.New(), uuid.New()
			p := mustAcquire(t, tenant, product, "req-0")

			reaper := permits.NewLeaseReaper(permits.NewRedisRepository(client), nil, 100*time.Millisecond)
			reaperCtx, cancel := context.WithCancel(ctx)
			go reaper.Start(reaperCtx)

			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				got, err := svc.Get(ctx, p.ID)
				if err == nil && got.Status == permits.PermitStatusExpired {
					break
				}
				time.Sleep(25 * time.Millisecond)
			}
			cancel()

			got, _ := svc.Get(ctx, p.ID)
			if got.Status != permits.PermitStatusExpired {
				t.Fatalf("reaper loop did not expire the permit: %s", got.Status)
			}
			if n := activePermits(t, client, product, tenant); n != 0 {
				t.Errorf("tenant usage: want 0, got %d", n)
			}
		})

		t.Run("list filtered by expired reflects the reclamation", func(t *testing.T) {
			reset(t, func(p *policy.Policy) { p.PermitTTL = 1 })
			p := mustAcquire(t, uuid.New(), uuid.New(), "req-0")

			time.Sleep(time.Until(p.ExpiresAt) + 50*time.Millisecond)
			if n := newReaper().RunOnce(ctx); n != 1 {
				t.Fatalf("sweep: want 1, got %d", n)
			}

			listAll := func(status permits.PermitStatus) []string {
				t.Helper()
				var ids []string
				filter := permits.PermitFilter{Status: status, Limit: 10}
				for {
					page, err := svc.List(ctx, filter)
					if err != nil {
						t.Fatalf("list: %v", err)
					}
					for _, got := range page.Permits {
						ids = append(ids, got.ID)
					}
					if page.NextCursor == "" {
						return ids
					}
					filter.Cursor = page.NextCursor
				}
			}

			if got := listAll(permits.PermitStatusExpired); !slices.Contains(got, p.ID) {
				t.Errorf("expired list missing %s: %v", p.ID, got)
			}
			if got := listAll(permits.PermitStatusActive); slices.Contains(got, p.ID) {
				t.Errorf("active list still contains expired %s: %v", p.ID, got)
			}
		})
	})

	t.Run("List", func(t *testing.T) {
		// Redis pages are approximate and unordered, so walk every page and compare as sets.
		listAll := func(t *testing.T, filter permits.PermitFilter) []string {
			t.Helper()
			var ids []string
			filter.Limit = 2 // small pages so the cursor is exercised
			for {
				page, err := svc.List(ctx, filter)
				if err != nil {
					t.Fatalf("list: %v", err)
				}
				for _, p := range page.Permits {
					ids = append(ids, p.ID)
				}
				if page.NextCursor == "" {
					break
				}
				filter.Cursor = page.NextCursor
			}
			slices.Sort(ids)
			return ids
		}
		sorted := func(ids ...string) []string { slices.Sort(ids); return ids }

		t.Run("returns every permit across pages and applies filters", func(t *testing.T) {
			reset(t)
			product := uuid.New()
			tenantA, tenantB := uuid.New(), uuid.New()
			a1 := mustAcquire(t, tenantA, product, "a-1")
			a2 := mustAcquire(t, tenantA, product, "a-2")
			b1 := mustAcquire(t, tenantB, product, "b-1")
			mustRelease(t, a1.ID)

			if got, want := listAll(t, permits.PermitFilter{}), sorted(a1.ID, a2.ID, b1.ID); !slices.Equal(got, want) {
				t.Errorf("all: want %v, got %v", want, got)
			}
			if got, want := listAll(t, permits.PermitFilter{TenantID: tenantA.String()}), sorted(a1.ID, a2.ID); !slices.Equal(got, want) {
				t.Errorf("tenant A: want %v, got %v", want, got)
			}
			activeA := permits.PermitFilter{TenantID: tenantA.String(), Status: permits.PermitStatusActive}
			if got, want := listAll(t, activeA), []string{a2.ID}; !slices.Equal(got, want) {
				t.Errorf("tenant A active: want %v, got %v", want, got)
			}
		})
	})
}
