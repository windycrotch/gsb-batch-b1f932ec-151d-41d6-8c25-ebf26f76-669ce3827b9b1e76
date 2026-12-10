# Governance

Rizzbase is an open source project founded and maintained by one person.
This document describes, honestly and briefly, how decisions are made today
and how that can change as the project grows.

## Maintainer

Paul Adamu is the founder of Rizzbase, its sole maintainer, and the final
decision maker on all project matters: design, releases, security response,
and community standards. There is no committee, board, or foundation behind
the project.

## How decisions are made

- Day to day decisions are made by the maintainer as part of the work and
  recorded in the open: commit history, release notes, issues, and the
  format and design documents in this repository.
- Significant changes to the `.rizz` file format or the encryption envelope
  are documented in `docs/` and covered by the conformance test vectors
  before they ship, so any implementation can be checked against them.
- Where a decision affects users, the reasoning is written down in the
  relevant issue, pull request, or document rather than held privately.

## Proposing changes

Anyone can propose a change:

- Open an issue to discuss a bug, an idea, or a design question.
- Open a pull request for a concrete change, following `CONTRIBUTING.md`.
- The maintainer reviews every proposal, may request changes, and makes the
  final call on whether it lands. A decision against a proposal will come
  with a reason in the thread.

## Future maintainers

Additional maintainers may be added in the future. They will be invited by
the founder, based on a record of sustained, high quality contribution to
the project and the trust that record builds. There is no application
process and no fixed timeline; if and when it happens, this document will
be updated to name the new maintainers and their areas.

## Code of conduct

Participation in Rizzbase is governed by the
[Code of Conduct](CODE_OF_CONDUCT.md). Reports go to paul@rizzbase.tech,
and enforcement decisions rest with the maintainer.
