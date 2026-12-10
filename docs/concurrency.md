# Concurrency contract

Rizzbase stores one Project in one local `.rizz` file. Its concurrency guarantees
apply to processes using the same local filesystem; network filesystems and
multi-host coordination are not supported.

## Reads and writes

- Reads do not acquire the write lock. Atomic same-directory replacement means
  a reader sees a complete old or new file, not a partially written project.
- Every mutation acquires the adjacent `<project>.rizz.lock` directory before
  reading the project and holds it through atomic publication.
- Lock creation and recovery are coordinated with an OS file lock on the
  adjacent `<project>.rizz.lock.guard` file. The guard file is persistent; the
  operating system releases its lock if a process exits or crashes.
- Lock acquisition is exclusive across SDK instances and engine processes that
  share the filesystem and honor this protocol.
- Calls made through one Node SDK instance are serialized in call order. The
  synchronous Python SDK serializes calls made through one instance. These
  instance queues do not coordinate other instances or external processes;
  the engine lock provides that coordination.
- A write with `lockWaitMs` waits for a known active local writer only for the
  requested bounded interval. A stale lock with a verified dead PID on this
  host is automatically removed under the guard before the new write proceeds.
  Empty or interrupted initialization locks containing only temporary metadata
  are also recovered under the guard. Orphaned temporary files for the project
  are removed under the same lock on the next write. Temporary names carry a
  hash of the destination name, so cleanup can never remove an active
  temporary file for another project in the same directory. Malformed locks,
  locks from another host, unexpected entries and symlink lock paths fail
  closed as `PROJECT_BUSY` for manual inspection. A normal crash needs no
  manual cleanup. A strange lock state stops the write and protects the data.
- If a write times out, the SDK does not replay it: the operation may already
  have committed. The caller must inspect state before deciding whether to
  repeat an application-level action.

## Lock diagnosis

`doctor` reports a lock as:

- `active`: metadata identifies a live PID on this host;
- `stale`: metadata identifies a PID that is no longer running on this host;
- `unknown`: metadata is malformed/unavailable, the host differs, or the
  process state cannot be established.

`doctor` is diagnostic and never removes locks. Writes recover locks whose
valid metadata identifies a dead PID on this host, or incomplete initialization
containing only temporary metadata, while holding the guard that serializes
cooperating lock creators. The next write also removes orphaned temporary
files that carry the project destination hash, including paged manifest, page
and index sidecar temporary files. Temporary files written by older versions
carry no destination hash, so ownership cannot be proven and they remain
listed for diagnosis instead of being deleted on a guess. Malformed metadata,
unknown entries, symlink lock paths, and locks belonging to another host
remain untouched; never treat `unknown` as stale.

The membership checkpoint lock follows the same rule. A checkpoint lock left
by a writer verified dead on this host, or by interrupted lock initialization,
is recovered automatically on the next checkpoint write, together with
orphaned temporary files for that checkpoint. Malformed, foreign host,
unexpected entry and symlink checkpoint locks fail closed.

## Scope

This is single-host file locking, not a distributed lock or multi-user
database. The bounded `project.batch` operation groups 1–100 ordered Lobby
and Yap mutations into one transaction: all mutations share one locked
read-modify-write cycle, the project snapshot and its index sidecar commit
together with compensation rollback on failure, and a content-addressed
batch receipt inside the encrypted project makes an exact retry idempotent
(no duplicate documents or journal operations). Two batches contending for
one project serialize on the lock; the late caller either commits after the
bounded `lockWaitMs` or receives `PROJECT_BUSY` with no partial effect. It
does not provide general transactions across arbitrary requests or
operations. Do not share a project over a network filesystem or expect a
process that bypasses the engine protocol to honor the lock.
