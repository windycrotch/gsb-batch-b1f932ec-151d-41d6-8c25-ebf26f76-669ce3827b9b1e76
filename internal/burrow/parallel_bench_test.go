package burrow

import (
	"net/url"
	"sort"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

// latencyProfile holds the wall-clock handler latency distribution for a fixed
// concurrency level. Benchmarks report P50/P95 so the authorization and token
// endpoints can be compared against their service-level targets without
// asserting environment-dependent thresholds inside the ordinary test run.
type latencyProfile struct {
	samples []time.Duration
}

func (p *latencyProfile) add(d time.Duration) { p.samples = append(p.samples, d) }

func (p *latencyProfile) percentile(q float64) time.Duration {
	if len(p.samples) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), p.samples...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	index := int(float64(len(sorted)-1) * q)
	return sorted[index]
}

func (p *latencyProfile) report(b *testing.B, name string) {
	b.ReportMetric(float64(p.percentile(0.50).Microseconds()), name+"_p50_us")
	b.ReportMetric(float64(p.percentile(0.95).Microseconds()), name+"_p95_us")
}

// runConcurrent runs work n times behind a single start gate so all goroutines
// contend simultaneously, and returns the per-iteration latency distribution.
func runConcurrent(n int, work func()) *latencyProfile {
	profile := &latencyProfile{}
	var start sync.WaitGroup
	start.Add(1)
	var done sync.WaitGroup
	var mu sync.Mutex
	for i := 0; i < n; i++ {
		done.Add(1)
		go func() {
			defer done.Done()
			start.Wait()
			begin := time.Now()
			work()
			d := time.Since(begin)
			mu.Lock()
			profile.add(d)
			mu.Unlock()
		}()
	}
	start.Done()
	done.Wait()
	return profile
}

// BenchmarkConcurrentAuthorization measures the authorization entry endpoint at
// the production concurrency target (50 parallel requests in one browser). Each
// request creates its own independent auth transaction.
func BenchmarkConcurrentAuthorization(b *testing.B) {
	srv, c, _ := testServer(b, "sqlite")
	app := testApp(b, srv, "spa")
	const concurrency = 50
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		profile := runConcurrent(concurrency, func() {
			verifier := oauth2.GenerateVerifier()
			q := url.Values{"client_id": {app.ClientID}, "redirect_uri": {app.RedirectURLs[0]}, "response_type": {"code"}, "scope": {"openid profile email"}, "state": {"s"}, "nonce": {"n"}, "code_challenge": {oauth2.S256ChallengeFromVerifier(verifier)}, "code_challenge_method": {"S256"}}
			// Drive the request through the authenticated browser so session and
			// browser-binding cookies are included, matching a real SSO flow.
			w := c.request("GET", "/oidc/authorize?"+q.Encode(), nil, false)
			if w.Code != 302 {
				b.Fatalf("authorize status %d: %s", w.Code, w.Body.String())
			}
		})
		profile.report(b, "authorize")
	}
}

// BenchmarkConcurrentTokenExchange measures the token endpoint at its target
// concurrency (30 parallel exchanges), each consuming a distinct single-use code.
// The token route enforces a per-IP rate limit (30 requests/minute), so run it
// as a single batch with -benchtime=1x; repeated benchmark iterations would
// trip the production limiter and report 429 rather than handler latency.
func BenchmarkConcurrentTokenExchange(b *testing.B) {
	srv, c, _ := testServer(b, "sqlite")
	// SPA clients use none-based token auth, matching the concurrency tests.
	app := testApp(b, srv, "spa")
	const concurrency = 30
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		b.StopTimer()
		type grant struct{ code, verifier string }
		grants := make([]grant, concurrency)
		for i := range grants {
			code, verifier := authorize(b, c, app, nil)
			grants[i] = grant{code, verifier}
		}
		b.StartTimer()
		profile := &latencyProfile{}
		var start sync.WaitGroup
		start.Add(1)
		var done sync.WaitGroup
		var mu sync.Mutex
		for i := 0; i < concurrency; i++ {
			done.Add(1)
			go func(i int) {
				defer done.Done()
				start.Wait()
				// Each exchange uses an independent browser so the per-browser
				// rate limiter cannot serialize the concurrent requests.
				begin := time.Now()
				w := exchange(newBrowser(srv), app, grants[i].code, grants[i].verifier)
				mu.Lock()
				profile.add(time.Since(begin))
				mu.Unlock()
				if w.Code != 200 {
					b.Errorf("exchange status %d: %s", w.Code, w.Body.String())
				}
			}(i)
		}
		start.Done()
		done.Wait()
		profile.report(b, "exchange")
	}
}
