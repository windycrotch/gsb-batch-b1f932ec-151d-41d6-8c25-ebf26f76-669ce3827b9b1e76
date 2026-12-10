# Reliability hardening: order & payment event chains

This document describes how the order and payment chains were made to converge
under failure and concurrency, and how the behavior is verified with a local,
reproducible sample. The runnable harness lives in [`verify/`](../verify/README.md);
the reusable primitives live in [`pkg/reliability`](../pkg/reliability).

## 1. Failure modes addressed

The original code had four concrete gaps, all visible in the snapshot:

1. **Duplicate payment callbacks** — `payment/internal/service.go`
   (`HandlePaymentWebhook`) inserted a `Transaction` with a plain `Create`, and
   `payment/internal/webhook.go` synchronously called the order service after
   the insert; a repeated callback created repeated transactions and the order
   status update was a plain `UPDATE ... WHERE id = ?` that could overwrite a
   terminal state.
2. **Dropped product events on failure** — `payment/internal/consumer.go`
   logged handler errors and continued; the message was never persisted for
   retry, and the raw partition consumer started at `OffsetNewest`, so events
   during downtime were skipped.
3. **Missing purchase events after a successful order write** —
   `order/internal/service.go` spawned a detached goroutine that did
   `producer.Input() <- msg`; the send was not tied to the database transaction,
   could block on a full Sarama channel (congestion), and the goroutine/error
   handling could lose the event on crash or shutdown.
4. **No shutdown contract** — workers and servers had no bounded drain or
   durable recovery; in-flight processing and pending compensation were lost
   on process exit.

## 2. Design: five durable, idempotent mechanisms

All mechanisms are implemented in `pkg/reliability` against GORM tables that
work on both PostgreSQL (production) and pure-Go SQLite (local verification).

### 2.1 Transactional outbox for order events

`order/internal/repository.go` `PutOrder` now writes the order, its lines, and
one `reliability_outbox` row per purchase event **in a single database
transaction**, using the original recommender wire format
(`{"type":"purchase","data":{"user_id":...,"product_id":...}}`).

`reliability.OutboxDispatcher` claims due rows atomically
(`UPDATE ... SET status=PROCESSING ... WHERE id=? AND status=PENDING`, with a
lease), publishes via a `Sink` (production: `pkg/kafka.OutboxSink`, a
Sarama sync producer with reconnect; verification: a congestible fake bus),
and marks the row `DONE` only after the sink acknowledges. Failures increment
attempts and schedule exponential backoff; `MaxAttempts=0` means retry forever.
An explicit `Replay` resets dead/pending rows.

Because the event channel is never touched on the order request path, channel
congestion cannot slow the下单接口; because the row commits with the order,
the event cannot be lost.

### 2.2 Idempotent payment callback intake

`payment/internal/reliable.go` `WebhookLedger.Record` implements the same
protocol as the reference `PaymentPipeline`:

1. Fast path: a `reliability_transactions`/`payment_transactions` row with the
   same `payment_id` already exists → return as a duplicate.
2. `ClaimInbox` inserts a `reliability_inbox` row keyed by `payment_id`
   (primary key). Exactly one of N concurrent identical callbacks wins the
   claim; losers poll the winner's outcome and return the durable transaction.
3. The winner commits, in one transaction: the `Transaction` (now with a
   **unique index on `payment_id`** — the hard backstop) and an
   `order_status_update` outbox event `{order_id, status}`.
4. The inbox is marked `DONE` with the result reference; failures are marked
   `FAILED` and returned as a 5xx so the provider retries.

The webhook handler parses/verifies the signature via the new
`dodoClient.ParseWebhook` (no response writes) and only answers 200 after the
durable record commits.

### 2.3 Guarded one-way order state machine

`reliability.OrderStateStore.Transition` (and the production
`order/internal/repository.go` `UpdateOrderPaymentStatus`) use a conditional
compare-and-set:

```sql
UPDATE orders SET payment_status = ?
WHERE id = ?
  AND (payment_status = '' OR payment_status IN ('PENDING','pending'));
```

The status is canonicalized (`Success/paid/payment.succeeded → PAID`,
`Failed/... → FAILED`). Exactly one concurrent caller can affect a row; once
terminal, every later callback — including a conflicting `FAILED` after `PAID`
— matches zero rows and cannot regress the order. The payment→order hop itself
is durable: the payment outbox relay (`OrderStatusSink` → order gRPC
`UpdateOrderStatus`) retries until the order service acknowledges, and the CAS
makes repeated relay deliveries safe.

### 2.4 Replayable compensation queue for product events

Product events are persisted as `reliability_compensation_tasks` rows with a
**unique `event_key`** (production Kafka path:
`kafka:<topic>:<partition>:<offset>`; the harness uses a deterministic
type+product+content hash). `reliability.Compensator` claims tasks with the
same lease protocol, runs a registered `Handler`, retries with backoff, and
parks exhausted tasks as `FAILED` — still durable and replayable via
`Compensator.Replay` / `ReplayByEventKey`.

The production `payment/internal/reliable.go` `ProductEventApplier` is
idempotent:

- **create**: look up the local `payment_products.product_id` unique mapping;
  if present, reconcile via provider update instead of creating again;
  otherwise call the channel and upsert the mapping (unique index added on
  `Product.ProductID`).
- **update**: resolve the provider product id from the local mapping (the old
  code mistakenly passed the merchant id to the provider update API), update
  the channel and local price.
- **delete**: archive the provider product (by mapped id) then delete the local
  row; an already-absent local row is a successful no-op.

The Kafka consumer (`payment/internal/consumer.go`
`StartDurableProductEventsConsumer`) persists every message before processing
and starts from `OffsetOldest`, so downtime backlog is replayed and offset-key
dedup prevents double effects. The harness's `FakeProductChannel` models the
idempotent channel contract (keyed upsert/archive, JSON-persisted like an
external provider) and injects transient/permanent failures and latency.

### 2.5 Bounded shutdown and restart recovery

`reliability.Lifecycle` tracks worker goroutines and in-flight operations with
a `WaitGroup`/atomic counter. `Shutdown(ctx, 5s)` closes `Stop()` so worker
loops stop claiming new work, lets in-flight handlers run under a drain
context that is canceled only at the deadline, and waits for tracked work.
On startup each worker reclaims interrupted claims
(`RequeueInterruptedTasks` / `RequeueInterruptedOutbox`: `RUNNING`/`PROCESSING`
rows back to `PENDING`); the idempotent handlers make the re-application safe.
Production mains (`order/cmd/order/main.go`, `payment/cmd/payment/main.go`)
install `signal.NotifyContext` for `SIGINT/SIGTERM`, start the workers, and on
signal stop the HTTP server and call `Lifecycle.Shutdown(5s)` before exit.

## 3. Requirement → guarantee → evidence

| Requirement | Mechanism | Evidence (this repo) |
|---|---|---|
| Same callback repeated any times → one transaction | inbox PK + `transactions.payment_id` unique + fast path | Scenario 01: 50 concurrent + 10 replays + 1 conflict → `transaction_rows=1`, 1 distinct response id |
| Order only `PENDING → PAID/FAILED` once, no rollback | conditional CAS in `OrderStateStore` and order repository | Scenario 01: `relay_cas_wins=1`, final `PAID`; `pkg/reliability` `TestOrderStateMachine_ConcurrentTransitionsExactlyOnce` (50 goroutines, mixed targets); `order/tests` production repo test |
| Product create/update/delete failures → replayable compensation; replay converges channel + local; no duplicate products | durable task queue + backoff + `Replay` + idempotent applier + unique keys | Scenario 03: 2 transient failures auto-retry; delete parked `FAILED` after 3; replay converges; repeated replay stays at 1 product; `payment/tests/reliable_test.go` |
| Order API P95 < 200 ms under channel congestion; events never lost | transactional outbox; request path only writes DB | Scenario 04: 300 orders under bus stall → **P95 1.004 ms**; 276 rows queued; after unstall 350/350 delivered; blocking-send baseline P95 220.9 ms |
| Shutdown: finish or persist within 5 s; restart continues; no loss/duplicate effect | Lifecycle drain + durable tables + startup reclaim + idempotency | Scenario 05: v1 shutdown **252 ms** drained; 40 tasks + 20 outbox durable; restart → 40/40 DONE, 4+16=20 events; stale-lease rows recovered once |
| 50 concurrent identical callbacks + 50 concurrent identical product events → unique final state | unique constraints + atomic claim + CAS | Scenarios 01/02, all run under `go test -race` with **0 data races** |

## 4. Reproduce

```bash
bash scripts/verify-reliability.sh          # gofmt + vet + race tests + demo
# or
go test -race -count=1 ./pkg/reliability/... ./verify/... \
  ./order/tests/... ./payment/tests/...
go run ./cmd/verify-reliability             # writes verify/results/*.{md,json}
```

The script was run in this environment on 2026-12-11 with Go 1.27.4 /
windows/amd64 (gcc 16.2 for `-race`), exit 0, all checks passing. Key
observed numbers from that run (see
[`verify/results/verification-report.md`](../verify/results/verification-report.md)
for the full table):

- **Callbacks**: 50/50 HTTP 200; 1 transaction; 1 response transaction id;
  inbox `DONE`; order `PAID` with 1 CAS win; 49 concurrent duplicates
  arbitrated (60 duplicate observations including the later sequential
  replays/conflict).
- **Product events**: 1 task / 1 channel product / 1 local row / 1 provider
  create across 50 concurrent ingests; 50 concurrent replay applies added 50
  handler invocations but zero extra rows/creates.
- **Compensation**: flaky create converged after 2 attempts; failed delete
  reached `FAILED` at exactly 3 attempts with the channel down; post-repair
  replay produced `InSync=true` (0/0); update settled at 2500 cents on both
  sides; replay counters `Retried=4, Replayed=3`.
- **Latency (congested bus)**: new order API n=300 `P50=0.507ms P95=1.004ms
  P99=5.599ms`; peak outbox backlog 276; after recovery
  `interaction_events` deliveries 350 = outbox `DONE` 350; legacy blocking
  send `P95=220.893ms`.
- **Shutdown/restart**: v1 `Shutdown` elapsed **252.2 ms**, `Drained=true`;
  at shutdown tasks `DONE:4 PENDING:36`, outbox `DONE:4 PENDING:16`; after
  restart tasks `DONE:40`, outbox `DONE:20`, reconciliation
  `LocalCount:40 ChannelActive:40 InSync:true`; order events split
  v1 bus=4 + v2 recovered=16 = 20; bulk replay of 40 tasks left 40/40 unique;
  seeded stale `RUNNING`/`PROCESSING` leftovers recovered (`Recovered=2`) and
  each applied/delivered exactly once.

Timing numbers are machine-dependent and will vary; the invariants (counts,
unique rows, transition counts, convergence, no races) are deterministic and
are asserted by the tests.

## 5. Integration notes for the real deployment

- The production services keep their existing interfaces and tests; the new
  behavior is additive wiring in `cmd/*/main.go`, the repositories (unique
  indexes + outbox writes/CAS), and new files under `order/internal` and
  `payment/internal`. The existing CI workflow
  (`.github/workflows/tests.yml`) already runs
  `go test -race` on every package except `tests/e2e` (which requires the full
  Docker stack), so the new tests run in CI unchanged.
- PostgreSQL is the production store; all reliability tables are created by
  `reliability.Migrate` (called from both repository constructors) alongside
  the existing GORM migrations. The unique indexes and conditional UPDATEs are
  standard PostgreSQL/SQLite-compatible SQL.
- Kafka delivery is at-least-once from the outbox relay; downstream handlers
  (the recommender) should treat purchase events by `(order_id, product_id)`
  idempotently — the outbox key is exactly that pair.
- The Dodo channel does not expose a merchant-supplied idempotency key in the
  wrapped SDK call used here; the payment service's unique
  `payment_products.product_id` mapping makes registration idempotent on
  replay. The reference fake channel implements the stronger keyed-upsert
  contract, which is what the harness proves end-to-end.
- In this evaluation environment the Docker daemon is stopped and no external
  services are reachable, so the executable evidence is the local SQLite/fake
  harness (which exercises the real reliability package and the real modified
  repository/ledger/applier code via the service tests). The Docker Compose
  stack and `tests/e2e` remain the path for live-system verification.
