package ldap

import (
	"context"
	"fmt"
	"runtime"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/go-ldap/ldap/v3"
	"github.com/turbot/steampipe-plugin-ldap/ldap/ldaptest"
)

const (
	testBaseDN   = "DC=example,DC=com"
	testEntries  = 5000 // 5 pages of 1000
	testPageSize = 1000
)

// memStore is an in-memory connectionStore standing in for the plugin's
// shared per-connection cache.
type memStore struct {
	mu sync.Mutex
	m  map[string]interface{}
}

func newMemStore() *memStore { return &memStore{m: map[string]interface{}{}} }

func (s *memStore) Get(_ context.Context, key string) (interface{}, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[key]
	return v, ok
}

func (s *memStore) Set(_ context.Context, key string, value interface{}) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[key] = value
	return nil
}

func (s *memStore) Delete(_ context.Context, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, key)
}

func testConfig(t *testing.T, srv *ldaptest.Server) *ldapConfig {
	t.Helper()
	host, port := srv.HostPort()
	user, pass, base := "cn=admin,dc=example,dc=com", "secret", testBaseDN
	return &ldapConfig{
		Host:     &host,
		Port:     &port,
		Username: &user,
		Password: &pass,
		BaseDN:   &base,
	}
}

func newServer(t *testing.T, entries int) *ldaptest.Server {
	t.Helper()
	srv, err := ldaptest.NewServer(ldaptest.MakeEntries(testBaseDN, entries))
	if err != nil {
		t.Fatalf("failed to start mock directory: %v", err)
	}
	t.Cleanup(srv.Close)
	return srv
}

// collect runs a full paged list and returns the received DNs.
func collect(ctx context.Context, store connectionStore, cfg *ldapConfig, pageSize uint32) ([]string, error) {
	var mu sync.Mutex
	var dns []string
	err := listEntries(ctx, store, cfg, testBaseDN, "(objectClass=*)", nil, pageSize, func(e *ldap.Entry) bool {
		mu.Lock()
		dns = append(dns, e.DN)
		mu.Unlock()
		return true
	})
	return dns, err
}

// assertCompleteSet verifies the received rows exactly match the directory:
// right count, no duplicates, no missing entries.
func assertCompleteSet(t *testing.T, dns []string, want int) {
	t.Helper()
	if len(dns) != want {
		t.Fatalf("expected %d rows, got %d", want, len(dns))
	}
	seen := make(map[string]int, len(dns))
	for _, dn := range dns {
		seen[dn]++
	}
	var dups []string
	for dn, n := range seen {
		if n > 1 {
			dups = append(dups, fmt.Sprintf("%s(x%d)", dn, n))
		}
	}
	if len(dups) > 0 {
		sort.Strings(dups)
		t.Fatalf("duplicate rows returned: %v", dups[:min(5, len(dups))])
	}
}

// TestReconnectMidPagination: the directory drops the connection in the
// middle of a paged list; the query must rebuild the session, retry the
// current page and still return the complete result set.
func TestReconnectMidPagination(t *testing.T) {
	srv := newServer(t, testEntries)
	cfg := testConfig(t, srv)
	store := newMemStore()

	// Drop the connection on every 3rd search request (mid-pagination).
	srv.SetKillEvery(3)

	dns, err := collect(context.Background(), store, cfg, testPageSize)
	if err != nil {
		t.Fatalf("list failed after connection loss: %v", err)
	}
	assertCompleteSet(t, dns, testEntries)

	// Session rebuilds must be bounded by injected failures: at most
	// failures + 1 reconnects.
	failures := srv.KillCount() + srv.DropCount()
	if got := srv.ReconnectCount(); got > failures+1 {
		t.Fatalf("reconnects %d exceed failures(%d)+1", got, failures)
	}
	if failures == 0 {
		t.Fatal("fault injection did not trigger - test is not exercising reconnects")
	}
	t.Logf("failures=%d reconnects=%d searches=%d", failures, srv.ReconnectCount(), srv.SearchCount())
}

// TestReconnectBoundedByFailures: with K injected kill events, the number of
// session rebuilds must not exceed K+1.
func TestReconnectBoundedByFailures(t *testing.T) {
	srv := newServer(t, testEntries)
	cfg := testConfig(t, srv)
	store := newMemStore()

	const failures = 4
	for i := 0; i < failures; i++ {
		dns, err := collect(context.Background(), store, cfg, testPageSize)
		if err != nil {
			t.Fatalf("query %d failed: %v", i, err)
		}
		assertCompleteSet(t, dns, testEntries)
		// Simulate a directory restart / idle disconnect between queries.
		srv.KillConnections()
	}

	// Final query after the last kill.
	dns, err := collect(context.Background(), store, cfg, testPageSize)
	if err != nil {
		t.Fatalf("final query failed: %v", err)
	}
	assertCompleteSet(t, dns, testEntries)

	if got := srv.ReconnectCount(); got > failures+1 {
		t.Fatalf("reconnects %d exceed failures(%d)+1", got, failures)
	}
	t.Logf("failures=%d reconnects=%d", failures, srv.ReconnectCount())
}

// TestFreshPagingStatePerQuery: a query stopped early (LIMIT) must not leak
// its paging cursor into the next query; every query starts at page one.
func TestFreshPagingStatePerQuery(t *testing.T) {
	srv := newServer(t, testEntries)
	cfg := testConfig(t, srv)
	store := newMemStore()
	ctx := context.Background()

	// Query 1: stop after 1500 rows (mid-way through page 2), like a LIMIT.
	var limited []string
	err := listEntries(ctx, store, cfg, testBaseDN, "(objectClass=*)", nil, testPageSize, func(e *ldap.Entry) bool {
		limited = append(limited, e.DN)
		return len(limited) < 1500
	})
	if err != nil {
		t.Fatalf("limited query failed: %v", err)
	}
	if len(limited) != 1500 {
		t.Fatalf("expected 1500 rows from limited query, got %d", len(limited))
	}

	// Query 2: must restart from the first page and return everything.
	dns, err := collect(ctx, store, cfg, testPageSize)
	if err != nil {
		t.Fatalf("full query failed: %v", err)
	}
	assertCompleteSet(t, dns, testEntries)

	// The limited query's rows must be a prefix of the full result.
	for i := 0; i < len(limited); i++ {
		if limited[i] != dns[i] {
			t.Fatalf("row %d differs between queries: %q vs %q (stale paging state?)", i, limited[i], dns[i])
		}
	}
}

// TestCancelStopsPromptly: a cancelled query must stop requesting pages and
// return the rows fetched so far within 200ms.
func TestCancelStopsPromptly(t *testing.T) {
	srv := newServer(t, testEntries)
	// 100ms of server-side latency per page so cancellation lands mid-wait.
	srv.SetPageDelay(100 * time.Millisecond)
	cfg := testConfig(t, srv)
	store := newMemStore()

	ctx, cancel := context.WithCancel(context.Background())

	var rows int
	done := make(chan error, 1)
	go func() {
		done <- listEntries(ctx, store, cfg, testBaseDN, "(objectClass=*)", nil, testPageSize, func(e *ldap.Entry) bool {
			rows++
			return true
		})
	}()

	// Let the first page complete, then cancel while the next page is in flight.
	time.Sleep(150 * time.Millisecond)
	cancelStart := time.Now()
	cancel()

	select {
	case err := <-done:
		elapsed := time.Since(cancelStart)
		if err != nil {
			t.Fatalf("cancelled query returned error: %v", err)
		}
		if elapsed > 200*time.Millisecond {
			t.Fatalf("query took %v to return after cancel (budget 200ms)", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("query did not return after cancellation")
	}

	if rows == 0 {
		t.Fatal("expected rows fetched before cancellation to be returned")
	}
	if rows >= testEntries {
		t.Fatalf("cancellation did not stop pagination: got all %d rows", rows)
	}

	// After cancellation, no further requests may hit the directory.
	searchesAtCancel := srv.SearchCount()
	time.Sleep(300 * time.Millisecond)
	if got := srv.SearchCount(); got != searchesAtCancel {
		t.Fatalf("directory received %d more requests after cancellation", got-searchesAtCancel)
	}

	// The next query on the same (shared) cache must start from a clean state.
	srv.SetPageDelay(0)
	dns, err := collect(context.Background(), store, cfg, testPageSize)
	if err != nil {
		t.Fatalf("query after cancellation failed: %v", err)
	}
	assertCompleteSet(t, dns, testEntries)
}

// TestConcurrentQueriesIsolated: concurrent queries sharing one session must
// all survive injected connection drops; one failure must not fail the
// others, and no row may be duplicated.
func TestConcurrentQueriesIsolated(t *testing.T) {
	srv := newServer(t, testEntries)
	cfg := testConfig(t, srv)
	store := newMemStore()

	const workers = 8
	var wg sync.WaitGroup
	errs := make([]error, workers)
	results := make([][]string, workers)

	// Killer goroutine: inject a bounded number of kill events (directory
	// restarts) while the queries are in flight, then leave the directory up
	// so queries can complete.
	const killEvents = 8
	var killerWg sync.WaitGroup
	killerWg.Add(1)
	go func() {
		defer killerWg.Done()
		for i := 0; i < killEvents; i++ {
			time.Sleep(5 * time.Millisecond)
			srv.KillConnections()
		}
	}()

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			dns, err := collect(context.Background(), store, cfg, testPageSize)
			errs[w] = err
			results[w] = dns
		}(w)
	}
	wg.Wait()
	killerWg.Wait()

	for w := 0; w < workers; w++ {
		if errs[w] != nil {
			t.Fatalf("worker %d failed: %v", w, errs[w])
		}
		assertCompleteSet(t, results[w], testEntries)
	}

	kills := srv.KillCount()
	if got := srv.ReconnectCount(); got > kills+1 {
		t.Fatalf("reconnects %d exceed kills(%d)+1", got, kills)
	}
	t.Logf("kills=%d reconnects=%d searches=%d", kills, srv.ReconnectCount(), srv.SearchCount())
}

// TestPerfAndMemory: 20 consecutive full queries (5 pages x 1000 entries)
// must have P95 <= 800ms, reuse the session (no rebuilds without failures),
// and not grow memory linearly with the query count.
func TestPerfAndMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping perf test in short mode")
	}
	srv := newServer(t, testEntries)
	cfg := testConfig(t, srv)
	store := newMemStore()
	ctx := context.Background()

	const queries = 20
	durations := make([]time.Duration, 0, queries)

	// Warm-up: establishes the shared session.
	warmDNS, err := collect(ctx, store, cfg, testPageSize)
	if err != nil {
		t.Fatalf("warm-up query failed: %v", err)
	}
	assertCompleteSet(t, warmDNS, testEntries)

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	for i := 0; i < queries; i++ {
		start := time.Now()
		dns, err := collect(ctx, store, cfg, testPageSize)
		if err != nil {
			t.Fatalf("query %d failed: %v", i, err)
		}
		durations = append(durations, time.Since(start))
		assertCompleteSet(t, dns, testEntries)
	}

	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	// P95 latency budget: 800ms.
	sorted := append([]time.Duration(nil), durations...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	p95 := sorted[int(float64(len(sorted))*0.95)-1]
	if p95 > 800*time.Millisecond {
		t.Fatalf("P95 latency %v exceeds 800ms budget (durations: %v)", p95, durations)
	}

	// No failures were injected: the shared session must be reused, not rebuilt.
	if got := srv.ReconnectCount(); got != 0 {
		t.Fatalf("unexpected session rebuilds without failures: %d", got)
	}

	// Memory must not grow linearly with query count. Allow a generous flat
	// overhead (32MB) for caches; linear growth over 20 x 5000 rows would be
	// far above that.
	growth := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	if growth > 32<<20 {
		t.Fatalf("heap grew by %d bytes over %d queries (possible leak)", growth, queries)
	}
	t.Logf("P95=%v max=%v heapGrowth=%d bytes", p95, sorted[len(sorted)-1], growth)
}

// BenchmarkListEntries measures a full paged list against the local
// simulated directory (5 pages x 1000 entries).
func BenchmarkListEntries(b *testing.B) {
	srv, err := ldaptest.NewServer(ldaptest.MakeEntries(testBaseDN, testEntries))
	if err != nil {
		b.Fatalf("failed to start mock directory: %v", err)
	}
	defer srv.Close()
	host, port := srv.HostPort()
	user, pass, base := "cn=admin,dc=example,dc=com", "secret", testBaseDN
	cfg := &ldapConfig{Host: &host, Port: &port, Username: &user, Password: &pass, BaseDN: &base}
	store := newMemStore()
	ctx := context.Background()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		n := 0
		err := listEntries(ctx, store, cfg, testBaseDN, "(objectClass=*)", nil, testPageSize, func(e *ldap.Entry) bool {
			n++
			return true
		})
		if err != nil {
			b.Fatalf("list failed: %v", err)
		}
		if n != testEntries {
			b.Fatalf("expected %d rows, got %d", testEntries, n)
		}
	}
}
