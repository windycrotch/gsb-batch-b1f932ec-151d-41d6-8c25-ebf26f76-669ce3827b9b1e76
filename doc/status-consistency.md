# Status consistency and advertisement correctness

This document describes the guarantees the console (`/status.json`,
`/status.json.gz`), the Prometheus endpoint (`/metrics`) and the BGP
advertisements make under configuration reloads, health-state churn and
process shutdown — and how the acceptance scenarios reproduce them.

## The single-source-of-truth model

Every mutation of service/VIP state happens on one goroutine (the
`Manager` reconcile loop). After each mutation it publishes an
immutable `*View` snapshot via an atomic pointer:

```
health flips ─┐
statistics   ─┼─▶ reconcile ─▶ buildVipStates ─▶ View{...} ─▶ /status.json
reloads      ─┤                    │                        ─▶ /status.json.gz
learn timer  ─┤                    └─▶ RIB ─▶ BGP            ─▶ /metrics
shutdown     ─┘
```

Readers never take a mutex and never merge two snapshots:
`/status.json` and `/metrics` each load the pointer exactly once, so two
requests served concurrently cannot observe a half-updated world, and a
single response is always internally consistent.

Every snapshot carries a `generation` number (also returned as the
`X-VC5-Generation` response header, and exported as
`vc5_generation` in the metrics output) so that a client can tell
whether two responses describe the same instant.

## VIP state: `available` vs `up`

The two notions are deliberately separate and are never conflated:

| Field | Meaning |
|---|---|
| `available` | the availability condition — `available >= required` — holds for *every* service sharing the VIP |
| `up` | the VIP is actually in the BGP RIB (advertised) |

Rules, implemented in `buildVipStates` (`view.go`):

* A VIP becomes `up` only when it is `available`, the learn timer has
  expired, **and** it has been continuously available for the maturity
  period (`-M/--maturity`, default 1s). The data-plane manifest is always
  applied *before* a VIP may be reported up.
* A VIP is withdrawn **immediately** when it stops being available.
  There is no "down maturity"; a VIP can never be reported up once its
  withdrawal has been decided.
* A VIP that is not advertised is *still rendered* in the console (as
  `available:false, up:false`), so "all backends dead" is visible as a
  state rather than as data disappearing from the page.

## Reload semantics

`Manager.Configure(cfg)` validates, applies, and only then acknowledges:

1. The candidate configuration is handed to the director
   (`cue.Director.Configure` validates fully before committing). A
   malformed configuration is rejected and the previous configuration
   stays in force.
2. The corresponding manifest is pushed to the data plane. If the
   balancer rejects it, the control plane is rolled back to the
   previous known-good configuration and the view is recomputed, so the
   console cannot describe a data plane which does not exist.
3. Only after both succeed is the new configuration adopted and the
   view republished. `Configure` does not return until the view reflects
   the new state, so a caller that waits for it sees a stable picture.

Manifests are fingerprinted; a reload (or a health flip) that does not
change the effective data-plane configuration is not re-applied.

## Shutdown semantics

On `SIGTERM`/`SIGQUIT` the process cancels the manager context. The
reconcile loop gives shutdown priority over any pending reload, publishes
a final view in which **every VIP is down and the RIB is empty**, and
*then* withdraws the BGP routes and closes the pool. `Manager.Done()`
closes only after that final view is published, so a reader that waits
for shutdown and then fetches `/status.json` can never see a withdrawn
VIP still marked up.

## Acceptance scenarios

The `acceptance` program (`go run ./acceptance`) drives the real
`vc5.Manager` with a scriptable health director and a recording
advertiser, and verifies every metric required by the acceptance
criteria:

| Scenario | Flag / test |
|---|---|
| 200 services × 8 backends, 50 health flips/s, reload every 2s | default `go run ./acceptance` |
| Reload failure alternated with good reloads | `-failreload` |
| All backends dead → convergence | `TestAllBackendsDeadConverges` |
| Reload failure (bad config) | `TestReloadFailureKeepsPreviousConfig` |
| Reload failure (data plane rejects) | `TestReloadDataPlaneFailureRollsBack` |
| Exit racing a reload | `TestReloadRacingExit` |
| Flapping across the availability threshold | `TestFlappingNeverAdvertisesUnavailableVip`, `TestFlapAndReloadNoUnavailableAdvertisement` |
| Learned advertisement delay | `TestMaturityDelaysAdvertisement` |
| Identical reload must not flap advertisements | `TestRebuildDoesNotRegressAdvertisement` |

Run the unit/invariant tests with:

```
go test ./...
```

Run the stress harness (JSON results on stdout or `-out FILE`, exit status
1 if any threshold is exceeded):

```
go run ./acceptance -services 200 -reals 8 -flips 50 \
    -reload 2s -duration 30s -out results.json
```

Thresholds enforced by the harness: P95 ≤ 200ms and P99 ≤ 500ms for both
endpoints, single-reload convergence ≤ 1s, heap growth ≤ 20% versus a
same-size *steady-state* baseline (readers active, no churn/reloads — see
the comment in `acceptance/main.go` for why a small warm-up heap is not a
meaningful denominator), zero cross-endpoint generation mismatches, and a
clean final view after shutdown.

Sample configurations live in `acceptance/configs/`:

* `scenario.json` — the normal topology (including a VIP shared by two
  services, which is only advertised when both are healthy);
* `scenario-reload.json` — the configuration applied by the reload
  loop (one service removed, a new VIP added);
* `invalid.json` — a configuration deliberately rejected by validation,
  used by `-failreload` to prove the previous known-good configuration
  remains in force.

The harness generates its own large configuration; the files above are
also valid inputs for the real binary
(`vc5 -w :8080 <address> acceptance/configs/scenario.json <nic>`).
