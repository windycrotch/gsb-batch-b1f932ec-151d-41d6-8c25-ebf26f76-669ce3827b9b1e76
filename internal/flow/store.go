package flow

import (
	"context"
	"errors"

	"keyway/internal/connection"
	"keyway/internal/tenant"
)

// ErrNotFound signals a missing record. For auth codes it deliberately
// covers unknown, expired, and already-consumed codes alike, so callers
// cannot be used as an oracle for which codes ever existed.
var ErrNotFound = errors.New("flow: record not found")

// ErrConnectionInactive signals that a login's connection is no longer the
// active incarnation it started under: disabled, deleted, or re-enabled
// since (each of those moves the connection to a new epoch). Logins that
// hit it fail closed and stay failed on retry.
var ErrConnectionInactive = errors.New("flow: connection no longer active")

// Storage persists tenants, their IdP connections, and flow records.
//
// WHY this interface lives in the consuming package instead of beside its
// implementation: the orchestrator defines what persistence it needs, and
// SQLite (or a future Postgres backend, or a test fake) satisfies it. This
// direction keeps the dependency graph acyclic — implementations import
// these record types, never the reverse.
type Storage interface {
	// CreateTenant records a new customer boundary. It fails when the ID
	// already exists so two tenants can never share one identity space.
	CreateTenant(ctx context.Context, t tenant.Tenant) error

	// GetTenant fetches one customer by ID for login-time allowlist and
	// connection lookups. Callers treat "not found" as an unknown tenant,
	// never as an empty tenant that would bypass checks.
	GetTenant(ctx context.Context, id string) (tenant.Tenant, error)

	// ListTenants enumerates customers for the admin API and status output.
	ListTenants(ctx context.Context) ([]tenant.Tenant, error)

	// AddTenantRedirectURI appends one callback URL to a tenant's allowlist.
	// Adding a URL that is already allowlisted succeeds idempotently, so
	// retries and overlapping automation never fail loudly.
	AddTenantRedirectURI(ctx context.Context, tenantID, uri string) error

	// RemoveTenantRedirectURI drops one callback URL from a tenant's
	// allowlist. Removing a URL that is not allowlisted fails loudly, so
	// a typo cannot silently leave the allowlist wider than intended.
	RemoveTenantRedirectURI(ctx context.Context, tenantID, uri string) error

	// CreateConnection records one IdP config under its owning tenant. It
	// fails when the ID already exists so callback URLs stay unambiguous.
	CreateConnection(ctx context.Context, c connection.Connection) error

	// GetConnection fetches one IdP config by ID for callback handling.
	GetConnection(ctx context.Context, id string) (connection.Connection, error)

	// ListConnectionsByTenant enumerates one tenant's IdP configs for the
	// admin API. It never returns connections belonging to other tenants.
	ListConnectionsByTenant(ctx context.Context, tenantID string) ([]connection.Connection, error)

	// DeleteConnection removes one IdP config so a decommissioned IdP can
	// no longer complete logins through its old callback URL. The removal
	// and the purge of that connection's pending logins are one atomic
	// unit, so no unfinished login can outlive its connection and mint a
	// code afterwards.
	DeleteConnection(ctx context.Context, id string) error

	// UpdateConnectionStatus flips one connection's lifecycle state (e.g.
	// untested to active after a dry-run passes). Only active and disabled
	// are legal targets: there is no path back to untested, so a tested
	// connection can never silently regress to pre-test state. Flipping to
	// disabled additionally bumps the connection's epoch and purges its
	// pending logins in the same atomic unit, so a login started before
	// the disable can never mint a code — not even after re-activation.
	UpdateConnectionStatus(ctx context.Context, id string, status connection.ConnectionStatus) error

	// SaveAuthRequest records one pending login started by /authorize.
	// Lookup by State at callback time is how the response is bound to the
	// exact login that produced it.
	SaveAuthRequest(ctx context.Context, r AuthRequest) error

	// GetAuthRequest fetches one pending login by ID. Expiry is enforced
	// by the flow layer, which owns the clock for login-time decisions.
	GetAuthRequest(ctx context.Context, id string) (AuthRequest, error)

	// ClaimAuthRequest atomically wins one pending login for finishing: a
	// single delete-and-return matching state, protocol, connection, and
	// the expiry window. Exactly one concurrent callback can claim a
	// login; every retry or duplicate reports ErrNotFound, so one login
	// can never mint two codes.
	ClaimAuthRequest(ctx context.Context, state string, protocol connection.ConnectionType, connectionID string, nowUnix int64) (AuthRequest, error)

	// DeleteAuthRequest discards one pending login after it completes,
	// fails, or is superseded, so stale logins cannot accumulate.
	DeleteAuthRequest(ctx context.Context, id string) error

	// IssueCode stores one single-use code carrying its verified Identity.
	IssueCode(ctx context.Context, c AuthCode) error

	// IssueCodeForActiveConnection stores one single-use code only if the
	// connection it was minted under is still active and still on the
	// epoch the login started with — one statement, so the check and the
	// insert cannot be split by a concurrent disable or delete. A
	// connection that moved on reports ErrConnectionInactive.
	IssueCodeForActiveConnection(ctx context.Context, c AuthCode, connectionID string, connectionEpoch int64) error

	// ConsumeCode atomically redeems one code: a single DELETE with a
	// RETURNING clause enforces exactly-once redemption and the expiry
	// window in one statement, regardless of connection pool size.
	// Unknown, expired, or already-consumed codes all report ErrNotFound.
	ConsumeCode(ctx context.Context, code string, nowUnix int64) (AuthCode, error)

	// DeleteExpired removes pending logins and codes past their expiry so
	// the database cannot fill with abandoned login attempts. It reports
	// how many records were removed.
	DeleteExpired(ctx context.Context, nowUnix int64) (int64, error)
}
