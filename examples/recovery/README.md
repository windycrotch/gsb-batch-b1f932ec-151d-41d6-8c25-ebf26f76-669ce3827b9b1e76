# Recoverable execution units — reproducible local sample

Everything in this folder runs with only the Go toolchain, against local
SQLite and a fake upstream HTTP service. No external services, no network.

## What it demonstrates

The function in [`supacraft.json`](./supacraft.json), `POST /fn/orders`,
performs exactly the shape from the brief:

1. one `http.request` to an external service (artificial 200 ms delay),
2. three `db.insert` writes,
3. an optional `fail` step when `"fail": true` is sent.

| Guarantee | How to observe it |
|---|---|
| A failed request rolls back **all** its writes — no new rows | The forced-failure request returns HTTP 500 and the row count for its tag is `0` |
| A failed rollback is reported, not disguised | HTTP 500 with `"code":"rollback_failed"`, `"partial_writes":true` (unit-tested in `internal/pipeline/unit_test.go` by injecting a rollback failure) |
| A stuck HTTP step ends quickly with a recognizable error | `GET /fn/slow` returns HTTP 504, `"code":"step_timeout"` after ~1 s; no partial response is placed in the pipeline context |
| Concurrent requests only roll back their own writes | 20 parallel requests, half failing: final row count equals the serial result (3 rows per success, 0 per failure) |
| Retry after failure works with no leftovers | `retry1` fails, then succeeds: exactly 3 rows, zero residue from attempt 1 |
| Canceled requests cannot write later rows | The client disconnect test leaves the row count unchanged |
| Latency budget | The load test prints P50/P95/P99; the target is P95 ≤ 800 ms and P99 ≤ 1500 ms on local SQLite with 20 concurrent requests |

## Run it

```bash
# from the repository root
go run ./examples/recovery

# knobs
go run ./examples/recovery -n 40 -upstream-delay 300ms
```

Typical output (numbers and ephemeral ports vary by machine):

```
== Fake upstream on http://127.0.0.1:..., normal delay 200ms, /slow stalls ==
== SupaCraft API on http://127.0.0.1:..., data in C:\...\supacraft-recovery-... ==

== Single-request semantics ==
  success request        -> HTTP 200, rows for ok1 = 3, body = {"ok":true,...}
  forced-fail request    -> HTTP 500, rows for bad1 = 0 (total stayed 3 -> 3), body = {"code":"partial_effects",...}
  retry attempt 1 (fail) -> HTTP 500, rows = 0
  retry attempt 2 (ok)   -> HTTP 200, rows for retry1 = 3, body = {"ok":true,...}
  stuck HTTP step        -> HTTP 504 after ~1s, body = {"code":"step_timeout",...}

== Concurrent load: 20 parallel requests, half failing ==
  total wall time      : ~400ms
  latency p50/p95/p99  : ~250ms / ~450ms / ~600ms   (max ~600ms)
  outcomes             : 10 succeeded, 10 failed

== Row-count audit (serial-execution equivalence) ==
  expected rows = 10 successful requests x 3 writes = 30
  load-test rows = 30, exactly the serial result; failed requests leaked 0 rows
  latency budget met: p95 <= 800ms and p99 <= 1500ms
```

## Inspect the database directly

The data directory is printed at startup. Count rows while the server
runs (or after a run, by copying the `*.db` file aside):

```bash
# sqlite3 is optional; the Go test suite has no such dependency
sqlite3 "<printed data dir>/recovery_demo.db" "SELECT tag, COUNT(*) FROM orders GROUP BY tag;"
```

Every failed request's tag is absent; every successful request has exactly
three rows.

## Equivalent automated tests

The same guarantees are enforced in the normal test suite:

```bash
# pipeline-level unit tests (rollback, savepoints, timeouts, injection of
# rollback/commit failures, 20-way concurrency)
go test ./internal/pipeline -run TestUnit -v

# end-to-end tests through the real HTTP router and SQLite file, including
# the P95/P99 budget assertion
go test ./internal/handler -run TestRecovery -v
```

## Error classification reference

| Response | `code` | Meaning |
|---|---|---|
| 504 | `step_timeout` | An `http.request` exceeded `timeout_seconds` (default 5 s) or the request's total deadline. Nothing from that response enters the pipeline context, and any prior writes roll back. |
| 499 | `request_canceled` | The client disconnected or the server shut down mid-run; writes were rolled back. |
| 4xx/5xx | `partial_effects` | Database writes were rolled back (`database_rolled_back: true`), but `partial_effects` lists the external calls/emails that already completed and cannot be undone. |
| 500 | `rollback_failed` | A step failed **and** the database rollback also failed — `partial_writes: true` means some writes may be durable. Investigate before retrying. |
| 500 | `commit_failed` | The request's transaction could not be committed; the state of its writes is unknown (`partial_writes: true`). |
| 4xx | — (from a `fail` step) | A deliberate business failure: all writes of the request were rolled back cleanly. |
