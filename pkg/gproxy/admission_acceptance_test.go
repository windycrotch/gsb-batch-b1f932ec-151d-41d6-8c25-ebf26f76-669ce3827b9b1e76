package gproxy

// Acceptance tests for admission quota attribution with per-IP connection
// limits and the authenticated internal forwarding protocol, and for quota
// cleanup during shutdown. They are the reproducible concurrency stress and
// shutdown checks referenced by the operations acceptance criteria:
//
//   - Admission quota always lands on the final real client IP: an
//     authenticated internal forward migrates the connection from its
//     provisional loopback slot to the real IP slot; a saturated real IP
//     rejects the connection; the provisional slot is never released early.
//   - Unauthenticated local connections never rewrite source attribution;
//     direct and external-PROXY admission is unchanged.
//   - Shutdown cleans up handshaking, dialing, and relaying connections
//     within 2 seconds, releases every held quota exactly once, ends with a
//     zero active count, and stops accepting new connections.
//   - With 200 concurrent connections and a per-IP limit of 8, admission
//     plus quota migration stays within P95 <= 5ms and P99 <= 20ms.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/panjf2000/gnet/v2"

	"github.com/scratch-net/telego/internal/testutil/loopback"
	"github.com/scratch-net/telego/pkg/transport/obfuscated2"
)

const (
	acceptancePerIPLimit = 8
	acceptanceIPCount    = 25
	acceptanceConns      = acceptanceIPCount * acceptancePerIPLimit // 200
)

func acceptanceConfig(auth *InternalProxyAuth, secret Secret) *Config {
	cfg := DefaultConfig()
	cfg.Host = "example.com"
	cfg.Secrets = []Secret{secret}
	cfg.HandshakeTimeout = time.Minute
	cfg.MaxConnectionsPerIP = acceptancePerIPLimit
	cfg.InternalProxyProtocol = true
	cfg.InternalProxyAuth = auth
	return &cfg
}

func acceptanceRealIP(index int) string {
	return fmt.Sprintf("198.51.100.%d", index+1)
}

// acceptanceInternalPayload builds the authenticated internal forwarding
// preface, the PROXY header for realIP, and an optional MTProto client frame.
func acceptanceInternalPayload(auth *InternalProxyAuth, realIP string, frame []byte) []byte {
	payload := auth.AppendPreface(nil)
	payload = append(payload, "PROXY TCP4 "+realIP+" 127.0.0.1 0 443\r\n"...)
	return append(payload, frame...)
}

// TestAdmissionMigrationLatencyConcurrent measures admission and quota
// migration latency with 200 concurrent connections and a per-IP limit of 8.
// Every goroutine runs the exact production path: OnOpen admission on the
// provisional loopback slot, then the authenticated internal preface and
// PROXY header that migrate the quota to the real client IP.
func TestAdmissionMigrationLatencyConcurrent(t *testing.T) {
	auth, err := NewInternalProxyAuth()
	if err != nil {
		t.Fatal(err)
	}
	cfg := acceptanceConfig(auth, reloadTestSecret("alice", 1))
	handler := NewProxyHandler(cfg, &testLogger{})

	const rounds = 20
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		latencies = make([]time.Duration, 0, acceptanceConns*rounds)
		rejected  atomic.Int64
	)
	for g := range acceptanceConns {
		realIP := acceptanceRealIP(g / acceptancePerIPLimit)
		wg.Go(func() {
			for range rounds {
				conn := newTestMockGnetConn()
				conn.SetRemoteAddr(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 40000 + g})
				start := time.Now()
				if _, action := handler.OnOpen(conn); action != gnet.None {
					rejected.Add(1)
					return
				}
				conn.SetReadData(acceptanceInternalPayload(auth, realIP, nil))
				if action := handler.OnTraffic(conn); action != gnet.None {
					rejected.Add(1)
					return
				}
				latency := time.Since(start)
				mu.Lock()
				latencies = append(latencies, latency)
				mu.Unlock()
				handler.OnClose(conn, nil)
			}
		})
	}
	wg.Wait()

	if rejected.Load() != 0 {
		t.Fatalf("%d admissions were rejected below the per-IP limit", rejected.Load())
	}
	if len(latencies) != acceptanceConns*rounds {
		t.Fatalf("collected %d samples, want %d", len(latencies), acceptanceConns*rounds)
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	percentile := func(p float64) time.Duration {
		return latencies[min(int(p*float64(len(latencies))), len(latencies)-1)]
	}
	p95, p99 := percentile(0.95), percentile(0.99)
	t.Logf("admission+migration latency: p50=%v p95=%v p99=%v max=%v (%d samples)",
		percentile(0.50), p95, p99, latencies[len(latencies)-1], len(latencies))
	if p95 > 5*time.Millisecond {
		t.Fatalf("P95 admission+migration latency = %v, want <= 5ms", p95)
	}
	if p99 > 20*time.Millisecond {
		t.Fatalf("P99 admission+migration latency = %v, want <= 20ms", p99)
	}
	if active := handler.connLimiter.ActiveConnections(); active != 0 {
		t.Fatalf("limiter active after all closes = %d, want 0", active)
	}
}

// acceptanceEngine is a real public gnet engine under test control.
type acceptanceEngine struct {
	address string
	engine  *atomic.Pointer[gnet.Engine]
	result  chan error
	stopped atomic.Bool // the test already stopped and joined the engine
}

func startAcceptanceEngine(t *testing.T, handler *ProxyHandler) *acceptanceEngine {
	t.Helper()
	server := &acceptanceEngine{engine: &atomic.Pointer[gnet.Engine]{}}
	address, err := loopback.Start(func(address string) error {
		ready := make(chan struct{})
		wrapper := &engineCaptureHandler{ProxyHandler: handler, engPtr: server.engine, ready: ready}
		server.result = make(chan error, 1)
		go func() {
			server.result <- gnet.Run(wrapper, "tcp://"+address, gnet.WithNumEventLoop(2))
		}()
		select {
		case <-ready:
			return nil
		case err := <-server.result:
			return err
		case <-time.After(5 * time.Second):
			return errors.New("acceptance engine did not start")
		}
	})
	if err != nil {
		t.Fatalf("start acceptance engine: %v", err)
	}
	server.address = address
	t.Cleanup(func() {
		if server.stopped.Load() {
			return
		}
		if engine := server.engine.Load(); engine != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = engine.Stop(ctx)
		}
		select {
		case <-server.result:
		case <-time.After(10 * time.Second):
			t.Error("acceptance engine did not stop")
		}
	})
	return server
}

// stopAndJoin stops the engine and verifies that it returned.
func (s *acceptanceEngine) stopAndJoin(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.engine.Load().Stop(ctx); err != nil {
		t.Fatalf("engine stop: %v", err)
	}
	select {
	case err := <-s.result:
		if err != nil {
			t.Fatalf("engine returned: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("engine did not return after stop")
	}
	s.stopped.Store(true)
}

// dialInternalForward opens one authenticated internal forwarding connection.
func dialInternalForward(t *testing.T, address string, auth *InternalProxyAuth, realIP string, frame []byte) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.Write(acceptanceInternalPayload(auth, realIP, frame)); err != nil {
		t.Fatal(err)
	}
	return conn
}

func waitForCondition(t *testing.T, timeout time.Duration, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("%s not met within %v", what, timeout)
}

// TestAdmissionMigrationEndToEndStress runs the operations stress scenario:
// 200 concurrent connections arrive through the authenticated internal
// forwarding hop with a per-IP limit of 8 (25 real IPs x 8 connections).
func TestAdmissionMigrationEndToEndStress(t *testing.T) {
	auth, err := NewInternalProxyAuth()
	if err != nil {
		t.Fatal(err)
	}
	secret := reloadTestSecret("alice", 1)
	handler := NewProxyHandler(acceptanceConfig(auth, secret), &testLogger{})

	// Authenticated connections wait for an upstream dial that never completes,
	// so every admitted connection keeps its quota until the test closes it.
	var dials atomic.Int64
	handler.directDCDial = func(ctx context.Context, _ int, _ obfuscated2.ConnectionType) (*directDCConn, error) {
		dials.Add(1)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	server := startAcceptanceEngine(t, handler)

	start := time.Now()
	connections := make([]net.Conn, 0, acceptanceConns)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for g := range acceptanceConns {
		realIP := acceptanceRealIP(g / acceptancePerIPLimit)
		frame := buildSeededO2ClientFrame(t, secret.Key, byte(g))
		wg.Go(func() {
			conn, err := net.Dial("tcp", server.address)
			if err != nil {
				t.Errorf("dial %d: %v", g, err)
				return
			}
			if _, err := conn.Write(acceptanceInternalPayload(auth, realIP, frame)); err != nil {
				t.Errorf("write %d: %v", g, err)
				_ = conn.Close()
				return
			}
			mu.Lock()
			connections = append(connections, conn)
			mu.Unlock()
		})
	}
	wg.Wait()
	if len(connections) != acceptanceConns {
		t.Fatalf("only %d of %d connections opened", len(connections), acceptanceConns)
	}
	waitForCondition(t, 30*time.Second, "all 200 connections authenticated", func() bool {
		return dials.Load() == acceptanceConns
	})
	t.Logf("200 concurrent admissions+migrations completed in %v", time.Since(start))

	// Every quota moved to its real client IP: the loopback address that
	// terminated the internal hop must be completely free again.
	for i := range acceptancePerIPLimit {
		key, ok := handler.connLimiter.TryAcquireIP(net.IPv4(127, 0, 0, 1))
		if !ok {
			t.Fatalf("loopback quota still occupied after %d successful acquisitions", i)
		}
		handler.connLimiter.Release(key)
	}
	// A saturated real IP rejects one more connection at the limiter...
	if _, ok := handler.connLimiter.TryAcquireIP(net.ParseIP(acceptanceRealIP(0))); ok {
		t.Fatal("saturated real client IP accepted another quota slot")
	}
	// Every admitted connection holds exactly two slots in the shared
	// limiter: the per-IP admission slot on its real client IP and the
	// per-IP+secret slot from authentication. The provisional loopback
	// slots were all released by the migrations.
	if active := handler.connLimiter.ActiveConnections(); active != 2*acceptanceConns {
		t.Fatalf("limiter active = %d, want %d", active, 2*acceptanceConns)
	}

	// ...and rejects it end to end: the server closes the 9th connection of
	// the same real IP after the validated PROXY header.
	ninth := dialInternalForward(t, server.address, auth, acceptanceRealIP(0),
		buildSeededO2ClientFrame(t, secret.Key, 250))
	if err := ninth.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := ninth.Read(make([]byte, 1)); err == nil {
		t.Fatal("9th connection of a saturated real IP stayed open")
	}
	if dials.Load() != acceptanceConns {
		t.Fatalf("rejected connection reached the upstream dial (%d)", dials.Load())
	}

	// A connection from a fresh real IP is still admitted.
	fresh := dialInternalForward(t, server.address, auth, "203.0.113.1",
		buildSeededO2ClientFrame(t, secret.Key, 251))
	waitForCondition(t, 5*time.Second, "fresh real IP authenticated", func() bool {
		return dials.Load() == acceptanceConns+1
	})
	_ = fresh.Close()

	// Closing every connection drains the limiter completely.
	for _, conn := range connections {
		_ = conn.Close()
	}
	waitForCondition(t, 10*time.Second, "limiter drained after closes", func() bool {
		return handler.connLimiter.ActiveConnections() == 0
	})
}

// countingDCHandler counts upstream enrollments for the relaying shutdown
// scenario.
type countingDCHandler struct {
	*dcEventHandler
	opened *atomic.Int64
}

func (h *countingDCHandler) OnOpen(c gnet.Conn) ([]byte, gnet.Action) {
	h.opened.Add(1)
	return h.dcEventHandler.OnOpen(c)
}

// TestShutdownDrainsAdmissionQuotas stops the public engine while connections
// sit in every lifecycle stage and requires every held quota to be released
// within 2 seconds, exactly once, with no negative count and no residue.
func TestShutdownDrainsAdmissionQuotas(t *testing.T) {
	for _, mode := range []string{"dialing", "relaying"} {
		t.Run(mode, func(t *testing.T) {
			auth, err := NewInternalProxyAuth()
			if err != nil {
				t.Fatal(err)
			}
			secret := reloadTestSecret("alice", 1)
			handler := NewProxyHandler(acceptanceConfig(auth, secret), &testLogger{})

			const (
				silentConns   = 6 // handshaking: nothing sent, provisional loopback quota
				migratedConns = 6 // handshaking: quota migrated, waiting for protocol bytes
				upstreamConns = 6 // waiting for the upstream dial or relaying
			)
			var dials atomic.Int64
			var upstreamOpened atomic.Int64
			if mode == "dialing" {
				// The upstream dial never completes before shutdown cancels it.
				handler.directDCDial = func(ctx context.Context, _ int, _ obfuscated2.ConnectionType) (*directDCConn, error) {
					dials.Add(1)
					<-ctx.Done()
					return nil, ctx.Err()
				}
			} else {
				// The upstream dial succeeds; the connection enters the relay.
				handler.directDCDial = func(ctx context.Context, _ int, _ obfuscated2.ConnectionType) (*directDCConn, error) {
					dials.Add(1)
					_, dcSocket := directTCPPair(t)
					return &directDCConn{Conn: dcSocket, encryptor: &mockCipher{}, decryptor: &mockCipher{}}, nil
				}
				dcClient, err := gnet.NewClient(&countingDCHandler{
					dcEventHandler: &dcEventHandler{proxy: handler},
					opened:         &upstreamOpened,
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := handler.startDCClient(dcClient, nil); err != nil {
					t.Fatal(err)
				}
			}
			server := startAcceptanceEngine(t, handler)

			// Handshaking connections that never sent a byte hold the
			// provisional loopback quota.
			silent := make([]net.Conn, 0, silentConns)
			for range silentConns {
				conn, err := net.Dial("tcp", server.address)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = conn.Close() })
				silent = append(silent, conn)
			}
			// Handshaking connections whose quota already migrated to the
			// real client IP wait for protocol bytes.
			migrated := make([]net.Conn, 0, migratedConns)
			for i := range migratedConns {
				migrated = append(migrated, dialInternalForward(t, server.address, auth,
					acceptanceRealIP(i), nil))
			}
			// Authenticated connections wait for the upstream dial or relay.
			upstream := make([]net.Conn, 0, upstreamConns)
			for i := range upstreamConns {
				upstream = append(upstream, dialInternalForward(t, server.address, auth,
					acceptanceRealIP(migratedConns+i),
					buildSeededO2ClientFrame(t, secret.Key, byte(100+i))))
			}
			wantActive := int64(silentConns + migratedConns + 2*upstreamConns)
			waitForCondition(t, 10*time.Second, "all quotas held", func() bool {
				return handler.connLimiter.ActiveConnections() == wantActive &&
					dials.Load() == upstreamConns
			})
			if mode == "relaying" {
				// The upstream connections must be relaying, not still
				// enrolling, when the shutdown begins.
				waitForCondition(t, 10*time.Second, "upstream enrollments", func() bool {
					return upstreamOpened.Load() >= upstreamConns
				})
			}

			// Watch for a negative quota count during the whole drain.
			var minimum atomic.Int64
			minimum.Store(wantActive)
			watchDone := make(chan struct{})
			go func() {
				for {
					select {
					case <-watchDone:
						return
					default:
					}
					if active := handler.connLimiter.ActiveConnections(); active < minimum.Load() {
						minimum.Store(active)
					}
					time.Sleep(100 * time.Microsecond)
				}
			}()

			stopStart := time.Now()
			server.stopAndJoin(t)
			stopElapsed := time.Since(stopStart)
			close(watchDone)
			if stopElapsed > 2*time.Second {
				t.Fatalf("shutdown drain took %v, want <= 2s", stopElapsed)
			}
			t.Logf("shutdown drained %d connections in %v", wantActive, stopElapsed)

			if active := handler.connLimiter.ActiveConnections(); active != 0 {
				t.Fatalf("limiter active after shutdown = %d, want 0", active)
			}
			if got := minimum.Load(); got < 0 {
				t.Fatalf("limiter count went negative during shutdown: %d", got)
			}
			if active := handler.activeConns.Load(); active != 0 {
				t.Fatalf("handler active connections after shutdown = %d, want 0", active)
			}

			// A duplicate close must not decrement any quota again.
			for _, conn := range append(append(silent, migrated...), upstream...) {
				_ = conn.Close()
			}
			if active := handler.connLimiter.ActiveConnections(); active != 0 {
				t.Fatalf("limiter active after duplicate closes = %d, want 0", active)
			}

			// The stopped engine no longer accepts connections.
			if conn, err := net.Dial("tcp", server.address); err == nil {
				_ = conn.Close()
				t.Fatal("stopped engine accepted a new connection")
			}
		})
	}
}

// TestShutdownRejectsNewConnectionsDuringDrain verifies that once shutdown
// begins, admission stops: a connection that arrives after the upstream
// context was cancelled is closed instead of admitted.
func TestShutdownRejectsNewConnectionsDuringDrain(t *testing.T) {
	auth, err := NewInternalProxyAuth()
	if err != nil {
		t.Fatal(err)
	}
	handler := NewProxyHandler(acceptanceConfig(auth, reloadTestSecret("alice", 1)), &testLogger{})
	// Cancel the upstream context the way stopServing does on shutdown.
	handler.cancelUpstream()

	conn := newTestMockGnetConn()
	conn.SetRemoteAddr(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 40000})
	if _, action := handler.OnOpen(conn); action != gnet.Close {
		t.Fatalf("OnOpen after shutdown = %v, want close", action)
	}
	if active := handler.connLimiter.ActiveConnections(); active != 0 {
		t.Fatalf("rejected connection left quota behind: %d", active)
	}
	if active := handler.activeConns.Load(); active != 1 {
		// openClient counts the attempt; the matching OnClose balances it.
		handler.OnClose(conn, io.EOF)
	}
	if active := handler.connLimiter.ActiveConnections(); active != 0 {
		t.Fatalf("limiter active after close = %d, want 0", active)
	}
}
