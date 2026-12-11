# Gatekeeper

An internal Go service that decides whether a product backend may start an expensive operation right now: **ALLOW**, **WAIT** or **REJECT**.

## Table of Contents

- [TL;DR](#tldr)
- [Problem](#problem)
- [Solutions Explored](#solutions-explored)
- [Actual Solution](#actual-solution)
  - [Request flow](#request-flow)
  - [What the system does](#what-the-system-does)
- [How It Got Here](#how-it-got-here)
- [Goals and Non-Goals](#goals-and-non-goals)
- [Breaking Points](#breaking-points)
- [Technical Decisions](#technical-decisions)
  - [Start in memory, behind an interface](#1-start-in-memory-behind-an-interface)
  - [Redis for shared permit state](#2-redis-for-shared-permit-state)
  - [Lua scripts for check-and-reserve](#3-lua-scripts-for-check-and-reserve)
  - [PostgreSQL for policies](#4-postgresql-for-policies)
  - [Leases instead of locks](#5-leases-instead-of-locks)
  - [Polling for bounded waiting](#6-polling-for-bounded-waiting)
  - [Fail closed](#7-fail-closed)
- [Running Locally](#running-locally)
- [API](#api)
- [Tests](#tests)

## TL;DR

- **Why:** Shared resources (DB connections, workers, external API quotas) are finite, and one tenant or heavy workload can use all of them.
- **What:** Callers acquire a permit before protected work and release it after. Limits cap **how many run at the same time**, at three levels per resource: **global → product → tenant**.
- **How:** Policies live in PostgreSQL. Active permits live in Redis, so every Gatekeeper instance shares one count. One Lua script checks every level and reserves a slot in a single step.
- **What worked:** No overshoot under concurrent acquires, idempotent acquire and release, bounded waiting with cancellation, lease renewal, automatic recovery of expired leases, and fail closed when Redis is down.
- **Status:** Done for now.

## Problem

- Shared resources are finite: DB connections, workers, external API quotas.
- One tenant or one heavy workload can use all of it, so everyone else slows down or fails.
- Rate limiting doesn't fix this: 10 requests/sec of a 60-second job still piles up 600 running jobs.
- Limits enforced inside each app instance don't add up: 5 instances × "max 10" = 50 actually running.

## Solutions Explored

- **Rate limiting (token bucket, API gateway limits)**
  - Controls arrivals, not how many are running. Long jobs still pile up.
- **A semaphore inside each product (mutex / buffered channel)**
  - Simple and fast, but each instance only sees its own count, so limits multiply with replicas.
  - Every product reimplements it, and there is no product or tenant level.
- **A job queue with a fixed worker pool**
  - Caps concurrency well, but forces every product to move its work onto a queue.
  - Overkill when the caller only needs to know "may I start now?".
- **A distributed lock (Redlock, etcd, ZooKeeper)**
  - A lock lets one holder in. Here N holders per level must be allowed in, so a counter fits better than a lock.
  - etcd and ZooKeeper add a cluster to run for a problem that one Redis instance already handles.

## Actual Solution

One small service that counts running work for every resource, product and tenant, across all of its instances.

### Request flow

```
Product backend                     Gatekeeper                         Stores
───────────────                     ──────────                         ──────
1. user request arrives
2. resolve tenant + resource
3. POST /permits/acquire  ───────►  load policy for resource  ───────► PostgreSQL
                                    atomic check + reserve    ───────► Redis
                          ◄───────  ALLOW (permit id, expiry)
                                    or 429 REJECT / wait timeout
4. do the protected work
5. POST /permits/{id}/release ───►  free slot (once)          ───────► Redis
   (in defer / finally)
```

### What the system does

- **Acquire:** Finds the policy by resource name (`policy.name == resource`) and checks the global, product and tenant limits in one atomic step. If all of them have room, it stores the permit and returns it.
- **Reject:** Returns 429 with a stable reason code (`CAPACITY_EXCEEDED`, `WAIT_TIMEOUT`) so the caller can decide whether to retry.
- **Wait:** If the policy allows it, the request waits up to `min(requested, policy max)`, capped at `max_waiters` per resource. It stops early if the caller disconnects.
- **Idempotency:** Retrying an acquire with the same `(product, idempotency_key)` returns the original permit without taking a second slot. A repeated release frees the slot only once.
- **Renew:** Extends the lease by the policy TTL, never past `created_at + max_permit_ttl`. A concurrent release always wins.
- **Expire (crash recovery):** A background lease reaper sweeps the expiry index every 250 ms and atomically moves every due active permit to `expired`, returning its global, product and tenant slots. The transition is a compare-and-swap in Redis, so expiry, release and renewal of the same permit can never return its capacity twice, and a renewed permit is never reclaimed early.
- **Waiter bookkeeping:** Each waiting request holds a unique token in a bounded per-resource set. Timeout, client disconnect and shutdown all return the exact token once; a process crash is covered by the set's TTL. A full waiting line rejects immediately instead of queueing.
- **Policies:** CRUD over PostgreSQL. A change applies to the next acquire, with no restart.
- **Operate:** Liveness and readiness checks (Postgres + Redis), structured logs with request IDs, graceful shutdown, and Swagger docs.

## How It Got Here

Infrastructure was added only when the previous step hit a limit it couldn't solve.

| Step          | What was built                                                   | Why it wasn't enough                                                                             |
| ------------- | ---------------------------------------------------------------- | ------------------------------------------------------------------------------------------------ |
| 1. In-memory  | Maps guarded by a `sync.Mutex`, concurrency tests, race detector | Correct in one process, but each instance keeps its own count, so 2 instances allow 2× the limit |
| 2. Redis      | Same repository interface, backed by Redis + Lua scripts         | Limits were still hard-coded; changing one meant a deploy                                        |
| 3. PostgreSQL | Policies table, migrations, seed data, policy CRUD API           | Done. Metrics and tracing were left out on purpose (see [Non-Goals](#non-goals))                 |

The in-memory repository still exists and runs the unit tests, so the service logic is tested without any infrastructure.

## Goals and Non-Goals

### Goals

- **Never overshoot:** active permits never exceed any level's limit, even across instances.
- **Safe retries:** duplicate acquires and releases don't corrupt the count.
- **Bounded everything:** wait time, number of waiters and permit lifetime all have caps.
- **Predictable failure:** when state can't be verified, nothing is admitted.
- **Minimal infrastructure:** add a dependency only when the current one can't do the job.

### Non-Goals

- **Authentication:** any caller that can reach the service is trusted.
- **Tenant and product registration:** IDs are taken as given. Unknown tenants aren't rejected.
- **Per-tenant overrides:** every tenant of a resource gets the policy's default limit.
- **Policy history:** updates overwrite the previous values.
- **Metrics and tracing:** no Prometheus or OpenTelemetry. Logs only.
- **Fairness:** waiters are not served first-come, first-served.
- **Load and multi-instance benchmarks.**

## Breaking Points

- **Expired permit, work still running.** When the reaper frees a slot while the old work continues, the real resource can be oversubscribed. Strict safety would need fencing tokens.
- **Redis is a single point of failure.** If it's down, nothing is admitted (by design), so its availability is Gatekeeper's availability.
- **Redis loses data** (restart without persistence, failover lag): counters reset and capacity can be briefly overshot.
- **Waiting is polling.** Each waiter retries every 50 ms. That's fine at small scale but wasteful with many waiters.
- **Hot resource.** Every instance hits the same Redis keys for one resource, so Redis throughput caps that resource's admission rate.
- **Policy lookups hit PostgreSQL on every acquire.** There's no cache. Fine at low volume, but it puts Postgres on the hot path.
- **Policy changes don't touch active permits.** Lowering a limit takes effect only as existing permits finish.
- **Extra latency.** Every protected operation adds a network round trip. Use rate limiting for cheap, high-volume work instead.

## Technical Decisions

### 1. Start in memory, behind an interface

- **Used:** a `PermitRepository` interface with an in-memory implementation (maps + one `sync.Mutex`). The service holds the rules (limits, waiting, renewal) and the repository only stores data and does the atomic check-and-reserve.
- **Instead of:** starting with Redis.
- **Why:** It proved the rules and the concurrency invariant with `go test -race` before any network or infrastructure was involved. Swapping storage later changed one constructor.
- **Breaks when:** more than one instance runs.

### 2. Redis for shared permit state

- **Used:** Redis for permits, usage counters, idempotency keys and waiter counts.
- **Instead of:**
  - **PostgreSQL row locks (`SELECT … FOR UPDATE`) on counter rows:** this would avoid a second datastore, but every acquire and release becomes a write transaction holding row locks. Hot resources would serialize on one row, and permit churn would bloat tables that need vacuuming.
  - **Sticky routing to one instance per resource:** keeps memory state but makes that instance a bottleneck and a single point of failure, and routing gets tricky with three limit levels.
- **Why:** The state is short-lived, small and high churn. Redis key TTLs clean up old permit records, and scripts give atomic multi-key updates without lock contention.
- **Breaks when:** one Redis instance can't keep up, or its availability isn't good enough (see [Breaking Points](#breaking-points)).

### 3. Lua scripts for check-and-reserve

- **Used:** one script for acquire (idempotency check, then every level's check, then reserve), one for release (only an `active` permit frees a slot), and a compare-and-swap script for renew.
- **Instead of:** `WATCH`/`MULTI` (retries under contention) or a distributed lock around the check (an extra round trip and lock expiry problems).
- **Why:** Redis runs a script start to finish with nothing in between. That gives the same guarantee as the mutex in step 1, across instances.
- **Breaks when:** the logic needs data Lua handles poorly (renewal's date math stays in Go for this reason, which is why renew uses compare-and-swap).

### 4. PostgreSQL for policies

- **Used:** a `policies` table (one row per resource), goose migrations and a CRUD API.
- **Instead of:** env vars or a config file (changing a limit means a redeploy) or storing policies in Redis (configuration shouldn't live in a store tuned for short-lived state).
- **Why:** Policies are durable, rarely written configuration that needs constraints (unique names, valid limits) and should survive Redis data loss.
- **Breaks when:** acquire volume makes a Postgres read per request too expensive. The next step would be an in-process cache with a short TTL.

### 5. Leases instead of locks

- **Used:** every permit has `expires_at` (policy TTL), optional renewal up to `max_permit_ttl`, and a status of `active`, `released` or `expired`.
- **Instead of:** permits that live until released.
- **Why:** A crashed caller must not hold capacity forever, and the hard lifetime cap stops endless renewal.
- **Breaks when:** work outlives its lease (see [Breaking Points](#breaking-points)). A lease reaper (`permit:expiry-index` zset swept every 250 ms) returns the slots of expired permits automatically.

### 6. Lease reaper for crash recovery

- **Used:** every active permit is indexed in a Redis sorted set scored by `expires_at`. One reaper per instance ticks every `PERMIT_REAPER_INTERVAL` (default 250 ms), lists due permits with `ZRANGEBYSCORE`, and runs an expiry Lua script that re-checks the stored permit bytes (compare-and-swap), flips `active -> expired`, decrements the three usage counters and removes the index member.
- **Instead of:** relying on the permit key's Redis TTL (the key would vanish but the counters would keep counting a non-existent permit) or putting the sweep inside the acquire script (adds work to the hot path and never runs when traffic stops).
- **Why:** the index makes a sweep touch only due permits instead of scanning every key, the CAS makes expiry mutually exclusive with a concurrent release or renewal (capacity is returned exactly once), and stale index members whose permit key already expired are self-healed.
- **Breaks when:** Redis is down; the sweep fails closed and retries on the next tick, so no counter is ever decremented on unverified state.

### 7. Polling for bounded waiting

- **Used:** when capacity is full and waiting is allowed, the request takes a waiter slot (a unique token in a bounded per-resource Redis set), then retries the acquire every 50 ms until it succeeds, times out or the caller's context is cancelled. One `select` handles all three, and the token is always returned by a deferred removal.
- **Instead of:** Redis pub/sub or a list-based queue to wake waiters on release.
- **Why:** No extra moving parts. Waiting is capped by `max_wait_duration` and `max_waiters`, so cost stays bounded. Tokens make slot removal idempotent, and the set's TTL reclaims the slot of a process that dies mid-wait.
- **Breaks when:** there are many waiters per resource. That's wasted Redis calls, and there's no FIFO fairness.

### 8. Fail closed

- **Used:** if Redis errors, acquire returns an error. Gatekeeper refuses to start without Postgres or Redis.
- **Instead of:** falling back to in-memory counts or allowing everything.
- **Why:** A limiter that silently stops limiting is worse than one that's down, because the protected resource would take unlimited load.
- **Breaks when:** availability matters more than the limit. That choice belongs to the calling product (skip the work, or run it unprotected).

## Running Locally

```bash
cp .env.example .env
docker compose -f docker-compose.dev.yaml --env-file .env up -d

set -a; source .env; set +a
export DATABASE_URL="postgres://$DB_USER:$DB_PASSWORD@$DB_HOST:$DB_PORT/$DB_NAME?sslmode=$DB_SSLMODE"
goose -dir migrations postgres "$DATABASE_URL" up
goose -dir seeds -no-versioning postgres "$DATABASE_URL" up

go run ./cmd/api
```

Full stack in Docker: `cp .env.prod.example .env` (set the passwords), then `docker compose -f docker-compose.prod.yaml up --build`. Migrations are run separately with goose.

Swagger UI: `http://localhost:8080/docs/v1/index.html`

## API

| Endpoint                               | Purpose                                  |
| -------------------------------------- | ---------------------------------------- |
| `POST /api/v1/permits/acquire`         | Acquire a permit (ALLOW / WAIT / REJECT) |
| `POST /api/v1/permits/{id}/release`    | Release a permit (idempotent)            |
| `POST /api/v1/permits/{id}/renew`      | Extend a permit's lease                  |
| `GET /api/v1/permits/{id}`             | Get a permit                             |
| `GET /api/v1/permits`                  | List permits (filters + cursor)          |
| `GET/POST/PUT/DELETE /api/v1/policies` | Manage policies                          |
| `GET /live`, `GET /ready`              | Liveness / readiness                     |

## Tests

```bash
go test ./internal/... -race                  # unit tests (in-memory store)
go test ./tests/integration/... -count=1      # real Postgres + Redis via Testcontainers (needs Docker)
```

Tech stack: Go, Gin, GORM, PostgreSQL, Redis (Lua), goose, Swagger, Testcontainers and Docker.
