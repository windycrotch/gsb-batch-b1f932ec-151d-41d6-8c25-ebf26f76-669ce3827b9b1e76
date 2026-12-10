# Security and limits

Rizzbase encrypts local Project data at rest. It does not protect a Project
from malware, a compromised operating system, or anyone who can inspect the
process while it is unlocked. It also cannot recover data whose passphrase has
been lost.

## Passphrase and encryption

- Choose a strong, unique passphrase and provide it through private input or a
  secrets manager. Never commit, log, print, or put it in CLI arguments.
- The engine derives a key with PBKDF2-HMAC-SHA256 (600,000 iterations) and
  uses AES-256-GCM. V1 encrypts one whole-file envelope. V2 wraps a random
  Project data key in its encrypted manifest and uses authenticated,
  independently encrypted 64 KiB pages.
- V2 page authentication binds the store ID, page ID, and page position. The
  page-encryption vector and V1 envelope vector are in
  [conformance guide](https://github.com/pazti/Rizz-Base/blob/main/conformance/README.md).
- Brainrot word-pair encoding is only a reversible representation; it adds no
  secrecy. Envelope metadata needed for decryption is public.
- There are no key slots and no in-place passphrase rotation. To change a
  passphrase, export a decrypted JSON backup and import it into a new Project
  with the new passphrase. This backup is plaintext, limited to 64 MiB, and
  must be protected. V1 and V2 format migration is a separate copy operation
  and uses the existing passphrase.

## Files, locks, recovery, and backups

- V1 is one `.rizz` file with a 64 MiB encoded-size limit. V2 is a `.rizz`
  directory with an encrypted manifest and pages; its manifest limit is 64
  MiB and its format boundary is 65,536 pages (4 GiB plaintext). That boundary
  is not a claim that full-project open or mutation at 4 GiB is practical:
  those operations still materialize the complete Project.
- V1 replacement writes and syncs a temporary file before atomic publication.
  V2 writes and syncs new pages before atomically replacing the manifest; the
  manifest replacement is the update commit point. Pre-commit process exits
  preserve the previous snapshot, and post-commit exits can leave harmless
  orphan pages for later cleanup.
- V2 process-exit, initialization recovery, and injected write/sync failure
  tests pass. Actual disk exhaustion and durability across host power loss or
  reboot have not been verified across supported filesystems. Network
  filesystems without the required locking and atomic replacement semantics
  are unsupported.
- Writers coordinate through an adjacent lock directory and persistent
  operating-system file lock. Valid stale local locks and recognized
  interrupted lock initialization recover automatically. Unknown or
  unexpected lock contents fail closed and are not deleted automatically.
- JSON `export()` is a plaintext snapshot of the whole Project, has a 64 MiB
  cap, and must be kept secure. Import validates the complete structure.
  Exports and restores do not overwrite existing destinations.
- The Go engine has fuzz targets for Brainrot encoding, envelope inspection
  and opening, and Project JSON parsing. A bounded local smoke run found no
  failures: Project JSON parsing ran 113,837 executions (168 new interesting
  inputs), Brainrot decoding ran 4,340 executions (15 new interesting inputs),
  and envelope opening ran 3 executions. The envelope path is slow because it
  performs the production 600,000-iteration KDF; this short run is not
  meaningful sustained cryptographic coverage. Fuzz targets and smoke runs
  are not proof that the implementation is free of defects.

## Threat-model boundaries

Rizzbase is local-only. It does not provide hosted storage, remote backup,
accounts, multi-user access, schema enforcement, persistent indexes, joins,
or arbitrary multi-request transactions. The bounded `project.batch` API
atomically applies 1–100 ordered Lobby/Yap create, update, and delete
mutations in one commit; it does not include Events, project metadata,
membership, or sync exchange. Other individual supported writes use atomic
publication, but separate requests are not grouped.

V2 remains a preview. Its query path streams through the document and bounds
the result page, but still scans the Project; it does not seek directly to
Lobby pages. `OpenProject`, mutations, and backup export still materialize the
whole Project. The 4 GiB value is a manifest/page-count boundary validated
with synthetic metadata, not an end-to-end tested Project size. See
[project scaling](#/docs/project-scaling) for measurements and
remaining release gates.

The website UI is a sample-data preview and cannot open local files. The
separate Wails desktop application, Rizzbase Studio, operates on local
Projects. See [the Studio guide](#/docs/studio).
