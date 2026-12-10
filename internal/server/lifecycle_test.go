// lifecycle_test.go validates the converging session lifecycle end-to-end over
// real TCP sockets and the real HTTP public entry point (no external network):
//
//   - register -> disconnect -> re-register cycles always succeed and release
//     the subdomain (plus parked data conns) within the 1s budget;
//   - a late data connection from an old session never enters a new session;
//   - a full data-conn pool yields an explicit 503 within 200ms (not a 5s 504);
//   - shutdown stops new registrations/visitors and closes every session within
//     2s, leaving no usable subdomain behind;
//   - concurrent registrations of one subdomain have exactly one winner and no
//     half-registered state.
package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kernelshard/expose/internal/server/protocol"
)

// startTestServer boots a real server on ephemeral ports and returns it once
// both listeners are ready.
func startTestServer(t *testing.T, domain string) *Server {
	t.Helper()
	srv := NewServer(domain, 0, 0)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		_ = srv.Stop()
	})
	go func() { _ = srv.Start(ctx) }()
	select {
	case <-srv.Ready():
	case <-time.After(2 * time.Second):
		t.Fatal("test server never became ready")
	}
	return srv
}

// testClient is a minimal loopback tunnel client speaking the wire protocol.
type testClient struct {
	controlConn net.Conn
	resp        protocol.TunnelResponse
}

// register dials the control plane and registers subdomain.
func register(t *testing.T, controlAddr, subdomain string) *testClient {
	t.Helper()
	conn, err := net.Dial("tcp", controlAddr)
	if err != nil {
		t.Fatalf("dial control plane: %v", err)
	}
	req := protocol.TunnelRequest{Type: protocol.TypeControl, Subdomain: subdomain}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		conn.Close()
		t.Fatalf("encode register: %v", err)
	}
	var resp protocol.TunnelResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		conn.Close()
		t.Fatalf("decode register response: %v", err)
	}
	if resp.Error != "" {
		conn.Close()
	}
	return &testClient{controlConn: conn, resp: resp}
}

// openDataConn dials a data socket for this client's session.
func (c *testClient) openDataConn(t *testing.T) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", c.controlConn.RemoteAddr().String())
	if err != nil {
		t.Fatalf("dial data conn: %v", err)
	}
	req := protocol.TunnelRequest{
		Type:          protocol.TypeData,
		Subdomain:     c.resp.Subdomain,
		SessionSecret: c.resp.SessionSecret,
	}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		conn.Close()
		t.Fatalf("encode data handshake: %v", err)
	}
	return conn
}

// close simulates a client going away (control socket drop).
func (c *testClient) close() { _ = c.controlConn.Close() }

// waitForRelease polls until the subdomain is no longer registered, returning
// how long release took. Fails the test if it exceeds the 1 second budget.
func waitForRelease(t *testing.T, srv *Server, subdomain string, budget time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	deadline := start.Add(budget)
	for time.Now().Before(deadline) {
		if _, ok := srv.tunnels.Load(subdomain); !ok {
			return time.Since(start)
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("subdomain %q was not released within %s", subdomain, budget)
	return budget
}

// waitForRegistered polls until the subdomain shows up in the registry.
func waitForRegistered(t *testing.T, srv *Server, subdomain string, budget time.Duration) {
	t.Helper()
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		if _, ok := srv.tunnels.Load(subdomain); ok {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("subdomain %q did not register within %s", subdomain, budget)
}

// publicHTTPAddr returns the host:port of the public listener for raw dialing.
func publicHTTPAddr(srv *Server) string {
	return srv.publicListener.Addr().String()
}

// doVisitorRequest issues one HTTP/1.1 request with a subdomain Host header and
// returns status code, latency and any read error.
func doVisitorRequest(t *testing.T, srv *Server, subdomain string) (int, time.Duration, error) {
	t.Helper()
	start := time.Now()
	conn, err := net.Dial("tcp", publicHTTPAddr(srv))
	if err != nil {
		return 0, time.Since(start), err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(6 * time.Second))
	req := fmt.Sprintf("GET / HTTP/1.1\r\nHost: %s.localhost\r\nConnection: close\r\n\r\n", subdomain)
	if _, err := conn.Write([]byte(req)); err != nil {
		return 0, time.Since(start), err
	}
	br := bufio.NewReader(conn)
	// Read just the status line.
	line, err := br.ReadString('\n')
	latency := time.Since(start)
	if err != nil {
		return 0, latency, err
	}
	var code int
	if _, scanErr := fmt.Sscanf(line, "HTTP/1.1 %d", &code); scanErr != nil {
		return 0, latency, fmt.Errorf("bad status line %q: %w", line, scanErr)
	}
	return code, latency, nil
}

// TestLifecycle_RegisterDisconnectReRegister_200 is the headline acceptance
// test: 200 consecutive cycles must re-register with 100% success, and the
// release-to-reregister P95 must stay under 1 second.
func TestLifecycle_RegisterDisconnectReRegister_200(t *testing.T) {
	srv := startTestServer(t, "localhost")
	const sub = "cyclic-app"
	const cycles = 200

	releaseLatencies := make([]time.Duration, 0, cycles)
	for i := range cycles {
		client := register(t, srv.ControlAddr(), sub)
		if client.resp.Error != "" {
			t.Fatalf("cycle %d: registration rejected: %s", i, client.resp.Error)
		}
		waitForRegistered(t, srv, sub, time.Second)

		// Park a data connection so we can also prove it is released on disconnect.
		dataConn := client.openDataConn(t)
		waitForParked(t, srv, sub)

		// Client drops the control connection (simulating a network failure).
		client.close()

		releaseLatencies = append(releaseLatencies, waitForRelease(t, srv, sub, time.Second))

		// The parked data socket must have been closed server-side.
		assertClosed(t, dataConn, time.Second)

		// Immediate re-registration of the same subdomain must succeed.
		next := register(t, srv.ControlAddr(), sub)
		if next.resp.Error != "" {
			t.Fatalf("cycle %d: re-registration rejected: %s", i, next.resp.Error)
		}
		if _, ok := srv.tunnels.Load(sub); !ok {
			t.Fatalf("cycle %d: subdomain missing after re-register", i)
		}
		next.close()
		waitForRelease(t, srv, sub, time.Second)
	}

	p95 := percentile(releaseLatencies, 95)
	t.Logf("release latency: max=%s p95=%s p50=%s",
		maxDur(releaseLatencies), p95, percentile(releaseLatencies, 50))
	if p95 > time.Second {
		t.Fatalf("release P95 %s exceeds 1s budget", p95)
	}
}

// waitForParked blocks until the session for subdomain has one parked conn.
func waitForParked(t *testing.T, srv *Server, subdomain string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		val, ok := srv.tunnels.Load(subdomain)
		if ok && len(val.(*Session).dataConns) > 0 {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("data connection for %q never parked", subdomain)
}

// assertClosed fails if conn stays readable/open beyond the budget.
func assertClosed(t *testing.T, conn net.Conn, budget time.Duration) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(budget))
	buf := make([]byte, 16)
	if _, err := conn.Read(buf); err == nil {
		t.Fatalf("expected socket to be closed, but read succeeded")
	}
}

// TestLifecycle_HeartbeatTimeout_ReleasesWithinBudget proves a silent client is
// evicted when the heartbeat deadline fires and the release still converges.
func TestLifecycle_HeartbeatTimeout_ReleasesWithinBudget(t *testing.T) {
	srv := startTestServer(t, "localhost")
	srv.SetControlTimeout(100 * time.Millisecond)
	const sub = "ghost"

	client := register(t, srv.ControlAddr(), sub)
	if client.resp.Error != "" {
		t.Fatalf("register failed: %s", client.resp.Error)
	}
	dataConn := client.openDataConn(t)
	waitForParked(t, srv, sub)

	// Client stays silent; server must time out the heartbeat and evict.
	release := waitForRelease(t, srv, sub, time.Second)
	if release > time.Second {
		t.Fatalf("heartbeat release took %s", release)
	}
	assertClosed(t, dataConn, time.Second)
	// Control socket should also be closed by the server.
	assertClosed(t, client.controlConn, time.Second)

	// Subdomain is immediately reusable.
	next := register(t, srv.ControlAddr(), sub)
	if next.resp.Error != "" {
		t.Fatalf("re-registration after heartbeat timeout rejected: %s", next.resp.Error)
	}
	next.close()
}

// TestLifecycle_StaleDataConn_NeverEntersNewSession is the epoch guard: a data
// socket authenticated against the old session must not land in the new pool.
func TestLifecycle_StaleDataConn_NeverEntersNewSession(t *testing.T) {
	srv := startTestServer(t, "localhost")
	const sub = "reborn"

	old := register(t, srv.ControlAddr(), sub)
	if old.resp.Error != "" {
		t.Fatalf("first register failed: %s", old.resp.Error)
	}
	oldSecret := old.resp.SessionSecret
	old.close()
	waitForRelease(t, srv, sub, time.Second)

	// A brand-new session takes over the same subdomain with a new secret.
	fresh := register(t, srv.ControlAddr(), sub)
	if fresh.resp.Error != "" {
		t.Fatalf("second register failed: %s", fresh.resp.Error)
	}
	if fresh.resp.SessionSecret == oldSecret {
		t.Fatal("expected a new session secret after re-registration")
	}
	val, ok := srv.tunnels.Load(sub)
	if !ok {
		t.Fatal("re-registered subdomain missing")
	}
	newSession := val.(*Session)

	// 1. A late socket presenting the OLD secret must be rejected.
	stale := dialDataHandshake(t, srv.ControlAddr(), sub, oldSecret)
	assertClosed(t, stale, time.Second)
	if len(newSession.dataConns) != 0 {
		t.Fatal("stale data conn with old secret entered the new session pool")
	}

	// 2. A late socket presenting a garbage secret is also rejected.
	bogus := dialDataHandshake(t, srv.ControlAddr(), sub, "not-the-secret")
	assertClosed(t, bogus, time.Second)
	if len(newSession.dataConns) != 0 {
		t.Fatal("bogus data conn entered the new session pool")
	}

	// 3. A legitimate socket from the new session is accepted.
	good := fresh.openDataConn(t)
	waitForParked(t, srv, sub)
	good.Close()
	fresh.close()
}

// dialDataHandshake opens a raw data connection with an arbitrary secret.
func dialDataHandshake(t *testing.T, controlAddr, sub, secret string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", controlAddr)
	if err != nil {
		t.Fatalf("dial data: %v", err)
	}
	req := protocol.TunnelRequest{Type: protocol.TypeData, Subdomain: sub, SessionSecret: secret}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		conn.Close()
		t.Fatalf("encode data: %v", err)
	}
	return conn
}

// TestLifecycle_PoolFull_Returns503_Fast: with no data connections parked, 100
// visitor requests must each get a 503 with P95 latency under 200ms, instead of
// waiting ~5s for a 504.
func TestLifecycle_PoolFull_Returns503_Fast(t *testing.T) {
	srv := startTestServer(t, "localhost")
	const sub = "busy-app"

	client := register(t, srv.ControlAddr(), sub)
	if client.resp.Error != "" {
		t.Fatalf("register failed: %s", client.resp.Error)
	}
	// Deliberately do NOT park any data connections: the pool stays empty,
	// mirroring a fully-consumed pool where every visitor must be rejected.

	const n = 100
	latencies := make([]time.Duration, 0, n)
	for range n {
		code, latency, err := doVisitorRequest(t, srv, sub)
		if err != nil {
			t.Fatalf("visitor request error: %v", err)
		}
		if code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503, got %d after %s", code, latency)
		}
		latencies = append(latencies, latency)
	}
	p95 := percentile(latencies, 95)
	t.Logf("pool-full 503 latency: max=%s p95=%s p50=%s",
		maxDur(latencies), p95, percentile(latencies, 50))
	if p95 > 200*time.Millisecond {
		t.Fatalf("503 P95 %s exceeds 200ms budget", p95)
	}
	client.close()
}

// TestLifecycle_Shutdown_ClosesAllSessions_Within2s exercises the full shutdown
// contract: no new registrations/visitors, all sessions and data conns closed
// within 2s, no subdomain left usable after Stop returns.
func TestLifecycle_Shutdown_ClosesAllSessions_Within2s(t *testing.T) {
	srv := startTestServer(t, "localhost")

	const tenants = 5
	clients := make([]*testClient, 0, tenants)
	dataConns := make([]net.Conn, 0, tenants)
	for i := range tenants {
		sub := fmt.Sprintf("tenant-%d", i)
		c := register(t, srv.ControlAddr(), sub)
		if c.resp.Error != "" {
			t.Fatalf("register %s: %s", sub, c.resp.Error)
		}
		clients = append(clients, c)
		dc := c.openDataConn(t)
		dataConns = append(dataConns, dc)
		waitForParked(t, srv, sub)
	}

	// Stop must return within the 2s budget.
	done := make(chan struct{})
	var stopErr error
	start := time.Now()
	go func() {
		stopErr = srv.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop() did not return within 2s")
	}
	shutdownTook := time.Since(start)
	if stopErr != nil {
		t.Fatalf("Stop returned error: %v", stopErr)
	}
	t.Logf("shutdown completed in %s", shutdownTook)

	// No subdomain registration may survive.
	for _, c := range clients {
		if _, ok := srv.tunnels.Load(c.resp.Subdomain); ok {
			t.Fatalf("subdomain %s still registered after shutdown", c.resp.Subdomain)
		}
	}

	// Clients must observe their control and data sockets closing.
	for i, c := range clients {
		assertClosed(t, c.controlConn, time.Second)
		assertClosed(t, dataConns[i], time.Second)
	}

	// New registrations are refused with an explicit error.
	conn, err := net.Dial("tcp", srv.ControlAddr())
	if err == nil {
		defer conn.Close()
		_ = json.NewEncoder(conn).Encode(protocol.TunnelRequest{Type: protocol.TypeControl, Subdomain: "late"})
		var resp protocol.TunnelResponse
		decErr := json.NewDecoder(conn).Decode(&resp)
		if decErr != nil || resp.Error == "" {
			t.Fatalf("expected explicit shutdown error on late register, resp=%+v err=%v", resp, decErr)
		}
	}

	// New visitor requests get a 503 (listener closed or handler gate).
	if ln := srv.publicListener; ln != nil {
		if vconn, derr := net.Dial("tcp", ln.Addr().String()); derr == nil {
			defer vconn.Close()
			_ = vconn.SetDeadline(time.Now().Add(time.Second))
			_, _ = vconn.Write([]byte("GET / HTTP/1.1\r\nHost: tenant-0.localhost\r\nConnection: close\r\n\r\n"))
			b, _ := io.ReadAll(vconn)
			if len(b) > 0 && !strings.Contains(string(b), "503") {
				t.Fatalf("expected 503 after shutdown, got: %s", string(b))
			}
		}
	}
}

// TestLifecycle_ConcurrentRegistration_ExactlyOneWinner hammers one subdomain
// with many simultaneous registrations: exactly one succeeds, the rest get an
// explicit error, and no half-registration remains once all settle.
func TestLifecycle_ConcurrentRegistration_ExactlyOneWinner(t *testing.T) {
	srv := startTestServer(t, "localhost")
	const sub = "contested"
	const contenders = 50

	var wg sync.WaitGroup
	results := make([]string, contenders) // "" for success, else error text
	conns := make([]net.Conn, contenders) // hold sockets open for the whole race
	for i := range contenders {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			conn, err := net.Dial("tcp", srv.ControlAddr())
			if err != nil {
				results[idx] = err.Error()
				return
			}
			conns[idx] = conn
			_ = json.NewEncoder(conn).Encode(protocol.TunnelRequest{Type: protocol.TypeControl, Subdomain: sub})
			var resp protocol.TunnelResponse
			if err := json.NewDecoder(conn).Decode(&resp); err != nil {
				results[idx] = err.Error()
				return
			}
			results[idx] = resp.Error
		}(i)
	}
	wg.Wait()
	t.Cleanup(func() {
		for _, c := range conns {
			if c != nil {
				_ = c.Close()
			}
		}
	})

	winners, losers := 0, 0
	for _, r := range results {
		if r == "" {
			winners++
		} else {
			losers++
		}
	}
	if winners != 1 {
		t.Fatalf("expected exactly 1 successful registration, got %d (losers=%d)", winners, losers)
	}
	if losers != contenders-1 {
		t.Fatalf("expected %d explicit rejections, got %d", contenders-1, losers)
	}

	// Exactly one live session, fully registered (no half state).
	val, ok := srv.tunnels.Load(sub)
	if !ok {
		t.Fatal("winning registration missing from registry")
	}
	sess := val.(*Session)
	if sess.isClosed() {
		t.Fatal("winning session is closed (half-registration)")
	}
	if sess.sessionSecret == "" || sess.dataConns == nil {
		t.Fatal("winning session is not fully initialized (half-registration)")
	}
}

// TestLifecycle_FullRequest_ThroughDataPool confirms the happy path still works
// after the refactor: a parked data conn carries a real proxied HTTP exchange.
func TestLifecycle_FullRequest_ThroughDataPool(t *testing.T) {
	srv := startTestServer(t, "localhost")
	const sub = "working"
	client := register(t, srv.ControlAddr(), sub)
	if client.resp.Error != "" {
		t.Fatalf("register: %s", client.resp.Error)
	}

	// Park one data connection and act as the laptop tunnel on its client end.
	dataConn := client.openDataConn(t)
	waitForParked(t, srv, sub)

	go func() {
		// Read the forwarded request, reply with a canned 200.
		buf := make([]byte, 1024)
		if _, err := dataConn.Read(buf); err != nil {
			return
		}
		_, _ = dataConn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 5\r\nConnection: close\r\n\r\nhello"))
	}()

	code, latency, err := doVisitorRequest(t, srv, sub)
	if err != nil {
		t.Fatalf("visitor request: %v", err)
	}
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d", code)
	}
	if latency > time.Second {
		t.Fatalf("proxied request too slow: %s", latency)
	}
	client.close()
}

// TestLifecycle_StopIsIdempotent calls Stop repeatedly and concurrently; it must
// never panic and always leave an empty registry.
func TestLifecycle_StopIsIdempotent(t *testing.T) {
	srv := startTestServer(t, "localhost")

	for i := range 3 {
		c := register(t, srv.ControlAddr(), fmt.Sprintf("idem-%d", i))
		if c.resp.Error != "" {
			t.Fatalf("register: %s", c.resp.Error)
		}
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := srv.Stop(); err != nil {
				t.Errorf("Stop returned error: %v", err)
			}
		}()
	}
	wg.Wait()

	remaining := 0
	srv.tunnels.Range(func(_, _ any) bool {
		remaining++
		return true
	})
	if remaining != 0 {
		t.Fatalf("expected empty registry after shutdown, found %d sessions", remaining)
	}
}

// TestLifecycle_Shutdown_ClosesInFlightVisitorStream proves a request already
// being proxied is torn down (both sockets close) when Stop runs, rather than
// leaking goroutines or sockets.
func TestLifecycle_Shutdown_ClosesInFlightVisitorStream(t *testing.T) {
	srv := startTestServer(t, "localhost")
	const sub = "streaming"
	client := register(t, srv.ControlAddr(), sub)
	if client.resp.Error != "" {
		t.Fatalf("register: %s", client.resp.Error)
	}
	dataConn := client.openDataConn(t)
	waitForParked(t, srv, sub)

	// Visitor dials and sends a request; the laptop side holds it open without
	// replying, simulating a long-running in-flight stream.
	visitor, err := net.Dial("tcp", publicHTTPAddr(srv))
	if err != nil {
		t.Fatalf("visitor dial: %v", err)
	}
	_, _ = visitor.Write([]byte(fmt.Sprintf("GET / HTTP/1.1\r\nHost: %s.localhost\r\n\r\n", sub)))

	// Wait until the laptop end receives the forwarded request (request in flight).
	buf := make([]byte, 1024)
	_ = dataConn.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := dataConn.Read(buf); err != nil {
		t.Fatalf("laptop did not receive forwarded request: %v", err)
	}

	// Shutdown must close both the visitor socket and the laptop data socket.
	stopStart := time.Now()
	_ = srv.Stop()
	stopTook := time.Since(stopStart)
	t.Logf("Stop() returned after %s", stopTook)
	if stopTook > 2*time.Second {
		t.Fatalf("Stop took %s, exceeds 2s budget", stopTook)
	}
	// Use short read deadlines now that Stop has already returned; the sockets
	// must already be closing.
	assertClosed(t, visitor, 500*time.Millisecond)
	assertClosed(t, dataConn, 500*time.Millisecond)
	assertClosed(t, client.controlConn, 500*time.Millisecond)
}

// TestLifecycle_ReRegister_RefreshesEpoch verifies each registration gets a
// distinct epoch ID, which is the basis for the stale-session isolation.
func TestLifecycle_ReRegister_RefreshesEpoch(t *testing.T) {
	srv := startTestServer(t, "localhost")
	const sub = "epoch-app"

	first := register(t, srv.ControlAddr(), sub)
	if first.resp.Error != "" {
		t.Fatalf("first register: %s", first.resp.Error)
	}
	id1 := srv.mustSession(t, sub).ID()
	first.close()
	waitForRelease(t, srv, sub, time.Second)

	second := register(t, srv.ControlAddr(), sub)
	if second.resp.Error != "" {
		t.Fatalf("second register: %s", second.resp.Error)
	}
	id2 := srv.mustSession(t, sub).ID()
	second.close()

	if id1 == id2 {
		t.Fatalf("expected distinct session epochs, both were %d", id1)
	}
	if id2 < id1 {
		t.Fatalf("expected monotonically increasing epochs, %d -> %d", id1, id2)
	}
}

// mustSession loads the current session for sub or fails the test.
func (s *Server) mustSession(t *testing.T, sub string) *Session {
	t.Helper()
	val, ok := s.tunnels.Load(sub)
	if !ok {
		t.Fatalf("no session registered for %q", sub)
	}
	return val.(*Session)
}

// --- small statistical helpers ---

func percentile(durations []time.Duration, p int) time.Duration {
	if len(durations) == 0 {
		return 0
	}
	cp := append([]time.Duration(nil), durations...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	idx := (len(cp) * p) / 100
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}

func maxDur(durations []time.Duration) time.Duration {
	var m time.Duration
	for _, d := range durations {
		if d > m {
			m = d
		}
	}
	return m
}
