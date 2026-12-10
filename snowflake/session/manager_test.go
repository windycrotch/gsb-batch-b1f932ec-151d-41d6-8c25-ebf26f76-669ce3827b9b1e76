package session

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/turbot/steampipe-plugin-snowflake/snowflake/session/fakesnow"
)

// fakeAuthClassifier is the deterministic classifier used by most session
// tests: it recognizes the concrete injected fake auth error.
func fakeAuthClassifier(err error) bool {
	var ae *fakesnow.AuthError
	return errors.As(err, &ae)
}

// newTestManager builds a Manager backed by a fake backend. tuneDB may adjust
// pool settings (e.g. SetMaxOpenConns) before the DB is used.
func newTestManager(t *testing.T, b *fakesnow.Backend, initialToken string, tuneDB func(*sql.DB), opts ...Option) *Manager {
	t.Helper()
	factory := func(_ context.Context, token string) (QueryExecutor, error) {
		db, err := b.OpenDB(token)
		if err != nil {
			return nil, err
		}
		if tuneDB != nil {
			tuneDB(db)
		}
		return db, nil
	}
	allOpts := []Option{
		WithInitialToken(initialToken),
		WithAuthClassifier(fakeAuthClassifier),
	}
	allOpts = append(allOpts, opts...)
	mgr := New(factory, allOpts...)
	t.Cleanup(func() { _ = mgr.Close() })
	return mgr
}

func newEnv(t *testing.T, initialToken string, opts ...Option) (*fakesnow.Backend, *Manager) {
	t.Helper()
	b := fakesnow.NewBackend(initialToken)
	return b, newTestManager(t, b, initialToken, nil, opts...)
}

// scanToken reads the single fake row produced by NORMAL/SLOW queries.
func scanToken(rows *sql.Rows) (name, servedToken string, err error) {
	if !rows.Next() {
		if e := rows.Err(); e != nil {
			return "", "", e
		}
		return "", "", errors.New("expected one row, got none")
	}
	if err := rows.Scan(&name, &servedToken); err != nil {
		return "", "", err
	}
	if rows.Next() {
		return "", "", errors.New("expected exactly one row")
	}
	if err := rows.Err(); err != nil {
		return "", "", err
	}
	return name, servedToken, nil
}

func queryToken(t *testing.T, ctx context.Context, mgr *Manager, query string) (name, token string) {
	t.Helper()
	rows, err := mgr.QueryContext(ctx, query)
	if err != nil {
		t.Fatalf("QueryContext(%q) unexpected error: %v", query, err)
	}
	defer func() { _ = rows.Close() }()
	name, token, err = scanToken(rows)
	if err != nil {
		t.Fatalf("scan %q: %v", query, err)
	}
	return name, token
}

// waitGroupTimeout waits for wg or times out; returns false on timeout so a
// hung concurrency test fails loudly instead of blocking the suite.
func waitGroupTimeout(wg *sync.WaitGroup, timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	k := int(math.Ceil(p * float64(len(sorted))))
	if k < 1 {
		k = 1
	}
	if k > len(sorted) {
		k = len(sorted)
	}
	return sorted[k-1]
}

func sortDurations(d []time.Duration) []time.Duration {
	out := append([]time.Duration(nil), d...)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func TestNormalQuery(t *testing.T) {
	b, mgr := newEnv(t, "tok-1")
	ctx := context.Background()

	name, token := queryToken(t, ctx, mgr, "SHOW DATABASES")
	if token != "tok-1" {
		t.Fatalf("served token = %q, want tok-1", token)
	}
	if name != "fake-row-0" {
		t.Fatalf("name = %q, want fake-row-0", name)
	}

	st := mgr.Stats()
	if st.Queries != 1 || st.AuthFailures != 0 || st.Recoveries != 0 || st.RefreshCalls != 0 || st.Retries != 0 {
		t.Fatalf("unexpected manager stats after normal query: %+v", st)
	}
	c := b.Counters()
	if c.QueriesStarted != 1 || c.AuthRejections != 0 || c.SessionsOpened != 1 {
		t.Fatalf("unexpected backend counters: %+v", c)
	}
}

func TestDefaultAuthErrorClassifier(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"canceled", context.Canceled, false},
		{"deadline", context.DeadlineExceeded, false},
		{"unrelated", errors.New("connection reset by peer"), false},
		{"fake auth", &fakesnow.AuthError{Token: "x"}, true},
		{"snowflake code text", errors.New("390113 (08001): Token is invalid"), true},
		{"http 401", errors.New("response status code: 401: Unauthorized"), true},
		{"wrapped session expired", fmt.Errorf("query failed: %w", errors.New("session has expired")), true},
		{"sentinel", ErrCredentialsExpired, true},
		{"oauth marker", errors.New("oauth access token expired"), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DefaultAuthErrorClassifier(tc.err); got != tc.want {
				t.Fatalf("DefaultAuthErrorClassifier(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestCloseThenQueryReestablishesSession(t *testing.T) {
	b, mgr := newEnv(t, "tok-1")
	ctx := context.Background()

	if _, token := queryToken(t, ctx, mgr, "SHOW DATABASES"); token != "tok-1" {
		t.Fatalf("warmup token = %q", token)
	}
	openedBeforeClose := b.Counters().SessionsOpened

	if err := mgr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if closed := b.Counters().SessionsClosed; closed < 1 {
		t.Fatalf("expected the cached fake session to be closed, closed=%d", closed)
	}

	// The requirement: after the connection is closed, a query must rebuild
	// a session instead of reusing the closed handle.
	name, token := queryToken(t, ctx, mgr, "SHOW SCHEMAS")
	if token != "tok-1" || name != "fake-row-0" {
		t.Fatalf("post-close query got name=%q token=%q", name, token)
	}
	c := b.Counters()
	if c.SessionsOpened <= openedBeforeClose {
		t.Fatalf("expected a new session after Close: opened before=%d after=%d", openedBeforeClose, c.SessionsOpened)
	}
	if c.ActiveSessions < 1 {
		t.Fatalf("expected an active session after re-establishment, active=%d", c.ActiveSessions)
	}

	// Close must be idempotent.
	if err := mgr.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestRefreshFailureReturnsExplicitErrorAndConsistentState(t *testing.T) {
	b := fakesnow.NewBackend("tok-1")
	oauth := fakesnow.NewOAuthServer(b, "tok-2")
	defer oauth.Close()
	mgr := newTestManager(t, b, "tok-1", nil, WithTokenRefresher(oauth.RefreshFunc))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Warm up the cached session with the initial token (no OAuth call).
	queryToken(t, ctx, mgr, "SELECT 1")
	b.Expire("tok-1")

	// Refresh endpoint fails explicitly with HTTP 500.
	oauth.SetFailStatus(500)
	start := time.Now()
	rows, err := mgr.QueryContext(ctx, "SHOW DATABASES")
	elapsed := time.Since(start)
	if rows != nil {
		_ = rows.Close()
	}
	if err == nil {
		t.Fatal("expected refresh failure to surface as an error")
	}
	var recErr *RecoveryError
	if !errors.As(err, &recErr) {
		t.Fatalf("expected *RecoveryError, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "500") {
		t.Fatalf("error should describe the HTTP 500 failure, got: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("failed refresh hung for %s", elapsed)
	}

	st := mgr.Stats()
	if st.RefreshCalls != 1 || st.Recoveries != 1 || st.Retries != 0 {
		t.Fatalf("unexpected stats after failed refresh: %+v", st)
	}
	if got := mgr.CurrentToken(); got != "tok-1" {
		t.Fatalf("token cache must not retain a half-updated token, got %q", got)
	}
	if b.Counters().AuthRejections == 0 {
		t.Fatal("expected the expired token to be rejected by the fake backend")
	}

	// Endpoint recovers: the manager must be usable again and perform a new
	// coalesced refresh rather than being stuck in a half-initialized state.
	oauth.SetFailStatus(0)
	_, token := queryToken(t, ctx, mgr, "SHOW DATABASES")
	if token != "tok-2" {
		t.Fatalf("recovery after endpoint restoration used token %q, want tok-2", token)
	}
	st = mgr.Stats()
	if st.RefreshCalls != 2 || st.Recoveries != 2 || st.Retries != 1 {
		t.Fatalf("unexpected stats after successful retry: %+v", st)
	}
	if got := oauth.Count.Load(); got != 2 {
		t.Fatalf("expected 2 OAuth HTTP requests (one failed, one ok), got %d", got)
	}
}

func TestRefreshFailureUnreachableEndpoint(t *testing.T) {
	b := fakesnow.NewBackend("tok-1")
	oauth := fakesnow.NewOAuthServer(b)
	oauth.Close() // endpoint now unreachable
	mgr := newTestManager(t, b, "tok-1", nil, WithTokenRefresher(oauth.RefreshFunc))

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	b.Expire("tok-1")
	start := time.Now()
	_, err := mgr.QueryContext(ctx, "SHOW DATABASES")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected error from unreachable refresh endpoint")
	}
	var recErr *RecoveryError
	if !errors.As(err, &recErr) {
		t.Fatalf("expected *RecoveryError, got %T: %v", err, err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("unreachable refresh path hung for %s: %v", elapsed, err)
	}
	t.Logf("unreachable refresh failed explicitly after %s: %v", elapsed, err)
}
