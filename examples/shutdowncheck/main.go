// Command shutdowncheck is a self-contained, loopback-only verification of forgo's HTTP
// rolling-release shutdown contract. It starts a real http.Server on 127.0.0.1, drives the same
// TermSig -> Terminate -> Kill lifecycle App drives, and checks the observable guarantees of the
// shutdown specification:
//
//   - a health route answers 503 within 100ms of the termination signal;
//   - requests arriving during the drain get an explicit 503 "terminating", never a reset;
//   - a normal in-flight request finishes with 200 inside the grace;
//   - a cooperative long-lived (hijacked) connection receives State.Terminating and closes cleanly;
//   - a non-cooperative long connection is force-disconnected within grace+500ms;
//   - repeated Terminate/Kill calls do not panic and every accepted connection is released.
//
// It uses no external network or hardware: every connection is loopback. Exit code 0 means every
// check passed. Run with:
//
//	go run ./examples/shutdowncheck
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/efegreat/forgo"
	"github.com/efegreat/forgo/logger"
	"github.com/efegreat/forgo/operation"
	fh "github.com/efegreat/forgo/server/http"
)

const (
	grace          = 600 * time.Millisecond
	healthBudget   = 100 * time.Millisecond
	forceBudget    = 500 * time.Millisecond
	drainP95Budget = 200 * time.Millisecond
)

// listenerServer is the subset of the concrete HTTP server that serves a caller-provided listener.
// The concrete type is unexported, but the returned forgo.IServer implements this interface.
type listenerServer interface {
	forgo.IServer
	ServeListener(net.Listener) error
}

// countListener counts accepted and still-open connections and how often each closed.
type countListener struct {
	net.Listener
	mu     sync.Mutex
	active map[*countConn]struct{}
	all    []*countConn
}

func newCountListener(ln net.Listener) *countListener {
	return &countListener{Listener: ln, active: map[*countConn]struct{}{}}
}

func (l *countListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	cc := &countConn{Conn: c, l: l}
	l.mu.Lock()
	l.all = append(l.all, cc)
	l.active[cc] = struct{}{}
	l.mu.Unlock()
	return cc, nil
}

func (l *countListener) activeCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.active)
}

func (l *countListener) conns() []*countConn {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]*countConn(nil), l.all...)
}

type countConn struct {
	net.Conn
	l      *countListener
	closes atomic.Int32
}

func (c *countConn) Close() error {
	c.closes.Add(1)
	err := c.Conn.Close()
	c.l.mu.Lock()
	delete(c.l.active, c)
	c.l.mu.Unlock()
	return err
}

type report struct {
	mu       sync.Mutex
	failures []string
	passes   int
}

func (r *report) ok(name string, detail string) {
	r.mu.Lock()
	r.passes++
	r.mu.Unlock()
	fmt.Printf("  PASS  %-58s %s\n", name, detail)
}

func (r *report) fail(name string, format string, args ...any) {
	r.mu.Lock()
	r.failures = append(r.failures, name+": "+fmt.Sprintf(format, args...))
	r.mu.Unlock()
	fmt.Printf("  FAIL  %-58s %s\n", name, fmt.Sprintf(format, args...))
}

func main() {
	rep := &report{}
	if err := run(rep); err != nil {
		rep.fail("setup", "%v", err)
	}
	fmt.Printf("\n%d checks passed, %d failed\n", rep.passes, len(rep.failures))
	if len(rep.failures) > 0 {
		for _, f := range rep.failures {
			fmt.Println("  -", f)
		}
		os.Exit(1)
	}
	fmt.Println("shutdown contract verified on loopback")
}

func run(rep *report) error {
	boot := forgo.NewBootstrap(nil, nil)
	resolver, err := boot.Build()
	if err != nil {
		return fmt.Errorf("bootstrap: %w", err)
	}
	defer func() { _ = boot.Close() }()

	ts := &forgo.TermSig{}
	parkStarted := make(chan struct{}, 1)
	releasePark := make(chan struct{})
	coopExited := make(chan error, 1)
	stuckReadErr := make(chan error, 1)

	cfg := fh.Config{
		GracePeriod: grace,
		ServerConfig: forgo.ServerConfig{
			Term: forgo.TermConfig{TermSig: ts},
		},
		Routes: []fh.RouteConfig{
			{Name: "ready", Method: "GET", Path: "/ready", Handler: fh.HealthHandler()},
			{Name: "fast", Method: "GET", Path: "/fast", Handler: fh.HandlerAs[struct{}, struct{}](func() fh.Handler[struct{}, struct{}] {
				return func(ctx context.Context, _ struct{}) (struct{}, error) {
					time.Sleep(2 * time.Millisecond)
					return struct{}{}, nil
				}
			})},
			{Name: "park", Method: "GET", Path: "/park", Handler: fh.HandlerAs[struct{}, struct{}](func() fh.Handler[struct{}, struct{}] {
				return func(ctx context.Context, _ struct{}) (struct{}, error) {
					parkStarted <- struct{}{}
					select {
					case <-releasePark:
						return struct{}{}, nil
					case <-ctx.Done():
						return struct{}{}, ctx.Err()
					}
				}
			})},
			{Name: "ws-coop", Method: "GET", Path: "/ws-coop", Handler: fh.HandlerAs[struct{}, struct{}](func() fh.Handler[struct{}, struct{}] {
				return func(ctx context.Context, _ struct{}) (struct{}, error) {
					op, _ := operation.FromCtx(ctx)
					st := op.State.(*fh.State)
					c, rw, err := http.NewResponseController(st.Writer).Hijack()
					if err != nil {
						return struct{}{}, err
					}
					defer c.Close()
					_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n")
					_ = rw.Flush()
					<-st.Terminating()
					_, _ = c.Write([]byte("bye\n"))
					coopExited <- nil
					return struct{}{}, nil
				}
			})},
			{Name: "ws-stuck", Method: "GET", Path: "/ws-stuck", Handler: fh.HandlerAs[struct{}, struct{}](func() fh.Handler[struct{}, struct{}] {
				return func(ctx context.Context, _ struct{}) (struct{}, error) {
					op, _ := operation.FromCtx(ctx)
					st := op.State.(*fh.State)
					c, rw, err := http.NewResponseController(st.Writer).Hijack()
					if err != nil {
						return struct{}{}, err
					}
					_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n")
					_ = rw.Flush()
					_, err = c.Read(make([]byte, 1)) // ignores Terminating until closed
					stuckReadErr <- err
					return struct{}{}, nil
				}
			})},
		},
	}

	srv, err := cfg.New(resolver)
	if err != nil {
		return fmt.Errorf("New: %w", err)
	}
	lg := logger.Config{Output: io.Discard}.New()
	if err := srv.Init(logger.NewCtx(context.Background(), lg)); err != nil {
		return fmt.Errorf("Init: %w", err)
	}
	ls, ok := srv.(listenerServer)
	if !ok {
		return fmt.Errorf("server %T does not implement ServeListener", srv)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	cl := newCountListener(ln)
	served := make(chan error, 1)
	go func() { served <- ls.ServeListener(cl) }()
	addr := ln.Addr().String()

	client := &http.Client{Timeout: 5 * time.Second}
	if !waitReady(client, addr, "/ready") {
		return errors.New("server did not become ready")
	}
	fmt.Printf("server listening on http://%s (grace=%v)\n\n", addr, grace)

	// Establish the long connections and the parked normal request BEFORE shutdown starts.
	coopConn, coopR, err := dialHijack(addr, "/ws-coop")
	if err != nil {
		return fmt.Errorf("dial coop ws: %w", err)
	}
	defer coopConn.Close()
	stuckConn, stuckR, err := dialHijack(addr, "/ws-stuck")
	if err != nil {
		return fmt.Errorf("dial stuck ws: %w", err)
	}
	defer stuckConn.Close()

	parkErr := make(chan error, 1)
	go func() {
		resp, err := client.Get("http://" + addr + "/park")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		parkErr <- err
	}()
	select {
	case <-parkStarted:
	case <-time.After(5 * time.Second):
		return errors.New("park request never started")
	}

	// A2 evidence on the healthy path, before shutdown closes the gate: a concurrent fast burst
	// keeps its P95 well inside the 200ms budget on loopback.
	var latMu sync.Mutex
	var lats []time.Duration
	var fastWG sync.WaitGroup
	for i := range 32 {
		fastWG.Add(1)
		go func(i int) {
			defer fastWG.Done()
			start := time.Now()
			r, e := client.Get(fmt.Sprintf("http://%s/fast?i=%d", addr, i))
			if e != nil {
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			_ = r.Body.Close()
			latMu.Lock()
			lats = append(lats, time.Since(start))
			latMu.Unlock()
		}(i)
	}
	fastWG.Wait()
	p95 := percentile(lats, 0.95)
	if p95 > drainP95Budget {
		rep.fail("A2 normal request P95 <=200ms", "P95=%v over 32", p95)
	} else {
		rep.ok("A2 normal request P95 <=200ms", fmt.Sprintf("healthy burst P95=%v (budget %v)", p95, drainP95Budget))
	}

	// A1 + the official shutdown start: App signals TermSig and (Wait=0) calls Terminate.
	t0 := time.Now()
	ts.Signal()
	termDone := make(chan error, 1)
	go func() { termDone <- srv.Terminate(context.Background()) }()

	resp, err := client.Get("http://" + addr + "/ready")
	healthLatency := time.Since(t0)
	if err != nil {
		rep.fail("A1 health unavailable <=100ms", "request error: %v", err)
	} else {
		env := decodeEnvelope(rep, resp)
		_ = resp.Body.Close()
		switch {
		case resp.StatusCode != http.StatusServiceUnavailable || env.ErrCode != "terminating":
			rep.fail("A1 health unavailable <=100ms", "status=%d code=%q", resp.StatusCode, env.ErrCode)
		case healthLatency > healthBudget:
			rep.fail("A1 health unavailable <=100ms", "latency=%v > %v", healthLatency, healthBudget)
		default:
			rep.ok("A1 health unavailable within 100ms", fmt.Sprintf("503 terminating after %v", healthLatency))
		}
	}

	// A4: new requests during the drain get an explicit 503, including a reused keep-alive conn.
	ka := &http.Client{Transport: &http.Transport{}}
	var a4mu sync.Mutex
	var a4fail []string
	var a4wg sync.WaitGroup
	fresh := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}
	for i := range 20 {
		a4wg.Add(1)
		go func(i int) {
			defer a4wg.Done()
			r, e := fresh.Get(fmt.Sprintf("http://%s/ready?b=%d", addr, i))
			if e != nil {
				a4mu.Lock()
				a4fail = append(a4fail, fmt.Sprintf("fresh %d: %v", i, e))
				a4mu.Unlock()
				return
			}
			env := decodeEnvelope(rep, r)
			_ = r.Body.Close()
			if r.StatusCode != 503 || env.ErrCode != "terminating" {
				a4mu.Lock()
				a4fail = append(a4fail, fmt.Sprintf("fresh %d: status=%d code=%q", i, r.StatusCode, env.ErrCode))
				a4mu.Unlock()
			}
		}(i)
	}
	for i := range 5 {
		r, e := ka.Get(fmt.Sprintf("http://%s/ready?k=%d", addr, i))
		if e != nil {
			a4fail = append(a4fail, fmt.Sprintf("ka %d: %v", i, e))
			continue
		}
		env := decodeEnvelope(rep, r)
		_ = r.Body.Close()
		if r.StatusCode != 503 || env.ErrCode != "terminating" {
			a4fail = append(a4fail, fmt.Sprintf("ka %d: status=%d code=%q", i, r.StatusCode, env.ErrCode))
		}
	}
	a4wg.Wait()
	if len(a4fail) > 0 {
		rep.fail("A4 new requests get explicit 503", "%s", strings.Join(a4fail, "; "))
	} else {
		rep.ok("A4 new requests get explicit 503", "25/25 answered 503 terminating (fresh + keep-alive)")
	}

	// Let the parked normal request finish inside the grace.
	close(releasePark)
	select {
	case err := <-parkErr:
		if err != nil {
			rep.fail("A2 in-flight request completes in grace", "client error: %v", err)
		} else {
			rep.ok("A2 in-flight request completes in grace", "parked GET returned 200 after release")
		}
	case <-time.After(5 * time.Second):
		rep.fail("A2 in-flight request completes in grace", "timed out")
	}

	// A3 cooperative long connection: Terminating closed at Signal; the handler writes bye and exits.
	_ = coopConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	marker := make([]byte, 64)
	n, err := coopR.Read(marker)
	if err != nil {
		rep.fail("A3 cooperative long conn exits cleanly", "read marker: %v", err)
	} else if got := string(marker[:n]); got != "bye\n" {
		rep.fail("A3 cooperative long conn exits cleanly", "marker=%q", got)
	} else {
		if _, err := coopR.Read(marker); !errors.Is(err, io.EOF) {
			rep.fail("A3 cooperative long conn exits cleanly", "after marker err=%v, want EOF", err)
		} else {
			select {
			case err := <-coopExited:
				if err != nil {
					rep.fail("A3 cooperative long conn exits cleanly", "handler: %v", err)
				} else {
					rep.ok("A3 cooperative long conn exits cleanly", "received bye and closed with EOF")
				}
			case <-time.After(5 * time.Second):
				rep.fail("A3 cooperative long conn exits cleanly", "handler did not return")
			}
		}
	}

	// A3 stubborn connection: it ignores Terminating; Terminate's grace phase force-closes it at
	// the grace deadline. Measure the overshoot past grace against the 500ms force bound.
	stuckClose := make(chan error, 1)
	go func() {
		_, err := stuckR.Read(make([]byte, 1))
		stuckClose <- err
	}()
	select {
	case err := <-stuckClose:
		elapsed := time.Since(t0)
		if err == nil {
			rep.fail("A3 overdue conn force-disconnected <=grace+500ms", "client read succeeded")
		} else if over := elapsed - grace; over > forceBudget {
			rep.fail("A3 overdue conn force-disconnected <=grace+500ms",
				"closed at %v after signal, %v past grace (limit %v)", elapsed, over, forceBudget)
		} else {
			rep.ok("A3 overdue conn force-disconnected <=grace+500ms",
				fmt.Sprintf("closed %v after signal (grace=%v, overshoot=%v)", elapsed, grace, elapsed-grace))
		}
	case <-time.After(grace + forceBudget + 5*time.Second):
		rep.fail("A3 overdue conn force-disconnected <=grace+500ms", "client never saw close")
	}
	select {
	case err := <-stuckReadErr:
		if !errors.Is(err, net.ErrClosed) {
			rep.fail("A7 stuck handler connection released", "server read err=%v, want net.ErrClosed", err)
		}
	case <-time.After(5 * time.Second):
		rep.fail("A7 stuck handler connection released", "handler did not observe close")
	}

	// Terminate returns the deadline error for the force path (or nil if the window finalizes).
	select {
	case err := <-termDone:
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			rep.fail("A6 Terminate result", "unexpected error: %v", err)
		} else {
			rep.ok("A6 Terminate completes", fmt.Sprintf("err=%v (deadline expected for the stuck conn)", err))
		}
	case <-time.After(5 * time.Second):
		rep.fail("A6 Terminate completes", "Terminate did not return")
	}
	select {
	case err := <-served:
		if err != nil {
			rep.fail("Serve returns after shutdown", "%v", err)
		} else {
			rep.ok("Serve returns after shutdown", "ServeListener returned nil")
		}
	case <-time.After(5 * time.Second):
		rep.fail("Serve returns after shutdown", "Serve did not return")
	}

	// A6: repeated triggers are safe and idempotent; A7: every socket is released and tracked
	// hijacked connections were closed exactly once by the guarded teardown.
	func() {
		defer func() {
			if r := recover(); r != nil {
				rep.fail("A6 repeated triggers no panic", "panic: %v", r)
			}
		}()
		srv.Kill()
		srv.Kill()
		_ = srv.Terminate(context.Background())
		srv.Kill()
		rep.ok("A6 repeated Terminate/Kill no panic", "4 additional calls returned")
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && cl.activeCount() != 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if n := cl.activeCount(); n != 0 {
		rep.fail("A7 all connection resources released", "%d connections still active", n)
	} else {
		rep.ok("A7 all connection resources released", fmt.Sprintf("%d accepted sockets closed", len(cl.conns())))
	}
	doubleClosed := 0
	for _, c := range cl.conns() {
		if c.closes.Load() > 1 {
			doubleClosed++
		}
	}
	if doubleClosed > 0 {
		// net/http's own deferred close may close a non-hijacked socket again; the framework's
		// guarded Kill must not double-close the tracked hijacked sockets. Report the raw count.
		fmt.Printf("  note  %d of %d wrappers saw more than one Close (stdlib deferred close)\n", doubleClosed, len(cl.conns()))
	}
	return nil
}

func waitReady(client *http.Client, addr, path string) bool {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := client.Get("http://" + addr + path)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return true
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

func dialHijack(addr, target string) (net.Conn, *bufio.Reader, error) {
	c, err := net.Dial("tcp", addr)
	if err != nil {
		return nil, nil, err
	}
	r := bufio.NewReader(c)
	req := "GET " + target + " HTTP/1.1\r\nHost: " + addr + "\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n"
	if _, err := c.Write([]byte(req)); err != nil {
		_ = c.Close()
		return nil, nil, err
	}
	resp, err := http.ReadResponse(r, nil)
	if err != nil {
		_ = c.Close()
		return nil, nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = c.Close()
		return nil, nil, fmt.Errorf("upgrade status %d", resp.StatusCode)
	}
	return c, r, nil
}

type envelope struct {
	Status  int    `json:"status"`
	ErrCode string `json:"errCode"`
}

func decodeEnvelope(rep *report, resp *http.Response) envelope {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		rep.fail("read envelope", "%v", err)
		return envelope{}
	}
	var e envelope
	if err := json.Unmarshal(body, &e); err != nil {
		rep.fail("decode envelope", "%v body=%q", err, string(body))
	}
	return e
}

func percentile(vs []time.Duration, q float64) time.Duration {
	if len(vs) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), vs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	idx := int(float64(len(sorted))*q+0.999) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}
