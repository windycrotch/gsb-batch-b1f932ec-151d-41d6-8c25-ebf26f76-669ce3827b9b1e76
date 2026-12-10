# What is Rizzbase?

Rizzbase is a local-first database. A Project is encrypted on your device and
can be stored as either a V1 `.rizz` file or a V2 `.rizz` directory. There is no
hosted database, account service, or realtime connection.

## What ships

- **Go engine and CLI** — the source of truth for encryption, storage, queries,
  and Project mutations.
- **Official Go, Node.js, and Python SDKs** — thin clients for the engine
  protocol. The Go engine also exposes an in-process core API.
- **Rizzbase Studio** — a Wails desktop application that opens local V1 files
  and V2 directories, creates either format, restores JSON backups, and copies
  V1 Projects to a new V2 destination.
- **Web preview** — sample-data screens only. The browser UI does not access
  local `.rizz` Projects.

V2 is a preview format. Its 64 KiB authenticated pages and copy-on-write
manifest raise the format limit, and its query path streams documents with
bounded result memory. Full-project open, edits, and JSON backup export still
materialize the Project. See [V2 storage](#/docs/format-v2) and
[project scaling and release gates](#/docs/project-scaling).

## Vocabulary

| Word | Means |
| --- | --- |
| Project | An encrypted database stored in a V1 file or V2 directory |
| Lobby | A named collection with a generated ID |
| Yap | A JSON document with an ID chosen by the caller |
| Event | An append-only activity record with an engine timestamp |
| Field | A value inside a JSON document |

```text
Project
├── general (Lobby)
│   ├── welcome (Yap)
│   └── rules (Yap)
└── users (Lobby)
    └── mika (Yap)
```

Lobbies group related records such as users or messages. Yaps accept JSON
objects, arrays, strings, numbers, booleans, and `null`; their IDs are unique
within a Lobby. Deleting a Lobby also deletes its Yaps in the same mutation.

## Data flow and limits

```text
Your app (SDK or Studio)
        │ private request
        ▼
Go engine / core API
        │ encrypt, validate, and publish
        ▼
V1 encrypted file or V2 encrypted page directory
```

The SDKs do not host a server. CLI and SDK passphrases travel in the request
body on stdin, not in command-line arguments or environment variables. Studio
keeps its passphrase in process memory until the Project is closed or Studio
exits.

V1 remains limited to a 64 MiB encoded file. V2 has a theoretical manifest
boundary of 65,536 pages (4 GiB plaintext), but that is not an end-to-end
capacity promise: open and mutations still materialize the complete Project.
Plaintext JSON backups are limited to 64 MiB. Rizzbase has no indexes, joins,
multi-user service, or hosted backups. Queries scan the selected Lobby;
V2 query scanning streams the Project but does not yet seek directly to Lobby
pages.

For installation, start with the [engine installation guide](#/docs/installation)
and then choose a [Go](#/docs/go-sdk), [Node.js](#/docs/node-sdk), or
[Python](#/docs/python-sdk) SDK. For the desktop application, see
[Rizzbase Studio](#/docs/studio). For security assumptions and limits, read
[Security and limits](#/docs/security).
