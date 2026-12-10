# Rizzbase `.rizz` format, version 2 (preview)

This document describes the current V2 paged-storage implementation. V2 is a
directory format, not a single file. It remains preview until the remaining
resource and crash-safety gates in
[project size scaling](#/docs/project-scaling) pass. “MUST”, “MUST
NOT”, and “SHOULD” are normative for this implementation.

## Directory layout

```text
project.rizz/
  manifest.rizz
  pages/
    <32-lowercase-hex-page-id>.page
```

Writers MUST create the project and `pages` directories with owner-only
permissions where the platform supports them. Page files MUST be owner-only.
The directory at the `.rizz` path distinguishes V2 from a V1 regular file.

The current engine supports at most 65,536 pages of 65,536 plaintext bytes
each, for a maximum of 4 GiB of plaintext. The last page MAY be shorter; an
empty document has no pages. The manifest itself is limited to the engine's
64 MiB encoded-file limit. The 4 GiB value is a format and manifest-validation
boundary, not a claim that full-project open or mutation at that size is
practical; those operations currently materialize the complete Project. The
boundary test validates synthetic manifest metadata without allocating a 4 GiB
Project.

## Manifest

`manifest.rizz` is a UTF-8 Brainrot encoding of the V1 encrypted envelope
defined in [the V1 format specification](#/docs/format-v1). Its decrypted bytes are one JSON
object with exactly these fields:

| Field | Type | Meaning |
| --- | --- | --- |
| `version` | integer | MUST equal `2` |
| `pageSize` | integer | MUST equal `65536` |
| `storeId` | string | 16 random bytes encoded as 32 lowercase hex characters |
| `key` | byte array | 32-byte random AES-256 data key, represented as standard padded Base64 by JSON |
| `size` | integer | Total plaintext byte length |
| `pages` | array of strings | Page IDs in plaintext order; each is 16 random bytes as 32 lowercase hex characters |

The manifest envelope's passphrase-derived key protects the manifest and the
random data key. Implementations MUST use the V1 envelope's exact passphrase
encoding and parameters. Opening a project decrypts the manifest once; page
encryption does not derive a passphrase key.

The number of entries in `pages` MUST equal
`ceil(size / pageSize)`. Page IDs MUST be unique. For entry `i`, the
corresponding filename is `<page-id>.page`.

## Page encryption

Each `.page` file is the concatenation of a 12-byte random AES-GCM nonce and
the AES-256-GCM ciphertext including its 16-byte authentication tag. There is
no compression. The nonce MUST be generated using a cryptographically secure
random source and MUST NOT be reused with the same data key.

The associated data is the following byte concatenation:

```text
ASCII("RIZZBASE-PAGE-V2")
|| ASCII(storeId)
|| ASCII(pageId)
|| U64BE(pageIndex)
```

`U64BE` is an unsigned 64-bit big-endian integer. The fixed 32-byte ASCII
hexadecimal encodings of `storeId` and `pageId` make the concatenation
unambiguous. Readers MUST authenticate every page they consume and reject a
missing page, an unexpected page length, or a failed tag.

The Project plaintext is the same JSON document schema as V1. V2's storage
layout does not change the Project object model. To allow streaming queries to
reject duplicate IDs without retaining every ID in memory, V2 writers MUST
serialize the top-level `lobbies` mapping and each Lobby's `yaps` mapping with
keys in strictly increasing UTF-8 byte order. The engine's streaming query
rejects an out-of-order Lobby index or selected Yap map.

## Publication, migration, and recovery

Writers MUST write and sync all new page files before publishing a manifest
that references them. The manifest replacement is the update commit point and
MUST be atomic on supported filesystems. Old pages MUST NOT be removed until
the new manifest is published and active readers can no longer reference the
old manifest. Unreferenced `.page` files are orphans and MAY be removed after
commit; the current engine removes them after a successful update.

An interrupted update before the manifest swap leaves the prior manifest and
its pages readable. An interruption after the swap may leave harmless orphan
pages, which a later update can collect. An interrupted initial directory
creation leaves a sibling `.creating` reservation. A later create recovers the
partial directory only if its contents match known engine-created temporary
files; unrecognized contents are preserved and fail closed. Once the initial
manifest is published, a subsequent parent-directory sync error is reported
but does not remove the project; callers should inspect the destination before
retrying creation.

V1-to-V2 migration MUST write to a new destination, verify that destination,
and leave the V1 source unchanged. Existing destinations MUST NOT be
overwritten. V2 does not currently promise bounded-memory full-project open,
mutation, or plaintext export. Queries stream the complete JSON document and
retain only their bounded result page; they do not yet seek directly to
Lobby-specific pages.

## Versioning and implementation status

The engine reports its highest supported storage format in
`projectFormatVersion`. V2 is reported as `2`; official SDKs accept engine
reports for formats `1` and `2`. Older engines and SDKs that support only V1
MUST reject V2 directories rather than interpreting them as V1 files.
Rizzbase Studio can create and restore V2 Projects, open a V2 directory, and
copy a V1 Project to a new V2 destination.

The current page-encryption vector is
[conformance/format-v2-page.json](https://github.com/pazti/Rizz-Base/blob/main/conformance/format-v2-page.json).
Implementations SHOULD run the V2 vector and the shared SDK behavior fixtures.
