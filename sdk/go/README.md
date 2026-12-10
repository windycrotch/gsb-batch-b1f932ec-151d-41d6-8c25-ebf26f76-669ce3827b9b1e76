# Go SDK

The Go SDK is a process client for the separately installed Rizzbase engine.
It uses the same JSON-over-stdin/stdout protocol as the Node.js and Python
SDKs. It never downloads the engine.

## Install

```sh
go get github.com/pazti/Rizz-Base/sdk/go
```

The module version is supplied by repository tags rather than a version field
in `go.mod`; for example, the Go 1.3.0 module tag is
`sdk/go/v1.3.0`.

Install the engine separately and put `rizzbase` on `PATH`, set
`RIZZBASE_BINARY`, or provide an explicit trusted executable path.

## Quick start

```go
package main

import (
	"context"
	"errors"
	"log"

	rizzbase "github.com/pazti/Rizz-Base/sdk/go"
)

func main() {
	ctx := context.Background()
	db, err := rizzbase.New("./journal.rizz", readPassphrasePrivately(),
		rizzbase.WithBinaryPath("/path/to/rizzbase"),
	)
	if err != nil {
		log.Fatal(err)
	}

	if _, err := db.Open(ctx); err != nil {
		var sdkErr *rizzbase.Error
		if !errors.As(err, &sdkErr) || sdkErr.Code != rizzbase.CodeFileNotFound {
			log.Fatal(err)
		}
		if _, err := db.Create(ctx, "Personal journal"); err != nil {
			log.Fatal(err)
		}
	}

	lobby, err := db.CreateLobby(ctx, "notes")
	if err != nil {
		log.Fatal(err)
	}
	if _, err := db.CreateYap(ctx, lobby.ID, "hello", map[string]any{
		"title": "Hello, local storage",
		"score": 10,
	}); err != nil {
		log.Fatal(err)
	}

	page, err := db.Query(lobby.ID).
		Where("score", rizzbase.GreaterEqual, 5).
		OrderBy("score", rizzbase.Descending).
		Limit(20).
		ExecPage(ctx)
	if err != nil {
		log.Fatal(err)
	}
	log.Println(len(page.Yaps))

	if err := db.Export(ctx, "./backup.json"); err != nil {
		log.Fatal(err)
	}
}
```

`readPassphrasePrivately` is application code; use a private prompt or secret
manager. Never hardcode, log, or pass the passphrase in process arguments.

## API

Create a client with `New(path, passphrase, options...)`; project paths must
end in `.rizz`. All engine operations take a `context.Context`.

- Project: `Create`, `CreatePaged`, `MigrateToPaged`, `Open`, `Doctor`, `Export`, `ImportBackup`
- Lobby: `CreateLobby`, `ListLobbies`, `DeleteLobby`, `ApplyBatch`
- Yap: `CreateYap`, `CreateYaps` (atomic batches of 1–1000), `GetYap`,
  `ListYaps`, `UpdateYap`, `DeleteYap`
- Queries: `QueryYaps`, `QueryYapPage`, and immutable `Query` builder with
  `Where`, `OrderBy`, `Limit`, `After`, `Exec`, and `ExecPage`
- Events: append-only `AppendEvent`, append-order `ListEvents`, and filtered,
  cursor-paged `QueryEvents` by kind and source
- Team sync: `GenerateSyncIdentity`, `InitializeSync`, `AttachSyncIdentity`,
  `UpdateSyncMembers`, `UpdateSyncMembership`, `MergeSyncOperations`, and
  `ResolveSyncConflict`. `Project.Sync` exposes the signed membership history,
  encrypted operation journal, and unresolved conflicts for exchange by an
  application-provided transport.

`InitializeSync` returns a passphrase-sealed owner identity envelope; retain it
securely for recovery. `GenerateSyncIdentity` returns a separately
passphrase-sealed identity envelope suitable for transferring to the project
owner when inviting a member.

`GetYap` returns `json.RawMessage`; `Yap.Data` is also raw JSON so callers can
decode into their own types. Creation and update methods accept ordinary Go
values encodable by `encoding/json`.

`ApplyBatch(ctx, mutations)` accepts 1–100 ordered `BatchMutation` values
(subject to the engine's 64 KiB request limit) with
operations `lobby.create`, `lobby.update`, `lobby.delete`, `yap.create`,
`yap.update`, and `yap.delete`. Lobby creation requires a caller-chosen ID;
Lobby update changes only its name. Yap updates replace the full JSON value.
All mutations share one lock and storage commit; any validation, operation, or
sync-journal error discards the complete batch. Synced projects record one
journal operation per mutation. Events, project metadata, membership, and
sync exchange are intentionally outside this API.

Use `WithBinaryPath`, `WithTimeout`, and `WithRetry` to configure the client.
Binary resolution is explicit path → `RIZZBASE_BINARY` → `PATH`. Before the
first request to each binary, the SDK validates engine version `>=1.1.0 <2.0.0`
and project formats 1–2. Only safe read timeouts are retried; writes are not
replayed, and wait for locks only within the configured `LockWait`.

`WithRetry` takes a complete `RetryOptions` value. Defaults are 3 attempts,
75 ms base delay, 1 s maximum delay, a 2 s additional retry budget, and a 1 s
write lock wait (each budget is reduced automatically when `WithTimeout` is
shorter).

Errors are `*rizzbase.Error` values with stable `Code` constants. Busy-project
details are available in `Context`. Exported JSON backups are plaintext,
owner-only, limited to 64 MiB, and never overwrite an existing destination.
The engine does not provide a network transport or server; applications must
securely exchange membership manifests and operations. Conflicted Lobby/Yap
reads fail with `CodeSyncConflict` until `ResolveSyncConflict` writes an
explicit causally later choice. Membership history and operation journals are
bounded and fail closed at their limits; compaction is not implemented. The
project-file layer does not currently enforce an independent monotonic trust
anchor, so restoring an older project file can roll back its local sync state.

## Conformance and tests

## Mini Cloud

Cloud mode moves the encrypted Project file between this machine and the
Rizzbase Mini Cloud. The work itself never changes: pull the file, open it
with the local engine as usual, push it back. The server only ever holds
ciphertext, and every push carries the version the work started from, so a
stale copy can never overwrite fresh work.

```go
ctx := context.Background()
cloud, err := rizzbase.NewCloud("") // reads RIZZBASE_CLOUD_API_KEY
if err != nil { /* handle */ }

project, err := cloud.CreateProject(ctx, "Field Notes")
version, err := cloud.Push(ctx, project.ID, "field-notes.rizz", 1)

version, err = cloud.Pull(ctx, project.ID, "field-notes.rizz") // later, or elsewhere
// ... work locally with the engine as usual ...
version, err = cloud.Push(ctx, project.ID, "field-notes.rizz", version)
```

A push that starts from an old version fails with `CodeVersionConflict` and
writes nothing; pull again and push from the fresh version. Server errors
surface with the API code itself, such as `CodeProjectLimitReached` or
`CodeInvalidAPIKey`. Keys are managed with `cloud.CreateKey(ctx, name)` and
`cloud.RevokeKey(ctx, keyID)`; a created key shows its plain value once, on
the returned value, and never again.

From the repository root, build the test engines and run the shared fixture
adapters as described in [`conformance/README.md`](../../conformance/README.md).
The Go adapter is `go run ./cmd/conformance` from this module; it accepts
optional fixture paths and validates expected fields and error codes before
emitting normalized results. `go test -race ./...` also tests read-timeout
retry behavior, write non-replay, active-lock waiting, stale-lock reporting,
and the full engine lifecycle.
