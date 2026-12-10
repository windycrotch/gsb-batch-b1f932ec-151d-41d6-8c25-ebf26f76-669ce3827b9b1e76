# Security policy

## Protecting project data

Rizzbase V1 stores all project metadata and Lobby/Yap data in encrypted
`.rizz` files. Brainrot encoding is reversible and is **not** a security layer.
The current key derivation is PBKDF2-HMAC-SHA256 with 600,000 iterations; weak
passphrases are still vulnerable to guessing. Use a strong, unique passphrase,
keep it private, and maintain separate encrypted backups.

Passphrases are supplied by the application through private stdin/API input.
Never put them in command-line arguments, source code, logs, issue reports, or
Git history. The library does not enforce minimum passphrase strength and
cannot recover a lost passphrase. If the current passphrase is known, it can
be rotated by exporting a decrypted JSON backup and importing it into a new
encrypted Project with a new passphrase. This is not an in-place key change;
see the [rotation procedure](docs/security.md#passphrase-rotation) and protect
the plaintext backup.

Local file access still matters: keep devices and backups secure. Project files
are created with owner-only permissions on Unix. A writer lock is a local
coordination mechanism, not protection from a hostile process running as the
same user. Do not use this V1 format for multi-user or network-hosted data.

## Supported versions

| Version | Supported |
| ------- | --------- |
| 1.3.x   | Yes       |
| < 1.3   | No        |

Security fixes are applied to the latest 1.3.x release line. Older releases
do not receive security updates, so please upgrade before reporting an issue
that may already be fixed.

## Scope

In scope:

- The Rizzbase engine and the `.rizz` file format (V1 and V2), including the
  encryption envelope and key derivation.
- The official SDKs in this repository (Go, Node and Python) and Rizzbase
  Studio.
- The Rizzbase Doctor verification tool.
- The mini cloud API (api.rizzbase.tech) and how the SDKs talk to it.

Out of scope:

- Forks and unofficial builds of Rizzbase.
- Third party applications that embed the SDKs; report those to their own
  maintainers.
- Issues that require a hostile process already running as the same user on
  the same machine; the local file model is documented above.

## Reporting a vulnerability

Do not report exploitable details in a public issue.

Report privately in either of these ways:

- Through GitHub: open the repository Security tab and choose "Report a
  vulnerability" (private vulnerability reporting). This keeps the report
  visible only to you and the maintainer until a fix is ready.
- By email: paul@rizzbase.tech.

Please include:

- The affected component and version (engine, SDK, Studio, Doctor, or the
  cloud API).
- A description of the issue and its impact: what an attacker gains, and
  under what conditions.
- Steps to reproduce, with the smallest example you can make. A proof of
  concept against a test project you created is ideal.
- Never include real project files, real passphrases, or sensitive user
  data in a report. Create a throwaway project for demonstrations.

## Response and disclosure

Rizzbase is maintained by one person, and these are aims rather than
guarantees:

- We aim to acknowledge a report within seven days.
- We aim to confirm whether the issue is accepted, and to give an initial
  severity assessment, within fourteen days of the report.
- Fixes for confirmed issues are prioritised alongside data integrity work,
  and shipped in the next release on the supported line.

Disclosure is coordinated: please keep the details private until a fix is
released or we agree a disclosure date with you. When a fix ships, the
release notes will describe the issue, and we are glad to credit the
reporter by name or handle unless they prefer to stay anonymous.
