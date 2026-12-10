package pomelo

import (
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/kudoochui/kudos/protocol/pomelo/pkg"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

func startConnector(t *testing.T, heartbeat time.Duration) (*Connector, chan bool) {
	t.Helper()
	c := NewConnector(
		WSAddr(freeAddr(t)),
		HeartbeatTimeout(heartbeat),
	)
	closeSig := make(chan bool)
	c.OnRun(closeSig)
	return c, closeSig
}

func wsDial(t *testing.T, c *Connector) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial("ws://"+c.opts.WSAddr, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	return conn
}

func sendPkg(t *testing.T, conn *websocket.Conn, pkgType int, body []byte) {
	t.Helper()
	if err := conn.WriteMessage(websocket.BinaryMessage, *pkg.Encode(pkgType, body)); err != nil {
		t.Fatalf("write pkg %d: %v", pkgType, err)
	}
}

// readPkg reads one package with a deadline. Returns pkgType=-1 on timeout.
func readPkg(conn *websocket.Conn, timeout time.Duration) (int, []byte, error) {
	conn.SetReadDeadline(time.Now().Add(timeout))
	_, data, err := conn.ReadMessage()
	if err != nil {
		return -1, nil, err
	}
	pkgType, body := pkg.Decode(data)
	return pkgType, body, nil
}

func handshake(t *testing.T, conn *websocket.Conn, uid int64) {
	t.Helper()
	body, _ := json.Marshal(map[string]interface{}{
		"sys":  map[string]interface{}{"uid": uid, "version": "1.0"},
		"user": map[string]interface{}{},
	})
	sendPkg(t, conn, pkg.TYPE_HANDSHAKE, body)
	pkgType, _, err := readPkg(conn, 2*time.Second)
	if err != nil {
		t.Fatalf("handshake response: %v", err)
	}
	if pkgType != pkg.TYPE_HANDSHAKE {
		t.Fatalf("handshake response type = %d, want %d", pkgType, pkg.TYPE_HANDSHAKE)
	}
	sendPkg(t, conn, pkg.TYPE_HANDSHAKE_ACK, nil)
	// the ack is treated as the first heartbeat: drain its response so later
	// reads see exactly what the test expects
	pkgType, _, err = readPkg(conn, 2*time.Second)
	if err != nil {
		t.Fatalf("ack heartbeat response: %v", err)
	}
	if pkgType != pkg.TYPE_HEARTBEAT {
		t.Fatalf("ack response type = %d, want HEARTBEAT(%d)", pkgType, pkg.TYPE_HEARTBEAT)
	}
}

func heartbeatOnce(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	sendPkg(t, conn, pkg.TYPE_HEARTBEAT, nil)
	pkgType, _, err := readPkg(conn, 2*time.Second)
	if err != nil {
		t.Fatalf("heartbeat response: %v", err)
	}
	if pkgType != pkg.TYPE_HEARTBEAT {
		t.Fatalf("heartbeat response type = %d, want %d", pkgType, pkg.TYPE_HEARTBEAT)
	}
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for: %s", msg)
}

// A player reconnects: the stale connection must be kicked and yield the
// session, the new connection takes over and receives pushes.
func TestReconnectTakeover(t *testing.T) {
	c, closeSig := startConnector(t, 5*time.Second)
	defer func() { close(closeSig); c.OnDestroy() }()

	const uid = 1001

	connA := wsDial(t, c)
	handshake(t, connA, uid)
	heartbeatOnce(t, connA)
	waitFor(t, 2*time.Second, func() bool { return c.sessions.GetSessionCount() == 1 }, "one session after first handshake")

	// same player handshakes again on a new connection
	connB := wsDial(t, c)
	handshake(t, connB, uid)

	// the stale connection must receive an explicit kick and be closed
	pkgType, _, err := readPkg(connA, 2*time.Second)
	if err != nil {
		t.Fatalf("stale connection must receive a kick notification: %v", err)
	}
	if pkgType != pkg.TYPE_KICK {
		t.Fatalf("stale connection received pkg %d, want KICK(%d)", pkgType, pkg.TYPE_KICK)
	}

	// the session is yielded: counter falls back to one
	waitFor(t, 2*time.Second, func() bool { return c.sessions.GetSessionCount() == 1 }, "stale session released")

	// the new connection holds the player session and receives pushes
	waitFor(t, 2*time.Second, func() bool {
		a, err := c.sessions.GetAgentByUserId(uid)
		return err == nil && a != nil
	}, "user bound to the new connection")
	agentB, _ := c.sessions.GetAgentByUserId(uid)
	agentB.PushMessage(7, []byte("hello"))
	pkgType, _, err = readPkg(connB, 2*time.Second)
	if err != nil {
		t.Fatalf("new connection must receive pushes: %v", err)
	}
	if pkgType != pkg.TYPE_DATA {
		t.Fatalf("push pkg type = %d, want DATA(%d)", pkgType, pkg.TYPE_DATA)
	}
	connB.Close()
}

// The heartbeat timeout follows the configured renewal window: after it
// elapses the connection is closed and the session is cleaned up.
func TestHeartbeatTimeout(t *testing.T) {
	c, closeSig := startConnector(t, 150*time.Millisecond) // timeout window = 300ms
	defer func() { close(closeSig); c.OnDestroy() }()

	conn := wsDial(t, c)
	handshake(t, conn, 2002)
	waitFor(t, 2*time.Second, func() bool { return c.sessions.GetSessionCount() == 1 }, "session established")

	// no more heartbeats: the connection must be dropped within the window
	waitFor(t, 3*time.Second, func() bool { return c.sessions.GetSessionCount() == 0 }, "session cleaned after heartbeat timeout")
	conn.Close()
}

// 200 concurrent connections each complete a handshake and a heartbeat
// renewal; then a graceful shutdown notifies every client and drains to zero.
func TestConcurrentLoadAndGracefulShutdown(t *testing.T) {
	const n = 200
	c, closeSig := startConnector(t, 10*time.Second)

	// warm up the accept/write paths so the measurement reflects steady-state
	// processing, not one-time startup costs
	for i := 0; i < 8; i++ {
		conn := wsDial(t, c)
		handshake(t, conn, int64(4000+i))
		heartbeatOnce(t, conn)
		conn.Close()
	}
	waitFor(t, 2*time.Second, func() bool { return c.sessions.GetSessionCount() == 0 }, "warmup sessions released")

	durations := make([]time.Duration, n)
	var wg sync.WaitGroup
	start := time.Now()
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			t0 := time.Now()
			conn, _, err := websocket.DefaultDialer.Dial("ws://"+c.opts.WSAddr, nil)
			if err != nil {
				t.Errorf("dial %d: %v", i, err)
				return
			}
			body, _ := json.Marshal(map[string]interface{}{
				"sys": map[string]interface{}{"uid": int64(5000 + i)},
			})
			if err := conn.WriteMessage(websocket.BinaryMessage, *pkg.Encode(pkg.TYPE_HANDSHAKE, body)); err != nil {
				t.Errorf("handshake %d: %v", i, err)
				return
			}
			if _, _, err := readPkg(conn, 5*time.Second); err != nil {
				t.Errorf("handshake resp %d: %v", i, err)
				return
			}
			if err := conn.WriteMessage(websocket.BinaryMessage, *pkg.Encode(pkg.TYPE_HEARTBEAT, nil)); err != nil {
				t.Errorf("heartbeat %d: %v", i, err)
				return
			}
			if _, _, err := readPkg(conn, 5*time.Second); err != nil {
				t.Errorf("heartbeat resp %d: %v", i, err)
				return
			}
			durations[i] = time.Since(t0)
			// keep the connection open; read the shutdown notification below
			go func() {
				pkgType, _, _ := readPkg(conn, 10*time.Second)
				if pkgType == pkg.TYPE_KICK {
					atomic.AddInt32(&kicked, 1)
				}
				conn.Close()
			}()
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(start)

	sorted := append([]time.Duration(nil), durations...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	p95 := sorted[int(float64(len(sorted))*0.95)-1]
	t.Logf("200 concurrent handshake+heartbeat: total=%v p95=%v", elapsed, p95)
	if p95 > 200*time.Millisecond {
		t.Fatalf("P95 = %v, want <= 200ms", p95)
	}

	waitFor(t, 3*time.Second, func() bool { return c.sessions.GetSessionCount() == n }, "all 200 sessions online")

	// graceful shutdown: offline notification goes out, sessions drain to 0
	shutdownStart := time.Now()
	close(closeSig)
	c.OnDestroy()
	shutdownElapsed := time.Since(shutdownStart)
	t.Logf("shutdown drain took %v, kicked=%d", shutdownElapsed, atomic.LoadInt32(&kicked))

	if shutdownElapsed > 5*time.Second {
		t.Fatalf("shutdown drain = %v, want <= 5s", shutdownElapsed)
	}
	if got := c.sessions.GetSessionCount(); got != 0 {
		t.Fatalf("session count after shutdown = %d, want 0", got)
	}
	if atomic.LoadInt32(&kicked) == 0 {
		t.Fatal("online clients must receive the offline notification")
	}
	// no residual timers: the dispatcher is closed and rearming is a no-op
	if tm := c.timers.AfterFunc(time.Second, func() {}); tm != nil {
		t.Fatal("timer dispatcher must be closed after shutdown")
	}
}

var kicked int32

// Reconnect storms racing with shutdown must not produce negative counters,
// leaked sessions, or panics from writes to closed connections.
func TestReconnectRacingShutdown(t *testing.T) {
	c, closeSig := startConnector(t, 10*time.Second)

	var stop int32
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			uid := int64(9000 + i%8) // few players, many reconnects
			for atomic.LoadInt32(&stop) == 0 {
				conn, _, err := websocket.DefaultDialer.Dial("ws://"+c.opts.WSAddr, nil)
				if err != nil {
					return // server stopped accepting
				}
				body, _ := json.Marshal(map[string]interface{}{
					"sys": map[string]interface{}{"uid": uid},
				})
				conn.WriteMessage(websocket.BinaryMessage, *pkg.Encode(pkg.TYPE_HANDSHAKE, body))
				readPkg(conn, 300*time.Millisecond)
				conn.Close()
			}
		}(i)
	}

	time.Sleep(200 * time.Millisecond)
	close(closeSig)
	c.OnDestroy()
	atomic.StoreInt32(&stop, 1)
	wg.Wait()

	if got := c.sessions.GetSessionCount(); got != 0 {
		t.Fatalf("session count after racing shutdown = %d, want 0", got)
	}
}

// Pushes attempted after a connection is gone must not panic.
func TestWriteAfterClose(t *testing.T) {
	c, closeSig := startConnector(t, 10*time.Second)
	defer func() { close(closeSig); c.OnDestroy() }()

	conn := wsDial(t, c)
	handshake(t, conn, 3003)
	waitFor(t, 2*time.Second, func() bool { return c.sessions.GetSessionCount() == 1 }, "session established")

	a, err := c.sessions.GetAgentByUserId(3003)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	a.Close() // force the server side closed as well

	// hammer the closed agent with writes; none may panic
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 1000; i++ {
			a.PushMessage(1, []byte(fmt.Sprintf("msg %d", i)))
			a.KickMessage("bye")
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("writes to a closed connection blocked")
	}
}
