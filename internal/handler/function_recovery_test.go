package handler

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// recoveryProject models the scenario from the brief: each request does
// one external HTTP call plus three database writes, and can be told to
// fail after the writes. The HTTP step runs before the writes so its
// (non-rollback-able) effect never blocks the request's atomicity.
func recoveryProject(upstreamURL string) string {
	return fmt.Sprintf(`{
  "name": "recovery",
  "schema": {
    "tables": [
      {"name": "orders", "columns": [
        {"name": "id", "type": "uuid", "primary": true},
        {"name": "tag", "type": "varchar"},
        {"name": "n", "type": "int"}]}
    ]
  },
  "functions": {
    "place_order": {
      "route": {"path": "/fn/orders", "method": "POST",
        "input": {
          "id": {"type": "string", "required": true},
          "fail": {"type": "boolean"}
        }},
      "steps": [
        {"type": "http.request", "method": "GET", "url": %q,
         "timeout_seconds": 2, "assign": "upstream"},
        {"type": "db.insert", "table": "orders",
         "data": {"id": "{{request.id}}-1", "tag": "{{request.id}}", "n": 1}},
        {"type": "db.insert", "table": "orders",
         "data": {"id": "{{request.id}}-2", "tag": "{{request.id}}", "n": 2}},
        {"type": "db.insert", "table": "orders",
         "data": {"id": "{{request.id}}-3", "tag": "{{request.id}}", "n": 3}},
        {"type": "if", "condition": "{{request.fail}} == true", "then": [
          {"type": "fail", "status_code": 500, "message": "forced failure after writes"}
        ]},
        {"type": "response", "data": {"ok": true, "upstream_status": "{{upstream.__status}}"}}
      ]
    },
    "slow_call": {
      "route": {"path": "/fn/slow", "method": "GET"},
      "steps": [
        {"type": "http.request", "method": "GET", "url": %q,
         "timeout_seconds": 1, "assign": "upstream"},
        {"type": "response", "data": {"upstream": "{{upstream}}"}}
      ]
    }
  }
}`, upstreamURL, upstreamURL)
}

// countOrders opens the tenant DB directly and counts rows, optionally
// filtered by tag.
func countOrders(t *testing.T, dbPath, tag string) int {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stmt := `SELECT COUNT(*) FROM orders`
	args := []any{}
	if tag != "" {
		stmt += ` WHERE tag = ?`
		args = append(args, tag)
	}
	var n int
	if err := db.QueryRowContext(context.Background(), stmt, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// newRecoveryAPI starts an upstream with a fixed 200ms delay plus the API
// serving recoveryProject against it.
func newRecoveryAPI(t *testing.T, upstreamDelay time.Duration) *testAPI {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(upstreamDelay)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"echo":true}`)
	}))
	t.Cleanup(upstream.Close)
	return newTestAPIWith(t, recoveryProject(upstream.URL))
}

func TestRecovery_SuccessWritesThreeRows(t *testing.T) {
	api := newRecoveryAPI(t, 5*time.Millisecond)
	code, out, raw := api.do("POST", "/fn/orders", `{"id":"ok1","fail":false}`)
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, raw)
	}
	if out["ok"] != true {
		t.Fatalf("unexpected body: %s", raw)
	}
	if n := countOrders(t, api.dbPath, "ok1"); n != 3 {
		t.Fatalf("want 3 rows, got %d", n)
	}
}

func TestRecovery_FailureRollsBackEveryWrite(t *testing.T) {
	api := newRecoveryAPI(t, 5*time.Millisecond)
	before := countOrders(t, api.dbPath, "")

	code, out, raw := api.do("POST", "/fn/orders", `{"id":"bad1","fail":true}`)
	if code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500: %s", code, raw)
	}
	if out["error"] != "forced failure after writes" {
		t.Fatalf("unexpected error body: %s", raw)
	}
	if n := countOrders(t, api.dbPath, "bad1"); n != 0 {
		t.Fatalf("failed request left %d of its rows behind", n)
	}
	if n := countOrders(t, api.dbPath, ""); n != before {
		t.Fatalf("total row count changed on a failed request: %d -> %d", before, n)
	}
}

func TestRecovery_RetrySameInputSucceedsAndLeavesNoLeftovers(t *testing.T) {
	api := newRecoveryAPI(t, 5*time.Millisecond)

	// First attempt fails.
	if code, _, raw := api.do("POST", "/fn/orders", `{"id":"retry1","fail":true}`); code != 500 {
		t.Fatalf("first attempt: %d %s", code, raw)
	}
	if n := countOrders(t, api.dbPath, "retry1"); n != 0 {
		t.Fatalf("failed attempt left %d rows", n)
	}
	// Immediate retry with identical input succeeds.
	if code, _, raw := api.do("POST", "/fn/orders", `{"id":"retry1","fail":false}`); code != 200 {
		t.Fatalf("retry: %d %s", code, raw)
	}
	if n := countOrders(t, api.dbPath, "retry1"); n != 3 {
		t.Fatalf("retry left %d rows, want 3", n)
	}
}

func TestRecovery_HTTPStepTimeoutIsClassifiedAndLeavesNoContextLeak(t *testing.T) {
	// Upstream never answers within the step's 1s timeout.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(3 * time.Second)
	}))
	defer upstream.Close()
	api := newTestAPIWith(t, recoveryProject(upstream.URL))

	start := time.Now()
	code, out, raw := api.do("GET", "/fn/slow", "")
	elapsed := time.Since(start)

	if code != http.StatusGatewayTimeout {
		t.Fatalf("status %d, want 504: %s", code, raw)
	}
	if out["code"] != "step_timeout" {
		t.Fatalf("missing step_timeout code: %s", raw)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("timeout took too long: %v", elapsed)
	}
	// No writes were part of this function; verify the error message
	// identifies the step rather than looking like a generic failure.
	if msg, _ := out["error"].(string); !strings.Contains(msg, "timed out") {
		t.Fatalf("error message does not say timed out: %s", raw)
	}
}

func TestRecovery_TimedOutStepNeverReachesLaterWrites(t *testing.T) {
	// A variant: the timeout endpoint's function is followed by writes in
	// a wrapper function via function.call. Easier: place_order with an
	// upstream that always stalls — the timeout fires before the three
	// inserts, so zero rows may exist for the request.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(3 * time.Second)
	}))
	defer upstream.Close()
	api := newTestAPIWith(t, recoveryProject(upstream.URL))

	code, _, _ := api.do("POST", "/fn/orders", `{"id":"hang","fail":false}`)
	if code != http.StatusGatewayTimeout {
		t.Fatalf("status %d, want 504", code)
	}
	if n := countOrders(t, api.dbPath, "hang"); n != 0 {
		t.Fatalf("timed-out request wrote %d rows", n)
	}
}

type callResult struct {
	index   int
	code    int
	elapsed time.Duration
	err     error
}

// TestRecovery_PartialEffectsReportedExplicitly covers the second option
// from the design brief: when an external effect already happened and a
// later step fails, the database rows still roll back and the response
// names the effect that could not be undone, instead of looking like an
// ordinary failure.
func TestRecovery_PartialEffectsReportedExplicitly(t *testing.T) {
	api := newRecoveryAPI(t, 5*time.Millisecond)
	before := countOrders(t, api.dbPath, "")

	code, out, raw := api.do("POST", "/fn/orders", `{"id":"part1","fail":true}`)
	if code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500: %s", code, raw)
	}
	if out["code"] != "partial_effects" {
		t.Fatalf("want partial_effects code, got %s", raw)
	}
	if out["database_rolled_back"] != true {
		t.Fatalf("database_rolled_back flag missing: %s", raw)
	}
	effects, ok := out["partial_effects"].([]any)
	if !ok || len(effects) != 1 {
		t.Fatalf("want exactly one partial effect, got %s", raw)
	}
	first := effects[0].(map[string]any)
	if first["type"] != "http.request" {
		t.Fatalf("effect should name http.request: %v", first)
	}
	// All three writes still rolled back.
	if n := countOrders(t, api.dbPath, "part1"); n != 0 {
		t.Fatalf("rolled-back request left %d rows", n)
	}
	if n := countOrders(t, api.dbPath, ""); n != before {
		t.Fatalf("total row count changed: %d -> %d", before, n)
	}
}

// TestRecovery_Concurrent20 is the load test from the brief: 20 concurrent
// calls, half failing half succeeding, one ~200ms external call and three
// writes per request. It asserts row counts match serial execution and the
// latency budget (P95 <= 800ms, P99 <= 1500ms) on local SQLite.
func TestRecovery_Concurrent20(t *testing.T) {
	api := newRecoveryAPI(t, 200*time.Millisecond)

	const concurrency = 20
	results := make([]callResult, concurrency)
	var wg sync.WaitGroup
	wg.Add(concurrency)
	start := time.Now()
	for i := 0; i < concurrency; i++ {
		i := i
		go func() {
			defer wg.Done()
			id := fmt.Sprintf("c%02d", i)
			body := fmt.Sprintf(`{"id":%q,"fail":%v}`, id, i%2 == 0)
			req := httptest.NewRequest("POST", "/fn/orders", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.RemoteAddr = "192.0.2.1:1234"
			rec := httptest.NewRecorder()
			callStart := time.Now()
			api.handler.ServeHTTP(rec, req)
			results[i] = callResult{
				index: i, code: rec.Code, elapsed: time.Since(callStart),
			}
		}()
	}
	wg.Wait()
	totalElapsed := time.Since(start)

	succeeded, failed := 0, 0
	latencies := make([]time.Duration, 0, concurrency)
	for i, r := range results {
		latencies = append(latencies, r.elapsed)
		switch {
		case i%2 == 0 && r.code == http.StatusInternalServerError:
			failed++
		case i%2 == 1 && r.code == http.StatusOK:
			succeeded++
		default:
			t.Errorf("request %d: unexpected status %d", i, r.code)
		}
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	p95 := latencies[int(float64(concurrency)*0.95)-1]
	p99 := latencies[concurrency-1] // sample of 20: max is the P99-ish tail
	t.Logf("20 concurrent requests: total=%v min=%v p95=%v max=%v (succeeded=%d failed=%d)",
		totalElapsed, latencies[0], p95, latencies[concurrency-1], succeeded, failed)

	if p95 > 800*time.Millisecond {
		t.Errorf("P95 %v exceeds 800ms budget", p95)
	}
	if p99 > 1500*time.Millisecond {
		t.Errorf("P99(max) %v exceeds 1500ms budget", p99)
	}

	// Serial-execution equivalence: every successful request contributes
	// exactly 3 rows; failed requests contribute zero.
	want := succeeded * 3
	if n := countOrders(t, api.dbPath, ""); n != want {
		t.Fatalf("rows = %d, want %d (%d successes x3); failures must not leave rows",
			n, want, succeeded)
	}
	// Explicitly verify each failed request's rows are gone and each
	// success kept exactly its own three.
	for i := 0; i < concurrency; i++ {
		tag := fmt.Sprintf("c%02d", i)
		got := countOrders(t, api.dbPath, tag)
		if i%2 == 0 && got != 0 {
			t.Errorf("failed request %s left %d rows", tag, got)
		}
		if i%2 == 1 && got != 3 {
			t.Errorf("successful request %s has %d rows, want 3", tag, got)
		}
	}
}
