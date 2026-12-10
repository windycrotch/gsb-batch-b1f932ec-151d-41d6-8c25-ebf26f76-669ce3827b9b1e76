# Local reliability verification harness

This directory contains a **fully local, reproducible** verification system for
the order/payment reliability work. It exercises the *same* `pkg/reliability`
primitives that the production services are wired with, against file-backed
SQLite and in-process fakes — no Docker daemon, Kafka, PostgreSQL or Dodo
credentials are needed.

## Run it

From the repository root:

```bash
# macOS / Linux / Git Bash on Windows — runs gofmt, vet, race tests and the demo
bash scripts/verify-reliability.sh

# Windows PowerShell
powershell -ExecutionPolicy Bypass -File scripts\verify-reliability.ps1

# Or only the scenario suite as Go tests (uses t.TempDir())
go test -race -count=1 ./verify/... ./pkg/reliability/...

# Or only the observable demo (writes the reports)
go run ./cmd/verify-reliability
```

Outputs:

- `verify/results/verification-report.md` — human-readable checks + metrics +
  raw observable lines for every scenario.
- `verify/results/verification-results.json` — machine-readable report.
- `verify/run-data/` — durable SQLite databases and the fake payment-channel
  JSON snapshot (deleted and recreated on every CLI run; git-ignored).

## What is verified

| Scenario | What it proves |
|---|---|
| `01-concurrent-callbacks` | 50 identical payment callbacks arrive over real HTTP at once → exactly **1** transaction row (`UNIQUE payment_id`), all 50 responses share one transaction id, the durable inbox arbitrates 49 losers, the order moves `PENDING → PAID` with exactly **1** CAS win. 10 sequential replays + a conflicting `payment.failed` change nothing. |
| `02-concurrent-product-events` | 50 identical product events enqueue concurrently → **1** durable task (unique event key), **1** channel product, **1** local row, provider create called once. 50 additional concurrent idempotent replay applies still produce no duplicates. |
| `03-compensation-replay` | First two channel creates fail → automatic retry converges; a delete against a down channel is persisted `FAILED` after 3 attempts (never dropped); repairing the channel and calling explicit replay converges channel archive + local deletion; replaying even `DONE` tasks is duplicate-free; update price convergence is idempotent. |
| `04-order-latency` | With the event bus **stalled**, 300 order requests have **P95 ≈ 1 ms** (SLA 200 ms) while up to 276 events pile up durably in the outbox; after unstalling all 350 purchase events are delivered with zero loss. A blocking-send anti-pattern on the same congested bus measures **P95 ≈ 221 ms** (misses the SLA). |
| `05-shutdown-restart` | 40 slow product tasks + 20 order outbox events are all durable at shutdown; v1 drains in **≈252 ms** (< 5 s) with in-flight handlers completed and unfinished rows left `PENDING`; a second runtime over the same files recovers all 40 tasks / 20 events and reconciles 40/40 products (4 events accepted before exit + 16 recovered after = 20, no loss); bulk replay after restart creates no duplicates; seeded `RUNNING`/`PROCESSING` rows with expired leases (hard-crash leftovers) are reclaimed at startup and applied exactly once. |

Every scenario is also asserted as a Go test in
[`reliability_verify_test.go`](reliability_verify_test.go), and the production
service code has its own tests:

- `order/tests/outbox_reliability_test.go` — real order repository writes
  outbox rows atomically with the order, relays them, and the guarded status
  UPDATE survives 50 concurrent conflicting callbacks.
- `payment/tests/reliable_test.go` — real `WebhookLedger` under 50 concurrent
  callbacks and the real `ProductEventApplier` + compensation worker with a
  mock Dodo client (create exactly once, replays reconcile).

## Layout

- `harness/db.go` — SQLite opening + harness tables.
- `harness/fakes.go` — `FakeProductChannel` (fault injection + JSON
  persistence, idempotent keyed upsert/archive), `FakeEventBus` (stall/delay/
  failure injection + delivery log), routing sink, order-status relay, and the
  blocking-send baseline bus.
- `harness/domain.go` — wire-compatible event types, `ProductSyncer`,
  `PaymentPipeline` (inbox + unique ledger + outbox), `OrderAPI` (transactional
  outbox write + latency histogram).
- `harness/runtime.go` — assembles one durable instance with lifecycle/workers.
- `harness/scenarios*.go` — the five scenarios and report model.
- `../cmd/verify-reliability/main.go` — CLI that runs all scenarios and writes
  the reports.
