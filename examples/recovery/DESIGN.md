# Recoverable execution units — design notes

This directory is the runnable sample and reference for the recoverable
execution-unit work. The implementation lives in `internal/pipeline`
(`unit.go`, `errors.go`) and is wired into the HTTP handler, the background
job worker and the cron runner.

## The contract, mapped to code

| Requirement | Where it is enforced |
| --- | --- |
| A request's DB writes share one transaction and fully roll back on failure | `pipeline.Unit` — one lazily-started SQLite transaction, `Finalize` commits or rolls back |
| A failed rollback is reported, never disguised as a normal error | `RollbackError` → HTTP 500 `rollback_failed` / `commit_failed` with `partial_writes:true` |
| External effects that already happened are named explicitly | `ExternalEffect` tracking → `PartialEffectsError` → HTTP `partial_effects` with the list |
| An HTTP step is bounded and a timeout is recognizable | `steps_http.go` per-step timeout → `StepTimeoutError` → HTTP 504 `step_timeout` |
| A half HTTP response never reaches later steps | the assign variable is only set after the full body is read; timeout returns before it |
| A request under load only rolls back its own writes | per-request transaction + WAL pool (`tenant.MaxOpenConns`) |
| Success/failure interleaving matches serial row counts | request-scoped tx; verified by `TestRecovery_Concurrent20` |
| Retry after failure leaves no residue | rollback removes rows/job rows; verified by the retry tests |
| A canceled request writes nothing | context errors roll back the tx; `request_canceled` (499) |

## Why a request-scoped transaction instead of one connection per process

The previous pool allowed a single open connection per tenant
(`SetMaxOpenConns(1)`). That serializes every request at the connection
acquisition step, so an in-flight HTTP call blocks all other requests and
the concurrency target is unreachable.

The new model keeps up to 32 connections (`tenant.MaxOpenConns`) in WAL mode:

- requests that have not written yet take **no** write lock (their reads go
  to the pool), so the 200ms HTTP phase runs fully in parallel;
- the first write begins one transaction per request; SQLite serializes the
  short write sections, and `busy_timeout(5000)` makes writers wait rather
  than fail;
- each request only ever touches its own transaction, so a rollback can never
  undo another request's committed rows.

## External side effects cannot be rolled back

A database transaction cannot undo an HTTP call or a sent email. The brief
allows either all-or-nothing *or* an explicit report of what already took
effect; this implementation does both:

- inside an explicit `transaction` step, `http.request` / `email.send` stay
  forbidden (the original rule), so that block remains purely atomic;
- outside one, an external step may run after a write. Each completed effect
  is recorded on the unit. If a later step fails, the writes still roll back
  and the response carries `partial_effects` naming each effect, instead of
  looking like an ordinary failure.

## Job enqueues join the transaction

`job.enqueue` after a write is deferred until the unit commits
(`EnqueueJobWithID` with a pre-assigned id). A rolled-back request therefore
leaves no job row; a committed one enqueues exactly once.

## Running

```bash
go run ./examples/recovery            # full demo + 20-way load test
go test ./internal/pipeline -run TestUnit -v
go test ./internal/handler  -run TestRecovery -v
```
