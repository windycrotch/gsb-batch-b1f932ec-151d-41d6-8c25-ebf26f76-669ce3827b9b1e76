// Command acceptance is a deterministic, dependency-free local reproduction
// harness for the HIBP plugin reliability requirements.
//
// It starts an in-process mock HIBP upstream, drives the real
// hibp/upstream.Client (the same layer the four Steampipe tables use) through
// every acceptance scenario from the task specification, and prints an
// observable report. It exits non-zero if any budget or behavior check fails.
//
// Run from the repository root:
//
//	go run ./cmd/acceptance
//
// The harness uses fixed fixtures and deterministic (non-jittered) backoff;
// running it repeatedly yields the same PASS/FAIL results and the same
// request-count guarantees (timing observations may vary within budgets).
package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pluginhibp "github.com/turbot/steampipe-plugin-hibp/hibp"
	"github.com/turbot/steampipe-plugin-hibp/hibp/upstream"
	"github.com/wneessen/go-hibp"
)

const (
	breachArrayJSON = `[
  {"Name":"Acme","Title":"Acme Example","Domain":"acme.example",
   "BreachDate":"2021-03-01","AddedDate":"2021-03-02T00:00:00Z",
   "ModifiedDate":"2021-03-03T00:00:00Z","PwnCount":12345,
   "Description":"A test breach","DataClasses":["Email addresses","Passwords"],
   "IsVerified":true,"LogoPath":"/Content/Logos/Acme.png"},
  {"Name":"Beta","Title":"Beta Corp","Domain":"beta.example",
   "BreachDate":"2022-07-09","AddedDate":"2022-07-10T00:00:00Z",
   "ModifiedDate":"2022-07-10T00:00:00Z","PwnCount":99,
   "Description":"Second breach","DataClasses":["Usernames"],
   "IsVerified":false,"LogoPath":"/Content/Logos/Beta.png"}
]`

	breachSingleJSON = `{"Name":"Acme","Title":"Acme Example","Domain":"acme.example",
   "BreachDate":"2021-03-01","AddedDate":"2021-03-02T00:00:00Z",
   "ModifiedDate":"2021-03-03T00:00:00Z","PwnCount":12345,
   "Description":"A test breach","DataClasses":["Email addresses"],
   "IsVerified":true,"LogoPath":"/Content/Logos/Acme.png"}`

	pasteArrayJSON = `[{"Source":"Pastebin","ID":"paste-id-1","Title":"Leaked paste",
   "Date":"2020-01-02T03:04:05Z","EmailCount":42}]`

	rangeBody = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa:7\nbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb:0\n"
)

// check is one acceptance assertion.
type check struct {
	name   string
	ok     bool
	detail string
}

type reporter struct {
	mu     sync.Mutex
	checks []check
}

func (r *reporter) record(name string, ok bool, detail string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.checks = append(r.checks, check{name: name, ok: ok, detail: detail})
	status := "PASS"
	if !ok {
		status = "FAIL"
	}
	fmt.Printf("[%s] %-58s %s\n", status, name, detail)
}

func (r *reporter) failed() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.checks {
		if !c.ok {
			n++
		}
	}
	return n
}

// scriptedMock holds per-key request counters for the scenarios.
type scriptedMock struct {
	mu        sync.Mutex
	rlCount   int64 // /breachedaccount/rl@example.com: 429,429,200
	cancelNum int64 // /breachedaccount/cancel@example.com: first blocks
	requests  []string
}

func (m *scriptedMock) handler(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.requests = append(m.requests, r.Method+" "+r.URL.Path)
	m.mu.Unlock()

	w.Header().Set("X-Mock-Upstream", "hibp-acceptance")

	switch {
	case r.URL.Path == "/breaches":
		upstream.WriteString(w, http.StatusOK, "application/json", breachArrayJSON, nil)

	case r.URL.Path == "/breach/Acme":
		upstream.WriteString(w, http.StatusOK, "application/json", breachSingleJSON, nil)

	case r.URL.Path == "/pasteaccount/normal@example.com":
		upstream.WriteString(w, http.StatusOK, "application/json", pasteArrayJSON, nil)

	case r.URL.Path == "/range/abcde":
		upstream.WriteString(w, http.StatusOK, "text/plain; charset=utf-8", rangeBody, nil)

	case r.URL.Path == "/breachedaccount/normal@example.com":
		upstream.WriteString(w, http.StatusOK, "application/json", breachArrayJSON, nil)

	case r.URL.Path == "/breachedaccount/conc@example.com":
		// Small delay widens the singleflight coalescing window.
		time.Sleep(15 * time.Millisecond)
		upstream.WriteString(w, http.StatusOK, "application/json", breachArrayJSON, nil)

	case r.URL.Path == "/breachedaccount/rl@example.com":
		n := atomic.AddInt64(&m.rlCount, 1)
		if n <= 2 {
			upstream.WriteString(w, http.StatusTooManyRequests, "application/json",
				`{"message":"rate limit simulated"}`, map[string]string{"Retry-After": "0"})
			return
		}
		upstream.WriteString(w, http.StatusOK, "application/json", breachArrayJSON, nil)

	case r.URL.Path == "/breachedaccount/limited@example.com",
		r.URL.Path == "/breachedaccount/defaultlimited@example.com":
		upstream.WriteString(w, http.StatusTooManyRequests, "application/json",
			`{"message":"rate limit simulated"}`, map[string]string{"Retry-After": "0"})

	case r.URL.Path == "/breachedaccount/404@example.com":
		upstream.WriteString(w, http.StatusNotFound, "text/plain", "404 Not Found", nil)

	case r.URL.Path == "/breachedaccount/cancel@example.com":
		n := atomic.AddInt64(&m.cancelNum, 1)
		if n == 1 {
			// Hold the request until the client cancels its context.
			<-r.Context().Done()
			return
		}
		upstream.WriteString(w, http.StatusOK, "application/json", breachArrayJSON, nil)

	default:
		upstream.WriteString(w, http.StatusNotFound, "text/plain", "404 Not Found", nil)
	}
}

func deterministicRetry() upstream.RetryPolicy {
	return upstream.RetryPolicy{
		MaxAttempts: 4,
		BaseDelay:   20 * time.Millisecond,
		MaxDelay:    100 * time.Millisecond,
		Multiplier:  2,
		Jitter:      false,
		MaxElapsed:  2500 * time.Millisecond,
	}
}

func newClient(mock *upstream.MockUpstream, policy upstream.RetryPolicy, capacity int) *upstream.Client {
	return upstream.New(upstream.Config{
		APIBaseURL:      mock.URL(),
		PasswordBaseURL: mock.URL(),
		CacheCapacity:   capacity,
		Retry:           policy,
		RequestTimeout:  5 * time.Second,
	})
}

func percentile(d []time.Duration, p float64) time.Duration {
	sorted := append([]time.Duration(nil), d...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	idx := int(float64(len(sorted))*p+0.999) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func main() {
	fmt.Println("==================================================================")
	fmt.Println(" HIBP Steampipe plugin - local acceptance reproduction")
	fmt.Println("==================================================================")

	sm := &scriptedMock{}
	mock := upstream.NewMockUpstream(sm.handler)
	defer mock.Close()
	fmt.Printf("mock upstream listening on %s\n\n", mock.URL())

	rep := &reporter{}
	ctx := context.Background()

	// ---------------------------------------------------------------- S1
	fmt.Println("-- S1: normal paths return correct fields for all four tables --")
	c1 := newClient(mock, deterministicRetry(), 1024)
	q := upstream.DefaultBreachQuery().WithoutTruncate()

	breaches, err := c1.ListBreaches(ctx, q)
	rep.record("hibp_breach list fields", err == nil && len(breaches) == 2 &&
		breaches[0].Name == "Acme" && breaches[0].BreachDate.Time().Format("2006-01-02") == "2021-03-01" &&
		len(breaches[0].DataClasses) == 2 && breaches[0].PwnCount == 12345,
		fmt.Sprintf("breaches=%d first=%s date=%s classes=%v",
			len(breaches), nameOrEmpty(breaches), breachDateOrEmpty(breaches), dataClassesOrEmpty(breaches)))

	one, err := c1.GetBreach(ctx, "Acme")
	rep.record("hibp_breach get by name", err == nil && one != nil && one.Name == "Acme" && one.Domain == "acme.example",
		fmt.Sprintf("err=%v name=%s", err, breachName(one)))

	acc, err := c1.BreachedAccount(ctx, "normal@example.com", q)
	rep.record("hibp_breached_account fields", err == nil && len(acc) == 2 && acc[1].Name == "Beta" && acc[1].IsVerified == false,
		fmt.Sprintf("breaches=%d names=%s", len(acc), breachNames(acc)))

	pastes, err := c1.ListPastes(ctx, "normal@example.com")
	rep.record("hibp_paste fields", err == nil && len(pastes) == 1 && pastes[0].ID == "paste-id-1" &&
		pastes[0].Source == "Pastebin" && pastes[0].EmailCount == 42 &&
		pastes[0].Date.UTC().Format("2006-01-02") == "2020-01-02",
		fmt.Sprintf("pastes=%d id=%s source=%s count=%d", len(pastes), pasteID(pastes), pasteSource(pastes), pasteCount(pastes)))

	matches, err := c1.ListPasswordHashes(ctx, "abcde")
	rep.record("hibp_password range parsing", err == nil && len(matches) == 1 &&
		matches[0].Hash == "abcde"+strings.Repeat("a", 35) && matches[0].Count == 7,
		fmt.Sprintf("matches=%d hash=%s count=%d", len(matches), matchHash(matches), matchCount(matches)))

	// ---------------------------------------------------------------- S2
	fmt.Println("\n-- S2: 429 rate limit -> bounded backoff retry -> success -------")
	c2 := newClient(mock, deterministicRetry(), 1024)
	start := time.Now()
	rlBreaches, err := c2.BreachedAccount(ctx, "rl@example.com", q)
	elapsedRL := time.Since(start)
	st2 := c2.Stats()
	rep.record("rate-limit retry recovers", err == nil && len(rlBreaches) == 2,
		fmt.Sprintf("elapsed=%v err=%v rows=%d", elapsedRL.Round(time.Millisecond), err, len(rlBreaches)))
	rep.record("rate-limit used backoff retries (2 retries / 3 attempts)",
		st2.HTTPRequests == 3 && st2.RetryAttempts == 2 && st2.RateLimitResponses == 2,
		fmt.Sprintf("http_requests=%d retries=%d 429s=%d", st2.HTTPRequests, st2.RetryAttempts, st2.RateLimitResponses))
	rep.record("rate-limit recovery within 3s budget", elapsedRL < 3*time.Second,
		fmt.Sprintf("elapsed=%v (budget 3s)", elapsedRL.Round(time.Millisecond)))

	// ---------------------------------------------------------------- S3
	fmt.Println("\n-- S3: persistent 429 -> exhausted, recognizable error -------")
	c3 := newClient(mock, deterministicRetry(), 64)
	start = time.Now()
	_, err = c3.BreachedAccount(ctx, "limited@example.com", q)
	elapsedExh := time.Since(start)
	var rlErr *upstream.RateLimitError
	isRL := errors.As(err, &rlErr) && errors.Is(err, upstream.ErrRateLimitExhausted)
	rep.record("rate-limit exhaustion returns typed recognizable error", isRL,
		fmt.Sprintf("elapsed=%v err=%s", elapsedExh.Round(time.Millisecond), err))
	rep.record("rate-limit exhaustion fails within 3s (no infinite wait)", elapsedExh < 3*time.Second,
		fmt.Sprintf("elapsed=%v attempts=%d", elapsedExh.Round(time.Millisecond), c3.Stats().HTTPRequests))
	rep.record("exhausted error is not silently empty", err != nil && strings.Contains(err.Error(), "429"),
		"error message contains HTTP 429 / rate limit")

	// ---------------------------------------------------------------- S4
	fmt.Println("\n-- S4: production default policy also bounded by 3s -----------")
	c4 := newClient(mock, upstream.DefaultRetryPolicy(), 64)
	start = time.Now()
	_, err = c4.BreachedAccount(ctx, "defaultlimited@example.com", q)
	elapsedDefault := time.Since(start)
	rep.record("default retry policy exhausts within 3s",
		err != nil && upstream.IsRateLimitError(err) && elapsedDefault < 3*time.Second,
		fmt.Sprintf("elapsed=%v err=%v", elapsedDefault.Round(time.Millisecond), firstLine(err)))

	// ---------------------------------------------------------------- S5
	fmt.Println("\n-- S5: upstream 404 -> explicit typed result, no retry -------")
	c5 := newClient(mock, deterministicRetry(), 64)
	_, err = c5.BreachedAccount(ctx, "404@example.com", q)
	rep.record("404 is typed as APIError/NotFound", upstream.IsNotFound(err) && strings.Contains(err.Error(), "404 Not Found"),
		fmt.Sprintf("err=%v", firstLine(err)))
	rep.record("404 is not retried (single upstream call)", c5.Stats().HTTPRequests == 1,
		fmt.Sprintf("http_requests=%d", c5.Stats().HTTPRequests))

	// ---------------------------------------------------------------- S6
	fmt.Println("\n-- S6: invalid hash input -> clear local error, no upstream ---")
	badCases := []struct{ name, plain, hash, prefix string }{
		{"hash too short", "", "abc", ""},
		{"hash non-hex", "", "z" + strings.Repeat("0", 39), ""},
		{"prefix too short", "", "", "ab"},
		{"prefix non-hex", "", "", "zzzzz"},
	}
	for _, tc := range badCases {
		_, _, verr := pluginhibp.ResolvePasswordSearch(tc.plain, tc.hash, tc.prefix)
		rep.record("invalid input rejected: "+tc.name, verr != nil && strings.Contains(verr.Error(), "hash") ||
			(verr != nil && strings.Contains(verr.Error(), "prefix")),
			fmt.Sprintf("error=%v", verr))
	}
	full, p5, verr := pluginhibp.ResolvePasswordSearch("password", "", "")
	rep.record("valid plaintext derives SHA-1 prefix", verr == nil && p5 == "5baa6" &&
		full == "5baa61e4c9b93f3f0682250b6cf8331b7ee68fd8",
		fmt.Sprintf("full=%s prefix=%s", full, p5))
	before := mock.RequestCount()
	_, err = c1.ListPasswordHashes(ctx, "ZZ")
	rep.record("invalid prefix never reaches upstream", err != nil && mock.RequestCount() == before,
		fmt.Sprintf("err=%v requests_delta=%d", firstLine(err), mock.RequestCount()-before))

	// ---------------------------------------------------------------- S7
	fmt.Println("\n-- S7: 20 concurrent identical account queries -> 1 call -----")
	c7 := newClient(mock, deterministicRetry(), 1024)
	const n = 20
	var wg sync.WaitGroup
	errs := make([]error, n)
	rows := make([][]*hibp.Breach, n)
	begin := time.Now()
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rows[i], errs[i] = c7.BreachedAccount(ctx, "conc@example.com", q)
		}(i)
	}
	wg.Wait()
	coldWave := time.Since(begin)
	allOK := true
	for i, e := range errs {
		if e != nil || len(rows[i]) != 2 {
			allOK = false
		}
	}
	rep.record("20 concurrent queries all succeed with identical data", allOK,
		fmt.Sprintf("wave_elapsed=%v", coldWave.Round(time.Millisecond)))
	rep.record("concurrent same-key requests produce exactly 1 upstream call",
		mock.PathCount("/breachedaccount/conc@example.com") == 1 && c7.Stats().HTTPRequests == 1,
		fmt.Sprintf("mock_path_calls=%d client_http=%d",
			mock.PathCount("/breachedaccount/conc@example.com"), c7.Stats().HTTPRequests))

	// ---------------------------------------------------------------- S8
	fmt.Println("\n-- S8: cached queries P95 <= 50ms (200 calls, 20 workers) --")
	const m = 200
	durations := make([]time.Duration, m)
	cachedErrs := make([]error, m)
	var wg2 sync.WaitGroup
	for i := 0; i < m; i++ {
		wg2.Add(1)
		go func(i int) {
			defer wg2.Done()
			t0 := time.Now()
			_, cachedErrs[i] = c7.BreachedAccount(ctx, "conc@example.com", q)
			durations[i] = time.Since(t0)
		}(i)
	}
	wg2.Wait()
	p50 := percentile(durations, 0.50)
	p95 := percentile(durations, 0.95)
	p99 := percentile(durations, 0.99)
	maxD := percentile(durations, 1.0)
	cachedOK := true
	for _, e := range cachedErrs {
		if e != nil {
			cachedOK = false
		}
	}
	rep.record("cached wave all succeed", cachedOK, "")
	rep.record("cached P95 latency <= 50ms", p95 <= 50*time.Millisecond,
		fmt.Sprintf("p50=%v p95=%v p99=%v max=%v", p50, p95, p99, maxD))
	rep.record("cached wave adds zero upstream calls", c7.Stats().HTTPRequests == 1,
		fmt.Sprintf("client_http_requests=%d (still 1)", c7.Stats().HTTPRequests))

	// ---------------------------------------------------------------- S9
	fmt.Println("\n-- S9: bounded LRU eviction policy and refetch --------------")
	c9 := upstream.New(upstream.Config{CacheCapacity: 3, Retry: deterministicRetry()})
	var loads atomic.Int64
	loadFn := func(key string) func(context.Context) (string, error) {
		return func(context.Context) (string, error) {
			loads.Add(1)
			return "v-" + key, nil
		}
	}
	for i := 1; i <= 5; i++ {
		key := fmt.Sprintf("k%d", i)
		v, e := upstream.Fetch(c9, ctx, key, loadFn(key))
		if e != nil || v != "v-"+key {
			rep.record("LRU insert "+key, false, e.Error())
		}
	}
	rep.record("cache capped at capacity 3", c9.Cache().Len() == 3, fmt.Sprintf("len=%d", c9.Cache().Len()))
	rep.record("LRU evicted 2 oldest entries", c9.Cache().Evictions() == 2, fmt.Sprintf("evictions=%d", c9.Cache().Evictions()))
	rep.record("LRU order is MRU-first [k5 k4 k3]", fmt.Sprint(c9.Cache().Keys()) == "[k5 k4 k3]",
		fmt.Sprintf("keys=%v", c9.Cache().Keys()))
	v, e := upstream.Fetch(c9, ctx, "k1", loadFn("k1"))
	rep.record("evicted key k1 is served by refetch", e == nil && v == "v-k1" && loads.Load() == 6,
		fmt.Sprintf("value=%s loads=%d", v, loads.Load()))
	v, e = upstream.Fetch(c9, ctx, "k3", loadFn("k3"))
	rep.record("key k3 evicted by k1 reinsertion then refetches", e == nil && v == "v-k3" && loads.Load() == 7,
		fmt.Sprintf("value=%s loads=%d keys=%v", v, loads.Load(), c9.Cache().Keys()))

	// ---------------------------------------------------------------- S10
	fmt.Println("\n-- S10: cancellation stops promptly; later query recovers ---")
	c10 := newClient(mock, deterministicRetry(), 64)
	cancelCtx, cancel := context.WithCancel(context.Background())
	type cr struct {
		b []*hibp.Breach
		e error
	}
	ch := make(chan cr, 1)
	go func() {
		b, e := c10.BreachedAccount(cancelCtx, "cancel@example.com", q)
		ch <- cr{b, e}
	}()
	time.Sleep(100 * time.Millisecond) // let the blocked request reach the mock
	cancel()
	select {
	case res := <-ch:
		rep.record("canceled query returns context.Canceled promptly", errors.Is(res.e, context.Canceled),
			fmt.Sprintf("err=%v", firstLine(res.e)))
	case <-time.After(2 * time.Second):
		rep.record("canceled query returns context.Canceled promptly", false, "timed out waiting for cancellation")
	}
	rep.record("canceled call issued exactly one upstream request",
		mock.PathCount("/breachedaccount/cancel@example.com") == 1,
		fmt.Sprintf("path_calls=%d", mock.PathCount("/breachedaccount/cancel@example.com")))

	recStart := time.Now()
	rec, err := c10.BreachedAccount(context.Background(), "cancel@example.com", q)
	recElapsed := time.Since(recStart)
	rep.record("query after cancellation succeeds again", err == nil && len(rec) == 2 && rec[0].Name == "Acme",
		fmt.Sprintf("elapsed=%v err=%v rows=%d", recElapsed.Round(time.Millisecond), err, len(rec)))
	rep.record("recovery issues a fresh upstream request (total 2)",
		mock.PathCount("/breachedaccount/cancel@example.com") == 2,
		fmt.Sprintf("path_calls=%d", mock.PathCount("/breachedaccount/cancel@example.com")))

	// ---------------------------------------------------------------- summary
	fmt.Println("\n==================================================================")
	failed := rep.failed()
	total := len(rep.checks)
	if failed == 0 {
		fmt.Printf("ACCEPTANCE RESULT: PASS (%d/%d checks)\n", total, total)
		fmt.Println("All reliability scenarios (retry, cancellation, cache,")
		fmt.Println("singleflight, LRU eviction, 404/invalid input, budgets) verified.")
		os.Exit(0)
	}
	fmt.Printf("ACCEPTANCE RESULT: FAIL (%d/%d checks failed)\n", failed, total)
	os.Exit(1)
}

// --- small formatting helpers for readable report rows ---

func firstLine(err error) string {
	if err == nil {
		return "<nil>"
	}
	s := err.Error()
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 160 {
		s = s[:157] + "..."
	}
	return s
}

func nameOrEmpty(bs []*hibp.Breach) string {
	if len(bs) == 0 {
		return ""
	}
	return bs[0].Name
}
func breachDateOrEmpty(bs []*hibp.Breach) string {
	if len(bs) == 0 || bs[0].BreachDate == nil {
		return ""
	}
	return bs[0].BreachDate.Time().Format("2006-01-02")
}
func dataClassesOrEmpty(bs []*hibp.Breach) []string {
	if len(bs) == 0 {
		return nil
	}
	return bs[0].DataClasses
}
func breachName(b *hibp.Breach) string {
	if b == nil {
		return "<nil>"
	}
	return b.Name
}
func breachNames(bs []*hibp.Breach) string {
	names := make([]string, 0, len(bs))
	for _, b := range bs {
		names = append(names, b.Name)
	}
	return strings.Join(names, ",")
}
func pasteID(ps []*hibp.Paste) string {
	if len(ps) == 0 {
		return ""
	}
	return ps[0].ID
}
func pasteSource(ps []*hibp.Paste) string {
	if len(ps) == 0 {
		return ""
	}
	return ps[0].Source
}
func pasteCount(ps []*hibp.Paste) int {
	if len(ps) == 0 {
		return 0
	}
	return ps[0].EmailCount
}
func matchHash(ms []hibp.Match) string {
	if len(ms) == 0 {
		return ""
	}
	return ms[0].Hash
}
func matchCount(ms []hibp.Match) int64 {
	if len(ms) == 0 {
		return 0
	}
	return ms[0].Count
}
