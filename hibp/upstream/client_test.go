package upstream

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wneessen/go-hibp"
)

// fastRetry is a deterministic, near-instant policy for unit tests.
func fastRetry() RetryPolicy {
	return RetryPolicy{
		MaxAttempts: 4,
		BaseDelay:   5 * time.Millisecond,
		MaxDelay:    20 * time.Millisecond,
		Multiplier:  2,
		Jitter:      false,
		MaxElapsed:  2 * time.Second,
	}
}

func testClient(t *testing.T, mock *MockUpstream, policy RetryPolicy, capacity int) *Client {
	t.Helper()
	if policy.MaxAttempts == 0 {
		policy = fastRetry()
	}
	return New(Config{
		APIBaseURL:      mock.URL(),
		PasswordBaseURL: mock.URL(), // single mock root serves /range too
		CacheCapacity:   capacity,
		Retry:           policy,
		RequestTimeout:  5 * time.Second,
	})
}

const breachJSON = `[{
  "Name":"Acme", "Title":"Acme Example", "Domain":"acme.example",
  "BreachDate":"2021-03-01", "AddedDate":"2021-03-02T00:00:00Z",
  "ModifiedDate":"2021-03-03T00:00:00Z", "PwnCount":12345,
  "Description":"A test breach", "DataClasses":["Email addresses","Passwords"],
  "IsVerified":true, "IsFabricated":false, "IsSensitive":false,
  "IsRetired":false, "IsSpamList":false, "LogoPath":"/Content/Logos/Acme.png"
}]`

const breachSingleJSON = `{
  "Name":"Acme", "Title":"Acme Example", "Domain":"acme.example",
  "BreachDate":"2021-03-01", "AddedDate":"2021-03-02T00:00:00Z",
  "ModifiedDate":"2021-03-03T00:00:00Z", "PwnCount":12345,
  "Description":"A test breach", "DataClasses":["Email addresses"],
  "IsVerified":true, "LogoPath":"/Content/Logos/Acme.png"
}`

const pasteJSON = `[{
  "Source":"Pastebin", "ID":"abc123", "Title":"A paste title",
  "Date":"2020-01-02T03:04:05Z", "EmailCount":42
}]`

func TestEndpointNormalPathsReturnCorrectFields(t *testing.T) {
	mock := NewMockUpstream(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/breaches":
			WriteString(w, 200, "application/json", breachJSON, nil)
		case "/breach/Acme":
			WriteString(w, 200, "application/json", breachSingleJSON, nil)
		case "/breachedaccount/a@example.com":
			WriteString(w, 200, "application/json", breachJSON, nil)
		case "/pasteaccount/a@example.com":
			WriteString(w, 200, "application/json", pasteJSON, nil)
		case "/range/abcde":
			// 35 hex suffixes -> full 40-char hash; plus a zero-count and a
			// malformed line that must be skipped.
			suffix := strings.Repeat("a", 35)
			WriteString(w, 200, "text/plain; charset=utf-8",
				fmt.Sprintf("%s:7\n%s:0\nmalformed-line\n", suffix, strings.Repeat("b", 35)), nil)
		default:
			WriteString(w, 404, "text/plain", "404 Not Found", nil)
		}
	})
	defer mock.Close()
	c := testClient(t, mock, fastRetry(), 128)
	ctx := context.Background()

	// hibp_breach list
	breaches, err := c.ListBreaches(ctx, DefaultBreachQuery().WithoutTruncate().WithoutUnverified().WithDomain("acme.example"))
	if err != nil {
		t.Fatalf("ListBreaches: %v", err)
	}
	if len(breaches) != 1 {
		t.Fatalf("expected 1 breach, got %d", len(breaches))
	}
	b := breaches[0]
	if b.Name != "Acme" || b.Title != "Acme Example" || b.Domain != "acme.example" {
		t.Fatalf("unexpected breach identity: %+v", b)
	}
	if b.PwnCount != 12345 || !b.IsVerified || b.LogoPath != "/Content/Logos/Acme.png" {
		t.Fatalf("breach fields wrong: %+v", b)
	}
	if got := b.BreachDate.Time().Format("2006-01-02"); got != "2021-03-01" {
		t.Fatalf("BreachDate = %q, want 2021-03-01", got)
	}
	if len(b.DataClasses) != 2 || b.DataClasses[0] != "Email addresses" || b.DataClasses[1] != "Passwords" {
		t.Fatalf("DataClasses wrong: %+v", b.DataClasses)
	}

	// Query parameters must match the historical go-hibp option mapping.
	reqs := mock.Requests()
	var breachListQuery string
	for _, r := range reqs {
		if r.Path == "/breaches" {
			breachListQuery = r.RawQuery
		}
	}
	for _, want := range []string{"truncateResponse=false", "includeUnverified=false", "domain=acme.example"} {
		if !strings.Contains(breachListQuery, want) {
			t.Fatalf("breaches query %q missing %q", breachListQuery, want)
		}
	}

	// hibp_breach get (also used by breached_account Get config)
	one, err := c.GetBreach(ctx, "Acme")
	if err != nil {
		t.Fatalf("GetBreach: %v", err)
	}
	if one.Name != "Acme" || one.BreachDate == nil {
		t.Fatalf("GetBreach fields wrong: %+v", one)
	}

	// hibp_breached_account list
	acc, err := c.BreachedAccount(ctx, "a@example.com", DefaultBreachQuery().WithoutTruncate())
	if err != nil {
		t.Fatalf("BreachedAccount: %v", err)
	}
	if len(acc) != 1 || acc[0].Name != "Acme" {
		t.Fatalf("BreachedAccount result wrong: %+v", acc)
	}

	// hibp_paste
	pastes, err := c.ListPastes(ctx, "a@example.com")
	if err != nil {
		t.Fatalf("ListPastes: %v", err)
	}
	if len(pastes) != 1 {
		t.Fatalf("expected 1 paste, got %d", len(pastes))
	}
	p := pastes[0]
	if p.ID != "abc123" || p.Source != "Pastebin" || p.Title != "A paste title" || p.EmailCount != 42 {
		t.Fatalf("paste fields wrong: %+v", p)
	}
	if p.Date.UTC().Format("2006-01-02T15:04:05Z") != "2020-01-02T03:04:05Z" {
		t.Fatalf("paste Date wrong: %v", p.Date)
	}

	// hibp_password range
	matches, err := c.ListPasswordHashes(ctx, "abcde")
	if err != nil {
		t.Fatalf("ListPasswordHashes: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("expected 1 non-zero valid match, got %d: %+v", len(matches), matches)
	}
	if want := "abcde" + strings.Repeat("a", 35); matches[0].Hash != want {
		t.Fatalf("hash = %q, want %q", matches[0].Hash, want)
	}
	if matches[0].Count != 7 {
		t.Fatalf("count = %d, want 7", matches[0].Count)
	}

	// Every endpoint was hit exactly once on the first (cold) pass.
	if mock.RequestCount() != 5 {
		t.Fatalf("expected 5 upstream requests, got %d", mock.RequestCount())
	}
}

func TestRateLimitRetrySucceedsWithinBudget(t *testing.T) {
	var attempts atomic.Int64
	mock := NewMockUpstream(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n < 3 {
			WriteString(w, http.StatusTooManyRequests, "application/json",
				`{"message":"rate limited"}`, map[string]string{"Retry-After": "0"})
			return
		}
		WriteString(w, 200, "application/json", `[]`, nil)
	})
	defer mock.Close()
	c := testClient(t, mock, fastRetry(), 64)

	start := time.Now()
	breaches, err := c.BreachedAccount(context.Background(), "rl@example.com", DefaultBreachQuery().WithoutTruncate())
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("expected success after retries, got %v", err)
	}
	if len(breaches) != 0 {
		t.Fatalf("expected empty list, got %d", len(breaches))
	}
	st := c.Stats()
	if st.HTTPRequests != 3 {
		t.Fatalf("HTTPRequests = %d, want 3 (2 retries)", st.HTTPRequests)
	}
	if st.RetryAttempts != 2 || st.RateLimitResponses != 2 {
		t.Fatalf("retry counters wrong: %+v", st)
	}
	if mock.PathCount("/breachedaccount/rl@example.com") != 3 {
		t.Fatalf("mock saw %d requests, want 3", mock.PathCount("/breachedaccount/rl@example.com"))
	}
	if elapsed > 3*time.Second {
		t.Fatalf("rate-limit recovery took %v, exceeds 3s budget", elapsed)
	}
	t.Logf("rate-limit recovery elapsed=%v attempts=%d", elapsed, attempts.Load())
}

func TestRateLimitExhaustionReturnsRecognizableError(t *testing.T) {
	mock := NewMockUpstream(func(w http.ResponseWriter, r *http.Request) {
		WriteString(w, http.StatusTooManyRequests, "application/json",
			`{"message":"rate limited"}`, map[string]string{"Retry-After": "0"})
	})
	defer mock.Close()
	policy := fastRetry()
	policy.MaxAttempts = 3
	c := testClient(t, mock, policy, 64)

	start := time.Now()
	_, err := c.BreachedAccount(context.Background(), "limited@example.com", DefaultBreachQuery())
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected rate-limit exhaustion error, got nil")
	}
	if !errors.Is(err, ErrRateLimitExhausted) {
		t.Fatalf("error must wrap ErrRateLimitExhausted, got %v", err)
	}
	var rl *RateLimitError
	if !errors.As(err, &rl) {
		t.Fatalf("error must be *RateLimitError, got %T: %v", err, err)
	}
	if rl.LastStatus != 429 || rl.Attempts != 3 {
		t.Fatalf("RateLimitError fields wrong: %+v", rl)
	}
	if !strings.Contains(err.Error(), "429") || !strings.Contains(err.Error(), "rate limit") {
		t.Fatalf("error message not recognizable: %q", err.Error())
	}
	if elapsed >= 3*time.Second {
		t.Fatalf("exhaustion took %v, must fail within 3s", elapsed)
	}
	st := c.Stats()
	if st.HTTPRequests != 3 {
		t.Fatalf("HTTPRequests = %d, want 3", st.HTTPRequests)
	}
	// Errors must not be cached: no entry should exist for the key.
	if c.Cache().Len() != 0 {
		t.Fatalf("failed call must not be cached, cache len=%d", c.Cache().Len())
	}
	t.Logf("rate-limit exhaustion elapsed=%v error=%s", elapsed, err)
}

// TestDefaultPolicyExhaustionBudget verifies the production backoff defaults
// still give up inside the 3-second requirement.
func TestDefaultPolicyExhaustionBudget(t *testing.T) {
	mock := NewMockUpstream(func(w http.ResponseWriter, r *http.Request) {
		WriteString(w, http.StatusTooManyRequests, "text/plain", "429 Too Many Requests",
			map[string]string{"Retry-After": "0"})
	})
	defer mock.Close()
	c := New(Config{
		APIBaseURL:      mock.URL(),
		PasswordBaseURL: mock.URL(),
		CacheCapacity:   64,
		Retry:           DefaultRetryPolicy(),
		RequestTimeout:  5 * time.Second,
	})

	start := time.Now()
	_, err := c.ListBreaches(context.Background(), DefaultBreachQuery())
	elapsed := time.Since(start)
	if err == nil || !IsRateLimitError(err) {
		t.Fatalf("expected recognizable rate-limit error, got %v", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("default policy exhaustion took %v > 3s", elapsed)
	}
	t.Logf("default-policy exhaustion elapsed=%v", elapsed)
}

func TestUpstream404IsTypedAndNotRetried(t *testing.T) {
	var hits atomic.Int64
	mock := NewMockUpstream(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		WriteString(w, http.StatusNotFound, "text/plain", "404 Not Found", nil)
	})
	defer mock.Close()
	c := testClient(t, mock, fastRetry(), 64)

	_, err := c.BreachedAccount(context.Background(), "nobody@example.com", DefaultBreachQuery())
	if err == nil {
		t.Fatal("expected 404 error")
	}
	if !IsNotFound(err) {
		t.Fatalf("IsNotFound must be true: %v", err)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 404 {
		t.Fatalf("expected *APIError 404, got %T %v", err, err)
	}
	if !strings.Contains(err.Error(), "404 Not Found") {
		t.Fatalf("error message must preserve '404 Not Found' for IgnoreConfig: %q", err.Error())
	}
	if hits.Load() != 1 {
		t.Fatalf("404 must not be retried, upstream hits=%d", hits.Load())
	}
}

func TestInvalidPrefixRejectedBeforeRequest(t *testing.T) {
	mock := NewMockUpstream(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected upstream request for invalid prefix: %s", r.URL.Path)
	})
	defer mock.Close()
	c := testClient(t, mock, fastRetry(), 64)
	_, err := c.ListPasswordHashes(context.Background(), "ZZ")
	if err == nil {
		t.Fatal("expected invalid prefix error")
	}
	if mock.RequestCount() != 0 {
		t.Fatalf("invalid input must not hit upstream, requests=%d", mock.RequestCount())
	}
}

func TestConcurrentSameKeyCoalescesToSingleUpstreamCall(t *testing.T) {
	var upstreamCalls atomic.Int64
	mock := NewMockUpstream(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		time.Sleep(15 * time.Millisecond) // widen the coalescing window
		WriteString(w, 200, "application/json", breachJSON, nil)
	})
	defer mock.Close()
	c := testClient(t, mock, fastRetry(), 1024)
	q := DefaultBreachQuery().WithoutTruncate()
	const n = 20

	var wg sync.WaitGroup
	errs := make([]error, n)
	results := make([][]*hibp.Breach, n)
	begin := time.Now()
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = c.BreachedAccount(context.Background(), "conc@example.com", q)
		}(i)
	}
	wg.Wait()
	coldElapsed := time.Since(begin)

	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent call %d failed: %v", i, err)
		}
		if len(results[i]) != 1 || results[i][0].Name != "Acme" {
			t.Fatalf("concurrent call %d returned wrong data", i)
		}
	}
	if got := upstreamCalls.Load(); got != 1 {
		t.Fatalf("cold concurrent wave produced %d upstream calls, want exactly 1", got)
	}
	if got := mock.PathCount("/breachedaccount/conc@example.com"); got != 1 {
		t.Fatalf("mock recorded %d calls for the key, want 1", got)
	}
	if st := c.Stats(); st.HTTPRequests != 1 {
		t.Fatalf("client HTTPRequests=%d, want 1", st.HTTPRequests)
	}
	t.Logf("cold wave (20 concurrent) elapsed=%v, upstream calls=1", coldElapsed)

	// Cached wave: measure per-query latency under the same 20-way concurrency.
	const m = 200
	durations := make([]time.Duration, m)
	cachedErrs := make([]error, m)
	var wg2 sync.WaitGroup
	beginCached := time.Now()
	for i := 0; i < m; i++ {
		wg2.Add(1)
		go func(i int) {
			defer wg2.Done()
			start := time.Now()
			_, cachedErrs[i] = c.BreachedAccount(context.Background(), "conc@example.com", q)
			durations[i] = time.Since(start)
		}(i)
	}
	wg2.Wait()
	cachedTotal := time.Since(beginCached)
	for i, err := range cachedErrs {
		if err != nil {
			t.Fatalf("cached call %d failed: %v", i, err)
		}
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	p50 := durations[m/2]
	idx95 := (m*95 + 99) / 100 // nearest-rank 95th percentile (1-based)
	idx99 := (m*99 + 99) / 100
	p95 := durations[idx95-1]
	p99 := durations[idx99-1]
	t.Logf("cached wave total=%v p50=%v p95=%v p99=%v max=%v",
		cachedTotal, p50, p95, p99, durations[m-1])
	if p95 > 50*time.Millisecond {
		t.Fatalf("cached P95=%v exceeds 50ms budget", p95)
	}
	if st := c.Stats(); st.CacheHits != m {
		t.Fatalf("CacheHits=%d, want %d", st.CacheHits, m)
	}
	if got := upstreamCalls.Load(); got != 1 {
		t.Fatalf("cached wave triggered %d additional upstream calls (total %d)", got-1, got)
	}
}

func TestRepeatedSequentialQueriesUseCache(t *testing.T) {
	var calls atomic.Int64
	mock := NewMockUpstream(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		WriteString(w, 200, "application/json", `[]`, nil)
	})
	defer mock.Close()
	c := testClient(t, mock, fastRetry(), 64)
	for i := 0; i < 10; i++ {
		if _, err := c.ListPastes(context.Background(), "repeat@example.com"); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("repeated queries caused %d upstream calls, want 1", calls.Load())
	}
}

func TestLRUEvictionThenRefetch(t *testing.T) {
	c := New(Config{CacheCapacity: 3, Retry: fastRetry()})
	ctx := context.Background()
	var loads atomic.Int64
	loadKey := func(key string) func(context.Context) (string, error) {
		return func(context.Context) (string, error) {
			loads.Add(1)
			return "value-" + key, nil
		}
	}

	// Insert five distinct keys into a capacity-3 cache.
	for i := 1; i <= 5; i++ {
		key := fmt.Sprintf("k%d", i)
		v, err := Fetch(c, ctx, key, loadKey(key))
		if err != nil || v != "value-"+key {
			t.Fatalf("initial fetch %s: v=%q err=%v", key, v, err)
		}
	}
	if got := c.Cache().Len(); got != 3 {
		t.Fatalf("cache len=%d, want 3", got)
	}
	if got := c.Cache().Evictions(); got != 2 {
		t.Fatalf("evictions=%d, want 2", got)
	}
	// LRU order after k1..k5 insertion: MRU front = k5,k4,k3; k1,k2 evicted.
	if keys := c.Cache().Keys(); fmt.Sprint(keys) != "[k5 k4 k3]" {
		t.Fatalf("LRU order = %v, want [k5 k4 k3]", keys)
	}

	// Evicted key k1 must be served by a fresh upstream load.
	v, err := Fetch(c, ctx, "k1", loadKey("k1"))
	if err != nil || v != "value-k1" {
		t.Fatalf("refetch k1: v=%q err=%v", v, err)
	}
	if got := loads.Load(); got != 6 {
		t.Fatalf("load count=%d, want 6 (5 initial + k1 refetch)", got)
	}
	// Reinserting k1 evicts the LRU victim k3.
	if keys := c.Cache().Keys(); fmt.Sprint(keys) != "[k1 k5 k4]" {
		t.Fatalf("after k1 refetch order = %v, want [k1 k5 k4]", keys)
	}
	// k3 was evicted; querying it again must correctly go back to source.
	v, err = Fetch(c, ctx, "k3", loadKey("k3"))
	if err != nil || v != "value-k3" {
		t.Fatalf("refetch k3: v=%q err=%v", v, err)
	}
	if got := loads.Load(); got != 7 {
		t.Fatalf("load count=%d, want 7", got)
	}
}

func TestCancellationStopsCallAndLaterQueryRecovers(t *testing.T) {
	var reqNum atomic.Int64
	mock := NewMockUpstream(func(w http.ResponseWriter, r *http.Request) {
		n := reqNum.Add(1)
		if n == 1 {
			// Slow upstream that ends when the client cancels the request.
			<-r.Context().Done()
			return
		}
		WriteString(w, 200, "application/json", breachJSON, nil)
	})
	defer mock.Close()
	c := testClient(t, mock, fastRetry(), 64)

	ctx, cancel := context.WithCancel(context.Background())
	type result struct {
		breaches []*hibp.Breach
		err      error
	}
	resCh := make(chan result, 1)
	go func() {
		b, err := c.BreachedAccount(ctx, "cancel@example.com", DefaultBreachQuery())
		resCh <- result{b, err}
	}()

	time.Sleep(100 * time.Millisecond) // ensure the first request is in flight
	cancel()

	select {
	case res := <-resCh:
		if !errors.Is(res.err, context.Canceled) {
			t.Fatalf("canceled call error = %v, want context.Canceled", res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled query did not return promptly")
	}
	if got := mock.PathCount("/breachedaccount/cancel@example.com"); got != 1 {
		t.Fatalf("canceled call produced %d upstream requests, want 1", got)
	}
	if c.Cache().Len() != 0 {
		t.Fatal("canceled result must not be cached")
	}

	// Recovery: a new query with a fresh context must succeed against the
	// now-healthy mock and issue a new upstream request.
	breaches, err := c.BreachedAccount(context.Background(), "cancel@example.com", DefaultBreachQuery())
	if err != nil {
		t.Fatalf("recovery query failed: %v", err)
	}
	if len(breaches) != 1 || breaches[0].Name != "Acme" {
		t.Fatalf("recovery data wrong: %+v", breaches)
	}
	if got := mock.PathCount("/breachedaccount/cancel@example.com"); got != 2 {
		t.Fatalf("after recovery mock requests=%d, want 2", got)
	}
}

func TestBackoffWaitIsInterruptible(t *testing.T) {
	mock := NewMockUpstream(func(w http.ResponseWriter, r *http.Request) {
		// A huge Retry-After would otherwise sleep for 30s.
		WriteString(w, 429, "text/plain", "429", map[string]string{"Retry-After": "30"})
	})
	defer mock.Close()
	policy := fastRetry()
	policy.MaxElapsed = 0 // disable budget so the Retry-After hint dominates
	policy.MaxAttempts = 5
	policy.MaxDelay = time.Second
	c := testClient(t, mock, policy, 64)

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := c.ListBreaches(ctx, DefaultBreachQuery())
		errCh <- err
	}()
	time.Sleep(80 * time.Millisecond)
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled during backoff, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("interrupted backoff did not return")
	}
	if mock.RequestCount() != 1 {
		t.Fatalf("only the first attempt should be sent before cancellation, got %d", mock.RequestCount())
	}
}

func TestFailedRateLimitThenRecoveryRefetches(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	mock := NewMockUpstream(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			WriteString(w, 429, "text/plain", "429", map[string]string{"Retry-After": "0"})
			return
		}
		WriteString(w, 200, "application/json", `[]`, nil)
	})
	defer mock.Close()
	policy := fastRetry()
	policy.MaxAttempts = 2
	c := testClient(t, mock, policy, 64)

	if _, err := c.ListPastes(context.Background(), "flaky@example.com"); !IsRateLimitError(err) {
		t.Fatalf("expected rate-limit error, got %v", err)
	}
	fail.Store(false)
	pastes, err := c.ListPastes(context.Background(), "flaky@example.com")
	if err != nil {
		t.Fatalf("recovery after upstream recovery failed: %v", err)
	}
	if len(pastes) != 0 {
		t.Fatalf("expected empty pastes, got %d", len(pastes))
	}
	// First logical call made 2 attempts; the recovery call makes 1 more.
	if got := mock.PathCount("/pasteaccount/flaky@example.com"); got != 3 {
		t.Fatalf("mock requests=%d, want 3 (2 failed attempts + 1 recovery)", got)
	}
}

func TestDifferentQueryParamsDoNotShareCache(t *testing.T) {
	var calls atomic.Int64
	mock := NewMockUpstream(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		WriteString(w, 200, "application/json", `[]`, nil)
	})
	defer mock.Close()
	c := testClient(t, mock, fastRetry(), 64)
	ctx := context.Background()

	q1 := DefaultBreachQuery()
	q2 := DefaultBreachQuery().WithoutUnverified()
	if _, err := c.ListBreaches(ctx, q1); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListBreaches(ctx, q2); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListBreaches(ctx, q1); err != nil { // repeat q1 -> cached
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("distinct queries must not collide: upstream calls=%d, want 2", calls.Load())
	}
}
