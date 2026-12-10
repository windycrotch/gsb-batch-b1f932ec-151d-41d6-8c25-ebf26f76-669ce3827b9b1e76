# Rizzbase SDK

Local-first encrypted Projects, Lobbies and Yaps for Node.js 20+.

```sh
npm install rizzbase
```

```ts
import { Rizzbase } from "rizzbase";

const db = new Rizzbase("./my-project.rizz", getPassphrasePrivately());
await db.open();

const lobby = await db.createLobby("general");
await db.createYap(lobby.id, "welcome", { message: "hello" });
const found = await db.query(lobby.id)
  .where("message", "==", "hello")
  .orderBy("message", "asc")
  .limit(10)
  .exec();

await db.export("./backup.json");
const restored = new Rizzbase("./restored.rizz", getPassphrasePrivately());
await restored.importBackup("./backup.json");
```

Install the Go engine separately, then provide it using the `binaryPath`
option, `RIZZBASE_BINARY`, or `PATH` (in that order). The SDK never downloads
an engine. It checks the engine version and project format before use. A new Project is created with
`await db.create("Project name")`; `open()` opens an existing Project.

## Mini Cloud

Cloud mode moves the encrypted Project file between this machine and the
Rizzbase Mini Cloud. The work itself never changes: pull the file, open it
with the local engine as usual, push it back. The server only ever holds
ciphertext, and every push carries the version the work started from, so a
stale copy can never overwrite fresh work.

```js
const { RizzbaseCloud } = require("rizzbase");

process.env.RIZZBASE_CLOUD_API_KEY = "rzb_..."; // or pass { apiKey }
const cloud = new RizzbaseCloud();

const project = await cloud.createProject("Field Notes");
let version = await cloud.push(project.id, "field-notes.rizz", 1);

version = await cloud.pull(project.id, "field-notes.rizz"); // later, or elsewhere
// ... work locally with new Rizzbase("field-notes.rizz", passphrase) ...
version = await cloud.push(project.id, "field-notes.rizz", version);
```

A push that starts from an old version throws `RizzbaseError` with code
`VERSION_CONFLICT` and writes nothing; pull again and push from the fresh
version. Server errors surface with the API code itself, such as
`PROJECT_LIMIT_REACHED` or `INVALID_API_KEY`. Keys are managed with
`cloud.createKey(name)` and `cloud.revokeKey(keyId)`; a created key shows
its plain value once, on the returned object, and never again.

For the full API reference, query semantics, decrypted-backup safety, security
guidance and V1 limits, see the
[SDK guide](https://github.com/pazti/Rizz-Base/blob/main/docs/node-sdk.md). JSON
backups contain plaintext Project data: store them securely and never commit
them. Get private passphrases from your own secure input flow; never commit or
log them. This is a local file library, not a cloud or realtime database.
