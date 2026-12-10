package snowflake

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	gosnowflake "github.com/snowflakedb/gosnowflake"
	"github.com/turbot/steampipe-plugin-sdk/v6/connection"
	"github.com/turbot/steampipe-plugin-sdk/v6/plugin"
	"github.com/turbot/steampipe-plugin-sdk/v6/plugin/context_key"

	"github.com/turbot/steampipe-plugin-snowflake/snowflake/session/fakesnow"
)

func strPtr(s string) *string { return &s }

// overrideFakeOpener routes the production sql.Open("snowflake", dsn)
// indirection to the hermetic fake driver, extracting the token the real DSN
// carries so the fake backend can validate it.
func overrideFakeOpener(t *testing.T, b *fakesnow.Backend) {
	t.Helper()
	original := openSnowflakeDB
	openSnowflakeDB = func(dsn string) (*sql.DB, error) {
		token := ""
		if _, query, ok := strings.Cut(dsn, "?"); ok {
			if values, err := url.ParseQuery(query); err == nil {
				token = values.Get("token")
			}
		}
		return b.OpenDB(token)
	}
	t.Cleanup(func() { openSnowflakeDB = original })
}

func newConnectQueryData(t *testing.T, cfg snowflakeConfig) *plugin.QueryData {
	t.Helper()
	cache, err := connection.NewConnectionCache("connect-acceptance", 1000)
	if err != nil {
		t.Fatalf("NewConnectionCache: %v", err)
	}
	conn := &plugin.Connection{Name: "connect-acceptance"}
	conn.SetConfig(cfg)
	return &plugin.QueryData{Connection: conn, ConnectionCache: cache}
}

func scanWiringToken(t *testing.T, rows *sql.Rows) (string, string, error) {
	t.Helper()
	if !rows.Next() {
		return "", "", rows.Err()
	}
	var name, token string
	if err := rows.Scan(&name, &token); err != nil {
		return "", "", err
	}
	return name, token, nil
}

// TestConnectWiringTokenRecoveryAndDedup exercises the real connect() path
// (config resolution, the real OAuth refresh HTTP helper, the real Snowflake
// error classifier and the SDK ConnectionCache) against the local fake
// service. It proves the plugin-level wiring delivers the same guarantees as
// the session package tests.
func TestConnectWiringTokenRecoveryAndDedup(t *testing.T) {
	b := fakesnow.NewBackend("wire-v1")
	// First issuance answers the initial connect-time exchange; the second
	// answers the single coalesced runtime refresh.
	oauth := fakesnow.NewOAuthServer(b, "wire-v1", "wire-v2")
	defer oauth.Close()
	overrideFakeOpener(t, b)

	cfg := snowflakeConfig{
		Account:           strPtr("fake-account"),
		User:              strPtr("fake-user"),
		OAuthRefreshToken: strPtr("refresh-secret"),
		OAuthClientID:     strPtr("fake-client-id"),
		OAuthClientSecret: strPtr("fake-client-secret"),
		OAuthEndpoint:     strPtr(oauth.URL),
		OAuthRedirectURL:  strPtr("https://example.invalid/callback"),
	}
	d := newConnectQueryData(t, cfg)
	ctx := context.Background()

	mgr, err := connect(ctx, d)
	if err != nil {
		t.Fatalf("connect failed: %v", err)
	}
	if got := oauth.Count.Load(); got != 1 {
		t.Fatalf("initial connect should perform exactly 1 OAuth exchange, got %d", got)
	}

	rows, err := mgr.QueryContext(ctx, "SHOW DATABASES")
	if err != nil {
		t.Fatalf("initial query: %v", err)
	}
	name, token, err := scanWiringToken(t, rows)
	_ = rows.Close()
	if err != nil {
		t.Fatalf("scan initial row: %v", err)
	}
	if token != "wire-v1" {
		t.Fatalf("initial query served by %q (row %q), want wire-v1", token, name)
	}

	// A second connect call with the same QueryData must hit the cache and
	// return the same manager (no second initial token exchange).
	cached, err := connect(ctx, d)
	if err != nil {
		t.Fatalf("cached connect failed: %v", err)
	}
	if cached != mgr {
		t.Fatal("connect did not return the cached *session.Manager")
	}
	if got := oauth.Count.Load(); got != 1 {
		t.Fatalf("cache-hit connect triggered OAuth, count=%d", got)
	}

	// Expire the access token and burst concurrent queries through the real
	// wired manager: exactly one additional refresh may occur.
	b.Expire("wire-v1")
	const n = 12
	var wg sync.WaitGroup
	errCh := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			qctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			r, qerr := mgr.QueryContext(qctx, "SHOW DATABASES")
			if qerr != nil {
				errCh <- fmt.Errorf("query %d: %w", i, qerr)
				return
			}
			defer func() { _ = r.Close() }()
			_, served, scanErr := scanWiringToken(t, r)
			if scanErr != nil {
				errCh <- fmt.Errorf("query %d scan: %w", i, scanErr)
				return
			}
			if served != "wire-v2" {
				errCh <- fmt.Errorf("query %d served by %q, want wire-v2", i, served)
			}
		}(i)
	}

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("wired concurrent recovery queries hung")
	}
	close(errCh)
	for e := range errCh {
		if e != nil {
			t.Fatal(e)
		}
	}

	if got := oauth.Count.Load(); got != 2 {
		t.Fatalf("expected 2 total OAuth requests (1 initial + 1 coalesced refresh), got %d", got)
	}
	st := mgr.Stats()
	if st.RefreshCalls != 1 || st.Recoveries != 1 || st.Retries < 1 {
		t.Fatalf("unexpected wired manager stats: %+v", st)
	}
	t.Logf("PASS connect wiring: 12 concurrent expired queries recovered with 1 refresh; total OAuth requests=2")
}

// TestConnectWiringCloseReestablishes verifies the plugin-cached manager
// rebuilds a session after Close instead of reusing a closed handle, through
// the real connect factory/DSN path.
func TestConnectWiringCloseReestablishes(t *testing.T) {
	b := fakesnow.NewBackend("wire-close-v1")
	oauth := fakesnow.NewOAuthServer(b, "wire-close-v1")
	defer oauth.Close()
	overrideFakeOpener(t, b)

	cfg := snowflakeConfig{
		Account:           strPtr("fake-account"),
		User:              strPtr("fake-user"),
		OAuthRefreshToken: strPtr("refresh-secret"),
		OAuthEndpoint:     strPtr(oauth.URL),
	}
	d := newConnectQueryData(t, cfg)
	ctx := context.Background()

	mgr, err := connect(ctx, d)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	rows, err := mgr.QueryContext(ctx, "SHOW WAREHOUSES")
	if err != nil {
		t.Fatalf("initial query: %v", err)
	}
	if _, token, err := scanWiringToken(t, rows); err != nil || token != "wire-close-v1" {
		_ = rows.Close()
		t.Fatalf("initial query token=%q err=%v", token, err)
	}
	_ = rows.Close()

	openedBeforeClose := b.Counters().SessionsOpened
	if err := mgr.Close(); err != nil {
		t.Fatalf("manager Close: %v", err)
	}
	if closed := b.Counters().SessionsClosed; closed < 1 {
		t.Fatalf("expected underlying fake session closed, got %d", closed)
	}

	// Query after close: the manager must call the factory again and open a
	// fresh fake session (the overridden opener builds a new *sql.DB).
	rows, err = mgr.QueryContext(ctx, "SHOW WAREHOUSES")
	if err != nil {
		t.Fatalf("post-close query should re-establish session: %v", err)
	}
	_, token, err := scanWiringToken(t, rows)
	_ = rows.Close()
	if err != nil {
		t.Fatalf("post-close scan: %v", err)
	}
	if token != "wire-close-v1" {
		t.Fatalf("post-close token=%q", token)
	}
	if c := b.Counters(); c.SessionsOpened <= openedBeforeClose {
		t.Fatalf("expected new session after Close: before=%d after=%d",
			openedBeforeClose, c.SessionsOpened)
	}
	t.Log("PASS connect wiring: query after Close re-established a new session")
}

// TestConnectWiringTableHydrateEndToEnd drives a real table list hydrate
// (listSnowflakeDatabases, the SHOW DATABASES translation) through the
// cached manager and the fake driver, including the hydrate's exact 12-column
// Scan order and StreamListItem callback, then verifies recovery across a
// token expiry on a second hydrate call.
func TestConnectWiringTableHydrateEndToEnd(t *testing.T) {
	b := fakesnow.NewBackend("table-v1")
	b.RowColumns = 12 // match the 12 sql.NullString targets in listSnowflakeDatabases
	oauth := fakesnow.NewOAuthServer(b, "table-v1", "table-v2")
	defer oauth.Close()
	overrideFakeOpener(t, b)

	cfg := snowflakeConfig{
		Account:           strPtr("fake-account"),
		User:              strPtr("fake-user"),
		OAuthRefreshToken: strPtr("refresh-secret"),
		OAuthEndpoint:     strPtr(oauth.URL),
	}
	d := newConnectQueryData(t, cfg)

	var streamMu sync.Mutex
	var streamed []Database
	d.StreamListItem = func(_ context.Context, items ...interface{}) {
		for _, item := range items {
			if db, ok := item.(Database); ok {
				streamMu.Lock()
				streamed = append(streamed, db)
				streamMu.Unlock()
			}
		}
	}

	// Table hydrates call plugin.Logger(ctx) unconditionally; attach a null
	// logger exactly as the SDK does for real query contexts.
	ctx := context.WithValue(context.Background(), context_key.Logger, hclog.NewNullLogger())

	if _, err := listSnowflakeDatabases(ctx, d, nil); err != nil {
		t.Fatalf("first listSnowflakeDatabases hydrate failed: %v", err)
	}
	streamMu.Lock()
	if len(streamed) != 1 {
		streamMu.Unlock()
		t.Fatalf("expected 1 streamed Database, got %d", len(streamed))
	}
	if !streamed[0].Name.Valid || streamed[0].Name.String != "table-v1" {
		streamMu.Unlock()
		t.Fatalf("streamed Database.Name = %+v, want table-v1 (2nd scanned column)", streamed[0].Name)
	}
	streamMu.Unlock()

	// Expire the token and run the same table hydrate again: the cached
	// manager must refresh once and the hydrate must stream the new token.
	b.Expire("table-v1")
	streamMu.Lock()
	streamed = nil
	streamMu.Unlock()

	if _, err := listSnowflakeDatabases(ctx, d, nil); err != nil {
		t.Fatalf("recovery listSnowflakeDatabases hydrate failed: %v", err)
	}
	streamMu.Lock()
	if len(streamed) != 1 || !streamed[0].Name.Valid || streamed[0].Name.String != "table-v2" {
		streamMu.Unlock()
		t.Fatalf("post-recovery streamed rows = %+v, want Name=table-v2", streamed)
	}
	streamMu.Unlock()

	if got := oauth.Count.Load(); got != 2 {
		t.Fatalf("expected 2 OAuth requests (initial + one recovery), got %d", got)
	}
	t.Log("PASS real listSnowflakeDatabases hydrate streamed rows before and after token recovery")
}

// TestClassifySnowflakeAuthError covers the production classifier including
// real gosnowflake.SnowflakeError codes and cancellation exclusion.
func TestClassifySnowflakeAuthError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"canceled", context.Canceled, false},
		{"deadline", context.DeadlineExceeded, false},
		{"session gone code", &gosnowflake.SnowflakeError{Number: gosnowflake.ErrSessionGone, Message: "session gone"}, true},
		{"token invalid code", &gosnowflake.SnowflakeError{Number: 390113, SQLState: "08001", Message: "Token is invalid"}, true},
		{"unrelated snowflake code", &gosnowflake.SnowflakeError{Number: 1003, Message: "SQL compilation error"}, false},
		{"plain network error", errors.New("read tcp: connection reset"), false},
		{"fake auth error text", &fakesnow.AuthError{Token: "x"}, true},
		{"wrapped oauth 401", fmt.Errorf("post query: %w", errors.New("response status code: 401: Unauthorized")), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifySnowflakeAuthError(tc.err); got != tc.want {
				t.Fatalf("classifySnowflakeAuthError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
