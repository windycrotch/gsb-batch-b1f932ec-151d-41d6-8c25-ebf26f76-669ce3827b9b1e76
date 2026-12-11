# Project conventions

These instructions apply to the entire repository. Follow the current code and
executable documentation when historical design records disagree with them.

## Product scope

Burrow is an independently implemented, lightweight, single-organization OIDC and SAML
identity provider inspired by Casdoor. Keep the implementation focused on shared
SSO, personal profiles, application portals, users, groups, roles, permissions,
application configuration and Burrow password authentication.

- Preserve the single-instance modular monolith. Avoid additional middleware,
  Redis, queues or deployment components without a concrete requirement.
- Support English and Simplified Chinese, and light, dark and system themes.
- Use PostgreSQL in production and support SQLite for development and tests.
- Keep production deployment configuration in the root `docker-compose.yml`.
  Standalone local integration examples belong under `examples/`.
- Do not add protocols, grants or account-provisioning features beyond the agreed
  OIDC and downstream SAML subset unless explicitly requested. SAML is SP-initiated
  Redirect/POST with signed requests and double-signed responses; Jenkins is the
  first example. Encryption, SLO, IdP-initiated login, SCIM and upstream SAML remain out of scope.

## Architecture and source ownership

The backend uses Go, Chi, GORM and `github.com/zitadel/oidc/v3`. The frontend uses
Bun, React, TypeScript, Ant Design and Vite. Use the versions declared in
`go.mod`, package manifests, lockfiles and CI; update related declarations
together when changing toolchains or dependencies.

The Go module is `github.com/ArkGravity/burrow`, matching the repository host.
Keep internal imports consistent with this module path.

| Location                                          | Responsibility                                                                    |
| ------------------------------------------------- | --------------------------------------------------------------------------------- |
| `cmd/burrow/main.go`                              | `serve`, `migrate`, `seed`, `keys-rotate`, `mfa-reset` and `healthcheck` commands |
| `configs/config.yaml`, `configs/embed.go`         | Tracked development defaults and embedded configuration                           |
| `internal/burrow/config.go`                       | YAML loading, environment overrides and validation                                |
| `internal/burrow/core.go`, `models.go`            | Database lifecycle, identity models, password handling and RBAC                   |
| `internal/burrow/seed.go`                         | Idempotent default-role and administrator initialization                          |
| `internal/burrow/admin.go`, `mutation.go`         | Management APIs, transactional authorization and auditing                         |
| `internal/burrow/mfa.go`                          | TOTP, restricted login transactions, MFA reset and operator recovery              |
| `internal/burrow/http.go`                         | Authentication, sessions, personal resources, portal and HTTP routing             |
| `internal/burrow/oidc_storage.go`, `oidc_http.go` | Downstream OIDC storage and protocol handlers                                     |
| `internal/burrow/network.go`, `cors.go`           | Proxy trust and browser origins                                                   |
| `internal/burrow/migrations/`                     | Explicit, checksummed SQL migrations                                              |
| `web/src/main.tsx`, `pages/`                      | UI layout, authentication, home and resource management                           |
| `web/src/lib/`, `components/`                     | API/session/access helpers, translations and shared components                    |
| `web/e2e/`, `examples/`                           | Browser regression tests and independent Web/SPA OIDC clients                     |
| `docs/`, `.github/workflows/ci.yml`               | References, operational instructions and CI                                       |

Keep backend changes in the existing package, split by responsibility. Do not
introduce package layers merely to reorganize files. Production builds embed the
frontend with `-tags embedweb`; build `web/dist` first, normally through
`make build`.

## Authentication and authorization

- Authenticate against the current enabled user and valid shared session with
  the user's current authentication version and completed MFA when the global
  `security.mfa_enabled` / `BURROW_MFA_ENABLED` policy is enabled (default false;
  operators must enable it explicitly).
  Disabling the policy skips TOTP for all accounts, preserves bindings and still
  requires temporary password changes. Re-enabling rejects password-only sessions,
  authorization-code exchange and online token use until MFA login completes.
  Password authentication creates a five-minute restricted transaction when any
  required steps remain; complete forced password changes and required MFA
  binding/verification before issuing a shared session.
- Only Administrator may reset MFA through the API, using their own unused code
  when the global MFA policy is enabled, and always providing
  an audit reason. Reset clears MFA, increments the authentication version, revokes
  sessions/tokens and deletes pending transactions atomically with the audit. Password
  reset preserves MFA. Operator `mfa-reset` requires server/database access and still
  forces password login and new binding when MFA is enabled; do not introduce anonymous recovery.
- Encrypt active and pending TOTP secrets with the existing master key. Persist and
  atomically consume the last accepted time step; prevent replay across binding, login
  and reset. Never expose secrets in lists, logs or audit records.
  Enforce management permissions on the server; UI visibility is supplementary.
- Recheck user, application and session access during both OIDC
  authorization and authorization-code exchange.
- Effective permissions combine direct user roles and group roles. There are no
  nested groups or inherited roles. The Administrator role ID grants administrator
  access; the `Builtin` flag alone must never grant that privilege.
- Protect the last enabled administrator with a password. Require `authorization:write`
  for explicit authorization relationship changes. `users:write` alone must not
  enable promotion or administrator password reset.
- Preserve transactional mutation handling: serialize decisions and writes,
  revalidate the actor's current permissions within the transaction, and commit
  the audit record with the mutation. Audit failure must roll back the mutation.
- Keep session cookies host-only, HttpOnly and SameSite=Lax, with Secure enabled
  in production. Preserve CSRF and Origin checks on unsafe browser requests.
- Use the existing Argon2id password handling and bounded parameters. Seeded or
  reset temporary passwords require a password change before full access.
- Never log passwords, client secrets, tokens, encryption keys or full secret
  configuration. Use quiet Compose validation to avoid printing resolved secrets.

## OIDC boundaries

- Continue using `zitadel/oidc/v3` through the existing OP adapter.
- Support Authorization Code with PKCE S256 required by default. Administrators
  may allow a specific Web application to omit PKCE using `allowWithoutPkce`;
  SPA clients always require PKCE. Submitted PKCE must always be validated and
  must use S256. Web clients use `client_secret_basic`; SPA clients use `none`.
- Preserve exact callback, logout and allowed-origin matching. Do not introduce
  wildcard redirects or permissive CORS.
- Preserve browser-bound state, nonce and PKCE transactions, expiry checks and
  atomic one-time authorization-code consumption. Concurrent authorizations in
  one browser must remain independent: restricted login transactions resolve by
  `(browser_hash, request_id)`, and every restricted step carries its own
  requestId/requestType; cancelling or re-authenticating one flow must not touch
  another tab's transaction.
- UserInfo validates online tokens against current user, application, session
  and permission state and returns distinguishable failures: `401`
  `invalid_token`/`session_invalid` for dead tokens or sessions versus `403`
  `insufficient_permission` for a live identity without the application grant.
  Keep application/permission changes and their token/session invalidation in a
  single database transaction, with identical behavior on SQLite and PostgreSQL.
- Honor the bounded shutdown lifecycle (`DrainTimeout`, 10s): fail new requests
  with recognizable `503 shutting_down`, keep `/healthz` live and flip `/readyz`,
  cancel in-flight request contexts at the deadline so transactional work rolls
  back rather than leaving a half-finished login.
- Authenticate users with Burrow passwords. Upstream Providers, external identity
  linking and per-user/application authentication-source settings were removed.
  Do not restore these features without an explicit requirement.
- Trust forwarded addresses only from configured proxy CIDRs.
- Keep downstream client secrets hashed and private signing keys
  encrypted with the existing master key. Preserve signing keys across restarts
  and historical public keys during rotation.
- Burrow logout revokes its shared session. Applications own their sessions;
  already issued offline-verifiable ID Tokens have their own expiry.
- Refresh Tokens, implicit/password grants, machine clients, dynamic registration
  and cross-application logout are outside the current implementation.

## Seed and default roles

`make seed` is explicit, noninteractive and idempotent. Run migration first. It
adds the missing Administrator role and creates the configured administrator only in an
empty user database. Repeated execution must preserve existing passwords,
profiles, account states and user assignments. Reject reserved-role conflicts
and an existing bootstrap username that is not already an administrator.

- **Administrator:** all management and application access, subject to account,
  application and session restrictions.
  Administrator is the only seeded built-in role and is immutable. Application-login
  permissions belong to ordinary roles assigned to users or groups. Do not attach
  blanket APP permissions to built-in roles. New users have no roles by default;
  respect explicit role assignments and never backfill existing users. Personal
  profiles and the portal require authentication, not a baseline role.

Migration 003 removes empty Viewer assignments and unused legacy Editor/Viewer
roles, converting assigned legacy roles with permissions to ordinary roles while
preserving their grants and user/group relationships. Seed must not recreate them.
Keep `app:<application ID>:login` stable internally. Permission lists and role
selectors display the current application name and Client ID using compact,
batched application references available under `permissions:read`.

The Users list returns group IDs and compact group references using batched
queries. Preserve this capability under `users:read` without requiring access to
the full Groups API. Avoid per-user membership queries.

## Configuration and persistence

- Configuration precedence is embedded YAML defaults, the selected YAML file,
  then exported `BURROW_*` environment overrides.
- Native commands never load `.env`; it is only for Docker Compose. Local
  development must work from YAML defaults without manual environment exports.
- Use ignored `configs/config.local.yaml` for machine-specific configuration.
  Explicit missing configuration paths are errors; relative paths resolve from
  the working directory.
- Tracked configuration and `.env.example` contain public development examples,
  not deployment credentials. Production rejects the example master key and
  initial administrator password. Never commit real credentials or local data.
- Preserve the original master key for an existing database. Key-file fallback
  applies only when the inline key is empty; do not overwrite existing key files.
- Coordinate config changes across YAML defaults, parsing/validation, CLI,
  `.env.example`, Compose, tests and documentation as applicable.
- Use explicit migrations, not runtime AutoMigrate. Never edit an applied
  checksummed migration. New versions also require corresponding migrator support.
- Migration 004 removes upstream authentication and Provider grants, revokes
  non-password sessions/tokens and removes their outstanding authorizations.
  Active users need a password and active users/applications must allow local
  login before upgrading; otherwise migration refuses and rolls back. Prepare
  them in the previous version or disable unused records. Preserve disabled
  users without passwords; reset their password before explicitly enabling them.
- Migration 005 adds mandatory MFA and schema v5, invalidates previous shared sessions,
  tokens and unfinished authorizations, and preserves identities, passwords, grants,
  applications and signing keys. Never edit migration 001–004 or auto-bind existing users.
- Migration 006 adds schema v6 and SAML without revoking OIDC data. Never edit
  migrations 001–005. Preserve independent replay guards through cancel/reset,
  key rotation and application deletion. New sessions/SAML times use UTC; the
  session marker preserves historical expiry comparisons. SAML requires fresh
  authentication for legacy sessions with ambiguous timestamps.
- Migration 007 adds schema v7 and indexes only (no data or byte changes to
  earlier migrations): `login_transactions(browser_hash, request_type,
  request_id)` for request-scoped restricted login resolution and
  `auth_transactions(browser_hash)`/`(user_id)` for browser-bound authorization
  lookups and cleanup. Never edit migrations 001–006. Migration SQL is split on
  `;` and executed statement-by-statement without stripping comments, so keep
  these files pure DDL with no `--` comments (document intent in Go/tests).
- Startup order is migration, seed, then server. Keep readiness and signing-key
  validation meaningful. Compose shutdown must preserve database volumes.

## Development workflow

Run commands from the repository root. Use RTK for agent shell commands when it
is available, following any host-provided RTK instructions. For unsupported
commands use `rtk proxy`, for example `rtk proxy make web-check`. In environments
without RTK, use the corresponding ordinary commands.

```bash
make deps
make migrate
make seed
make run       # backend: localhost:8080
make web-dev   # separate terminal; frontend: localhost:5173
```

Use `CONFIG=configs/config.local.yaml` consistently for migration, seed and run
when using local overrides. Inspect `make help` for available actions.

- Use Bun with frozen lockfiles for frontend and SPA example dependencies. Do not
  introduce npm, Yarn or pnpm lockfiles.
- Use `gofmt` for Go and the locally installed Prettier for frontend/docs/config
  formatting. Do not install Prettier when the local tool is already available.
- Put user-facing translations in both language dictionaries in
  `web/src/lib/i18n.tsx`. Keep language keys aligned and preserve theme support.
- Reuse existing API, session and access helpers. Keep security decisions in the
  backend and do not expose implementation details in product flows.
- Keep fixes scoped, preserve unrelated user edits, and synchronize README,
  configuration references and operational guides when behavior changes.
- Keep the native SVG brand asset in `web/public/logo.svg`; the favicon and
  `BrandMark` component share it. The signed-in sidebar has one top brand entry,
  linking to the portal, and retains the mark when collapsed on narrow screens.
- Derive the UI footer version from `web/package.json`; do not maintain a second
  hard-coded display version.
- Release preparation uses an ordinary short-lived PR; a `release/vX.Y.Z` branch
  is not required. Synchronize versions, installation/upgrade documentation and
  project conventions before tagging. Only tag an exact main commit whose full
  push CI, including image publication, succeeded. Validate the release workflow,
  attachments and public image digests before publishing its draft; never move
  published tags or replace historical assets. See `docs/development/releases.md`.

## Local SSO integrations

- On 2026-10-21, the user reported successful manual local integration of Grafana
  and Nightingale through OIDC and Jenkins through SAML using the current guides.
  Preserve this checkpoint separately from automated tests, CI and production validation.
- This October 21 acceptance environment was subsequently removed at the user's
  request: its containers, data volumes, network and test images were deleted.
  Source and screenshots remain; a fresh setup needs new accounts and SSO configuration.
- The user reported successful local OIDC web-login acceptance for Grafana,
  Nightingale and Harbor on 2026-10-01. Keep this user-reported checkpoint distinct
  from automated checks, production validation and official OIDC certification.
- The acceptance environment was subsequently removed at the user's request,
  including its containers, volumes, networks, example images and Harbor's local
  generated directories. The example source remains available for a fresh setup;
  do not assume its previous local accounts or SSO settings still exist.
- Maintain the independent `examples/local-sso` deployment without changing the
  root Compose or clearing existing databases. Burrow uses dev SQLite; Grafana,
  Nightingale and Harbor are reached through the example Nginx.
- Jenkins is opt-in through the `jenkins` profile and its own data volume. Keep
  realm/Matrix configuration manual in that example; automatic setup belongs
  only to the isolated opt-in Jenkins browser fixture. Do not make default E2E
  depend on Jenkins. Record real SP results separately from Go/SDK self-tests.
- Create downstream Applications manually in Burrow and grant login permissions
  through ordinary roles assigned to users or groups. Burrow authenticates these
  users with passwords; upstream Providers are no longer supported.
- Grafana and Harbor retain PKCE S256 enforcement. Only the Nightingale v9.1.1
  Web application uses `allowWithoutPkce`; this exception must not become global.
- Configure Nightingale and Harbor OIDC manually in their own UIs using the
  README examples. Do not restore automatic SSO import services or OIDC environment
  overrides. `n9e.config.toml` supplies runtime settings, not Nightingale SSO.
- Harbor's helper uses the official prepare image, then merges generated
  `runtime/docker-compose.yml` with maintained `docker-compose.override.yml`.
  Maintain deployment settings in `harbor.yml`; preserve generated internal keys
  and database data. The parent example `.gitignore` excludes Harbor runtime,
  data, logs and Python caches. Never stage those local artifacts.
- Nightingale's root portal URL may require clicking its SSO button; the user
  accepted this behavior and deferred automatic-entry changes. Harbor acceptance
  covers its web UI, not Docker/Helm CLI authentication or project provisioning.
- See [local SSO setup and UI configuration](examples/local-sso/README.md) and
  [verification checkpoints](docs/testing/oidc-conformance.md) for current details.

## Codex and project memory

- Track project MCP and plugin settings in `.codex/config.toml`; keep other
  `.codex/` local state ignored. Supply `MEM0_API_KEY` through the environment,
  never as a literal secret in tracked configuration.
- Enable Context7 through the `context7@context7-marketplace` plugin, matching
  Optimus. Authenticate through the plugin's OAuth flow, then start a new Codex
  thread. Do not add a duplicate `[mcp_servers.context7]` entry or configure
  `CONTEXT7_API_KEY` for this plugin setup. Serena MCP is no longer configured.
- Mem0's platform Project is `ArkGravity`, shared by the Burrow and Optimus
  repositories. Distinguish repository memories with native `app_id`:
  `burrow` for this repository and `optimus` for Optimus. Do not create a separate
  platform Project or duplicate repository scope in metadata.
- Write Burrow memories with top-level `user_id="logic"` and `app_id="burrow"`.
  Explicitly filter reads and searches by both native fields, combined with
  `AND`. Do not rely on the MCP server's default user scope.
- Keep memory metadata empty (`{}`); omit it on new writes. Do not add project-name
  prefixes to memory text. Before updating a memory by ID, verify its user and
  application scope; after updating, read back the text, scope and metadata.
- Recall relevant Burrow memories before substantive project work. Treat current
  source, executable documentation and user instructions as authoritative when
  stored memories disagree. Save durable decisions, conventions and verified
  checkpoints after completing work; update existing topic memories when useful
  instead of creating duplicates. Never store credentials or local secret data.
- The project Mem0 server uses `default_tools_approval_mode = "approve"`, a
  15-second startup timeout and a 60-second tool timeout. This enables automatic
  tool approval within the user's authorized task; it does not authorize unrelated
  changes or deletion of other projects' memories.
- Report failed memory operations accurately. Do not claim a checkpoint was
  saved until the operation succeeds, and verify important writes by reading them
  back. Keep historical test results distinct from checks run in the current task.

## Verification and delivery

- On 2026-10-02, the user reported successful manual browser acceptance of the
  mandatory MFA feature. Preserve this user-reported checkpoint separately from
  automated regression results, remote CI and production validation.

| Command                                        | Coverage                                                |
| ---------------------------------------------- | ------------------------------------------------------- |
| `make lint`                                    | Go static analysis                                      |
| `make test`                                    | Go race tests; PostgreSQL tests skip without a test DSN |
| `make test-db`                                 | Go race tests with required `BURROW_TEST_POSTGRES_DSN`  |
| `make web-check`                               | Frontend typecheck and unit tests                       |
| `make check`                                   | Backend and frontend checks                             |
| `make browser-install`, `make test-e2e`        | Chromium flows and independent OIDC clients             |
| `make build`                                   | Frontend and embedded production binary                 |
| `make compose-config COMPOSE_ENV=.env.example` | Quiet deployment configuration validation               |

Use a dedicated PostgreSQL test database with schema creation permission; never
point tests at production. Browser tests use temporary SQLite data and ports
18080, 19001 and 19002. Preserve temporary-resource cleanup.

Choose checks appropriate to the change. Authorization, seed, migration and
protocol changes need relevant backend coverage on both database drivers;
browser/session changes need applicable end-to-end flows. Verify concurrent
consumption, revocation and privilege boundaries when those behaviors change.
For documentation-only changes, check formatting, links and `git diff --check`;
do not repeat an unchanged, already verified full suite without a reason.

Report the checks actually run and material limitations. Local engineering
interoperability tests do not imply official OIDC certification or successful
remote CI. Do not claim a container build or deployment that was not performed.
Commit and push only when requested, using scoped staging and descriptive commit
messages. Never force-push or discard unrelated changes without authorization.

## References

- [README and common commands](README.md)
- [Installation and first login](docs/installation.md)
- [Local development, builds and checks](docs/development/getting-started.md)
- [Contributing](CONTRIBUTING.md)
- [Private vulnerability reporting](SECURITY.md)
- [Documentation index](docs/README.md)
- [Configuration reference](docs/development/configuration.md)
- [Seed and role boundaries](docs/development/seed.md)
- [OIDC adapter boundaries](docs/development/oidc-adapter.md)
- [Backup, recovery and key rotation](docs/operations/recovery.md)
- [Verification report](docs/testing/oidc-conformance.md)
