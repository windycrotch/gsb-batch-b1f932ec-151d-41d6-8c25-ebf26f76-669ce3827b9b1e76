# Cross-SDK conformance

The V1 `.rizz` container and decrypted Project document are specified in
[`docs/format-v1.md`](../docs/format-v1.md); the V2 directory format is
specified in [`docs/format-v2.md`](../docs/format-v2.md). The deterministic
V1 envelope vector verifies the word encoding, header, PBKDF2 parameters,
AES-GCM additional data, and decryption result. The V2 page vector verifies
the page AAD and AES-GCM ciphertext/tag. Both vectors use test-only key
material and MUST NOT be reused in a real Project.

Fixtures in `fixtures/` are language-neutral JSON scenario files. Each fixture
contains ordered engine operations, optional setup files, captured values, and
expected response fields or error codes. Paths and generated IDs are isolated
per run; runners compare only stable values, not timestamps, generated IDs, or
absolute paths.

## Implementing an adapter

The fixtures are an SDK behavior contract, independent of adapter language.
An adapter MUST run every fixture step through the SDK under test and emit a
JSON array of fixture results:

```json
[
  {
    "fixture": "project-lifecycle",
    "steps": 1,
    "results": [
      { "step": "create", "result": { "ok": true, "project": {} } }
    ]
  }
]
```

Each step result is `{ "ok": true, ...result }` or
`{ "ok": false, "errorCode": "CODE" }`. Adapters MUST emit the same result
shape and MUST NOT include logs or diagnostics on stdout. The existing runners
normalize generated IDs, timestamps, cursors, and temporary paths; adapters
must apply equivalent normalization before comparison.

A fixture has a `name` and ordered `steps`. Each step has a unique `id`, an
`operation`, and optional `args`, `expect`, and `capture`:

- `expect.fields` asserts a dotted path in the operation result; array indexes
  and `length` are supported. `expect.errorCode` asserts the SDK error code.
- `capture` maps a reference name to a result path. Later arguments can use
  `"${name}"`; predefined paths such as `"$project"` are also available.
- A `{"$repeat":{"value":"x","count":N}}` argument expands to a repeated
  string, allowing deterministic boundary tests without large fixtures.
- `setupFiles` and `setupDirectories` create isolated inputs. File values may
  be text, JSON values, or `{"brainrotBytes":N}` for encoded-file size tests.
  `skipIfRoot` marks tests that require a non-root user.

The current operation vocabulary is `create`, `create.paged`, `open`, `doctor`,
`project.import`, `project.migrate`,
`project.export`, `sdk.export`, `lobby.create`, `lobby.list`, `lobby.delete`,
`project.batch`,
`yap.create`, `yap.bulkCreate`, `yap.get`, `yap.list`, `yap.query`,
`yap.queryPage`, `yap.update`, `yap.delete`, `event.append`, `event.list`,
`event.query`, `sync.initialize`, and `sync.inspect`. Add coverage by extending
the shared fixtures and updating every official adapter; do not make
language-specific expected results.

`compare.py` compares two or more normalized adapter outputs, so a future SDK
can participate without changing the comparison tool:

```sh
python3 conformance/compare.py node.json python.json go.json future-sdk.json
```

The SDK fixture runners test public SDK behavior using the supplied engine,
including V1-to-V2 migration, V2 project creation, and V2 query behavior. They
do not independently implement the engine or replace the byte-level format
vectors above.

## Run locally

Build a compatible engine and the language SDKs, then run their adapters
against the same fixtures. Each adapter runs the production SDK; compare their
normalized results after all three runs:

```sh
cd engine
go build -ldflags="-X main.version=1.1.0" -o /tmp/rizzbase ./cmd/rizzbase
go build -ldflags="-X main.version=2.0.0" -o /tmp/rizzbase-incompatible ./cmd/rizzbase
go build -o /tmp/rizzbase-protocol-error ./cmd/conformance-test-engine
go build -ldflags="-X main.mode=nonzero" -o /tmp/rizzbase-nonzero ./cmd/conformance-test-engine
export RIZZBASE_BINARY=/tmp/rizzbase
export RIZZBASE_INCOMPATIBLE_BINARY=/tmp/rizzbase-incompatible
export RIZZBASE_PROTOCOL_ERROR_BINARY=/tmp/rizzbase-protocol-error
export RIZZBASE_NONZERO_BINARY=/tmp/rizzbase-nonzero
cd ../sdk
npm install
npm run build
cd ../python
python3 -m pip install .
cd ../sdk/go
go test -race ./...
go run ./cmd/conformance > /tmp/go-conformance.json
cd ../..
node conformance/node-runner.cjs > /tmp/node-conformance.json
python3 conformance/python-runner.py > /tmp/python-conformance.json
python3 conformance/compare.py /tmp/node-conformance.json /tmp/python-conformance.json /tmp/go-conformance.json
```

The Node, Python, and Go runners normalize timestamps, generated IDs, encoded
sizes (which vary with randomized encrypted metadata), and machine-specific
paths before producing per-step results. The Go runner lives
in [`sdk/go/cmd/conformance/`](../sdk/go/cmd/conformance/) and accepts optional
fixture paths; without arguments it runs every JSON fixture.

CI runs all three runners and compares their normalized JSON results. Add
scenario coverage by extending fixtures rather than duplicating expectations
in language-specific tests. Keep fixture inputs offline and avoid assertions
on timestamps, generated IDs, and machine-specific file paths.

## Recorded V2 conformance snapshot

Local validation on 2026-11-29 ran the current shared fixtures against the
Node.js and Python 1.3.0 SDK source and the Go SDK at the current source
checkout (the Go module does not declare an independent package version). Each
adapter ran all 11 fixtures and 112 steps; all three normalized outputs
matched.

| SDK | Version tested | Fixtures | Steps | Result |
| --- | --- | ---: | ---: | --- |
| Node.js | 1.3.0 source | 11 | 112 | Pass |
| Python | 1.3.0 source | 11 | 112 | Pass |
| Go | source checkout, unversioned | 11 | 112 | Pass |

This is a repository-recorded test result, not a tagged SDK release or an
external certification. It covers shared SDK behavior, including V2 creation
and V1-to-V2 migration; the engine's metadata-only test covers the 4 GiB
manifest page-count boundary. It does not allocate or operate on a 4 GiB
Project. See [`project-size-scaling.md`](../docs/project-size-scaling.md) for
the remaining size, resource, and crash-durability gates.

The atomic-batch fixture covers ordered cross-Lobby/Yap mutations, rollback on
a late validation/operation failure, and sync-journal consistency across SDKs.
The query fixture covers atomic `yap.bulkCreate` and `yap.query` cursor
continuation, ensuring all SDKs share the batch and page response shapes. The
Events fixture covers append order, exact kind/source filters, cursor
continuation, and rejection of cursors used with different filters.
The sync-journal fixture initializes owner membership, journals normal Lobby
and Yap writes, and compares the resulting membership, operation, and conflict
counts across all three SDKs. Sync exchange remains application-provided; the
fixture does not imply a network transport.
