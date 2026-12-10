/*
Package fakesnow provides a hermetic fake database/sql driver and a fake OAuth2
token endpoint for acceptance tests of the Snowflake plugin's session manager.

It simulates the behaviors the resilience work targets without any real
Snowflake credentials or network access:

  - token-gated sessions: a connection opened with a token that the Backend no
    longer accepts fails every query with *AuthError (token expired);
  - cancellable slow queries and cancellable streaming result sets, honoring
    the caller context so database/sql releases the pooled connection;
  - session lifecycle accounting (opened/closed/active/max-active) to prove
    that canceled queries release and reuse sessions;
  - a controllable OAuth token endpoint (sequential tokens, failure status,
    and a response gate) to exercise refresh deduplication and failure paths.

The package depends only on the Go standard library and must only be imported
by tests.
*/
package fakesnow

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DriverName is the database/sql driver name registered by this package.
const DriverName = "fakesnow"

// AuthError is returned by the fake driver when the token bound to a
// connection has expired or been revoked on the fake backend. Its message
// mirrors the shape of a gosnowflake token-expiry error so substring-based
// classifiers recognize it.
type AuthError struct {
	Token string
}

func (e *AuthError) Error() string {
	return fmt.Sprintf("fakesnow: access token expired or invalid (Snowflake code 390113, token=%q)", e.Token)
}

// Backend holds the shared fake service state and test observability counters.
type Backend struct {
	id string

	mu          sync.Mutex
	validTokens map[string]bool

	// QueryDelay is the simulated latency of ordinary queries (0 = immediate).
	QueryDelay time.Duration
	// SlowDelay is the simulated duration of a SLOW query before it would
	// return rows; cancellation interrupts it immediately.
	SlowDelay time.Duration
	// StreamRows is the number of rows returned by a STREAM query.
	StreamRows int
	// StreamRowDelay is the per-row delay while streaming (cancellable).
	StreamRowDelay time.Duration
	// RowColumns is the number of columns every fake result row reports.
	// Defaults to 2 (name, served_token); table-hydrate tests that Scan the
	// real SHOW/DESCRIBE column lists set this to the expected arity and
	// receive empty strings for columns beyond the first two.
	RowColumns int

	SessionsOpened  atomic.Int64
	SessionsClosed  atomic.Int64
	ActiveSessions  atomic.Int64
	MaxActive       atomic.Int64
	QueriesStarted  atomic.Int64
	QueriesCanceled atomic.Int64
	QueriesTimedOut atomic.Int64
	AuthRejections  atomic.Int64
	RowsServed      atomic.Int64
}

var (
	registryMu sync.Mutex
	registry   = map[string]*Backend{}
	backendSeq atomic.Int64
)

// NewBackend creates a fake backend whose initial valid token is
// initialToken and registers it with the driver.
func NewBackend(initialToken string) *Backend {
	b := &Backend{
		id:          fmt.Sprintf("backend-%d", backendSeq.Add(1)),
		validTokens: map[string]bool{initialToken: true},
		QueryDelay:  2 * time.Millisecond,
		SlowDelay:   5 * time.Second,
		StreamRows:  50,
	}
	registryMu.Lock()
	registry[b.id] = b
	registryMu.Unlock()
	return b
}

// DSN returns the driver DSN that binds a new connection to this backend and
// the given token.
func (b *Backend) DSN(token string) string {
	return "backend=" + url.QueryEscape(b.id) + "&token=" + url.QueryEscape(token)
}

// OpenDB opens a *sql.DB backed by the fake driver for this backend/token.
// The returned DB is lazy; the first query opens a fake session.
func (b *Backend) OpenDB(token string) (*sql.DB, error) {
	return sql.Open(DriverName, b.DSN(token))
}

// SetTokens replaces the set of tokens the backend accepts.
func (b *Backend) SetTokens(tokens ...string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	next := make(map[string]bool, len(tokens))
	for _, t := range tokens {
		next[t] = true
	}
	b.validTokens = next
}

// Expire removes token from the accepted set, simulating expiry without a
// replacement token.
func (b *Backend) Expire(token string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.validTokens, token)
}

// TokenValid reports whether token is currently accepted.
func (b *Backend) TokenValid(token string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.validTokens[token]
}

// Counters is a point-in-time snapshot of backend metrics.
type Counters struct {
	SessionsOpened  int64
	SessionsClosed  int64
	ActiveSessions  int64
	MaxActive       int64
	QueriesStarted  int64
	QueriesCanceled int64
	QueriesTimedOut int64
	AuthRejections  int64
	RowsServed      int64
}

// Counters returns the current metric snapshot.
func (b *Backend) Counters() Counters {
	return Counters{
		SessionsOpened:  b.SessionsOpened.Load(),
		SessionsClosed:  b.SessionsClosed.Load(),
		ActiveSessions:  b.ActiveSessions.Load(),
		MaxActive:       b.MaxActive.Load(),
		QueriesStarted:  b.QueriesStarted.Load(),
		QueriesCanceled: b.QueriesCanceled.Load(),
		QueriesTimedOut: b.QueriesTimedOut.Load(),
		AuthRejections:  b.AuthRejections.Load(),
		RowsServed:      b.RowsServed.Load(),
	}
}

func (b *Backend) noteSessionOpened() {
	b.SessionsOpened.Add(1)
	active := b.ActiveSessions.Add(1)
	for {
		max := b.MaxActive.Load()
		if active <= max || b.MaxActive.CompareAndSwap(max, active) {
			return
		}
	}
}

func (b *Backend) noteSessionClosed() {
	b.SessionsClosed.Add(1)
	b.ActiveSessions.Add(-1)
}

func (b *Backend) noteCanceled(err error) {
	if errors.Is(err, context.DeadlineExceeded) {
		b.QueriesTimedOut.Add(1)
	} else {
		b.QueriesCanceled.Add(1)
	}
}

func backendForDSN(dsn string) (*Backend, string, error) {
	q, err := url.ParseQuery(dsn)
	if err != nil {
		return nil, "", fmt.Errorf("fakesnow: invalid DSN %q: %w", dsn, err)
	}
	id := q.Get("backend")
	token := q.Get("token")
	registryMu.Lock()
	b := registry[id]
	registryMu.Unlock()
	if b == nil {
		return nil, "", fmt.Errorf("fakesnow: unknown backend %q", id)
	}
	return b, token, nil
}

type driverImpl struct{}

func init() {
	sql.Register(DriverName, &driverImpl{})
}

func (d *driverImpl) Open(dsn string) (driver.Conn, error) {
	b, token, err := backendForDSN(dsn)
	if err != nil {
		return nil, err
	}
	b.noteSessionOpened()
	return &fakeConn{backend: b, token: token}, nil
}

type fakeConn struct {
	backend *Backend
	token   string
}

func (c *fakeConn) Prepare(string) (driver.Stmt, error) {
	return nil, driver.ErrSkip
}

func (c *fakeConn) Close() error {
	c.backend.noteSessionClosed()
	return nil
}

func (c *fakeConn) Begin() (driver.Tx, error) {
	return nil, driver.ErrSkip
}

// QueryContext implements driver.QueryerContext.
func (c *fakeConn) QueryContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.backend.QueriesStarted.Add(1)

	if !c.backend.TokenValid(c.token) {
		c.backend.AuthRejections.Add(1)
		return nil, &AuthError{Token: c.token}
	}

	switch {
	case strings.HasPrefix(query, "SLOW"):
		delay := c.backend.SlowDelay
		if delay <= 0 {
			delay = 5 * time.Second
		}
		if err := waitContext(ctx, delay); err != nil {
			c.backend.noteCanceled(err)
			return nil, err
		}
		return newRows(c, ctx, 1, 0), nil

	case strings.HasPrefix(query, "STREAM"):
		n := c.backend.StreamRows
		if n <= 0 {
			n = 50
		}
		return newRows(c, ctx, n, c.backend.StreamRowDelay), nil

	default:
		if delay := c.backend.QueryDelay; delay > 0 {
			if err := waitContext(ctx, delay); err != nil {
				c.backend.noteCanceled(err)
				return nil, err
			}
		}
		return newRows(c, ctx, 1, 0), nil
	}
}

func waitContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

type fakeRows struct {
	conn  *fakeConn
	ctx   context.Context
	cols  []string
	n     int
	idx   int
	delay time.Duration
}

func newRows(c *fakeConn, ctx context.Context, n int, delay time.Duration) *fakeRows {
	colCount := c.backend.RowColumns
	if colCount <= 0 {
		colCount = 2
	}
	cols := make([]string, colCount)
	for i := range cols {
		switch i {
		case 0:
			cols[i] = "name"
		case 1:
			cols[i] = "served_token"
		default:
			cols[i] = fmt.Sprintf("col_%d", i)
		}
	}
	return &fakeRows{
		conn:  c,
		ctx:   ctx,
		cols:  cols,
		n:     n,
		delay: delay,
	}
}

func (r *fakeRows) Columns() []string { return r.cols }

func (r *fakeRows) Close() error { return nil }

func (r *fakeRows) Next(dest []driver.Value) error {
	if r.idx >= r.n {
		return io.EOF
	}
	if r.delay > 0 {
		t := time.NewTimer(r.delay)
		select {
		case <-r.ctx.Done():
			t.Stop()
			r.conn.backend.noteCanceled(r.ctx.Err())
			return r.ctx.Err()
		case <-t.C:
		}
	}
	i := r.idx
	r.idx++
	r.conn.backend.RowsServed.Add(1)
	// Fill every column the driver reported. The first two carry the row id
	// and the serving token (used by assertions); remaining columns are empty
	// strings so real table hydrates scanning into sql.NullString succeed.
	for j := range dest {
		switch j {
		case 0:
			dest[j] = fmt.Sprintf("fake-row-%d", i)
		case 1:
			dest[j] = r.conn.token
		default:
			dest[j] = ""
		}
	}
	return nil
}

// OAuthServer is a controllable fake OAuth2 refresh-token endpoint.
type OAuthServer struct {
	*httptest.Server

	Backend *Backend

	mu     sync.Mutex
	issued int
	tokens []string

	// Count counts HTTP requests received.
	Count atomic.Int64
	// Started is closed once when the first request arrives.
	Started     chan struct{}
	startedOnce sync.Once

	// FailStatus, when non-zero, makes the endpoint respond with that HTTP
	// status instead of a token.
	FailStatus atomic.Int32
	// Gate, when non-nil, is waited on before every successful response;
	// tests use it to hold the refresh in flight and prove dedup.
	Gate <-chan struct{}
}

// NewOAuthServer starts a fake token endpoint that issues tokens sequentially
// from tokens (reusing the last value after exhaustion) and registers each
// issued token with backend. If tokens is empty it issues oauth-token-1, ...
func NewOAuthServer(backend *Backend, tokens ...string) *OAuthServer {
	o := &OAuthServer{
		Backend: backend,
		tokens:  tokens,
		Started: make(chan struct{}),
	}
	o.Server = httptest.NewServer(http.HandlerFunc(o.handle))
	return o
}

// SetFailStatus configures the HTTP status returned by the token endpoint
// (0 restores successful token issuance).
func (o *OAuthServer) SetFailStatus(status int) {
	o.FailStatus.Store(int32(status))
}

// SetGate installs a channel the handler waits on before responding.
func (o *OAuthServer) SetGate(gate <-chan struct{}) { o.Gate = gate }

func (o *OAuthServer) handle(w http.ResponseWriter, r *http.Request) {
	o.Count.Add(1)
	o.startedOnce.Do(func() { close(o.Started) })

	if o.Gate != nil {
		select {
		case <-o.Gate:
		case <-r.Context().Done():
			return
		}
	}

	if code := o.FailStatus.Load(); code != 0 {
		w.WriteHeader(int(code))
		_, _ = fmt.Fprint(w, `{"error":"invalid_grant","error_description":"fake refresh failed"}`)
		return
	}

	o.mu.Lock()
	var token string
	if len(o.tokens) > 0 {
		if o.issued >= len(o.tokens) {
			token = o.tokens[len(o.tokens)-1]
		} else {
			token = o.tokens[o.issued]
		}
		o.issued++
	} else {
		o.issued++
		token = fmt.Sprintf("oauth-token-%d", o.issued)
	}
	o.mu.Unlock()

	if o.Backend != nil {
		o.Backend.SetTokens(token)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": token,
		"token_type":   "bearer",
		"expires_in":   3600,
	})
}

// RefreshFunc returns a session.TokenRefresher-compatible function that calls
// this fake endpoint with the OAuth refresh-token grant.
func (o *OAuthServer) RefreshFunc(ctx context.Context) (string, error) {
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", "fake-refresh-token")
	form.Set("redirect_uri", "https://example.invalid/callback")

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.URL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("oauth request could not be created: %w", err)
	}
	req.SetBasicAuth("fake-client-id", "fake-client-secret")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded;charset=UTF-8")

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("oauth request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("response status code: %s: %s", resp.Status, http.StatusText(resp.StatusCode))
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("oauth response body could not be read: %w", err)
	}
	var result struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return "", fmt.Errorf("oauth response JSON could not be parsed: %w", err)
	}
	if result.AccessToken == "" {
		return "", errors.New("oauth response contained no access_token")
	}
	return result.AccessToken, nil
}
