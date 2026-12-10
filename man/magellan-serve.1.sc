magellan-serve(1) "magellan" "OpenCHAMI"

# NAME

magellan serve - Run magellan as a long-lived BMC service (REST API)

# SYNOPSIS

*magellan serve* [OPTIONS]

# DESCRIPTION

The magellan serve command runs magellan as a persistent daemon exposing a REST
API for BMC inventory and power operations. The server runs until it receives
SIGINT or SIGTERM, then drains in-flight requests. The API is backed by the same
shared core as the CLI, so behavior is consistent across front-ends.

# OPTIONS

*--host* _host_
	Host/IP to bind (default: all interfaces)

*--port* _port_
	Port to listen on (default: 8500)

*--tls-cert* _file_
	Path to TLS certificate (enables HTTPS when set with --tls-key)

*--tls-key* _file_
	Path to TLS private key

*--auth-token* _token_
	Require this bearer token on /v1 routes (auth disabled when empty)

*--secrets-file* _file_
	Path to the node secrets file (used to resolve BMC credentials)

*-i, --insecure* _scope_
	Skip TLS certificate verification for the given scope: *none* (verify
	everywhere, the default), *bmc* (BMC connections), *secrets* (the secret
	manager connection), or *both*. The bare form *-i*/*--insecure* (and the
	*true* alias) means *bmc*; *false* means *none*.

*--vendor* _name_
	Force a vendor plugin instead of auto-detecting the BMC vendor for every
	request served by the daemon. Accepted values are *generic*, *hpe*, *dell*,
	*supermicro*, *cray*, and *lenovo* (case-insensitive). Use *generic* to
	bypass vendor plugins entirely. When this flag is not set, the vendor plugin
	is auto-detected per BMC. An unrecognized value is an error and causes the
	daemon to exit at startup.

*--job-journal* _file_
	Path to the append-only JSONL journal of power-job state transitions used
	for restart recovery (default: <user config dir>/magellan/power-jobs.jsonl).
	Jobs left non-terminal by a hard crash are reconciled to the
	*unconfirmed*/*restart_recovered* state on the next start and are never
	reported as success. Pass *off* (or *none*/*disabled*) to keep the job
	registry purely in memory.

*--job-drain-timeout* _duration_
	How long shutdown waits for queued/running power jobs to finish naturally
	before cancelling in-flight BMC work and terminalizing unfinished jobs as
	*unconfirmed*/*shutdown* (default: 10s; the whole process exits within the
	15s shutdown budget).

*--job-max-completed* _n_
	Maximum number of completed power-job records retained in resident memory;
	the oldest completed records are evicted by completion time (default: 1000).
	Queries for evicted ids return 410 Gone with code *job_expired*.

# ENVIRONMENT VARIABLES

- *SERVER_HOST* / *HOST*: Host/IP to bind
- *SERVER_PORT* / *PORT*: Port to listen on
- *SERVER_TLS_CERT* / *TLS_CERT*: TLS certificate path
- *SERVER_TLS_KEY* / *TLS_KEY*: TLS private key path
- *SERVER_AUTH_TOKEN* / *AUTH_TOKEN*: Bearer token required for /v1 routes
- *SERVER_VENDOR*: Vendor plugin to force for all requests
- *SECRETS_FILE*: Path to node secrets file
- *INSECURE*: TLS verification scope (none, bmc, secrets, both; *true*/*false* accepted)
- *SERVER_JOB_JOURNAL*: Power-job journal path (*off* disables)
- *SERVER_JOB_DRAIN_TIMEOUT*: Shutdown drain window (e.g. *3s*)
- *SERVER_JOB_MAX_COMPLETED*: In-memory completed-job retention cap (default 1000)

# AUTHENTICATION

When *--auth-token* is set, all requests to /v1/\* must include an
Authorization: Bearer <token> header. Liveness/readiness endpoints (/healthz,
/readyz) are unauthenticated. For simple testing, generate a token with
tokensmith (https://github.com/OpenCHAMI/tokensmith):

```
token=$(tokensmith --duration 1h)
curl -H "Authorization: Bearer $token" http://localhost:8500/v1/... or https:// if TLS enabled
```

# API ENDPOINTS

## GET /healthz

Liveness probe. Returns 200 OK when the server is running.

Example:

```
curl -s http://localhost:8500/healthz
```

Response:

```
{"status":"ok"}
```

## GET /readyz

Readiness probe. Returns 200 OK when the server is ready.

Example:

```
curl -s http://localhost:8500/readyz
```

Response:

```
{"status":"ready"}
```

## POST /v1/inventory

Crawl one or more BMCs for Redfish inventory. The response is the same
collect-format JSON array emitted by *magellan collect*, so it can be piped
directly into *magellan send*.

Request headers:
- *Content-Type*: application/json
- *Authorization*: Bearer <token> (required if auth enabled)

Body (any of the following):

Single BMC:

```
{
	"bmc": "https://127.0.0.1:5000"
}
```

Multiple BMCs:

```
{
	"bmcs": ["https://172.16.0.10", "https://172.16.0.11"]
}
```

Bare JSON array of BMC URLs:

```
["https://172.16.0.10", "https://172.16.0.11"]
```

Body fields:

- *bmc* (string, optional): a single BMC base URL
- *bmcs* (array of strings, optional): multiple BMC base URLs

At least one BMC is required (via *bmc*, *bmcs*, or a bare array); otherwise a 400 is returned.

Example:

```
curl -s -X POST http://localhost:8500/v1/inventory \\
	-H "Authorization: Bearer $token" \\
	-H "Content-Type: application/json" \\
	-d '{"bmcs":["https://172.16.0.10","https://172.16.0.11"]}'
```

Response headers: *Content-Type*: application/json

Response (200): a JSON array of collect-format objects, ready for *magellan send*:

```
[
	{
		"ID": "x1000c0s0b0",
		"FQDN": "172.16.0.10",
		"User": "admin",
		"Systems": [...],
		"Managers": [...],
		"SchemaVersion": 1
	}
]
```

Pipe straight into *magellan send*:

```
curl -s -X POST http://localhost:8500/v1/inventory \\
	-H "Authorization: Bearer $token" \\
	-H "Content-Type: application/json" \\
	-d '{"bmc":"https://172.16.0.10"}' | magellan send -d @- https://smd.example.com
```

Errors: 400 (missing/invalid body or no BMCs), 401 (bad token), 502 (BMC failure).

## GET /v1/power

Get current power state of a ComputerSystem.

Query parameters:

- *bmc* (required): BMC base URL
- *system* (required): ComputerSystem Redfish ID

Headers:

- *Authorization*: Bearer <token> (required if auth enabled)

Example:

```
curl -s "http://localhost:8500/v1/power?bmc=https://127.0.0.1:5000&system=Node0" \\
	-H "Authorization: Bearer $token"
```

Example with curl flags:

```
curl -s -G http://localhost:8500/v1/power \\
	-H "Authorization: Bearer $token" \\
	--data-urlencode "bmc=https://127.0.0.1:5000" \\
	--data-urlencode "system=Node0"
```

Response (200):

```
{
	"bmc": "https://127.0.0.1:5000",
	"system": "Node0",
	"powerState": "On"
}
```

## GET /v1/power/reset-types

Get supported reset types for a ComputerSystem.

Query parameters:

- *bmc* (required): BMC base URL
- *system* (required): ComputerSystem Redfish ID

Headers:

- *Authorization*: Bearer <token> (required if auth enabled)

Example:

```
curl -s "http://localhost:8500/v1/power/reset-types?bmc=https://127.0.0.1:5000&system=Node0" \\
	-H "Authorization: Bearer $token"
```

Example with curl flags:

```
curl -s -G http://localhost:8500/v1/power/reset-types \\
	-H "Authorization: Bearer $token" \\
	--data-urlencode "bmc=https://127.0.0.1:5000" \\
	--data-urlencode "system=Node0"
```

Response (200):

```
{
	"bmc": "https://127.0.0.1:5000",
	"system": "Node0",
	"resetTypes": ["On", "ForceOff", "GracefulShutdown", "ForceRestart", "Nmi"]
}
```

## POST /v1/power

Issue a power operation or raw reset, optionally confirming the resulting state.

This endpoint is backed by the same serial, trackable job manager as
*POST /v1/power/jobs*: for a given *(bmc, system)* target at most one job is
dispatched to the BMC at a time, later submissions queue in FIFO order, and
every response carries a stable *jobId* (and *id*) that can be queried under
*GET /v1/power/jobs/{id}*. The endpoint keeps its historical synchronous
response contract: it waits for the job's outcome and returns the legacy
payload/status codes below. For a fully asynchronous workflow use
*POST /v1/power/jobs*.

Headers:

- *Content-Type*: application/json
- *Authorization*: Bearer <token> (required if auth enabled)
- *Idempotency-Key* (optional): deduplicates retries scoped to *(bmc, system)*;
  the same key returns the same job and never dispatches a second BMC action

Body (vendor-neutral operation, optional wait):

```
{
	"bmc": "https://127.0.0.1:5000",
	"system": "Node0",
	"operation": "off",
	"wait": true,
	"timeoutSeconds": 120,
	"idempotencyKey": "optional-client-generated-key"
}
```

Body (raw reset type):

```
{
	"bmc": "https://127.0.0.1:5000",
	"system": "Node0",
	"resetType": "ForceRestart"
}
```

Fields:

- *bmc* (required): BMC base URL
- *system* (required): ComputerSystem Redfish ID
- *operation* or *resetType* (exactly one required): vendor-neutral operation name or raw Redfish ResetType
- *wait* (optional): if true with operation, confirms transition to expected state inside the job
- *timeoutSeconds* (optional): timeout for wait confirmation
- *idempotencyKey* (optional): same value may also be sent as *idempotency_key* or the *Idempotency-Key* header

Vendor-neutral operations: on, off, soft-off, force-off, soft-restart, hard-restart, init.

Responses:

- 202 Accepted: operation issued (may not be confirmed); body includes *jobId*
- 200 OK: operation issued and confirmed (wait=true with status *confirmed*)
- 400 Bad Request: invalid/missing fields, unknown operation, or *wait* with *resetType*
- 401 Unauthorized: missing/invalid bearer token (if auth enabled)
- 422 Unprocessable Entity: operation not supported by the target (the job is terminal *failed* with code *unsupported_operation* and is never retried)
- 502 Bad Gateway: definitive BMC operation failure

Response headers: *Content-Type*: application/json

Response bodies:

```
{"issued": true, "operation": "off", "jobId": "job_...", "id": "job_...", "job_id": "job_...", "status": "succeeded"}
{"issued": true, "resetType": "ForceRestart", "jobId": "job_..."}
{"operation": "off", "status": "confirmed", "finalState": "Off", "escalated": false, "escalatedTo": "", "jobId": "job_..."}
```

The second/third forms preserve the historical payloads; the wait form returns
the transition status (*confirmed*, *timed-out*, or *unconfirmable*). When
confirmation times out, the backing job is terminal *unconfirmed* with reason
*confirmation_timeout*.

Example (graceful off with confirmation):

```
curl -s -X POST http://localhost:8500/v1/power \
	-H "Authorization: Bearer $token" \
	-H "Content-Type: application/json" \
	-d '{"bmc":"https://127.0.0.1:5000","system":"Node0","operation":"off","wait":true}'
```

## POWER JOBS

Power operations are modeled as jobs so that concurrent requests for the same
machine cannot race the BMC. The manager serializes jobs per target
(*bmc* + *system*): one worker drains a FIFO queue for each target, while
different targets execute in parallel.

Job lifecycle statuses:

- *queued*: accepted, waiting for the preceding job(s) on the same target
- *running*: the BMC interaction is in progress
- *succeeded*: terminal; the action was accepted and (when *wait* was set) confirmed
- *failed*: terminal definitive failure (validation, unsupported operation, rejected BMC call); the manager never retries a job
- *unconfirmed*: terminal when the action was issued (or may have been) but the outcome is unknown: confirmation timeout, ambiguous transport timeout, shutdown cancellation (*reason* *shutdown*), or restart recovery (*reason* *restart_recovered*)

Each job has a stable identifier (*job_* + random hex) returned as *id* and
*jobId*. Completed records are retained in memory up to
*--job-max-completed* (default 1000); the oldest completed records are evicted
by completion time. Evicted identifiers answer 410 Gone with
*code* *job_expired* and *expired* *true*; identifiers that never existed
answer 404 with *code* *job_not_found*.

### POST /v1/power/jobs (and POST /v1/jobs)

Create a job asynchronously. The request body is the same as *POST /v1/power*
(including *idempotencyKey*). Returns 202 with the job snapshot for a new
job, or 200 with the same job when the idempotency key replays an existing
(*bmc*, *system*, key) submission. A repeated idempotent submission never
causes a second BMC dispatch.

```
curl -s -X POST http://localhost:8500/v1/power/jobs \
	-H "Authorization: Bearer $token" \
	-H "Content-Type: application/json" \
	-H "Idempotency-Key: off-node0-20261211-01" \
	-d '{"bmc":"https://172.16.0.10","system":"Node0","operation":"off"}'
```

Response (202):

```
{
	"id": "job_9f3c...",
	"jobId": "job_9f3c...",
	"idempotencyKey": "off-node0-20261211-01",
	"bmc": "https://172.16.0.10",
	"system": "Node0",
	"kind": "operation",
	"operation": "off",
	"status": "queued",
	"state": "queued",
	"attempts": 1,
	"createdAt": "2026-12-11T02:00:00Z"
}
```

### GET /v1/power/jobs/{id} (and GET /v1/jobs/{id})

Query a job by stable identifier. Returns 200 with the full job snapshot
(including *reason*, *errorCode*, *error*, and *result* with transition
details) once known.

```
curl -s http://localhost:8500/v1/power/jobs/job_9f3c... \
	-H "Authorization: Bearer $token"
```

Terminal example (unconfirmed after a confirmation timeout):

```
{
	"id": "job_9f3c...",
	"status": "unconfirmed",
	"state": "unconfirmed",
	"reason": "confirmation_timeout",
	"errorCode": "timeout_unconfirmed",
	"error": "power operation was issued but did not reach its target state before the confirmation deadline",
	"result": {"dispatched": true, "transitionStatus": "timed-out", "finalState": "On"},
	"completedAt": "2026-12-11T02:05:00Z"
}
```

Status codes: 200 found; 404 unknown id (*job_not_found*); 410 evicted record
(*job_expired*); 401 unauthenticated.

### GET /v1/power/jobs

List resident jobs newest-first (optional *?limit=N*, default 100) together
with manager *stats* (counts by status, retention cap, evicted ids).

# SHUTDOWN AND RESTART RECOVERY

On SIGINT/SIGTERM the daemon stops accepting new jobs (new submissions receive
503 *shutting_down*) and drains within the 15s graceful-shutdown budget. Jobs
still queued for a target are terminalized immediately as
*unconfirmed*/*shutdown*; in-flight jobs are allowed the
*--job-drain-timeout* window to finish, after which their execution contexts
are cancelled and any non-terminal record is force-terminalized as
*unconfirmed*/*shutdown*. The process therefore never exits with a dangling
"issued but unconfirmed" record.

When the JSONL journal is enabled (default), every transition is appended. On
startup the manager replays the latest snapshot per job; records left
non-terminal by a hard crash are reconciled to *unconfirmed*/*restart_recovered*
and are never re-executed or reported as success.

# ERROR RESPONSES

Errors return JSON:

```
{"error": "message"}
```

Common cases: missing query params (400), invalid job body/unknown operation (400), missing/invalid token (401), unknown job id (404), evicted job id (410), unsupported operation (422), shutting down (503), BMC connectivity/Redfish errors (502).

# TLS VERIFICATION

The daemon connects to BMCs using the URLs provided in requests. By default, TLS
certificate verification is performed. To skip verification (e.g. self-signed
certificates), start the daemon with *--insecure* (global) or pass
*insecure=true* as a query parameter or set the *X-Magellan-Insecure* header to
a truthy value (*true*, *1*, *t*, *yes*, *y*, *on*) on a per-request basis.

```
magellan serve --insecure --port 8500
curl -X POST "http://localhost:8500/v1/inventory?insecure=true" \\
	-H "Content-Type: application/json" \\
	-d '{"bmc":"https://127.0.0.1:5000"}'
```

# VENDOR SELECTION

magellan supports vendor-specific BMC behavior through a plugin system. By
default the daemon auto-detects each BMC's vendor and applies the matching
plugin. Pass *--vendor* (or set *SERVER_VENDOR*) to force a specific plugin for
every request instead:

- *generic*: bypass all vendor plugins and use only the built-in Redfish behavior
- *hpe*, *dell*, *supermicro*, *cray*, *lenovo*: force that vendor's plugin

An unrecognized value is a hard error: the daemon exits at startup rather than
silently falling back to the generic plugin.

```
magellan serve --vendor hpe --port 8500
SERVER_VENDOR=hpe magellan serve
```

# EXAMPLES

Start with HTTPS and token:

```
magellan serve --port 8500 --tls-cert cert.pem --tls-key key.pem --auth-token "$TOKEN"
```

Start on localhost, insecure (dev only):

```
magellan serve --host 127.0.0.1 --port 8080 --insecure
```

Start with the default port (8500) and a secrets file:

```
magellan serve --secrets-file secrets.json
```

Configure with environment variables:

```
SERVER_PORT=9000 SERVER_AUTH_TOKEN="$TOKEN" magellan serve
```

# SEE ALSO

*magellan*(1), *magellan-collect*(1), *magellan-power*(1), *magellan-settings*(1),
*magellan-send*(1)

