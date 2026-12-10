package session

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/turbot/steampipe-plugin-snowflake/snowflake/session/fakesnow"
)

// TestAcceptanceTokenExpiryRecoveryWithinTwoSeconds verifies the headline
// recovery contract: once a token failure is observed, the next query is
// served with a freshly refreshed token within 2 seconds, exactly one OAuth
// refresh request is made, and a replacement session is established.
func TestAcceptanceTokenExpiryRecoveryWithinTwoSeconds(t *testing.T) {
	b := fakesnow.NewBackend("tok-v1")
	oauth := fakesnow.NewOAuthServer(b, "tok-v2")
	defer oauth.Close()
	mgr := newTestManager(t, b, "tok-v1", nil,
		WithTokenRefresher(oauth.RefreshFunc),
		WithRecoveryTimeout(5*time.Second),
	)

	ctx := context.Background()
	if _, token := queryToken(t, ctx, mgr, "SHOW DATABASES"); token != "tok-v1" {
		t.Fatalf("warmup served token = %q, want tok-v1", token)
	}
	sessionsBeforeRecovery := b.Counters().SessionsOpened

	// Simulate the access token expiring: v1 is rejected by the fake
	// Snowflake backend. The OAuth endpoint, when refreshed, issues v2 and
	// registers it with the same backend (a coordinated local fake service).
	b.Expire("tok-v1")

	start := time.Now()
	rows, err := mgr.QueryContext(ctx, "SHOW DATABASES")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("query after token expiry failed (expected automatic recovery): %v", err)
	}
	var name, token string
	func() {
		defer func() { _ = rows.Close() }()
		name, token, err = scanToken(rows)
	}()
	if err != nil {
		t.Fatalf("scan recovered rows: %v", err)
	}
	if token != "tok-v2" {
		t.Fatalf("recovered query served token = %q (%s), want tok-v2", token, name)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("token recovery took %s; acceptance budget is 2s", elapsed)
	}
	t.Logf("PASS token-expiry recovery end-to-end in %s (row=%s served_by=%s)", elapsed, name, token)

	st := mgr.Stats()
	if st.RefreshCalls != 1 || st.Recoveries != 1 || st.Retries != 1 || st.AuthFailures != 1 {
		t.Fatalf("unexpected recovery stats: %+v", st)
	}
	if got := oauth.Count.Load(); got != 1 {
		t.Fatalf("expected exactly 1 OAuth refresh HTTP request, got %d", got)
	}
	if c := b.Counters(); c.SessionsOpened <= sessionsBeforeRecovery {
		t.Fatalf("expected a replacement session after refresh: opened before=%d after=%d",
			sessionsBeforeRecovery, c.SessionsOpened)
	}
}

// TestAcceptanceConcurrentRefreshDedup verifies the no-refresh-storm contract:
// a burst of concurrent queries hitting an expired token coalesces onto a
// single refresh, including a second wave that arrives while the refresh is
// deliberately held in flight.
func TestAcceptanceConcurrentRefreshDedup(t *testing.T) {
	b := fakesnow.NewBackend("tok-v1")
	releaseRefresh := make(chan struct{})
	oauth := fakesnow.NewOAuthServer(b, "tok-burst")
	oauth.SetGate(releaseRefresh)
	defer oauth.Close()
	mgr := newTestManager(t, b, "tok-v1", nil,
		WithTokenRefresher(oauth.RefreshFunc),
	)

	ctx := context.Background()
	queryToken(t, ctx, mgr, "SHOW DATABASES") // warm the pooled session
	b.Expire("tok-v1")

	const wave1, wave2 = 20, 10
	const total = wave1 + wave2

	var wg sync.WaitGroup
	errCh := make(chan error, total)
	tokenCh := make(chan string, total)
	barrier := make(chan struct{})

	launch := func() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-barrier
			qctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			rows, err := mgr.QueryContext(qctx, "SHOW DATABASES")
			if err != nil {
				errCh <- err
				return
			}
			defer func() { _ = rows.Close() }()
			_, served, scanErr := scanToken(rows)
			if scanErr != nil {
				errCh <- scanErr
				return
			}
			tokenCh <- served
		}()
	}

	for i := 0; i < wave1; i++ {
		launch()
	}
	close(barrier) // release wave 1 simultaneously

	// Wait until the single leader has entered the refresh endpoint and is
	// blocked on the gate.
	select {
	case <-oauth.Started:
	case <-time.After(2 * time.Second):
		t.Fatal("refresh leader never reached the OAuth endpoint")
	}
	// Let wave 1 pile onto the in-flight recovery flight.
	time.Sleep(150 * time.Millisecond)

	// Wave 2 arrives DURING the refresh and must join the same refresh.
	for i := 0; i < wave2; i++ {
		launch()
	}
	time.Sleep(150 * time.Millisecond)

	close(releaseRefresh) // let the single refresh complete

	if !waitGroupTimeout(&wg, 10*time.Second) {
		t.Fatal("concurrent recovery queries hung")
	}
	close(errCh)
	close(tokenCh)

	for err := range errCh {
		if err != nil {
			t.Fatalf("concurrent query failed: %v", err)
		}
	}
	served := make([]string, 0, total)
	for tok := range tokenCh {
		served = append(served, tok)
	}
	if len(served) != total {
		t.Fatalf("expected %d successful token results, got %d", total, len(served))
	}
	for i, tok := range served {
		if tok != "tok-burst" {
			t.Fatalf("query %d served by token %q, want tok-burst", i, tok)
		}
	}

	if got := oauth.Count.Load(); got != 1 {
		t.Fatalf("refresh storm detected: %d OAuth requests for %d concurrent queries", got, total)
	}
	st := mgr.Stats()
	if st.RefreshCalls != 1 || st.Recoveries != 1 {
		t.Fatalf("expected exactly one coalesced recovery (refresh=%d recoveries=%d)",
			st.RefreshCalls, st.Recoveries)
	}
	t.Logf("PASS %d concurrent expired-token queries coalesced into 1 refresh; all served by tok-burst", total)
}

// TestAcceptanceCancellationReuseFiftyCycles verifies the session-reuse
// contract under a single-connection pool (MaxOpenConns=1): 50 interleaved
// cancel/timeout + normal cycles all complete, each canceled query releases
// the session within the 1s reuse bound, and the same physical fake session
// is reused throughout (no leaked/occupied connection).
func TestAcceptanceCancellationReuseFiftyCycles(t *testing.T) {
	b := fakesnow.NewBackend("tok-1")
	b.QueryDelay = time.Millisecond
	b.StreamRows = 20
	b.StreamRowDelay = 2 * time.Millisecond

	mgr := newTestManager(t, b, "tok-1", func(db *sql.DB) {
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
	})

	ctx := context.Background()
	if _, token := queryToken(t, ctx, mgr, "SHOW DATABASES"); token != "tok-1" {
		t.Fatalf("warmup token = %q", token)
	}
	sessionsAfterWarmup := b.Counters().SessionsOpened

	var maxReuseLatency time.Duration
	for cycle := 0; cycle < 50; cycle++ {
		switch cycle % 3 {
		case 0:
			// Cancel a slow query while it is executing before first row.
			qctx, cancel := context.WithCancel(ctx)
			go func() {
				time.Sleep(2 * time.Millisecond)
				cancel()
			}()
			_, err := mgr.QueryContext(qctx, "SLOW big query")
			cancel()
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cycle %d (query cancel): want context.Canceled, got %v", cycle, err)
			}

		case 1:
			// Cancel while a large result set is streaming.
			qctx, cancel := context.WithCancel(ctx)
			rows, err := mgr.QueryContext(qctx, "STREAM big result")
			if err != nil {
				cancel()
				t.Fatalf("cycle %d (stream start): %v", cycle, err)
			}
			go func() {
				time.Sleep(5 * time.Millisecond)
				cancel()
			}()
			rowCount := 0
			for rows.Next() {
				rowCount++
			}
			streamErr := rows.Err()
			_ = rows.Close()
			cancel()
			if !errors.Is(streamErr, context.Canceled) {
				t.Fatalf("cycle %d (stream cancel): want context.Canceled, got %v (rows consumed=%d)",
					cycle, streamErr, rowCount)
			}

		case 2:
			// Deadline expiry on a slow query is the timeout analogue.
			qctx, cancel := context.WithTimeout(ctx, 2*time.Millisecond)
			_, err := mgr.QueryContext(qctx, "SLOW big query")
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("cycle %d (timeout): want context.DeadlineExceeded, got %v", cycle, err)
			}
		}

		// The session must be immediately reusable for a normal query; the
		// acceptance bound is 1 second from cancellation to reuse.
		reuseStart := time.Now()
		rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, token := queryToken(t, rctx, mgr, "SHOW DATABASES")
		cancel()
		reuseLatency := time.Since(reuseStart)
		if token != "tok-1" {
			t.Fatalf("cycle %d reuse query token = %q", cycle, token)
		}
		if reuseLatency > time.Second {
			t.Fatalf("cycle %d: session reuse took %s, exceeding 1s bound", cycle, reuseLatency)
		}
		if reuseLatency > maxReuseLatency {
			maxReuseLatency = reuseLatency
		}
	}

	c := b.Counters()
	if c.SessionsOpened != sessionsAfterWarmup {
		t.Fatalf("single session was not reused across cycles: sessions opened after warmup=%d, total opened=%d",
			sessionsAfterWarmup, c.SessionsOpened)
	}
	if c.ActiveSessions != 1 {
		t.Fatalf("expected exactly 1 active session at end, got %d", c.ActiveSessions)
	}
	t.Logf("PASS 50 cancel/timeout+normal cycles all completed; max measured reuse latency=%s; "+
		"canceled queries=%d timed-out=%d total queries=%d sessions opened=%d",
		maxReuseLatency, c.QueriesCanceled, c.QueriesTimedOut, c.QueriesStarted, c.SessionsOpened)
}

// runMix executes n concurrent queries of which the first canceled are
// canceled after cancelAfter; the rest run a normal one-row query and drain it.
// It returns sorted per-query completion latencies.
func runMix(t *testing.T, mgr *Manager, n, canceled int, cancelAfter time.Duration) []time.Duration {
	t.Helper()
	var wg sync.WaitGroup
	latencies := make([]time.Duration, n)
	errs := make([]error, n)

	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			start := time.Now()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			if i < canceled {
				time.AfterFunc(cancelAfter, cancel)
				_, err := mgr.QueryContext(ctx, "SLOW")
				latencies[i] = time.Since(start)
				errs[i] = err
				return
			}

			rows, err := mgr.QueryContext(ctx, "NORMAL")
			if err != nil {
				latencies[i] = time.Since(start)
				errs[i] = err
				return
			}
			_, _, scanErr := scanToken(rows)
			_ = rows.Close()
			latencies[i] = time.Since(start)
			errs[i] = scanErr
		}(i)
	}

	if !waitGroupTimeout(&wg, 15*time.Second) {
		t.Fatal("concurrent mix hung")
	}

	canceledOK, normalOK := 0, 0
	for i := 0; i < n; i++ {
		if i < canceled {
			if errors.Is(errs[i], context.Canceled) {
				canceledOK++
			} else {
				t.Errorf("canceled query #%d returned %v, want context.Canceled", i, errs[i])
			}
		} else if errs[i] != nil {
			t.Errorf("normal query #%d failed: %v", i, errs[i])
		} else {
			normalOK++
		}
	}
	if canceledOK != canceled || normalOK != n-canceled {
		t.Fatalf("mix outcome mismatch: canceled=%d/%d normal=%d/%d", canceledOK, canceled, normalOK, n-canceled)
	}
	return sortDurations(latencies)
}

// TestPerformanceBudget20ConcurrentWith5Canceled encodes the performance
// acceptance budget: 20 concurrent queries on one cached connection (5 of
// them canceled) must complete with P95 <= 800ms and P99 <= 1500ms. It runs
// against both the default pool and a constrained 4-connection pool to prove
// cancellation-driven release prevents queue buildup.
func TestPerformanceBudget20ConcurrentWith5Canceled(t *testing.T) {
	const n, canceled = 20, 5

	cases := []struct {
		name string
		tune func(*sql.DB)
	}{
		{"default-pool", nil},
		{"max-open-conns-4", func(db *sql.DB) { db.SetMaxOpenConns(4) }},
		{"max-open-conns-1", func(db *sql.DB) { db.SetMaxOpenConns(1) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := fakesnow.NewBackend("tok-perf")
			b.QueryDelay = 3 * time.Millisecond
			mgr := newTestManager(t, b, "tok-perf", tc.tune)

			wallStart := time.Now()
			sorted := runMix(t, mgr, n, canceled, 5*time.Millisecond)
			wall := time.Since(wallStart)

			p50 := percentile(sorted, 0.50)
			p95 := percentile(sorted, 0.95)
			p99 := percentile(sorted, 0.99)
			max := sorted[len(sorted)-1]
			t.Logf("PERF[%s] wall=%s p50=%s p95=%s p99=%s max=%s (budget p95<=800ms p99<=1500ms)",
				tc.name, wall, p50, p95, p99, max)

			if p95 > 800*time.Millisecond {
				t.Errorf("P95 completion %s exceeds 800ms budget", p95)
			}
			if p99 > 1500*time.Millisecond {
				t.Errorf("P99 completion %s exceeds 1500ms budget", p99)
			}
			if st := mgr.Stats(); st.RefreshCalls != 0 || st.AuthFailures != 0 {
				t.Errorf("canceled mix must not trigger auth recovery: %+v", st)
			}
		})
	}
}

// TestManagerDoesNotSerializeNormalQueries proves the manager adds no global
// query lock: 16 concurrent 30ms queries against an unlimited pool finish in
// roughly one latency window rather than 16 serial windows.
func TestManagerDoesNotSerializeNormalQueries(t *testing.T) {
	b := fakesnow.NewBackend("tok-parallel")
	b.QueryDelay = 30 * time.Millisecond
	mgr := newTestManager(t, b, "tok-parallel", nil)

	const n = 16
	var wg sync.WaitGroup
	start := time.Now()
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rows, err := mgr.QueryContext(context.Background(), "NORMAL")
			if err != nil {
				t.Errorf("query %d: %v", i, err)
				return
			}
			defer func() { _ = rows.Close() }()
			if _, _, err := scanToken(rows); err != nil {
				t.Errorf("query %d scan: %v", i, err)
			}
		}(i)
	}
	if !waitGroupTimeout(&wg, 10*time.Second) {
		t.Fatal("parallel queries hung")
	}
	elapsed := time.Since(start)
	// Serial execution would take ~480ms plus overhead; parallel should be
	// one 30ms window plus scheduling margin.
	if elapsed > 250*time.Millisecond {
		t.Fatalf("concurrent queries appear serialized: %d x 30ms took %s", n, elapsed)
	}
	t.Logf("PASS %d parallel 30ms queries completed in %s (no manager-wide serialization)", n, elapsed)
}

// TestQueryContextHonorsPreCanceledContext ensures a query with an already
// canceled context returns immediately without touching the driver/recovery.
func TestQueryContextHonorsPreCanceledContext(t *testing.T) {
	b, mgr := newEnv(t, "tok-1")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	_, err := mgr.QueryContext(ctx, "NORMAL")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("pre-canceled query took %s", elapsed)
	}
	if c := b.Counters(); c.QueriesStarted != 0 {
		t.Fatalf("driver should not be invoked for pre-canceled ctx, counters=%+v", c)
	}
}
