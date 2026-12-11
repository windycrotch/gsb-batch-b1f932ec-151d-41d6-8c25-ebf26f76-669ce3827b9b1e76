package verifyapi_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sgaunet/jwt-cli/internal/verifyapi"
)

// startServer runs Serve on an ephemeral port and returns its address and a
// cancel function, waiting until the listener reports it is ready.
func startServer(t *testing.T, cfg verifyapi.ServerConfig) (addr string, cancel context.CancelFunc, done <-chan error) {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Failed to listen: %v", err)
	}

	ctx, cancelFunc := context.WithCancel(context.Background())
	ready := make(chan net.Addr, 1)
	errc := make(chan error, 1)

	go func() {
		errc <- verifyapi.ServeListener(ctx, cfg, listener, func(a net.Addr) {
			ready <- a
		})
	}()

	select {
	case a := <-ready:
		addr = a.String()
	case err := <-errc:
		cancelFunc()
		t.Fatalf("Serve failed before it was ready: %v", err)
	case <-time.After(5 * time.Second):
		cancelFunc()
		t.Fatal("Serve did not become ready within 5s")
	}

	return addr, cancelFunc, errc
}

// TestServeStopsCleanlyOnCancel checks that cancelling the context returns nil -
// the condition for exiting with status 0 - and that the port is released.
func TestServeStopsCleanlyOnCancel(t *testing.T) {
	addr, cancel, done := startServer(t, verifyapi.ServerConfig{})

	if _, err := http.Get("http://" + addr + "/healthz"); err != nil {
		t.Fatalf("Server was not serving: %v", err)
	}

	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Expected a clean shutdown, got: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return after cancellation")
	}

	// The port must be free again.
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("Expected the port to be released, got: %v", err)
	}
	_ = listener.Close()
}

// TestServeDrainsInFlightRequests checks that a shutdown requested while a
// request is being served waits for that request to complete rather than cutting
// the connection.
func TestServeDrainsInFlightRequests(t *testing.T) {
	addr, cancel, done := startServer(t, verifyapi.ServerConfig{})

	secret := strings.Repeat("k", 32)
	token := signHS256(t, secret, `{"email":"user@example.com"}`)
	body := `{"token":"` + token + `","algorithm":"hs256","key":"` + secret + `"}`

	// Start a burst of requests, then cancel only after they are all in flight.
	const inflight = 40
	var wg sync.WaitGroup
	statuses := make(chan int, inflight)
	errs := make(chan error, inflight)

	start := make(chan struct{})
	for i := 0; i < inflight; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			resp, err := http.Post("http://"+addr+"/verify", "application/json", bytes.NewBufferString(body))
			if err != nil {
				errs <- err
				return
			}
			defer func() { _ = resp.Body.Close() }()
			_, _ = io.Copy(io.Discard, resp.Body)
			statuses <- resp.StatusCode
		}()
	}

	close(start)
	// Give the requests a moment to reach the server, then begin shutdown.
	time.Sleep(50 * time.Millisecond)
	cancel()

	wg.Wait()
	close(statuses)
	close(errs)

	for err := range errs {
		// A connection refused because the listener closed before this request
		// was accepted is acceptable: it is a request that never reached the
		// server. A request that was in flight must not fail.
		if !strings.Contains(err.Error(), "connection refused") {
			t.Errorf("An in-flight request failed during shutdown: %v", err)
		}
	}
	for status := range statuses {
		if status != http.StatusOK {
			t.Errorf("Expected every drained request to succeed, got %d", status)
		}
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Expected a clean shutdown, got: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return after cancellation")
	}
}

// TestServeRejectsNewRequestsAfterShutdownStarts checks that once shutdown has
// been requested, a new connection is refused rather than served.
func TestServeRejectsNewRequestsAfterShutdownStarts(t *testing.T) {
	addr, cancel, done := startServer(t, verifyapi.ServerConfig{})

	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Expected a clean shutdown, got: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return after cancellation")
	}

	_, err := http.Get("http://" + addr + "/healthz")
	if err == nil {
		t.Fatal("Expected a request after shutdown to fail")
	}
}

// TestServeReportsBindFailure checks that a bind failure is returned instead of
// blocking, so a caller can exit non-zero.
func TestServeReportsBindFailure(t *testing.T) {
	// Occupy a port, then ask Serve to bind it.
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Failed to occupy a port: %v", err)
	}
	defer func() { _ = occupied.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	err = verifyapi.Serve(ctx, verifyapi.ServerConfig{Addr: occupied.Addr().String()}, nil)
	if err == nil {
		t.Fatal("Expected a bind failure, got nil")
	}
	if !strings.Contains(err.Error(), "failed to listen") {
		t.Errorf("Expected the error to name the listen failure, got: %v", err)
	}
}

// TestServeShutdownTimeoutForcesClose checks that a request that never finishes
// cannot hold the process open past the shutdown deadline.
func TestServeShutdownTimeoutForcesClose(t *testing.T) {
	// A listener that accepts and then does nothing would hold a connection
	// open; the handler is fast, so instead the shutdown timeout is set very
	// small and a request body is sent slowly. The test asserts that Serve
	// returns within a bounded time regardless.
	addr, cancel, done := startServer(t, verifyapi.ServerConfig{
		ShutdownTimeout: 100 * time.Millisecond,
		ReadTimeout:     time.Minute,
	})

	// Open a connection and send a partial body, so the request is in flight and
	// the server is still reading it when shutdown begins.
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("Failed to dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	_, err = conn.Write([]byte("POST /verify HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\n{"))
	if err != nil {
		t.Fatalf("Failed to write partial body: %v", err)
	}
	time.Sleep(20 * time.Millisecond)

	cancel()

	select {
	case <-done:
		// Shutdown either completed or was forced; both are acceptable as long as
		// it returned. A forced shutdown returns an error, which is the documented
		// escape hatch and not a test failure.
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return despite its shutdown timeout")
	}
}
