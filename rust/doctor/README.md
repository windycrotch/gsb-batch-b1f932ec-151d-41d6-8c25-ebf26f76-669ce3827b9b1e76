# Rizzbase Doctor (Rust)

A small standalone tool that fully verifies Rizzbase encrypted projects:
it opens a project with its passphrase, checks every layer of the format,
and reports in plain language whether the project is sound and, when it is
not, exactly where the damage is.

The Doctor understands both storage formats:

- **V1**: a single `.rizz` file. The Doctor decodes the Brainrot text
  encoding, validates the envelope header, derives the key exactly as the
  Go engine does (PBKDF2-HMAC-SHA256, 600,000 iterations), opens the
  AES-256-GCM envelope, parses the decrypted Project document, and reports
  its lobby, yap and event counts.
- **V2**: a paged project directory. The Doctor decrypts and validates
  the manifest, then authenticates **every page** with the page additional
  data defined in `docs/format-v2.md`. It reports how many pages verified
  and identifies every damaged page by position and page ID, then parses
  the assembled Project document for the same counts as V1.

## The read only guarantee

The Doctor never writes to an examined project. Files are opened read
only; nothing is created, modified or deleted inside a project directory
(no lock files, no temporary files, no repairs). Verifying a project can
never change it. The end to end test hashes real projects before and
after examination to prove this.

## Usage

```text
rizzbase-doctor [--json] <path>
```

The passphrase comes from the `RIZZBASE_DOCTOR_PASSPHRASE` environment
variable, or from an interactive prompt without echo when the variable is
not set. The passphrase is never printed, logged or stored, and an empty
passphrase is rejected.

With `--json` the same facts are printed as a machine readable report:
the verdict, the stage reached, every problem, the project counts, and
for V2 the per page results including the identity of damaged pages.

Failures are reported by stage: invalid encoding, invalid magic or
unsupported format, truncated file, authentication failed (a wrong
passphrase and damaged data are indistinguishable, exactly as in the Go
engine), an unparsable decrypted document, an invalid manifest, or
damaged pages.

Hostile input is expected: truncated, empty, random and mutated files all
end in a clean report and an exit code, never a panic.

## Exit codes

| Code | Meaning |
| ---: | --- |
| 0 | The project is sound: everything decrypted and every check passed. |
| 1 | Damage or invalid format found. |
| 2 | Usage error: missing file, missing or empty passphrase, bad arguments. |

## Building and testing

```text
cargo build --release     # binary: target/release/rizzbase-doctor
cargo test --release      # conformance vectors, unit and CLI tests
tests/e2e.sh              # builds the Go engine, creates real V1 and V2
                          # projects, and checks sound, damage, wrong
                          # passphrase, truncation and read only behavior
```

Dependencies are kept lean and standard for this job: `aes-gcm`,
`pbkdf2`, `sha2`, `serde`, `serde_json`, `base64` and `rpassword`.
`Cargo.lock` is checked in.

## Notes and limits

- Projects whose decrypted document carries a `sync` extension are
  reported at the document stage: the Doctor does not verify
  synchronization data, and `docs/format-v1.md` instructs implementations
  without sync support to reject such projects rather than silently
  discard the extension.
- A V2 project whose plaintext is larger than 256 MiB still has every
  page authenticated, but the document is not assembled in memory, so the
  report carries page facts without lobby, yap and event counts.
- Orphan `.page` files (present on disk, not referenced by the manifest)
  are harmless leftovers of interrupted updates. The Doctor counts them
  as a note, never as damage.
