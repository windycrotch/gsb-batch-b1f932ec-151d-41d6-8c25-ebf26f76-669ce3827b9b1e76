# Project size scaling

Status: V2 paged-storage and bounded-memory engine-query paths are implemented
as a preview. The approved 512 MiB query gate passed on the local 2-CPU
reference environment. Process-exit and injected filesystem-failure tests pass;
host-crash durability and broader workload benchmarks remain pending. V1
remains unchanged at 64 MiB.

## Selected V2 direction

- A V2 Project is a directory at its `.rizz` path, containing an encrypted
  manifest and independently authenticated 64 KiB data pages. The manifest
  holds the wrapped project key and page IDs; the current implementation caps
  projects at 65,536 pages (4 GiB plaintext). This is a format/manifest limit,
  not an end-to-end capacity claim: full-project open, mutation, and export
  still materialize the document.
- Multi-page changes use copy-on-write: write and sync new pages first, then
  atomically replace the manifest as the commit point. Keep the prior page set
  until the new manifest is durable; garbage collection must never remove pages
  referenced by the committed manifest.
- Use a random Project data key protected by a passphrase-derived key. Derive
  the wrapping key once when opening a Project, not once per page. Authenticate
  page identity and position as additional data.
- V2 queries stream the complete JSON document through bounded page buffers,
  skip unrelated JSON values, and retain at most `limit + 1` matching Yaps for
  ordered/filtered pagination. They currently scan the complete Project;
  they do not yet seek directly to Lobby-specific pages. Cursor continuation
  scans twice to locate its sort position.
- `OpenProject`, V2 mutations, and plaintext backup export still materialize
  the complete Project. V2 mutations write new pages before an atomic manifest
  swap, then remove obsolete/orphan pages while readers are excluded.
- Existing V1 files remain readable and writable. Migration is explicit and
  writes to a new destination; it must verify the destination before the user
  switches applications. Never replace or delete the V1 source during
  migration.
- V2 directories are recognized separately from V1 regular files. The engine
  and official Node, Python, and Go SDKs now support `projectFormatVersion`
  1–2 and expose explicit V2 creation and V1-to-V2 migration APIs.
- Rizzbase Studio can create and restore V2 Projects, open V2 directories, and
  copy an open V1 Project to a new V2 destination.

## Provisional V2 query gate

The approved acceptance target is a 512 MiB single-Lobby fixture queried with
filters and ordering, returning up to 100 Yaps: p95 latency at or below 5
seconds and peak RSS at or below 128 MiB on the 2-CPU reference host. On the
local Linux/amd64 2-CPU environment, 20 runs returned 100 Yaps with a p95
latency of 4,013 ms and peak RSS of 37,105,664 bytes. Both provisional
thresholds passed. This is a single-host result, not a general capacity or
latency guarantee; V2 remains preview until the remaining release gates pass.

Do not use a Yap count as a capacity limit. Decoded record size, metadata,
object structure, and encrypted encoding affect file size differently.

## Current V1 baseline

A one-iteration local benchmark on Linux/amd64, Go 1.27.3, 2 CPUs (Intel Xeon
Platinum 8573C), with 20,000 small Yaps measured:

| Operation | Encoded project | Latency | Go allocations |
| --- | ---: | ---: | ---: |
| Open | 43,801,474 B | 473 ms | 298.0 MB/op |
| Filtered, ordered query page | 43,808,486 B | 527 ms | 350.6 MB/op |

This confirms the V1 whole-project memory cost near its file-size boundary. It
is a single sample, and Go allocations are not peak resident memory; these
numbers are diagnostic only, not a V2 SLO or capacity guarantee.

## V2 operation measurements

Local diagnostic measurements used Go 1.27.3 on Linux/amd64 with 2 reported
CPUs. Fixtures contained 131,072 small Yaps and were created immediately
before the measured operation; operations were run sequentially. Results are
engine-core timings without SDK process startup; p95 from a single run is only
that sample, not a distribution.

| Plaintext fixture | Operation | Runs | p50 | p95 | Peak RSS |
| ---: | --- | ---: | ---: | ---: | ---: |
| 32 MiB | JSON backup export | 3 | 1,101 ms | 1,170 ms | 260,653,056 B |
| 64 MiB | Open | 3 | 717 ms | 807 ms | 337,752,064 B |
| 64 MiB | Update one Yap | 3 | 2,310 ms | 2,404 ms | 622,292,992 B |
| 128 MiB | Open | 1 | 1,296 ms | 1,296 ms | 543,391,744 B |
| 128 MiB | Update one Yap | 1 | 4,395 ms | 4,395 ms | 1,044,418,560 B |

Export of the exact 64 MiB fixture was rejected because formatted JSON exceeds
the SDK's 64 MiB backup limit. This demonstrates that V2 storage size does not
raise the backup/export limit. The 128 MiB export was not attempted for the
same reason. Higher-memory open/update cases were not run on this shared host:
the 128 MiB update already peaked above 1 GiB. These results are diagnostic,
not capacity guarantees.

## Remaining release gates

1. Measure import, cold/warm latency, and peak RSS on a maintained reference
   host; repeat the 512 MiB query gate there.
2. Measure representative Yap sizes, Lobby counts, query patterns, and update
   frequency at 64, 128, 256, and 512 MiB. The 256 and 512 MiB open/update
   cases were not run on this shared host; the 128 MiB update already peaked
   above 1 GiB.
3. Injected page-write, sync, and pre-publication failures preserve the prior
   pages; subprocess exits before/after manifest publication verify snapshot
   preservation and orphan recovery; interrupted initialization tests preserve
   unrecognized contents. Actual full-disk behavior and power-loss/reboot
   durability on supported filesystems remain unverified.
4. The engine's metadata-only test accepts a 65,536-page manifest and rejects
   one page beyond it. SDK conformance covers V2 creation and V1-to-V2
   migration; no 4 GiB payload was allocated, so this is not an end-to-end
   maximum-size operation test. Backup/export remains limited to 64 MiB.
5. V1/V2 byte-level vectors and current shared SDK fixture results are recorded
   in the [conformance guide](https://github.com/pazti/Rizz-Base/blob/main/conformance/README.md).

## Benchmark matrix

Run controlled benchmarks at:

- 20,000 small Yaps, the existing near-capacity baseline.
- 50,000 small Yaps.
- The approved 512 MiB query gate and the candidate 4 GiB page-count boundary.
- Mixed small, medium, and large Yap payloads.
- Cold and warm sequential operations.
- Concurrent writers, including lock timeout and crash recovery cases.

Each result should report exact encoded size, runtime distribution, peak
process memory, heap allocations, host CPU/memory/storage, and SDK process
startup overhead. Compare Node and Python against the engine-only baseline.

## Implementation constraints

- V1 reads and writes decrypt or re-encrypt the whole Project. Raising its
  limit increases worst-case memory and latency even when individual records
  are small; do not solve V1 scaling by merely increasing its cap.
- A 64 KiB request cap limits operation payloads independently of file size.
  Large state changes need chunked or batched protocol support, not a larger
  request silently accepted without protocol and compatibility tests.
- V2 page and manifest publication must be crash-safe on supported local
  filesystems. Document directory copy/backup behavior and fail clearly on
  unsupported filesystems.
- Export/restore must retain secure temporary-file behavior and never
  overwrite an existing destination.
- Compatibility changes must update the format specification, conformance
  fixtures, SDK support ranges, CLI errors, documentation, and release notes.

## Decision gates

Promote V2 beyond preview only if the workload and SLO are met, resource bounds
are documented, crash recovery is tested at each manifest-commit boundary,
conformance results are published, and cross-SDK behavior is identical.
