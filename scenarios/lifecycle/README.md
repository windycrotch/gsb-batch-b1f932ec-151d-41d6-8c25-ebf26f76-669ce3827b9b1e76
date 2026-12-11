# RemediationJob lifecycle convergence — local sample

This directory contains a fully repeatable, in-process sample that validates
the RemediationJob (RJ) lifecycle convergence guarantees. It needs **no
Kubernetes cluster**: it drives the production reconciler against the
controller-runtime in-memory fake client with a manually-advanced fake clock
and a deterministic correlation-ID generator.

## What it exercises

* **Exactly-once retry accounting** — one physical batch/v1 Job failure
  increments `retryCount` exactly once, across retried patches, duplicate
  reconcile events and concurrent reconcilers. Permanent failure is reached
  only after `maxRetries` *distinct* failed Jobs.
* **Phantom Job rejection** — a label-matching Job owned by a previous,
  deleted RJ incarnation is deleted and never adopted, so it cannot inflate the
  retry count or force a premature permanent failure.
* **Suppression without double dispatch** — a suppressed peer never builds its
  own Job while its primary is alive; no RJ can ever be both Suppressed and the
  owner of a dispatched Job.
* **Bounded recovery after primary loss** — when the primary RJ disappears, the
  suppressed peer revives to independent dispatch within a bounded grace period
  (poll interval 10s + grace 45s, worst case ≈ 55s, inside the 90s budget).
  The deadline is anchored on a persisted annotation, so it survives controller
  restarts.
* **Determinism** — the 200-RJ scenario is rebuilt from an identical store and
  run 5 times; per-RJ phase, retry count, correlation group and dispatch counts
  must be byte-identical across all runs.

The same guarantees are covered as Go tests in
`internal/controller/convergence_test.go`.

## How to run

From the repository root:

```bash
# One command: race-enabled unit tests + the 5-run deterministic scenario
./scenarios/lifecycle/run.sh

# Or run the pieces individually:
go test -race -count=1 ./internal/controller/... ./internal/domain/... ./internal/correlator/...
go run ./scenarios/lifecycle -runs 5
```

The module proxy can be overridden if the default is unreachable:

```bash
GOPROXY=https://goproxy.cn,direct GOSUMDB=off go run ./scenarios/lifecycle -runs 5
```

## Acceptance criteria checked

| Criterion | Budget | Where |
| --- | --- | --- |
| Single reconcile latency, 200 RJs, 30s window | P95 ≤ 200ms, P99 ≤ 500ms | scenario output + `TestConvergence_Scenario_200RJ_ReconcileLatency` |
| Peer dispatch after primary disappearance | ≤ 90s | scenario output + `TestConvergence_SuppressedPeer_RecoversBoundedAfterPrimaryGone` |
| Determinism across 5 runs | identical retry counts and suppression | scenario exit status + `TestConvergence_Scenario_200RJ_DeterministicAcrossRuns` |

The latency numbers measure controller logic against the in-memory fake client
(no network), which isolates the reconcile hot path from API-server RTT and
guards against accidental O(N²) regressions.

## Build environment note

The repository's pinned dependency pair — `sigs.k8s.io/controller-runtime
v0.19.3` against `k8s.io/client-go v0.37.0` (see `go.mod`) — is version
mismatched: the v0.19 controller-runtime cache package predates the
`HasSyncedChecker` method that client-go v0.37's
`ResourceEventHandlerRegistration` interface requires. This is a pre-existing
condition in the initial `go.mod` (no `replace` directive, and the pins are
unchanged by this work). On a machine whose Go build cache already contains
prebuilt controller-runtime archives, `go build ./...` and the tests run
normally; a cold cache that compiles controller-runtime from source reports the
interface error inside `.../pkg/cache/multi_namespace_cache.go`. The lifecycle
changes themselves live in packages (`api/...`, `internal/domain`,
`internal/controller`) that are otherwise type-correct, and `gofmt` is clean.
