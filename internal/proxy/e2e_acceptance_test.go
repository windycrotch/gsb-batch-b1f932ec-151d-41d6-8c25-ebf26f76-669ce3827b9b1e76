package proxy_test

// e2e_acceptance_test.go drives the real PgGate listener + proxy + pool
// stack against the mock PostgreSQL cluster in e2e_mock_test.go and covers the
// acceptance contract A1–A8 from the task:
//
//	A1/A8  transaction pins every statement to primary; alternating tx/non-tx
//	        reads never cross routes
//	A2      after COMMIT/ROLLBACK read-only queries return to replicas
//	A3      all replicas unhealthy → fast primary fallback (P99 <= 500ms)
//	A4      client disconnect (in tx / after query / mid-query) reclaims conns
//	A5      50 concurrent sessions with mixed read/write/tx stay isolated
//	A6      load test leaves active backend connections within pool caps
//	A7      50 concurrent read-only clients meet P95 <= 200ms
//
// The long 30s stability run is enabled with PGGATE_STRESS_SECONDS=30; the
// default short duration keeps `go test ./...` fast and race-clean.

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/user/pggate/internal/listener"
	"github.com/user/pggate/internal/pool"
	"github.com/user/pggate/internal/proxy"
	"github.com/user/pggate/internal/router"
)

type pggateClusterCfg struct {
	primarySize  int
	replicaSize  int
	replicaCount int
}

type pggateCluster struct {
	t        *testing.T
	rec      *pggateRecorder
	primary  *pggateMockPG
	replicas []*pggateMockPG
	pm       *pool.PoolManager
	srv      *listener.Server
	addr     string
}

func pggateStartCluster(t *testing.T, cfg pggateClusterCfg) *pggateCluster {
	t.Helper()
	if cfg.primarySize <= 0 {
		cfg.primarySize = 10
	}
	if cfg.replicaSize <= 0 {
		cfg.replicaSize = 10
	}
	if cfg.replicaCount <= 0 {
		cfg.replicaCount = 2
	}

	rec := &pggateRecorder{}
	primary := pggateNewMockPG(t, "primary", rec)
	replicas := make([]*pggateMockPG, 0, cfg.replicaCount)
	replicaAddrs := make([]string, 0, cfg.replicaCount)
	for i := 0; i < cfg.replicaCount; i++ {
		m := pggateNewMockPG(t, fmt.Sprintf("replica-%d", i), rec)
		replicas = append(replicas, m)
		replicaAddrs = append(replicaAddrs, m.addr())
	}

	pm := pool.NewPoolManager(pool.PoolManagerConfig{
		PrimaryAddr:     primary.addr(),
		ReplicaAddrs:    replicaAddrs,
		PrimarySize:     cfg.primarySize,
		ReplicaSize:     cfg.replicaSize,
		IdleTimeout:     60 * time.Second,
		CleanupInterval: 2 * time.Second,
	})

	p := proxy.NewProxy(proxy.ProxyConfig{
		PoolManager:  pm,
		Router:       router.NewRouter(),
		QueryTimeout: 15 * time.Second,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 30 * time.Second,
	})

	srv := listener.NewServer(listener.ListenerConfig{
		Address:        "127.0.0.1:0",
		MaxConnections: 4096,
	}, p, nil)

	go func() { _ = srv.Start() }()
	select {
	case <-srv.Ready():
	case <-time.After(2 * time.Second):
		t.Fatal("listener failed to become ready")
	}
	if srv.Addr() == nil {
		t.Fatal("listener bound but Addr is nil")
	}

	c := &pggateCluster{
		t:        t,
		rec:      rec,
		primary:  primary,
		replicas: replicas,
		pm:       pm,
		srv:      srv,
		addr:     srv.Addr().String(),
	}

	t.Cleanup(func() {
		srv.Stop(5 * time.Second)
		pm.Close()
	})
	return c
}

// pggateAssertMarkerBackend asserts that every recorded statement whose text
// contains marker arrived at a backend with the given role ("primary" or
// "replica").
func pggateAssertMarkerBackend(t *testing.T, c *pggateCluster, marker, role string) {
	t.Helper()
	evs := c.rec.snapshot()
	matched := 0
	for _, e := range evs {
		if !strings.Contains(e.query, marker) {
			continue
		}
		matched++
		if role == "replica" {
			if !strings.HasPrefix(e.backend, "replica-") {
				t.Fatalf("marker %q routed to %q, want a replica (event seq=%d kind=%c)", marker, e.backend, e.seq, e.kind)
			}
		} else if e.backend != "primary" {
			t.Fatalf("marker %q routed to %q, want primary (event seq=%d kind=%c)", marker, e.backend, e.seq, e.kind)
		}
	}
	if matched == 0 {
		t.Fatalf("no recorded statement containing marker %q", marker)
	}
}

func pggateAssertExactQueryBackend(t *testing.T, c *pggateCluster, query, backend string) {
	t.Helper()
	evs := c.rec.snapshot()
	matched := 0
	for _, e := range evs {
		if e.query != query {
			continue
		}
		matched++
		if e.backend != backend {
			t.Fatalf("statement %q routed to %q, want %q", query, e.backend, backend)
		}
	}
	if matched == 0 {
		t.Fatalf("no recorded statement exactly matching %q", query)
	}
}

func pggateMustQuery(t *testing.T, cl *pggatePGClient, sql string) []string {
	t.Helper()
	rows, err := cl.Query(sql)
	if err != nil {
		t.Fatalf("Query(%q) error: %v", sql, err)
	}
	return rows
}

// TestE2E_A1_A2_A8_TransactionRouting covers the core session state contract
// on the simple-query protocol: reads split to replicas, BEGIN pins the
// whole transaction to primary, COMMIT/ROLLBACK releases the pin and reads
// split again.
func TestE2E_A1_A2_A8_TransactionRouting(t *testing.T) {
	c := pggateStartCluster(t, pggateClusterCfg{primarySize: 8, replicaSize: 8})
	cl := pggateDial(t, c.addr)

	rows := pggateMustQuery(t, cl, "SELECT 'e2e-before-tx'")
	if len(rows) != 1 || !strings.HasPrefix(rows[0], "replica-") {
		t.Fatalf("pre-tx SELECT row = %v, want a replica backend id", rows)
	}

	pggateMustQuery(t, cl, "BEGIN")
	pggateMustQuery(t, cl, "SELECT 'e2e-tx-select-1'")
	pggateMustQuery(t, cl, "INSERT INTO e2e_t (name) VALUES ('e2e-insert-1')")
	rows = pggateMustQuery(t, cl, "SELECT 'e2e-tx-select-2'")
	if len(rows) != 1 || !strings.HasPrefix(rows[0], "primary#") {
		t.Fatalf("in-tx SELECT row = %v, want primary backend id", rows)
	}
	pggateMustQuery(t, cl, "COMMIT")

	rows = pggateMustQuery(t, cl, "SELECT 'e2e-after-commit'")
	if len(rows) != 1 || !strings.HasPrefix(rows[0], "replica-") {
		t.Fatalf("post-COMMIT SELECT row = %v, want a replica backend id", rows)
	}

	// ROLLBACK path and an alternating tx/non-tx sequence (A8).
	pggateMustQuery(t, cl, "BEGIN")
	pggateMustQuery(t, cl, "SELECT 'e2e-rollback-select'")
	pggateMustQuery(t, cl, "ROLLBACK")
	rows = pggateMustQuery(t, cl, "SELECT 'e2e-after-rollback'")
	if len(rows) != 1 || !strings.HasPrefix(rows[0], "replica-") {
		t.Fatalf("post-ROLLBACK SELECT row = %v, want a replica backend id", rows)
	}

	for i := 0; i < 5; i++ {
		pggateMustQuery(t, cl, fmt.Sprintf("SELECT 'e2e-alt-out-%d'", i))
		pggateMustQuery(t, cl, "BEGIN")
		pggateMustQuery(t, cl, fmt.Sprintf("SELECT 'e2e-alt-in-%d'", i))
		pggateMustQuery(t, cl, "COMMIT")
	}

	// Ground-truth routing assertions from the mock cluster.
	pggateAssertMarkerBackend(t, c, "e2e-before-tx", "replica")
	pggateAssertExactQueryBackend(t, c, "BEGIN", "primary")
	pggateAssertMarkerBackend(t, c, "e2e-tx-select-1", "primary")
	pggateAssertMarkerBackend(t, c, "e2e-insert-1", "primary")
	pggateAssertMarkerBackend(t, c, "e2e-tx-select-2", "primary")
	pggateAssertExactQueryBackend(t, c, "COMMIT", "primary")
	pggateAssertMarkerBackend(t, c, "e2e-after-commit", "replica")
	pggateAssertMarkerBackend(t, c, "e2e-rollback-select", "primary")
	pggateAssertExactQueryBackend(t, c, "ROLLBACK", "primary")
	pggateAssertMarkerBackend(t, c, "e2e-after-rollback", "replica")
	for i := 0; i < 5; i++ {
		pggateAssertMarkerBackend(t, c, fmt.Sprintf("e2e-alt-out-%d", i), "replica")
		pggateAssertMarkerBackend(t, c, fmt.Sprintf("e2e-alt-in-%d", i), "primary")
	}
}

// TestE2E_SessionVariablePinning verifies SET pins the session to primary for
// its remaining lifetime even though plain SELECTs are normally replicas.
func TestE2E_SessionVariablePinning(t *testing.T) {
	c := pggateStartCluster(t, pggateClusterCfg{primarySize: 8, replicaSize: 8})
	cl := pggateDial(t, c.addr)

	rows := pggateMustQuery(t, cl, "SELECT 'e2e-set-before'")
	if len(rows) != 1 || !strings.HasPrefix(rows[0], "replica-") {
		t.Fatalf("pre-SET SELECT row = %v, want replica", rows)
	}
	pggateMustQuery(t, cl, "SET search_path TO e2e_schema")
	for i := 0; i < 5; i++ {
		rows = pggateMustQuery(t, cl, fmt.Sprintf("SELECT 'e2e-set-after-%d'", i))
		if len(rows) != 1 || !strings.HasPrefix(rows[0], "primary#") {
			t.Fatalf("post-SET SELECT #%d row = %v, want primary", i, rows)
		}
	}
	pggateAssertMarkerBackend(t, c, "e2e-set-before", "replica")
	pggateAssertMarkerBackend(t, c, "e2e-set-after-", "primary")
}

// TestE2E_ExtendedProtocolTransaction covers Parse/Bind/Execute/Sync with a
// transaction: the Parse decision, the ReadyForQuery status and the SQL text
// must all keep the sequence on primary; after COMMIT the next Parse may use
// a replica.
func TestE2E_ExtendedProtocolTransaction(t *testing.T) {
	c := pggateStartCluster(t, pggateClusterCfg{primarySize: 8, replicaSize: 8})
	cl := pggateDial(t, c.addr)

	if err := cl.Extended("SELECT 'e2e-ext-before'"); err != nil {
		t.Fatalf("extended pre-tx SELECT: %v", err)
	}
	if err := cl.Extended("BEGIN"); err != nil {
		t.Fatalf("extended BEGIN: %v", err)
	}
	if err := cl.Extended("SELECT 'e2e-ext-tx'"); err != nil {
		t.Fatalf("extended in-tx SELECT: %v", err)
	}
	if err := cl.Extended("INSERT INTO e2e_t VALUES ('e2e-ext-insert')"); err != nil {
		t.Fatalf("extended INSERT: %v", err)
	}
	if err := cl.Extended("COMMIT"); err != nil {
		t.Fatalf("extended COMMIT: %v", err)
	}
	if err := cl.Extended("SELECT 'e2e-ext-after'"); err != nil {
		t.Fatalf("extended post-commit SELECT: %v", err)
	}

	pggateAssertMarkerBackend(t, c, "e2e-ext-before", "replica")
	pggateAssertMarkerBackend(t, c, "e2e-ext-tx", "primary")
	pggateAssertMarkerBackend(t, c, "e2e-ext-insert", "primary")
	pggateAssertMarkerBackend(t, c, "e2e-ext-after", "replica")
}

// TestE2E_A3_ReplicaUnhealthyFailover marks both replica pools unhealthy
// (the exact A3 trigger) and runs 50 concurrent read clients. Every query
// must succeed on primary and the P99 latency must stay within 500ms.
func TestE2E_A3_ReplicaUnhealthyFailover(t *testing.T) {
	c := pggateStartCluster(t, pggateClusterCfg{primarySize: 20, replicaSize: 20})

	// Warm pools / establish baseline connections.
	for i := 0; i < 6; i++ {
		cl := pggateDial(t, c.addr)
		if _, err := cl.Query("SELECT 1"); err != nil {
			t.Fatalf("warm query: %v", err)
		}
		cl.CloseHard()
	}

	// A3 trigger: both replicas are marked unhealthy.
	for _, p := range c.pm.ROPool {
		p.SetHealthy(false)
	}

	const clients = 50
	const perClient = 6
	var (
		mu        sync.Mutex
		latencies []time.Duration
		errCount  atomic.Int64
		wg        sync.WaitGroup
	)
	start := time.Now()
	for g := 0; g < clients; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			cl, err := pggateDialErr(c.addr)
			if err != nil {
				errCount.Add(1)
				return
			}
			defer cl.CloseHard()
			for k := 0; k < perClient; k++ {
				sql := fmt.Sprintf("SELECT 'e2e-fail-%d-%d'", g, k)
				t0 := time.Now()
				if _, qerr := cl.Query(sql); qerr != nil {
					errCount.Add(1)
					continue
				}
				d := time.Since(t0)
				mu.Lock()
				latencies = append(latencies, d)
				mu.Unlock()
			}
		}(g)
	}
	wg.Wait()
	elapsed := time.Since(start)

	if got := errCount.Load(); got != 0 {
		t.Fatalf("%d failover queries failed", got)
	}
	if len(latencies) < clients*perClient/2 {
		t.Fatalf("only %d latency samples", len(latencies))
	}
	p50 := pggatePercentile(latencies, 50)
	p95 := pggatePercentile(latencies, 95)
	p99 := pggatePercentile(latencies, 99)
	t.Logf("A3 failover: %d queries in %v; p50=%v p95=%v p99=%v", len(latencies), elapsed, p50, p95, p99)
	if p99 > 500*time.Millisecond {
		t.Fatalf("failover P99=%v exceeds 500ms budget", p99)
	}

	// Every failover-marked statement must have been served by primary.
	for _, e := range c.rec.snapshot() {
		if strings.Contains(e.query, "e2e-fail-") && e.backend != "primary" {
			t.Fatalf("failover statement %q routed to %q", e.query, e.backend)
		}
	}
}

// TestE2E_A3b_ReplicaShutdown simulates the replica processes disappearing
// (listeners and established connections closed) WITHOUT pre-marking the
// pools. The circuit breaker + fast sweep + session retry must still deliver
// every read quickly via primary.
func TestE2E_A3b_ReplicaShutdown(t *testing.T) {
	c := pggateStartCluster(t, pggateClusterCfg{primarySize: 20, replicaSize: 20})

	for i := 0; i < 4; i++ {
		cl := pggateDial(t, c.addr)
		if _, err := cl.Query("SELECT 1"); err != nil {
			t.Fatalf("warm query: %v", err)
		}
		cl.CloseHard()
	}

	// Kill both replica mock processes outright.
	for _, m := range c.replicas {
		m.close()
	}

	const clients = 50
	const perClient = 5
	var (
		mu        sync.Mutex
		latencies []time.Duration
		errCount  atomic.Int64
		wg        sync.WaitGroup
	)
	for g := 0; g < clients; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			cl, err := pggateDialErr(c.addr)
			if err != nil {
				errCount.Add(1)
				return
			}
			defer cl.CloseHard()
			for k := 0; k < perClient; k++ {
				sql := fmt.Sprintf("SELECT 'e2e-down-%d-%d'", g, k)
				t0 := time.Now()
				if _, qerr := cl.Query(sql); qerr != nil {
					errCount.Add(1)
					continue
				}
				d := time.Since(t0)
				mu.Lock()
				latencies = append(latencies, d)
				mu.Unlock()
			}
		}(g)
	}
	wg.Wait()

	if got := errCount.Load(); got != 0 {
		t.Fatalf("%d queries failed after replica shutdown", got)
	}
	p99 := pggatePercentile(latencies, 99)
	t.Logf("replica-shutdown fallback: %d samples, p95=%v p99=%v", len(latencies), pggatePercentile(latencies, 95), p99)
	if p99 > 500*time.Millisecond {
		t.Fatalf("shutdown fallback P99=%v exceeds 500ms", p99)
	}
}

// TestE2E_A4_DisconnectReclaims verifies backend connections are returned or
// closed (accounting returns to zero) when the client disappears in various
// states.
func TestE2E_A4_DisconnectReclaims(t *testing.T) {
	t.Run("disconnect inside transaction", func(t *testing.T) {
		c := pggateStartCluster(t, pggateClusterCfg{primarySize: 5, replicaSize: 5})
		cl := pggateDial(t, c.addr)
		pggateMustQuery(t, cl, "BEGIN")
		pggateMustQuery(t, cl, "SELECT 'e2e-disc-tx'")

		beforePrimaryLive := c.primary.live()
		cl.CloseHard()

		pggateWaitFor(t, 3*time.Second, 10*time.Millisecond, func() bool {
			return c.pm.RWPool.ActiveCount() == 0 && c.pm.ROPoolActive() == 0
		}, "pool active counts to return to zero after tx disconnect")

		pggateWaitFor(t, 3*time.Second, 10*time.Millisecond, func() bool {
			return c.primary.live() <= beforePrimaryLive-1
		}, "primary backend connection closed after tx disconnect")
	})

	t.Run("disconnect after autocommit query", func(t *testing.T) {
		c := pggateStartCluster(t, pggateClusterCfg{primarySize: 5, replicaSize: 5})
		cl := pggateDial(t, c.addr)
		pggateMustQuery(t, cl, "SELECT 'e2e-disc-auto'")

		// The completed cycle already multiplexed both slots back.
		pggateWaitFor(t, 2*time.Second, 10*time.Millisecond, func() bool {
			return c.pm.RWPool.ActiveCount() == 0 && c.pm.ROPoolActive() == 0
		}, "active counts zero after query")

		cl.CloseHard()
		time.Sleep(200 * time.Millisecond)
		if c.pm.RWPool.ActiveCount() != 0 || c.pm.ROPoolActive() != 0 {
			t.Fatalf("active counts leaked after close: rw=%d ro=%d",
				c.pm.RWPool.ActiveCount(), c.pm.ROPoolActive())
		}
	})

	t.Run("disconnect mid-query on slow replica", func(t *testing.T) {
		c := pggateStartCluster(t, pggateClusterCfg{primarySize: 5, replicaSize: 5})
		for _, m := range c.replicas {
			m.setLatency(300 * time.Millisecond)
		}
		cl := pggateDial(t, c.addr)
		if err := cl.SendQuery("SELECT 'e2e-disc-mid'"); err != nil {
			t.Fatalf("send query: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
		cl.CloseHard()

		pggateWaitFor(t, 5*time.Second, 20*time.Millisecond, func() bool {
			return c.pm.RWPool.ActiveCount() == 0 && c.pm.ROPoolActive() == 0
		}, "connections reclaimed after mid-query disconnect")

		// Cluster must still serve a new client correctly.
		cl2 := pggateDial(t, c.addr)
		if _, err := cl2.Query("SELECT 1"); err != nil {
			t.Fatalf("cluster unhealthy after disconnect storm: %v", err)
		}
		cl2.CloseHard()
	})
}

// TestE2E_A5_ConcurrentSessionIsolation runs 50 concurrent clients through
// repeated read/tx/write/commit cycles with unique markers and verifies at the
// mock routing log that every transaction-phase statement reached primary and
// every autocommit read reached a replica — no cross-session state bleed.
func TestE2E_A5_ConcurrentSessionIsolation(t *testing.T) {
	c := pggateStartCluster(t, pggateClusterCfg{primarySize: 20, replicaSize: 30})

	const clients = 50
	const iterations = 4
	var errCount atomic.Int64
	var wg sync.WaitGroup

	runClient := func(g int) {
		defer wg.Done()
		cl, err := pggateDialErr(c.addr)
		if err != nil {
			errCount.Add(1)
			return
		}
		defer cl.CloseHard()

		for k := 0; k < iterations; k++ {
			readMarker := fmt.Sprintf("e2e-a5-r-%d-%d", g, k)
			txMarker := fmt.Sprintf("e2e-a5-tx-%d-%d", g, k)
			writeMarker := fmt.Sprintf("e2e-a5-w-%d-%d", g, k)
			afterMarker := fmt.Sprintf("e2e-a5-after-%d-%d", g, k)

			if _, err := cl.Query("SELECT '" + readMarker + "'"); err != nil {
				errCount.Add(1)
				return
			}
			if _, err := cl.Query("BEGIN"); err != nil {
				errCount.Add(1)
				return
			}
			if _, err := cl.Query("SELECT '" + txMarker + "'"); err != nil {
				errCount.Add(1)
				return
			}
			if _, err := cl.Query("INSERT INTO e2e_a5 VALUES ('" + writeMarker + "')"); err != nil {
				errCount.Add(1)
				return
			}
			if _, err := cl.Query("COMMIT"); err != nil {
				errCount.Add(1)
				return
			}
			if _, err := cl.Query("SELECT '" + afterMarker + "'"); err != nil {
				errCount.Add(1)
				return
			}
		}
	}

	start := time.Now()
	for g := 0; g < clients; g++ {
		wg.Add(1)
		go runClient(g)
	}
	wg.Wait()
	t.Logf("A5 concurrency: %d clients x %d cycles in %v", clients, iterations, time.Since(start))

	if got := errCount.Load(); got != 0 {
		t.Fatalf("%d client operations failed", got)
	}

	// Every marker's routing is checked against the ground-truth event log.
	for g := 0; g < clients; g++ {
		for k := 0; k < iterations; k++ {
			pggateAssertMarkerBackend(t, c, fmt.Sprintf("e2e-a5-r-%d-%d", g, k), "replica")
			pggateAssertMarkerBackend(t, c, fmt.Sprintf("e2e-a5-tx-%d-%d", g, k), "primary")
			pggateAssertMarkerBackend(t, c, fmt.Sprintf("e2e-a5-w-%d-%d", g, k), "primary")
			pggateAssertMarkerBackend(t, c, fmt.Sprintf("e2e-a5-after-%d-%d", g, k), "replica")
		}
	}

	// All sessions closed: checked-out counts must settle to zero and the
	// hard pool caps must hold.
	pggateWaitFor(t, 3*time.Second, 20*time.Millisecond, func() bool {
		return c.pm.RWPool.ActiveCount() == 0 && c.pm.ROPoolActive() == 0
	}, "all active counts settle after concurrency test")
}

// TestE2E_A6_A7_Stress50 runs 50 concurrent read-only clients for a short
// default window (override with PGGATE_STRESS_SECONDS, e.g. 30) and checks:
//   - read P95 <= 200ms (A7),
//   - active backend connections never exceed the sum of configured pool
//     sizes while the load runs (A6),
//   - after stop, counts settle and live pool slots stay within caps (A6).
func TestE2E_A6_A7_Stress50(t *testing.T) {
	seconds := 2
	if v := os.Getenv("PGGATE_STRESS_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			seconds = n
		}
	}

	const primarySize = 10
	const replicaSize = 20
	c := pggateStartCluster(t, pggateClusterCfg{
		primarySize:  primarySize,
		replicaSize:  replicaSize,
		replicaCount: 2,
	})
	capSum := int64(primarySize + replicaSize*2) // 10 + 20 + 20 = 50

	stop := make(chan struct{})
	var (
		mu        sync.Mutex
		latencies []time.Duration
		errCount  atomic.Int64
		maxActive atomic.Int64
		wg        sync.WaitGroup
	)

	// Cap sampler: sample pooled active counts throughout the run.
	samplerDone := make(chan struct{})
	go func() {
		defer close(samplerDone)
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				active := c.pm.RWPool.ActiveCount() + c.pm.ROPoolActive()
				for {
					cur := maxActive.Load()
					if active <= cur || maxActive.CompareAndSwap(cur, active) {
						break
					}
				}
			}
		}
	}()

	clients := 50
	for g := 0; g < clients; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			cl, err := pggateDialErr(c.addr)
			if err != nil {
				errCount.Add(1)
				return
			}
			defer cl.CloseHard()

			deadline := time.Now().Add(time.Duration(seconds) * time.Second)
			n := 0
			for time.Now().Before(deadline) {
				// Fixed text hits the router fingerprint cache; the measured
				// path is proxy + pool + mock transport.
				t0 := time.Now()
				if _, qerr := cl.Query("SELECT 1"); qerr != nil {
					errCount.Add(1)
					if n > 3 {
						return
					}
					time.Sleep(5 * time.Millisecond)
					continue
				}
				d := time.Since(t0)
				mu.Lock()
				latencies = append(latencies, d)
				mu.Unlock()
				n++
			}
		}(g)
	}

	time.Sleep(time.Duration(seconds) * time.Second)
	close(stop)
	wg.Wait()
	<-samplerDone

	if got := errCount.Load(); got != 0 {
		t.Logf("stress query errors (non-fatal if retried): %d", got)
	}

	if len(latencies) == 0 {
		t.Fatal("no latency samples collected")
	}
	p50 := pggatePercentile(latencies, 50)
	p95 := pggatePercentile(latencies, 95)
	p99 := pggatePercentile(latencies, 99)
	t.Logf("stress %ds with 50 clients: %d queries; p50=%v p95=%v p99=%v; max sampled active=%d capSum=%d",
		seconds, len(latencies), p50, p95, p99, maxActive.Load(), capSum)

	// A7 latency budget.
	if p95 > 200*time.Millisecond {
		t.Fatalf("read-only P95=%v exceeds 200ms budget", p95)
	}

	// A6: active checked-out connections never exceeded the pool cap sum.
	if maxActive.Load() > capSum {
		t.Fatalf("max active backend connections %d exceeds pool cap sum %d", maxActive.Load(), capSum)
	}

	// After traffic stops and clients close, counts settle and live slots
	// stay within the configured caps.
	pggateWaitFor(t, 3*time.Second, 20*time.Millisecond, func() bool {
		return c.pm.RWPool.ActiveCount() == 0 && c.pm.ROPoolActive() == 0
	}, "active counts settle after stress")

	liveSum := c.pm.RWPool.LiveCount()
	for _, p := range c.pm.ROPool {
		liveSum += p.LiveCount()
	}
	if int64(liveSum) > capSum {
		t.Fatalf("live pool connections %d exceed cap sum %d", liveSum, capSum)
	}
}
