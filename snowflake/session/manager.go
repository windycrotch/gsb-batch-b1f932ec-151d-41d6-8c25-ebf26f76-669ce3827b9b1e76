/*
Package session provides a resilient, concurrency-safe session manager for
database/sql-backed connections such as the Snowflake driver used by the
steampipe-plugin-snowflake plugin.

The manager wraps a lazily-created [QueryExecutor] (a *sql.DB in production)
and adds two guarantees that a bare cached *sql.DB does not provide:

  - Credential recovery: when a query fails because the access token (or the
    server-side session) has expired or been revoked, the manager performs a
    single recovery operation that refreshes the token and rebuilds the
    executor, then retries the query exactly once with the fresh credential.
    Concurrent queries that observe the same failure coalesce onto that one
    recovery via a single-flight group, so a burst of expired-token queries
    triggers exactly one token refresh (no refresh storm). Queries that arrive
    while a recovery is in progress join the in-flight recovery instead of
    starting their own.
  - Cancellation hygiene: queries always run with the caller's context through
    the standard database/sql path. A canceled or timed-out query never triggers
    credential recovery and its connection is released back to the pool as soon
    as the driver honors the context (or rows are closed), so a canceled large
    query does not pin a session.

The package has no third-party dependencies and is exercised by hermetic tests
with an injected fake database/sql driver and a fake OAuth endpoint; no real
Snowflake credentials or network access are required.
*/
package session

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultRecoveryTimeout bounds the shared refresh+rebuild operation.
	// It is deliberately longer than the fast fake refresh used in acceptance
	// tests (which must complete well under the 2s recovery budget) while still
	// guaranteeing that a hung OAuth endpoint fails the query instead of
	// hanging forever.
	DefaultRecoveryTimeout = 10 * time.Second

	// DefaultEstablishTimeout bounds an initial/reconnect executor creation.
	DefaultEstablishTimeout = 10 * time.Second
)

// ErrCredentialsExpired may be returned by an injected classifier/driver to
// mark a credential-invalidation error that should trigger recovery.
var ErrCredentialsExpired = errors.New("session: credentials expired or rejected")

// QueryExecutor is the subset of *sql.DB used by the plugin. *sql.DB satisfies
// the interface; tests may substitute a fake implementation or, more
// realistically, a *sql.DB backed by a registered fake driver.
type QueryExecutor interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	Close() error
}

// TokenRefresher exchanges a long-lived refresh token for a new access token.
// The manager invokes it at most once per coalesced recovery.
type TokenRefresher func(ctx context.Context) (accessToken string, err error)

// ExecutorFactory creates a new QueryExecutor bound to accessToken. Production
// implementations build a driver DSN (including the token) and call
// sql.Open. sql.Open is lazy, so connection/authentication errors surface on
// the first query against the returned executor.
type ExecutorFactory func(ctx context.Context, accessToken string) (QueryExecutor, error)

// AuthErrorClassifier reports whether err indicates that the current access
// token or server session was invalidated (expired/revoked/gone) and a fresh
// credential plus replacement session is required.
type AuthErrorClassifier func(err error) bool

// Option configures a Manager.
type Option func(*Manager)

// WithInitialToken supplies the access token the first executor is built with.
// When empty the factory receives an empty token; the first query may still
// succeed for auth methods that do not use a bearer token (password/key).
func WithInitialToken(token string) Option {
	return func(m *Manager) { m.token = token }
}

// WithTokenRefresher installs the token refresh function used on auth failures.
// When nil, recovery simply rebuilds the executor with the existing token
// (useful for password/key authentication and static tokens).
func WithTokenRefresher(refresh TokenRefresher) Option {
	return func(m *Manager) { m.refresh = refresh }
}

// WithAuthClassifier overrides the default auth-error classifier.
func WithAuthClassifier(classify AuthErrorClassifier) Option {
	return func(m *Manager) {
		if classify != nil {
			m.classify = classify
		}
	}
}

// WithRecoveryTimeout sets the bound for the coalesced refresh+rebuild
// operation. A non-positive value falls back to DefaultRecoveryTimeout.
func WithRecoveryTimeout(timeout time.Duration) Option {
	return func(m *Manager) {
		if timeout > 0 {
			m.recoveryTimeout = timeout
		}
	}
}

// WithEstablishTimeout sets the bound for initial/reconnect executor creation.
// A non-positive value falls back to DefaultEstablishTimeout.
func WithEstablishTimeout(timeout time.Duration) Option {
	return func(m *Manager) {
		if timeout > 0 {
			m.establishTimeout = timeout
		}
	}
}

// StatsSnapshot is a point-in-time copy of Manager counters, useful for tests
// and operational diagnostics.
type StatsSnapshot struct {
	Queries        int64
	AuthFailures   int64
	Recoveries     int64
	RefreshCalls   int64
	Retries        int64
	Establishments int64
	Closes         int64
}

// Manager is a concurrency-safe cached session with automatic credential
// recovery and single-flight refresh. All methods are safe for concurrent use.
type Manager struct {
	establish ExecutorFactory
	refresh   TokenRefresher
	classify  AuthErrorClassifier

	recoveryTimeout  time.Duration
	establishTimeout time.Duration

	// mu guards db, token and the logical lifecycle state. It is never held
	// across network/driver calls.
	mu    sync.Mutex
	db    QueryExecutor
	token string

	// Single-flight groups coalesce concurrent establishment and recovery.
	establishFlight flightGroup[QueryExecutor]
	recoveryFlight  flightGroup[QueryExecutor]

	stats managerStats
}

type managerStats struct {
	queries        atomic.Int64
	authFailures   atomic.Int64
	recoveries     atomic.Int64
	refreshCalls   atomic.Int64
	retries        atomic.Int64
	establishments atomic.Int64
	closes         atomic.Int64
}

// New creates a Manager backed by establish. The factory must be non-nil.
func New(establish ExecutorFactory, opts ...Option) *Manager {
	m := &Manager{
		establish:        establish,
		classify:         DefaultAuthErrorClassifier,
		recoveryTimeout:  DefaultRecoveryTimeout,
		establishTimeout: DefaultEstablishTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	if m.classify == nil {
		m.classify = DefaultAuthErrorClassifier
	}
	return m
}

// QueryContext executes query against the cached session, transparently
// recovering once from an invalidated token/session. It returns the *sql.Rows
// to the caller, which MUST close them (as the plugin table hydrates already
// do via defer rows.Close()).
//
// The caller's context governs the whole query; cancellation or deadline
// expiry is never treated as an auth failure and never triggers a refresh.
func (m *Manager) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.stats.queries.Add(1)

	db, err := m.executor(ctx)
	if err != nil {
		return nil, err
	}

	rows, err := db.QueryContext(ctx, query, args...)
	if err == nil {
		return rows, nil
	}

	// Cancellation/timeout of the caller must not trigger recovery: the query
	// was aborted by the user/timeout, not rejected for bad credentials.
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, err
	}

	if !m.classify(err) {
		return nil, err
	}
	m.stats.authFailures.Add(1)

	fresh, recErr := m.recover(ctx, db)
	if recErr != nil {
		// Explicit, wrapped error: callers (and the Steampipe query engine)
		// see the failure instead of a hung query. The manager keeps its
		// previous consistent state; no half-built executor is cached.
		return nil, &RecoveryError{Query: query, Cause: recErr}
	}

	m.stats.retries.Add(1)
	return fresh.QueryContext(ctx, query, args...)
}

// Close tears down the currently cached executor and its pooled sessions.
// The Manager itself remains usable: the next QueryContext re-establishes a
// fresh session through the factory rather than touching the closed handle.
// Close is idempotent.
func (m *Manager) Close() error {
	m.stats.closes.Add(1)
	m.mu.Lock()
	db := m.db
	m.db = nil
	// m.token is intentionally retained so re-establishment can reuse the
	// latest credential; if it is itself expired, the next query's auth
	// failure drives a fresh refresh.
	m.mu.Unlock()

	if db != nil {
		return db.Close()
	}
	return nil
}

// Stats returns a snapshot of the manager's counters.
func (m *Manager) Stats() StatsSnapshot {
	return StatsSnapshot{
		Queries:        m.stats.queries.Load(),
		AuthFailures:   m.stats.authFailures.Load(),
		Recoveries:     m.stats.recoveries.Load(),
		RefreshCalls:   m.stats.refreshCalls.Load(),
		Retries:        m.stats.retries.Load(),
		Establishments: m.stats.establishments.Load(),
		Closes:         m.stats.closes.Load(),
	}
}

// CurrentToken returns the token currently associated with the cached
// executor (mainly useful for tests/diagnostics).
func (m *Manager) CurrentToken() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.token
}

// executor returns the cached executor, establishing one on first use or
// after Close. Concurrent callers coalesce onto a single establishment.
func (m *Manager) executor(ctx context.Context) (QueryExecutor, error) {
	m.mu.Lock()
	if m.db != nil {
		db := m.db
		m.mu.Unlock()
		return db, nil
	}
	token := m.token
	m.mu.Unlock()

	return m.establishFlight.Do(ctx, m.establishTimeout, func(opCtx context.Context) (QueryExecutor, error) {
		if m.establish == nil {
			return nil, errors.New("session: no executor factory configured")
		}
		m.stats.establishments.Add(1)
		db, err := m.establish(opCtx, token)
		if err != nil {
			return nil, fmt.Errorf("session: establish connection failed: %w", err)
		}

		m.mu.Lock()
		// Another path may have installed an executor while we were building;
		// prefer the cached one and close the redundant handle.
		if existing := m.db; existing != nil {
			m.mu.Unlock()
			_ = db.Close()
			return existing, nil
		}
		m.db = db
		m.mu.Unlock()
		return db, nil
	})
}

// recover coalesces token refresh + executor rebuild + swap into a single
// shared operation. failed is the executor whose query produced the auth
// error; if a recovery has already replaced it, the new executor is returned
// immediately without another refresh.
func (m *Manager) recover(waitCtx context.Context, failed QueryExecutor) (QueryExecutor, error) {
	m.mu.Lock()
	if m.db != nil && m.db != failed {
		db := m.db
		m.mu.Unlock()
		return db, nil
	}
	m.mu.Unlock()

	return m.recoveryFlight.Do(waitCtx, m.recoveryTimeout, func(opCtx context.Context) (QueryExecutor, error) {
		return m.runRecovery(opCtx)
	})
}

// runRecovery is the leader-only recovery body. It refreshes the token (when a
// refresher is configured), builds the replacement executor fully BEFORE
// swapping it into the cache, and only then closes the old executor. On any
// failure the cached state is untouched, so no half-initialized session is
// ever observable.
func (m *Manager) runRecovery(opCtx context.Context) (QueryExecutor, error) {
	m.stats.recoveries.Add(1)

	token := m.CurrentToken()
	if m.refresh != nil {
		m.stats.refreshCalls.Add(1)
		next, err := m.refresh(opCtx)
		if err != nil {
			return nil, fmt.Errorf("token refresh failed: %w", err)
		}
		if strings.TrimSpace(next) == "" {
			return nil, errors.New("token refresh returned an empty access token")
		}
		token = next
	}

	if m.establish == nil {
		return nil, errors.New("session: no executor factory configured")
	}
	m.stats.establishments.Add(1)
	newDB, err := m.establish(opCtx, token)
	if err != nil {
		return nil, fmt.Errorf("replacement session establishment failed: %w", err)
	}

	m.mu.Lock()
	old := m.db
	m.db = newDB
	m.token = token
	m.mu.Unlock()

	if old != nil && old != newDB {
		// Release the expired/poisoned pool. database/sql closes idle
		// connections immediately; connections still running are unaffected
		// until they return (and are governed by their own contexts).
		_ = old.Close()
	}
	return newDB, nil
}

// RecoveryError wraps a failed credential-recovery attempt so callers can
// detect and report the explicit failure.
type RecoveryError struct {
	Query string
	Cause error
}

func (e *RecoveryError) Error() string {
	if e.Query != "" {
		return fmt.Sprintf("session: authentication recovery failed for query %q: %v", e.Query, e.Cause)
	}
	return fmt.Sprintf("session: authentication recovery failed: %v", e.Cause)
}

// Unwrap exposes the underlying refresh/establish error.
func (e *RecoveryError) Unwrap() error { return e.Cause }

// authErrorMarkers are lowercase substrings of driver/HTTP error text that
// indicate an expired/invalid token or gone session. The production Snowflake
// wiring supplies a stricter classifier that also inspects
// *gosnowflake.SnowflakeError codes; this default keeps the package usable with
// generic drivers and the injected fake.
var authErrorMarkers = []string{
	"token is invalid",
	"invalid token",
	"invalid access token",
	"access token has expired",
	"access token expired",
	"token expired",
	"expired token",
	"oauth token",
	"bearer token",
	"unauthorized",
	"http 401",
	"status code: 401",
	"401 unauthorized",
	"session has expired",
	"session expired",
	"session is not found",
	"session gone",
	"authentication failed",
	"failed to authenticate",
	"invalid credentials",
}

// DefaultAuthErrorClassifier recognizes common credential-invalidation signals
// in wrapped driver errors.
func DefaultAuthErrorClassifier(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrCredentialsExpired) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range authErrorMarkers {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// flight coalesces concurrent executions of the same operation.
type flight[T any] struct {
	done chan struct{}
	val  T
	err  error
}

// flightGroup runs fn once for the first caller; concurrent callers wait for
// the shared result. The leader's fn runs under a context derived from
// context.Background with timeout (when > 0) so that one caller's context
// cancellation cannot abort the shared recovery for everyone. Waiters may
// abandon the wait early through their own waitCtx; the shared operation
// still completes and its result is shared with later arrivals.
type flightGroup[T any] struct {
	mu sync.Mutex
	f  *flight[T]
}

// Do executes fn coalesced with any in-flight execution.
func (g *flightGroup[T]) Do(waitCtx context.Context, timeout time.Duration, fn func(opCtx context.Context) (T, error)) (T, error) {
	if waitCtx == nil {
		waitCtx = context.Background()
	}

	g.mu.Lock()
	if f := g.f; f != nil {
		g.mu.Unlock()
		select {
		case <-f.done:
			return f.val, f.err
		case <-waitCtx.Done():
			var zero T
			return zero, waitCtx.Err()
		}
	}
	f := &flight[T]{done: make(chan struct{})}
	g.f = f
	g.mu.Unlock()

	opCtx := context.Background()
	if timeout > 0 {
		var cancel context.CancelFunc
		opCtx, cancel = context.WithTimeout(opCtx, timeout)
		defer cancel()
	}

	f.val, f.err = fn(opCtx)

	g.mu.Lock()
	g.f = nil
	g.mu.Unlock()
	close(f.done)

	return f.val, f.err
}
