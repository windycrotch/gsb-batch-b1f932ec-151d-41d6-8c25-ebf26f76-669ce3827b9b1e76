# Verifying the login handoff

The "pending login" is the single trusted handoff credential: one login
mints at most one code, one code redeems at most once, and a disabled or
deleted connection's unfinished logins can never mint a code — not even
after the connection is re-enabled. This document is the repeatable local
proof. Everything runs against the real HTTP entry points (`/authorize`,
`/callback/*`, `/token`, `/admin/*`) on a real loopback TCP server backed
by a real SQLite file; no in-memory fakes are involved.

## Run it

```bash
go test ./...                                   # everything except the load proof
KEYWAY_LOADTEST=1 go test ./internal/api/ -run TestLoadMixedCallbackAndToken -v
go test ./internal/api/ -run 'TestConcurrent|TestDisable|TestDelete|TestRestart' -v
go test ./internal/storage/ -run 'TestClaim|TestIssue|TestLifecycle|TestRestart|TestMigrates' -v
go test -race ./internal/...                    # data-race proof (load budgets self-skip)
```

The load proof is opt-in (`KEYWAY_LOADTEST=1`) because wall-clock budgets
are only meaningful on an otherwise quiet machine; run it on its own, not
as part of a parallel `go test ./...` fan-out.

## What each scenario constructs

### One login → at most one code (concurrent duplicate callbacks)

`internal/api/consistency_test.go` — `TestConcurrentDuplicateCallbacks`

One pending login is started, the IdP's signed answer is minted once, and
16 goroutines POST the identical callback to `/callback/saml/{id}` at the
same time — the browser-retry pattern. The pending login is claimed by a
single atomic `DELETE ... RETURNING` (`ClaimAuthRequest`), so exactly one
response is a 302 carrying a code and the other 15 get the identical 400.
The one code then redeems once (200) and never again (400). The same
exactly-once claim is pinned at the storage layer by
`TestClaimAuthRequestExactlyOnce` (32 goroutines, one winner).

### One code → at most one redemption

`TestConcurrentRedeemExactlyOnce` completes one login, then fires 16
concurrent `/token` requests for the same code. Redemption is a single
`DELETE ... RETURNING` (`ConsumeCode`), so exactly one request wins.

### Disable / delete mid-login, and no resurrection on re-enable

`TestDisableAndReenableRetiresPendingLogin`, `TestDeleteRetiresPendingLogin`

A login is started, then the connection is disabled (or deleted) through
the admin API before the callback arrives. The callback fails with 400.
Re-enabling the same connection does **not** revive the old login — the
same callback fails again — while a fresh login through the re-enabled
connection succeeds.

The mechanism: every connection carries an `epoch` (random at creation,
bumped atomically on every disable; delete-and-recreate re-randomizes).
`/authorize` records the epoch on the pending login, and the code insert
is gated in the same SQL statement on `status='active' AND epoch=<login's
epoch>` (`IssueCodeForActiveConnection`). Because SQLite serializes
writers, either the lifecycle change or the code insert commits first —
there is no interleaving that lets an old login mint a code. Disabling or
deleting also purges the connection's pending logins in the same
transaction (`TestLifecyclePurgesPendingLogins`,
`TestIssueCodeRequiresActiveEpoch`).

### Restart recovery

`internal/api/consistency_test.go` — `TestRestartKeepsRules`

One database file, two server lifetimes: the store is closed and a fresh
stack (new process analogue: new store, new service, new keys except the
IdP's) is opened on the same file. Before the "restart" the test stages:
a pending login awaiting its callback, an expired pending login, an
unredeemed code, an already-redeemed code, and an already-expired code.
Afterwards: the pending login still completes and redeems (200), the
unredeemed code redeems exactly once, the redeemed code stays consumed
(400), the expired code and expired login stay dead (400), and after
`DeleteExpired` runs, the expired rows are physically gone — nothing
redeemable remains. `internal/storage/sqlite_claim_test.go` —
`TestRestartKeepsRules` pins the same rules directly at the storage
layer, including that the connection's epoch survives the restart.

Durability note: the database runs WAL with `synchronous=NORMAL`. Every
commit is written to the WAL file before the commit returns, so a process
restart sees all committed records; only an OS crash (not a service
restart) could lose the last commit.

### Load: 200 concurrent mixed requests

`internal/api/load_test.go` — `TestLoadMixedCallbackAndToken`

Per round, 100 logins are started through the real `/authorize` (the
AuthnRequest is decoded from the redirect to mint each IdP answer), then
200 callback requests (100 logins × original + duplicate delivery) are
held in flight at once, followed by 200 token requests (100 codes ×
original + duplicate redemption). Budgets, asserted every round for 3
consecutive rounds:

- P95 ≤ 250 ms, P99 ≤ 500 ms per request (callback or token)
- exactly 100 callback successes and 100 token successes per round
- resident heap growth ≤ 64 MiB across the run (GC-settled
  `runtime.MemStats.HeapInuse` before round 1 vs after round 3)

Observed on a 16-core Windows 11 workstation: P95 ≈ 60–115 ms,
P99 ≈ 65–135 ms, heap growth ≈ 4–6 MiB. The test also skips itself under
`-short` and under `-race` (detector instrumentation inflates wall-clock
several-fold and would measure the tool, not the service).
