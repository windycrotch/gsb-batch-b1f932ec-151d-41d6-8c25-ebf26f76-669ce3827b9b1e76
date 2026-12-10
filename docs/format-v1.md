# Rizzbase `.rizz` file format, version 1

This document specifies the V1 container and decrypted Project document for
independent implementations. The specification and conformance vectors are
available under the repository's MIT license. “MUST”, “MUST NOT”, and “SHOULD”
are normative requirements.

## Container

A `.rizz` file is UTF-8 text that encodes a binary envelope using the V1
Brainrot vocabulary. It is not a JSON file.

### Text encoding

Each binary byte is encoded as two lowercase words: the high nibble first,
then the low nibble. The vocabulary's order is the nibble value:

| Value | Word | Value | Word |
| ---: | --- | ---: | --- |
| 0 | `rizz` | 8 | `yeet` |
| 1 | `skibidi` | 9 | `sus` |
| 2 | `gyatt` | 10 | `based` |
| 3 | `sigma` | 11 | `slay` |
| 4 | `ohio` | 12 | `drip` |
| 5 | `aura` | 13 | `mewing` |
| 6 | `delulu` | 14 | `goated` |
| 7 | `bussin` | 15 | `bet` |

Writers MUST emit one ASCII space between words and one final line feed.
Readers MUST accept that canonical form; they MAY accept other whitespace
between tokens. Readers MUST reject unknown words and an odd number of tokens.
This encoding provides no secrecy.

### Binary envelope

All offsets are zero-based. Integers and identifiers are bytes; there are no
multi-byte integer fields.

| Offset | Length | V1 value |
| ---: | ---: | --- |
| 0 | 4 | ASCII `RIZZ` |
| 4 | 1 | Container format version `1` |
| 5 | 1 | Key derivation identifier `1` (PBKDF2-HMAC-SHA256) |
| 6 | 2 | Reserved; MUST be zero |
| 8 | 16 | Random salt |
| 24 | 12 | Random AES-GCM nonce |
| 36 | variable | AES-256-GCM ciphertext followed by its 16-byte tag |

The complete 36-byte header is AES-GCM additional authenticated data. The
ciphertext encrypts the UTF-8 bytes of the Project JSON document described
below. There is no compression. Binary envelope length is plaintext length
plus 52 bytes.

The encryption key is derived from the exact UTF-8 bytes of the passphrase
(without Unicode normalization) using PBKDF2-HMAC-SHA256, 600,000 iterations,
and a 32-byte output. Empty passphrases MUST be rejected. Writers MUST use
cryptographically secure random bytes for the salt and nonce on every write.

Readers MUST reject unsupported format/KDF identifiers, nonzero reserved
bytes, envelopes shorter than 52 bytes, and failed authentication. Wrong
passphrases and modified ciphertext are indistinguishable authentication
failures. The header, salt, nonce, encoded file size, and timing are public.

The current engine limits the encoded `.rizz` file to 64 MiB. This is an
implementation limit, not a limit implied by the envelope layout.

## Decrypted Project document

The decrypted payload is one UTF-8 JSON object. A reader MUST reject malformed
JSON, trailing non-whitespace JSON values, unsupported project versions, and
unknown object fields. JSON object key order is not significant. Writers SHOULD
emit compact JSON; semantically equivalent valid JSON is readable.

The V1 top-level object has these fields:

| Field | Type | Requirement |
| --- | --- | --- |
| `version` | integer | MUST equal `1` |
| `projectId` | string | Optional; empty is allowed, otherwise non-whitespace and at most 128 UTF-8 bytes |
| `name` | string | Required; non-whitespace and at most 256 UTF-8 bytes |
| `createdAt` | string | Required RFC 3339 timestamp |
| `lobbies` | object | Lobby ID to Lobby mapping; writers SHOULD include it |
| `events` | array | Optional event records |
| `sync` | object | Optional synchronization extension |

For V1 compatibility, a missing or `null` `lobbies` value is read as an empty
object. Each Lobby's missing or `null` `yaps` value is read as an empty object.

Each `lobbies` value has `id` (which MUST equal its map key), `name`,
`createdAt`, and `yaps`. The ID MUST contain a non-whitespace character and be
at most 128 UTF-8 bytes. The name MUST contain a non-whitespace character.
`yaps` maps IDs with the same ID constraints to any valid JSON value, including
`null`, arrays, objects, strings, numbers, and booleans. Lobby timestamps MUST
be valid and non-zero.

Each optional event has `id`, `kind`, `createdAt`, `data`, and optional
`source`. Event IDs MUST be unique, non-whitespace, and at most 128 UTF-8
bytes. `kind` MUST contain a non-whitespace character and be at most 256 UTF-8
bytes. `data` MUST be any valid JSON value. `createdAt` MUST be a valid
non-zero timestamp.

### Synchronization extension

The optional `sync` object has `ownerPublicKey`, `membershipHistory`, and
`operations`, and may have `conflicts` and `identityEnvelope`. Binary values
(`[]byte` fields) are standard padded Base64 strings. Membership entries
contain `version`, `projectId`, `epoch`, `ownerId`, `keyDigest`, `members`, and
`signature`; each member contains `actorId`, `signingPublicKey`,
`encryptionPublicKey`, `role`, and `keyEnvelope`. Roles are `owner`, `editor`,
or `reader`. A key envelope contains `version`, `epoch`, `ephemeralPublicKey`,
`nonce`, and `ciphertext`. Operations contain `projectId`, `membershipEpoch`,
`id` (`actor`, `sequence`), `key`, `clock`, and optional `encryptedValue`,
`deleted`, and `signature`. A conflict contains `key` and `operations`.
`identityEnvelope`, when present, is also standard padded Base64.

An implementation that supports synchronization MUST preserve these fields
and apply the synchronization validation rules. Implementations that do not
support synchronization MUST reject a Project containing `sync` rather than
silently discarding it. The shared SDK conformance fixtures cover the public
sync initialization and journal behavior; they do not replace independent
verification of sync signatures or key-wrapping cryptography. The outer
container and non-sync Project schema are the interoperable V1 core; the sync
cryptographic subprotocol still needs its own standalone specification before
an independent implementation can claim sync interoperability.

## Versioning and security

V1 readers MUST NOT reinterpret an unknown container version or KDF identifier
as V1. A future incompatible container change requires a new explicit format
version and test vectors. The format does not provide passphrase recovery,
key rotation, or integrity for metadata outside the authenticated header and
ciphertext. Brainrot encoding is only a reversible representation.

## Conformance

The deterministic container vector is
[conformance/format-v1.json](https://github.com/pazti/Rizz-Base/blob/main/conformance/format-v1.json).
SDK behavior fixtures and their adapter contract are documented in the
[conformance guide](https://github.com/pazti/Rizz-Base/blob/main/conformance/README.md).
Implementations SHOULD
run the format vector and every behavioral fixture they claim to support.
