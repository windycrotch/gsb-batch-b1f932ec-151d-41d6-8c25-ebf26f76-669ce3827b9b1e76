# SDKs in other languages

Install the engine separately; no SDK downloads it. The official Go, Node.js,
and Python SDKs provide language-specific APIs and binary resolution, but all
use the same protocol: one JSON request on stdin and one JSON response on
stdout. The CLI reference is the behavioral specification.

## Status

| Language | Status | Notes |
| --- | --- | --- |
| Node.js / TypeScript | Stable V1; V2 preview | `npm install rizzbase`, see Node.js SDK page |
| Python | Stable V1; V2 preview | Install from `python/`; Python 3.10+; no auto-download |
| Go | Official V1; V2 preview | Process SDK, `go get github.com/pazti/Rizz-Base/sdk/go`; see [Go SDK](../sdk/go/README.md) |

The Python package is under [`python/`](../python/README.md). The Node.js,
Python, and Go SDKs share the same engine protocol and offline fixtures in
[`conformance/`](../conformance/README.md). The V1 `.rizz` container is specified in
[`docs/format-v1.md`](./format-v1.md); V2 paged storage is described in
[`docs/format-v2.md`](./format-v2.md).

## Release versions

The engine release is `1.3.0`; Node.js and Python package metadata is aligned
to `1.3.0` in this source tree, but those packages have not been published.
The Go module does not put a version in `go.mod`; Go versions are assigned by
repository tags using the module subdirectory prefix (for example,
`sdk/go/v1.3.0`). Version alignment does not replace the shared conformance
gate, and it does not mean these source changes have been released.

## Engine and project-format compatibility

The compatibility check is a supported-range contract, not a promise that
every future engine release will retain every behavior:

| SDK | Supported engine versions | Project formats |
| --- | --- | --- |
| Node.js / TypeScript | `>=1.1.0 <2.0.0` | V1 and V2 (`projectFormatVersion: 1–2`) |
| Python | `>=1.1.0 <2.0.0` | V1 and V2 (`projectFormatVersion: 1–2`) |
| Go | `>=1.1.0 <2.0.0` | V1 and V2 (`projectFormatVersion: 1–2`) |

All SDKs reject engines below `1.1.0`, engine major version `2` or later, and
formats outside 1–2. V1 files remain supported. V2 projects are directories;
use `createPaged` / `create_paged` / `CreatePaged` for new projects or the
matching `migrateToPaged` API to copy a V1 Project into a new destination.
Migration verifies the copy and never alters the V1 source. V2 is not a
drop-in format for older engines or SDKs.

The Go, Node.js, and Python SDKs share the same append-only
[Events API](./events.md), including exact kind/source filters and cursor
pagination.

## Go API

The Go client is a process-based SDK under [`sdk/go/`](../sdk/go/README.md).
Create a client with `rizzbase.New(path, passphrase, options...)`; methods use
`context.Context` and return typed `*rizzbase.Error` values. It includes
Project, Lobby, Yap, query/cursor, diagnostics, and JSON backup operations.
The Go integration tests use `RIZZBASE_BINARY` to test against the production
engine.

## Python API

The Python API mirrors Node with Python's standard synchronous conventions:

```python
from rizzbase import Rizzbase

db = Rizzbase("./my-project.rizz", get_passphrase_privately())

# db.create("My project")   # first run only
# db.open()                  # later runs

lobby = db.create_lobby("general")
db.create_yap(lobby["id"], "welcome", {"message": "hello"})
welcome = db.get_yap(lobby["id"], "welcome")
yaps = db.query(lobby["id"]).where("message", "==", "hello").order_by("score", "desc").limit(10).execute()
db.export("./backup.json")
```

Python SDK behavior:

- Constructor takes `(path, passphrase, binary_path=None, timeout_s=30, retry=None)`.
- Binary resolution order: explicit `binary_path` → `RIZZBASE_BINARY` env → `PATH` → error with install instructions. No silent download.
- Check `rizzbase --version` before the first request and reject unsupported engine or project-format versions with a typed compatibility error.
- Shared offline behavior fixtures live in [`conformance/`](../conformance/README.md); add a runner for each SDK so implementations use the same expected results.
- Errors raise `RizzbaseError` with stable `code` strings matching the CLI `errorCode` set.
- Only safe read operations retry engine timeouts; write operations wait for a lock within a bounded budget and are never replayed.
- Read/write coordination and its limits are specified in [`concurrency.md`](./concurrency.md).
- Queries validate locally (`field` dot-paths, six operators, non-negative integer limit) before spawning the engine.
- `create_yaps` batches 1–1000 Yap creations atomically in one engine request.
- `applyBatch` / `apply_batch` / `ApplyBatch` apply 1–100 ordered Lobby and Yap create/update/delete mutations in one engine request and storage commit (subject to the 64 KiB request limit). Lobby creation uses a supplied ID; updates change only the name. Other Project/Events/sync-management operations are not included.
- Cursor pagination is available with `query_yap_page` / `execute_page`; existing list query methods remain array-returning.

## Build your own SDK in 20 minutes

1. Resolve the `rizzbase` executable (explicit path → env → `PATH`).
2. Serialize `{ operation, path, passphrase, ... }` to stdin (cap 64 KiB).
3. Spawn with no shell, no passphrase in argv/env, with a timeout.
4. Parse stdout JSON: `ok:true` → return payload key (`project/lobby/lobbies/yap/yaps/data`); `ok:false` → raise typed error from `errorCode`.
5. Validate JSON values client-side (plain data, finite numbers) so engine errors stay rare.

Any language that can spawn a process and speak JSON can be a first-class SDK.
