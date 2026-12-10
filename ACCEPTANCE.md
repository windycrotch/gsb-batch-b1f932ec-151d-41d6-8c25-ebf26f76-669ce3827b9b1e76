# Resilient Snowflake connection — acceptance guide

This change makes the plugin's long-lived Snowflake connection self-healing
when an OAuth access token expires and ensures canceled/timed-out queries
release their pooled sessions promptly. All verification is **local and
hermetic**: a fake `database/sql` driver (`snowflake/session/fakesnow`) models
token expiry, cancellable slow queries and streaming, and an in-process
`httptest` OAuth endpoint issues/refreshes tokens. No real Snowflake
credentials or external network are used.

## What changed

- `snowflake/session/manager.go` — new concurrency-safe `Manager` wrapping a
  cached `QueryExecutor` (a `*sql.DB` in production):
  - auth-error detection → one coalesced **single-flight recovery**
    (refresh token → rebuild executor with the new token → swap → close the
    old pool) → exactly one retry of the query;
  - concurrent queries that observe the same expiry share one refresh and one
    rebuilt executor; arrivals during the in-flight refresh join it; a late
    caller whose failed executor was already replaced reuses the new one;
  - cancellation/deadline is never classified as an auth failure and never
    triggers a refresh;
  - refresh/establish failures return a wrapped `*RecoveryError` explicitly,
    bound by timeouts, and leave the previous consistent cache state (no
    half-initialized executor);
  - `Close()` tears down the current pool but the manager stays usable — the
    next query re-establishes a session through the factory.
- `snowflake/connect.go` — `connect` now caches a `*session.Manager` (same
  `"snowflake"` cache key; all 18 table hydrates keep calling
  `db.QueryContext(ctx, ...)` unchanged). Cold-start cache misses for one
  connection are also coalesced; the OAuth exchange gained a context-aware,
  timeout-bounded variant while preserving the original exported helper.
- `snowflake/recovery.go` — Snowflake-aware classifier: recognizes
  `*gosnowflake.SnowflakeError` codes `390111` (session gone) and token
  codes `390112–390115`, plus token/session/401 message markers; excludes
  context cancellation.
- `snowflake/session/fakesnow/fakesnow.go` — fake driver + fake OAuth server
  used by the tests.

## Run everything

```bash
# Full suite (recommended; runs all acceptance tests and wiring tests)
go test ./... -count=1

# Acceptance scenarios only, with timing/percentile logs
make acceptance

# Race detector on the concurrency core
make test-race

# Performance benchmarks
make bench

# Vet
make vet
```

On Windows (PowerShell) the `go test ./... -count=1` command works directly;
`make` is available under Git Bash / the bundled toolchain.

## Requirement → test coverage

| Requirement | Test | What it asserts |
| --- | --- | --- |
| Normal query works | `session.TestNormalQuery`; `snowflake.TestConnectWiringTokenRecoveryAndDedup`; `snowflake.TestConnectWiringTableHydrateEndToEnd` | Row scanned with the expected token; counters sane; the real `listSnowflakeDatabases` hydrate (`SHOW DATABASES`, 12-column Scan + `StreamListItem`) streams a `Database` before and after recovery through the SDK cache |
| Token-expiry recovery within 2s with a new token | `session.TestAcceptanceTokenExpiryRecoveryWithinTwoSeconds` | Expired token → automatic retry serves `tok-v2`; end-to-end latency measured and asserted `< 2s` (observed ~5ms); exactly 1 OAuth request; replacement session opened |
| Concurrent refresh dedup (no storm; arrivals during refresh) | `session.TestAcceptanceConcurrentRefreshDedup` | 20 queries released together + 10 more launched while the refresh is gated in flight → all 30 succeed on the new token; exactly **1** OAuth HTTP request and **1** coalesced recovery |
| Canceled query releases session within 1s; 50 interleaved cycles | `session.TestAcceptanceCancellationReuseFiftyCycles` | `MaxOpenConns(1)` pool; 50 cycles alternating query-cancel / stream-cancel / deadline-timeout followed by a normal reuse query; every reuse latency `< 1s` (observed max ~1.6–3.1ms); exactly **1** physical session opened across all 50 cycles; all cycles complete |
| Performance budget: 20 concurrent (5 canceled) P95 ≤ 800ms, P99 ≤ 1500ms | `session.TestPerformanceBudget20ConcurrentWith5Canceled` | Runs under default pool, `MaxOpenConns(4)` and `MaxOpenConns(1)`; computes nearest-rank P50/P95/P99 per query; asserts the budgets and logs numbers (with 3ms fake latency, worst observed on the single-conn pool under a loaded shared machine: P95 ≈ 68ms / P99 ≈ 72ms — well under budget) |
| Refresh failure → explicit error, no hang, no half-state | `session.TestRefreshFailureReturnsExplicitErrorAndConsistentState`, `TestRefreshFailureUnreachableEndpoint`; wiring classifier `snowflake.TestClassifySnowflakeAuthError` | HTTP 500 and connection-refused both return `*RecoveryError` promptly; token cache stays at the old value; after the endpoint recovers the next query refreshes again and succeeds |
| Close then query re-establishes (no reused closed handle) | `session.TestCloseThenQueryReestablishesSession`; `snowflake.TestConnectWiringCloseReestablishes` | `Close` closes the fake session; subsequent query opens a new session (session-open counter increases) and succeeds through the real `connect` factory/DSN path |
| Canceled/pre-canceled contexts do not trigger refresh | `session.TestQueryContextHonorsPreCanceledContext`; perf mix stats assertion | Pre-canceled ctx returns immediately without touching the driver; the 5 canceled perf queries produce zero auth failures/refreshes |
| Manager does not serialize queries | `session.TestManagerDoesNotSerializeNormalQueries` | 16 × 30ms concurrent queries finish in one latency window (~30ms vs ~480ms serial) |
| Race safety | `go test -race ./snowflake/session/...` | Clean under the race detector |
| Benchmark | `session.BenchmarkConcurrentMix`, `session.BenchmarkTokenRefreshDedup` | `go test ./snowflake/session/ -bench=. -run=^$` |

## How the fake service models the failure

- `fakesnow.Backend` holds the set of currently accepted tokens. A connection
  opened with a token that has been removed (`Backend.Expire`) gets
  `*fakesnow.AuthError` ("access token expired or invalid … code 390113") on
  every query — matching the driver error shape the production classifier
  recognizes.
- `fakesnow.OAuthServer` is an `httptest` server implementing the
  `grant_type=refresh_token` form post with basic auth. It can issue a
  sequence of tokens (and registers each with the backend, modeling a
  coordinated token service), return a configurable failure status, or block
  on a gate channel so a test can hold the single refresh in flight.
- The fake driver implements `driver.QueryerContext`; `SLOW` queries wait on
  the caller context, and `STREAM` rows honor cancellation between rows, so
  the tests exercise the real `database/sql` connection release/reuse path
  (including `Rows.Close`).

## Notes on production behavior

- The recovery retry happens at the `QueryContext` boundary used by every
  table hydrate (`SHOW ...` / `DESCRIBE ...` / `ACCOUNT_USAGE` selects).
  Errors that surface while streaming rows (`rows.Next`/`Scan`) are returned
  to the hydrate as before; the next query against the cached manager triggers
  recovery if the session was invalidated.
- For password/key/static-token auth there is no refresh function; recovery
  rebuilds the executor with the existing credential, which replaces a gone
  session/pool. For OAuth refresh-token auth the new access token is embedded
  in a fresh DSN and a new `*sql.DB` is swapped in; the old pool is closed
  after the swap.
- The SDK `ConnectionCache` keeps the manager for its 1-hour TTL; cache
  clearing/config rotation deletes the entry and the next `connect` builds a
  fresh manager (cold-start creation is itself single-flighted per
  connection).
