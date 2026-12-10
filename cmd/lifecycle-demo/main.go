// Command lifecycle-demo is a standalone, locally reproducible sample for the
// connection/session lifecycle convergence fix in github.com/Cyinx/einx.
//
// It wires the real stack (TCP server + frame protocol + heartbeat manager +
// module event loop + generation-fenced SessionRegistry) and exercises, in one
// process:
//
//  1. a single connection's clean lifecycle (exactly one offline callback);
//  2. fast reconnect with a late old-connection close (new session survives);
//  3. heartbeat-timeout / peer-close competition (one callback);
//  4. the 200-connection load budget (20 heartbeats + 20 business msgs/s each,
//     P95/P99 event latency, RSS growth <= 64MB);
//  5. graceful shutdown drain (<=2s, zero residual timers) and post-shutdown
//     connection rejection.
//
// Run:
//
//	go run ./cmd/lifecycle-demo
//
// It exits non-zero if any invariant is violated. The rigorous repeated/race
// checks live in the go test probes (see scripts/verify-lifecycle.sh).
package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Cyinx/einx/event"
	"github.com/Cyinx/einx/internal/lifecycle"
	"github.com/Cyinx/einx/module"
	"github.com/Cyinx/einx/network"
)

const (
	msgLogin uint32 = 1
	msgLoad  uint32 = 2

	loadClients  = 200
	trafficEvery = 50 * time.Millisecond // 20 heartbeat + 20 business frames/s
	warmup       = 1200 * time.Millisecond
	steady       = 3 * time.Second

	p95Budget = 20 * time.Millisecond
	p99Budget = 50 * time.Millisecond
	memBudget = 64 << 20
)

type counters struct {
	connects      int64
	playerOnline  int64
	offline       int64
	stale         int64
	offlineByConn sync.Map // connID -> *int64
}

type demoClient struct {
	conn     net.Conn
	writeMu  sync.Mutex
	stopCh   chan struct{}
	once     sync.Once
	readerWg sync.WaitGroup
	traffic  sync.WaitGroup
}

func main() {
	fmt.Println("=== einx session lifecycle demo ===")
	failures := 0
	check := func(ok bool, format string, args ...interface{}) {
		if ok {
			fmt.Printf("  [PASS] %s\n", fmt.Sprintf(format, args...))
		} else {
			failures++
			fmt.Printf("  [FAIL] %s\n", fmt.Sprintf(format, args...))
		}
	}

	// ---- wiring -----------------------------------------------------------
	reg := network.NewSessionRegistry()
	cnt := &counters{}
	reg.OnConnect = func(s *network.Session) { atomic.AddInt64(&cnt.connects, 1) }
	reg.OnPlayerOnline = func(s *network.Session) { atomic.AddInt64(&cnt.playerOnline, 1) }
	reg.OnOffline = func(s *network.Session, reason network.OfflineReason) {
		atomic.AddInt64(&cnt.offline, 1)
		v, _ := cnt.offlineByConn.LoadOrStore(s.ID, new(int64))
		atomic.AddInt64(v.(*int64), 1)
		// Keep the console sample readable: narrate the named scenarios only;
		// the 200 load sessions are summarized by the final counters.
		if len(s.Key) < 5 || s.Key[:5] != "load-" {
			fmt.Printf("    offline: conn=%d key=%q gen=%d reason=%s\n", s.ID, s.Key, s.Generation, reason)
		}
	}
	reg.OnStaleClose = func(s *network.Session) {
		atomic.AddInt64(&cnt.stale, 1)
		fmt.Printf("    stale close fenced: conn=%d key=%q gen=%d\n", s.ID, s.Key, s.Generation)
	}

	var latMu sync.Mutex
	latencies := make([]int64, 0, 20000)
	mod := module.NewModule("lifecycle-demo")
	er := mod.(event.EventReceiver)
	router := mod.(interface {
		RegisterHandler(module.ProtoTypeID, module.MsgHandler)
	})
	router.RegisterHandler(msgLogin, func(ctx module.Context, data interface{}) {
		reg.BindPlayer(ctx.GetSender(), string(data.([]byte)))
	})
	router.RegisterHandler(msgLoad, func(_ module.Context, data interface{}) {
		body, _ := data.([]byte)
		if len(body) >= 8 {
			sendNano := int64(binary.BigEndian.Uint64(body[:8]))
			d := time.Since(time.Unix(0, sendNano)).Nanoseconds()
			latMu.Lock()
			latencies = append(latencies, d)
			latMu.Unlock()
		}
	})
	module.EventProcessObserver = nil // latency is measured end-to-end in the handler

	disp := &demoDispatcher{er: er}
	srv := network.NewTcpServerMgr(
		network.Name("lifecycle-demo-server"),
		network.ListenAddr("127.0.0.1:0"),
		network.Module(er),
		network.ServeHandler(disp),
		network.TransportKeepAlive(true, 200),
	).(*network.TcpServerMgr)

	var modWG sync.WaitGroup
	modDone := make(chan struct{})
	go func() {
		mod.(interface{ Run(*sync.WaitGroup) }).Run(&modWG)
		close(modDone)
	}()

	er.PushEventMsg(&event.ComponentEventMsg{
		MsgType: event.EVENT_COMPONENT_CREATE,
		Sender:  srv,
		Attach:  reg,
	})
	ready := &demoReady{ch: make(chan struct{})}
	er.PushEventMsg(ready)
	select {
	case <-ready.ch:
	case <-time.After(2 * time.Second):
		fmt.Println("FATAL: module did not process component create")
		os.Exit(2)
	}

	network.StartPing()
	if !srv.Start() {
		fmt.Println("FATAL: server start failed")
		os.Exit(2)
	}
	addr := srv.Address().String()
	fmt.Printf("server listening on %s (ping=200ms)\n", addr)

	baseRSS := lifecycle.ProcessRSSBytes()
	var baseMS runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&baseMS)
	baseGoroutines := runtime.NumGoroutine()

	// ---- scenario 1: clean single connection ------------------------------
	fmt.Println("\n[1] single connection clean disconnect")
	c1 := dialDemo(addr)
	mustLogin(c1, "demo-player-1")
	s1 := waitSession(reg, c1, addr, 2*time.Second)
	check(s1 != nil, "accepted connection registered (id=%d)", func() uint64 {
		if s1 == nil {
			return 0
		}
		return s1.ID
	}())
	check(waitPlayer(reg, "demo-player-1", s1.ID, 2*time.Second), "player bound to session")
	c1.Close()
	check(waitUntil(3*time.Second, func() bool { return reg.ConnCount() == 0 }), "online set emptied after disconnect")
	check(atomic.LoadInt64(&cnt.offline) == 1, "exactly one offline callback (got %d)", atomic.LoadInt64(&cnt.offline))

	// ---- scenario 2: fast reconnect + late old close ----------------------
	fmt.Println("\n[2] fast reconnect with late old close")
	key := "demo-reconnect"
	r1 := dialDemo(addr)
	mustLogin(r1, key)
	rs1 := waitSession(reg, r1, addr, 2*time.Second)
	check(waitPlayer(reg, key, rs1.ID, 2*time.Second), "first generation online (gen=%d)", rs1.Generation)
	r1.StartTraffic(50 * time.Millisecond) // keep old conn alive with heartbeats

	r2 := dialDemo(addr)
	mustLogin(r2, key)
	rs2 := waitSession(reg, r2, addr, 2*time.Second)
	check(rs2.ID != rs1.ID, "reconnect gets a new connection id (%d != %d)", rs2.ID, rs1.ID)
	check(waitPlayer(reg, key, rs2.ID, 2*time.Second), "second generation becomes current (gen=%d)", rs2.Generation)

	r1.Close() // old connection's close arrives after the new registration
	check(waitUntil(3*time.Second, func() bool { return reg.StaleFenced() >= 1 }), "old close recognized as stale")
	cur, ok := reg.PlayerSession(key)
	check(ok && cur.ID == rs2.ID, "new session still online after stale close (cur=%v)", cur)
	check(reg.ConnCount() == 1, "exactly one active connection remains (got %d)", reg.ConnCount())
	r2.Close()
	check(waitUntil(3*time.Second, func() bool { return reg.OfflineCallbacks() == 2 }),
		"current generation close delivers the second player offline (total=%d)", reg.OfflineCallbacks())
	check(reg.PlayerCount() == 0, "player map empty")

	// ---- scenario 3: heartbeat timeout vs peer close competition ----------
	fmt.Println("\n[3] heartbeat timeout / peer close race")
	c3 := dialDemo(addr)
	s3 := waitSession(reg, c3, addr, 2*time.Second)
	// Silent client: no pong refreshes lastPingTick; timeout window ~1.1s.
	timer := time.NewTimer(1100 * time.Millisecond)
	go func() { <-timer.C; c3.Close() }()
	check(waitUntil(4*time.Second, func() bool { return !reg.HasConn(s3.ID) }), "racing connection terminated")
	timer.Stop()
	if v, ok := cnt.offlineByConn.Load(s3.ID); ok {
		check(atomic.LoadInt64(v.(*int64)) == 1, "racing connection offline callback exactly once")
	} else {
		check(false, "racing connection produced an offline callback")
	}

	// ---- scenario 4: 200-connection load budget ---------------------------
	fmt.Printf("\n[4] load: %d clients x 20 heartbeats + 20 business msg/s\n", loadClients)
	clients := make([]*demoClient, 0, loadClients)
	for i := 0; i < loadClients; i++ {
		c := dialDemo(addr)
		mustLogin(c, fmt.Sprintf("load-%03d", i))
		// Start heartbeats/business traffic immediately so the short demo
		// ping interval cannot reap idle clients while the fleet registers.
		c.StartTraffic(trafficEvery)
		clients = append(clients, c)
	}
	check(waitUntil(8*time.Second, func() bool {
		return reg.ConnCount() == loadClients && reg.PlayerCount() == loadClients
	}), "all %d load clients registered (conns=%d players=%d)",
		loadClients, reg.ConnCount(), reg.PlayerCount())

	time.Sleep(warmup)
	latMu.Lock()
	latencies = latencies[:0]
	latMu.Unlock()
	time.Sleep(steady)

	latMu.Lock()
	samples := append([]int64(nil), latencies...)
	latMu.Unlock()
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	p95 := percentile(samples, 0.95)
	p99 := percentile(samples, 0.99)
	fmt.Printf("    samples=%d  P50=%v  P95=%v  P99=%v\n", len(samples),
		time.Duration(percentile(samples, 0.50)), time.Duration(p95), time.Duration(p99))
	check(len(samples) > loadClients*10, "collected enough latency samples (%d)", len(samples))
	check(time.Duration(p95) <= p95Budget, "P95 %v <= %v", time.Duration(p95), p95Budget)
	check(time.Duration(p99) <= p99Budget, "P99 %v <= %v", time.Duration(p99), p99Budget)

	// ---- scenario 5: shutdown drain with live load -----------------------
	fmt.Println("\n[5] graceful shutdown")
	drainStart := time.Now()
	drainOK := srv.CloseAndWait(2 * time.Second)
	check(drainOK, "server drain completed")
	check(waitUntil(2*time.Second, func() bool { return reg.ConnCount() == 0 && reg.PlayerCount() == 0 }),
		"registry converged to empty after shutdown events (conns=%d players=%d)", reg.ConnCount(), reg.PlayerCount())
	mod.(moduleCloser).Close()
	select {
	case <-modDone:
	case <-time.After(2 * time.Second):
		check(false, "module event loop stopped")
	}
	network.StopPing()
	drainElapsed := time.Since(drainStart)
	check(drainElapsed <= 2*time.Second, "all resources released within 2s (took %v)", drainElapsed)
	check(srv.ActiveCount() == 0, "server tracks 0 connections")
	check(network.PingLinkerCount() == 0, "0 residual heartbeat timers")

	for _, c := range clients {
		c.Close()
	}
	runtime.GC()
	runtime.GC()
	time.Sleep(150 * time.Millisecond)
	runtime.GC()
	finalRSS := lifecycle.ProcessRSSBytes()
	var finalMS runtime.MemStats
	runtime.ReadMemStats(&finalMS)
	rssDelta := int64(finalRSS) - int64(baseRSS)
	goroutines := runtime.NumGoroutine()
	fmt.Printf("    drain=%v  RSS %dMB->%dMB (delta=%+dMB, budget 64MB)  heap %dMB->%dMB  goroutines %d->%d\n",
		drainElapsed, baseRSS>>20, finalRSS>>20, rssDelta>>20,
		baseMS.HeapAlloc>>20, finalMS.HeapAlloc>>20, baseGoroutines, goroutines)
	check(rssDelta <= memBudget, "resident memory growth %dMB <= 64MB", rssDelta>>20)
	check(goroutines <= baseGoroutines+40, "goroutines settled (%d vs base %d)", goroutines, baseGoroutines)

	// ---- A8: new connections refused after shutdown ---------------------
	if conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond); err == nil {
		_ = conn.Close()
		check(false, "post-shutdown dial was accepted")
	} else {
		check(true, "post-shutdown dial rejected: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	offlineAfter := atomic.LoadInt64(&cnt.offline)
	check(network.PingLinkerCount() == 0, "no heartbeat timers after quiet period")
	fmt.Printf("\n    totals: connects=%d playerOnline=%d offlineCallbacks=%d staleFenced=%d registryDupSuppressed=%d\n",
		atomic.LoadInt64(&cnt.connects), atomic.LoadInt64(&cnt.playerOnline), offlineAfter,
		atomic.LoadInt64(&cnt.stale), reg.DuplicateSuppressed())

	fmt.Println("\n=== demo result:", map[bool]string{true: "ALL CHECKS PASSED", false: "FAILURES PRESENT"}[failures == 0], "===")
	if failures != 0 {
		os.Exit(1)
	}
}

// moduleCloser is the subset of *module.module used by the demo.
type moduleCloser interface{ Close() }

// demoDispatcher routes decoded frames into the module event loop.
type demoDispatcher struct{ er event.EventReceiver }

func (d *demoDispatcher) ServeHandler(a network.Agent, id network.ProtoTypeID, body []byte) {
	d.er.PostData(event.EVENT_TCP_READ_MSG, id, a, body)
}
func (d *demoDispatcher) ServeRpc(_ network.Agent, _ network.ProtoTypeID, _ []byte) {}

// demoReady is the ordered marker processed after COMPONENT_CREATE.
type demoReady struct {
	ch   chan struct{}
	once sync.Once
}

func (e *demoReady) GetType() event.EventType { return event.EVENT_COMPONENT_CUSTOM }
func (e *demoReady) Reset()                   {}
func (e *demoReady) GetSender() event.Agent   { return nil }
func (e *demoReady) GetAction() func(event.CustomActionEventMsg) {
	return func(event.CustomActionEventMsg) { e.once.Do(func() { close(e.ch) }) }
}

func dialDemo(addr string) *demoClient {
	conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		fmt.Printf("FATAL dial %s: %v\n", addr, err)
		os.Exit(2)
	}
	c := &demoClient{conn: conn, stopCh: make(chan struct{})}
	c.readerWg.Add(1)
	go c.readLoop()
	return c
}

func mustLogin(c *demoClient, key string) {
	if err := c.writeFrame(encodeFrame('P', msgLogin, []byte(key))); err != nil {
		fmt.Printf("FATAL login %s: %v\n", key, err)
		os.Exit(2)
	}
}

func (c *demoClient) readLoop() {
	defer c.readerWg.Done()
	hdr := make([]byte, 4)
	for {
		if _, err := io.ReadFull(c.conn, hdr); err != nil {
			return
		}
		bodyLen := int(binary.BigEndian.Uint16(hdr[1:3]))
		if hdr[0] == 'T' {
			continue
		}
		if bodyLen > 0 {
			body := make([]byte, bodyLen)
			if _, err := io.ReadFull(c.conn, body); err != nil {
				return
			}
		}
	}
}

func (c *demoClient) writeFrame(b []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	for off := 0; off < len(b); {
		n, err := c.conn.Write(b[off:])
		if err != nil {
			return err
		}
		off += n
	}
	return nil
}

func (c *demoClient) StartTraffic(interval time.Duration) {
	c.traffic.Add(1)
	go func() {
		defer c.traffic.Done()
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-c.stopCh:
				return
			case <-t.C:
				_ = c.writeFrame([]byte{'T', 0, 0, 0})
				payload := make([]byte, 16)
				binary.BigEndian.PutUint64(payload[0:8], uint64(time.Now().UnixNano()))
				_ = c.writeFrame(encodeFrame('P', msgLoad, payload))
			}
		}
	}()
}

func (c *demoClient) Close() {
	c.once.Do(func() {
		close(c.stopCh)
		_ = c.conn.Close()
	})
	c.readerWg.Wait()
	c.traffic.Wait()
}

func encodeFrame(msgType byte, msgID uint32, body []byte) []byte {
	out := make([]byte, 4+4+len(body))
	out[0] = msgType
	binary.BigEndian.PutUint16(out[1:3], uint16(len(body)+4))
	out[3] = 0
	binary.BigEndian.PutUint32(out[4:8], msgID)
	copy(out[8:], body)
	return out
}

func waitUntil(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return cond()
}

func waitPlayer(reg *network.SessionRegistry, key string, wantID uint64, timeout time.Duration) bool {
	return waitUntil(timeout, func() bool {
		s, ok := reg.PlayerSession(key)
		return ok && s.ID == wantID
	})
}

func waitSession(reg *network.SessionRegistry, c *demoClient, addr string, timeout time.Duration) *network.Session {
	local := c.conn.LocalAddr().String()
	var found *network.Session
	_ = waitUntil(timeout, func() bool {
		for _, s := range reg.ActiveSessions() {
			if tc, ok := s.Agent.(*network.TcpConn); ok && tc.RemoteAddr() != nil &&
				tc.RemoteAddr().String() == local {
				found = s
				return true
			}
		}
		return false
	})
	return found
}

func percentile(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	return sorted[int(float64(len(sorted)-1)*p)]
}
