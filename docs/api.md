# HTTP API

`mcp-scanner-api` exposes the CLI's scanner over HTTP.

## Read this first

API callers choose what the scanner connects to, reads, and sometimes runs.
The default accepts only remote targets. Enabling local or executable targets
requires authentication.

The server binds to loopback at `127.0.0.1:8080`. Set
`MCP_SCANNER_API_ADDR` to expose it, and add access control in front of any
network-facing listener.

Loopback keeps other machines out, not the user's own browser. `/v1` therefore
refuses what only a web page sends: a request with an `Origin` header (unless
it is in `MCP_SCANNER_API_ALLOWED_ORIGINS`), a `POST` whose `Content-Type` is
not `application/json`, and a `Host` header outside the allowed names, which is
how a DNS-rebound page reaches a loopback listener. The allowed names default
to `localhost`, `127.0.0.1`, `::1` and the listen host. A listener on every
interface (`0.0.0.0`, `::`) checks no `Host` unless
`MCP_SCANNER_API_ALLOWED_HOSTS` names the hosts clients use, and logs a
warning at startup. `/healthz` and `/readyz` are not checked.

## Endpoints

| Method | Path | Purpose |
|---|---|---|
| `POST` | `/v1/scans` | submit a scan, returns `202` with an id |
| `GET` | `/v1/scans/{id}` | poll for the result |
| `POST` | `/v1/scans/{id}/cancel` | cancel a pending or running scan; waits for the terminal record |
| `GET` | `/healthz` | liveness, never authenticated |
| `GET` | `/readyz` | readiness, never authenticated |

Submit:

```sh
curl -X POST localhost:8080/v1/scans \
  -H 'content-type: application/json' \
  -d '{"target":{"kind":"remote","url":"https://mcp.example.com/mcp"}}'
```

```json
{"id": "scan_1f3c...", "status": "PENDING"}
```

Beyond `target`, a submission may carry three optional fields:

| Field | Meaning |
|---|---|
| `analyzers` | Restricts the run to these analyzers. An unknown name is accepted with `202`, then the stored scan becomes `ERROR`. The LLM analyzer is enabled when the server config names `llm` in `analyzers` or sets `llm.provider` or `llm.api_key_env`. Otherwise an explicitly requested `llm` scan is incomplete. |
| `fail_on` | the lowest severity that makes `pass` false, or `"none"` to turn the gate off. Defaults to the server's configured threshold. |
| `blocking_severity` | the lowest severity that makes the scan's own `verdict` `UNSAFE`, independent of `fail_on`. Defaults to `medium`. |

These thresholds do not change the findings. Because the caller controls
`fail_on`, `pass` represents that caller's gate, not server policy.

Requests cannot set `active_probes`; it is a deployment setting.

Poll:

```sh
curl localhost:8080/v1/scans/scan_1f3c...
```

The response is an envelope with `id`, request `status`, `created_at`, and an
optional failure `message`. Once complete, it also has `result`, `pass`, and
`exit_code`. Its `result` field uses the same versioned document the CLI writes
with `--format json`; see [the result schema](result-schema.md).

The submission `status` lifecycle is:

| Status | Meaning |
|---|---|
| `PENDING` | accepted, waiting for a concurrency slot |
| `RUNNING` | the scanner is running |
| `DONE` | the scan ran to completion and a `result` is stored (the result's own `status` may still be `PARTIAL`/`ERROR`/`SKIPPED`, with `verdict` `UNKNOWN`; read `result.status`, not just the envelope status) |
| `CANCELLED` | cancelled by `POST .../cancel` or by server shutdown before completion; the stored `result` keeps every analyzer's partial output, cut-off analyzers are `PARTIAL` with coverage limits, and the policy decision is fail-closed (`pass: false`, `exit_code: 3` by default) |
| `ERROR` | the submission could not be run (invalid options such as an unknown analyzer name); `message` says why |

A cancel or shutdown never leaves a record in `PENDING`/`RUNNING`: the run
goroutine persists a terminal record before its scratch directories,
connections and subprocess trees are released.

Cancel a scan:

```sh
curl -X POST localhost:8080/v1/scans/scan_1f3c.../cancel \
  -H "Authorization: Bearer $TOKEN"
```

The endpoint delivers cancellation to the scan's context and waits up to the
server's cancel-await budget for the run goroutine to persist its terminal
`CANCELLED` record and run its cleanups, then returns the same envelope `GET`
would. If an analyzer ignores cancellation long enough to outlive that budget,
the endpoint returns `202` with `cancel_requested: true`; keep polling `GET`,
which still reaches `CANCELLED` when the analyzer unwinds. Cancelling an
already-terminal scan is a safe no-op that returns its terminal status; an
unknown or evicted id returns `404`.

## Configuration

All of it is environment variables.

| Variable | Default | Meaning |
|---|---|---|
| `MCP_SCANNER_API_ADDR` | `127.0.0.1:8080` | listen address |
| `MCP_SCANNER_API_CONFIG` | none | path to a scanner config file |
| `MCP_SCANNER_API_ALLOWED_KINDS` | `remote` | comma-separated target kinds this server accepts |
| `MCP_SCANNER_API_TOKEN_ENV` | `MCP_SCANNER_API_TOKEN` | name of the variable holding the bearer token |
| `MCP_SCANNER_API_BASE_DIR` | none | directory that filesystem targets must stay inside |
| `MCP_SCANNER_API_ALLOWED_HOSTS` | loopback names and the listen host; none on every interface | comma-separated `Host` names `/v1` serves |
| `MCP_SCANNER_API_ALLOWED_ORIGINS` | none | comma-separated browser origins (`https://dash.example`) allowed to call `/v1` |

An unknown allowed kind stops startup.

`MCP_SCANNER_API_CONFIG` sets deployment-wide `active_probes` and
`allow_tool_calls`. Requests cannot override the connection policy created at
startup.

## Target kinds and what enabling one costs you

| Kind | What a submitter gains | Requirements |
|---|---|---|
| `remote` | the scanner connects to a URL they choose | none |
| `static` | the scanner reads a local file they name | token, and a base directory |
| `source` | the scanner reads a local directory they name | token, and a base directory |
| `package` | the scanner downloads and unpacks a package they name | token |
| `stdio` | **the scanner runs a command they name** | token |

Only `stdio` accepts `command` and `args`. Other kinds drop or reject them so
callers cannot use the runtime analyzer to select a host executable.

The API rejects `config`, which can expand into multiple targets and results.

All non-remote kinds require a bearer token. `static` and `source` paths must
resolve within `MCP_SCANNER_API_BASE_DIR`. Invalid sensitive-kind
configurations stop startup.

A `package` target's submitted `path` is ignored. The scanner uses a temporary
directory and removes it after the scan. For source, static, and package
targets, discovery-prefixed errors are replaced with a generic message.
Separately, the configured base directory is replaced with `<base>` wherever
it appears in analyzer errors, warnings, skip reasons, or limit records. Other
paths, such as a package scratch directory, have no blanket redaction
guarantee.

Enabling `stdio` grants callers command execution as the scanner's user.

## Authentication

When the variable named by `MCP_SCANNER_API_TOKEN_ENV` contains a token, every
route except the two health checks requires:

```
Authorization: Bearer <token>
```

The scanner reads one token at startup, compares it in constant time, and never
logs or returns it.

## What the token grants

The token is not scoped. Any holder can submit scans and read any result whose
id they know. Scan ids contain 96 random bits, but the API does not isolate
callers.

If you need results kept apart, run separate instances. Do not hand the same
token to parties that should not read each other's scans.

## Shutdown

On `SIGINT` or `SIGTERM`, the server marks itself not ready (`/readyz` returns
`503`, new submissions get `503`), cancels the root scan context so every
pending and running scan unwinds, and waits for the scan goroutines to persist
their terminal `CANCELLED` records and finish their cleanups - temporary
package/source directories are removed, MCP connections are closed, and stdio
target process trees (including helpers the target spawned) are reaped via
process groups on Unix and job objects plus a tree kill on Windows. The drain
is bounded by the shutdown grace period; the HTTP listener then shuts down.
Records are in memory, so a process killed outside the graceful path still
loses them, but a normal signal leaves every accepted scan in a recognizable
terminal state with its partial results retained.

## Reaching private addresses

`allow_private_networks` permits loopback, link-local, and private destinations.
Any caller can then probe the deployment's internal network. Enable it only
when every caller is trusted with that access.

## Retention

Results stay in memory until they exceed the fixed retention window, record
limit, or 256 MiB total size limit. The API binary does not expose a setting for
the size limit. The oldest records leave first. Poll promptly and persist
results you need.

If one result exceeds the size cap, the server drops its `snapshot`, adds a
warning, and keeps its findings, coverage, and decision.

Evicted and unknown ids both return `404`.

Nothing is written to disk, so a restart loses every result.

## Limits

Concurrent scans and total in-flight submissions are both bounded, and request
bodies are capped. By default, four scans run while up to 64 accepted scans may
be pending or running. Further submissions receive `429`.

Fixed listener limits are 10 seconds for headers, 30 seconds for request
bodies, and 2 minutes for idle connections and response writes.

Remote targets can still make scans slow and large within those bounds.

## Errors

Errors omit sensitive details. Precise filesystem failures go to server logs,
not callers.

| Status | Meaning |
|---|---|
| `400` | malformed or oversized body, or a target kind or path this server does not accept |
| `401` | missing or wrong bearer token |
| `404` | no scan with that id, or it has been evicted |
| `429` | too many scans in flight |
| `500` | the server could not allocate a scan id/directory or encode a response |
| `503` | the server is shutting down |

HTTP status does not represent the scan verdict. A completed scan with a
critical finding still returns `200`; read the result body.

## Verifying the lifecycle

`scripts/run-acceptance.sh` (or `make acceptance`) builds
`cmd/scan-acceptance`, a harness that drives the real `Scanner.Scan` and the
real HTTP handler with locally generated fake source trees and fake analyzers
(exercising real coverage, cancellation and cleanup paths - not fixed
conclusions). It repeatedly checks fail-closed behavior for required-analyzer
timeout/crash, explicit coverage gaps for truncation and limits, isolation and
stable ordering across 20 concurrent scans of one target, cancel/shutdown
terminalization with partial-result and resource-release assertions, and the
500-file / 10-analyzer / 20-concurrent budget (P95 <= 8s, peak RSS <= 512MiB,
50 consecutive byte-identical results). `QUICK=1` runs a small smoke subset;
`RUNS=3` repeats the whole suite. The Go tests `internal/api/lifecycle_test.go`,
`pkg/scanner/cancellation_test.go` and `internal/mcp/transport/procgroup_windows_test.go`
cover the same contracts in the normal `go test` gate.
