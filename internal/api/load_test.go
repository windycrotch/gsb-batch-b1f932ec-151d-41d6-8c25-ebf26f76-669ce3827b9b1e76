package api

// Load proof for the login handoff: 200 concurrent callback and token
// requests per round against the real HTTP entry points and a real SQLite
// file, three rounds back to back, with per-round P95/P99 budgets and a
// resident-memory growth budget across the whole run. Wall-clock budgets
// are meaningless on a contended machine, so the test is opt-in and skips
// unless KEYWAY_LOADTEST=1 is set (and under -short or -race):
//
//	KEYWAY_LOADTEST=1 go test ./internal/api/ -run TestLoadMixedCallbackAndToken -v
//
// Concurrency is constructed by holding 200 requests in flight at once:
// 100 fresh callbacks plus 100 duplicate deliveries of the same callbacks
// (the browser-retry pattern), then 100 redemptions plus 100 duplicate
// redemptions of the issued codes.

import (
	"net/http"
	"net/url"
	"os"
	"runtime"
	"sort"
	"sync"
	"testing"
	"time"
)

const (
	loadLogins       = 100 // logins per round; each drives 2 callback + 2 token requests
	loadRounds       = 3
	loadP95Budget    = 250 * time.Millisecond
	loadP99Budget    = 500 * time.Millisecond
	loadMemoryBudget = 64 << 20 // 64 MiB of resident heap growth
)

// loadResult collects one request's outcome for the round's report.
type loadResult struct {
	elapsed  time.Duration
	status   int
	location string
}

func TestLoadMixedCallbackAndToken(t *testing.T) {
	if testing.Short() {
		t.Skip("load test: skipped in -short mode")
	}
	if raceEnabled {
		t.Skip("load test: wall-clock budgets are meaningless under the race detector")
	}
	if os.Getenv("KEYWAY_LOADTEST") != "1" {
		t.Skip("load test: set KEYWAY_LOADTEST=1 to run the latency and memory proof")
	}
	server, _, _, idpKey, idpCert := apiStack(t)
	ts, client := apiServe(t, server)

	var baseMem runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&baseMem)

	for round := 1; round <= loadRounds; round++ {
		// Setup (not measured): start 100 logins through the real
		// /authorize endpoint and mint each IdP answer.
		type login struct{ response, relay string }
		logins := make([]login, loadLogins)
		for i := range logins {
			response, relay := apiStartLogin(t, client, ts.URL, idpKey, idpCert)
			logins[i] = login{response, relay}
		}

		// Measured phase 1: every callback delivered twice, all 200 in
		// flight at once. Exactly 100 may succeed.
		callbacks := fireLoad(2*loadLogins, func(i int) loadResult {
			l := logins[i%loadLogins]
			start := time.Now()
			resp := apiCallback(client, ts.URL, l.response, l.relay)
			defer drain(resp)
			out := loadResult{elapsed: time.Since(start), status: resp.StatusCode}
			if location, err := resp.Location(); err == nil {
				out.location = location.String()
			}
			return out
		})
		okCallbacks, codes := 0, make([]string, 0, loadLogins)
		for _, res := range callbacks {
			if res.status == http.StatusFound {
				okCallbacks++
				if parsed, err := url.Parse(res.location); err == nil {
					codes = append(codes, parsed.Query().Get("code"))
				}
			} else if res.status != http.StatusBadRequest {
				t.Fatalf("round %d: callback status = %d, want 302 or 400", round, res.status)
			}
		}
		if okCallbacks != loadLogins || len(codes) != loadLogins {
			t.Fatalf("round %d: %d successful callbacks, %d codes; want %d each",
				round, okCallbacks, len(codes), loadLogins)
		}

		// Measured phase 2: every code redeemed twice, all 200 in flight.
		// Exactly 100 may succeed.
		tokens := fireLoad(2*loadLogins, func(i int) loadResult {
			start := time.Now()
			resp := apiToken(client, ts.URL, codes[i%loadLogins])
			defer drain(resp)
			return loadResult{elapsed: time.Since(start), status: resp.StatusCode}
		})
		okTokens := 0
		for _, res := range tokens {
			if res.status == http.StatusOK {
				okTokens++
			} else if res.status != http.StatusBadRequest {
				t.Fatalf("round %d: token status = %d, want 200 or 400", round, res.status)
			}
		}
		if okTokens != loadLogins {
			t.Fatalf("round %d: %d successful redemptions, want %d", round, okTokens, loadLogins)
		}

		all := append(append([]loadResult{}, callbacks...), tokens...)
		p95, p99 := percentile(all, 0.95), percentile(all, 0.99)
		t.Logf("round %d: %d requests, p95=%v p99=%v", round, len(all), p95, p99)
		if p95 > loadP95Budget {
			t.Errorf("round %d: p95 = %v, budget %v", round, p95, loadP95Budget)
		}
		if p99 > loadP99Budget {
			t.Errorf("round %d: p99 = %v, budget %v", round, p99, loadP99Budget)
		}
	}

	runtime.GC()
	var endMem runtime.MemStats
	runtime.ReadMemStats(&endMem)
	growth := int64(endMem.HeapInuse) - int64(baseMem.HeapInuse)
	t.Logf("resident heap growth over %d rounds: %d bytes (inuse %d -> %d)",
		loadRounds, growth, baseMem.HeapInuse, endMem.HeapInuse)
	if growth > loadMemoryBudget {
		t.Errorf("resident heap grew %d bytes, budget %d", growth, loadMemoryBudget)
	}
}

// fireLoad runs n requests concurrently and returns their results in
// launch order.
func fireLoad(n int, request func(i int) loadResult) []loadResult {
	results := make([]loadResult, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = request(i)
		}(i)
	}
	wg.Wait()
	return results
}

// percentile returns the p-quantile of request latencies (nearest rank).
func percentile(results []loadResult, p float64) time.Duration {
	latencies := make([]time.Duration, len(results))
	for i, res := range results {
		latencies[i] = res.elapsed
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	rank := int(p*float64(len(latencies)) + 0.5)
	if rank < 1 {
		rank = 1
	}
	if rank > len(latencies) {
		rank = len(latencies)
	}
	return latencies[rank-1]
}
