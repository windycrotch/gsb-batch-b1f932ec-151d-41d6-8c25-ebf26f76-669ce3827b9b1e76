// Command loopback-demo is a fully self-contained, offline demonstration of the
// self-hosted tunnel gateway. It uses only the loopback interface and the Go
// standard library plus the internal server package — no external network.
//
// It wires together three roles:
//
//  1. A local origin HTTP service standing in for the developer's laptop app.
//  2. A real tunnel Server (TCP control plane + HTTP public entry point).
//  3. A minimal tunnel client that registers a subdomain, maintains a pool of
//     data connections, and bridges visitor traffic to the local origin.
//
// Run it with:
//
//	go run ./examples/loopback-demo
//
// The demo registers "demo-app", makes a public HTTP request through the
// tunnel, simulates a client disconnect followed by an immediate
// re-registration, and finally triggers a graceful shutdown.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/kernelshard/expose/internal/pool"
	"github.com/kernelshard/expose/internal/server"
	"github.com/kernelshard/expose/internal/server/protocol"
)

func main() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 1. Local origin service (the developer's app on localhost).
	origin := newOriginServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "hello from the local origin service")
	}))
	defer origin.close()
	originPort := origin.listener.Addr().(*net.TCPAddr).Port
	log.Printf("origin service listening on 127.0.0.1:%d", originPort)

	// 2. Real tunnel gateway on ephemeral loopback ports.
	srv := server.NewServer("localhost", 0, 0)
	go func() {
		if err := srv.Start(ctx); err != nil {
			log.Printf("server stopped: %v", err)
		}
	}()
	select {
	case <-srv.Ready():
	case <-time.After(2 * time.Second):
		log.Fatal("server never became ready")
	}
	log.Printf("tunnel gateway: control=%s public=%s", srv.ControlAddr(), srv.PublicAddr())

	// 3. Tunnel client registers "demo-app" and bridges to the origin.
	client := newDemoClient(srv.ControlAddr(), "demo-app", originPort)
	if err := client.register(); err != nil {
		log.Fatalf("registration failed: %v", err)
	}
	log.Printf("registered; public URL: %s", client.publicURL)
	client.runPool(ctx, 4)

	// Give the pool a moment to park data connections.
	time.Sleep(100 * time.Millisecond)

	// 4. A public visitor hits the tunnel by subdomain.
	body, code := visitorGet(srv.PublicAddr(), "demo-app")
	log.Printf("visitor request -> status=%d body=%q", code, body)
	if code != http.StatusOK {
		log.Fatalf("expected 200 through tunnel, got %d", code)
	}

	// 5. Simulate a client drop and prove immediate re-registration works.
	log.Printf("simulating client disconnect...")
	client.disconnect()
	if err := waitUntilReleased(srv, "demo-app", time.Second); err != nil {
		log.Fatalf("subdomain not released: %v", err)
	}
	log.Printf("subdomain released; re-registering immediately")

	client2 := newDemoClient(srv.ControlAddr(), "demo-app", originPort)
	if err := client2.register(); err != nil {
		log.Fatalf("re-registration failed: %v", err)
	}
	client2.runPool(ctx, 4)
	time.Sleep(100 * time.Millisecond)
	body, code = visitorGet(srv.PublicAddr(), "demo-app")
	log.Printf("post-reconnect visitor request -> status=%d body=%q", code, body)
	if code != http.StatusOK {
		log.Fatalf("expected 200 after re-registration, got %d", code)
	}

	// 6. Graceful shutdown must close every session within the budget.
	log.Printf("triggering graceful shutdown")
	shutdownDone := make(chan struct{})
	go func() {
		_ = srv.Stop()
		close(shutdownDone)
	}()
	select {
	case <-shutdownDone:
		log.Printf("shutdown complete; no subdomain registrations remain")
	case <-time.After(2 * time.Second):
		log.Fatal("shutdown exceeded 2s budget")
	}
}

// demoClient is a minimal self-hosted tunnel client for the demo.
type demoClient struct {
	controlAddr string
	subdomain   string
	originPort  int

	controlConn net.Conn
	secret      string
	publicURL   string
}

func newDemoClient(controlAddr, subdomain string, originPort int) *demoClient {
	return &demoClient{controlAddr: controlAddr, subdomain: subdomain, originPort: originPort}
}

func (c *demoClient) register() error {
	conn, err := net.Dial("tcp", c.controlAddr)
	if err != nil {
		return fmt.Errorf("dial control: %w", err)
	}
	req := protocol.TunnelRequest{Type: protocol.TypeControl, Subdomain: c.subdomain}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		conn.Close()
		return err
	}
	var resp protocol.TunnelResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		conn.Close()
		return err
	}
	if resp.Error != "" {
		conn.Close()
		return fmt.Errorf("server error: %s", resp.Error)
	}
	c.controlConn = conn
	c.secret = resp.SessionSecret
	c.publicURL = resp.PublicURL
	return nil
}

// runPool opens n persistent data connections and bridges each parked socket
// to the local origin once a request arrives.
func (c *demoClient) runPool(ctx context.Context, n int) {
	for range n {
		go c.maintainDataConn(ctx)
	}
}

func (c *demoClient) maintainDataConn(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		conn, err := c.dialData()
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(200 * time.Millisecond):
				continue
			}
		}
		c.bridge(conn)
	}
}

func (c *demoClient) dialData() (net.Conn, error) {
	conn, err := net.Dial("tcp", c.controlAddr)
	if err != nil {
		return nil, err
	}
	req := protocol.TunnelRequest{
		Type:          protocol.TypeData,
		Subdomain:     c.subdomain,
		SessionSecret: c.secret,
	}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// bridge waits for an HTTP request on the tunnel socket, dials the local
// origin, and copies bytes in both directions until either side closes.
func (c *demoClient) bridge(tunnel net.Conn) {
	defer tunnel.Close()

	buf := make([]byte, 4*1024)
	n, err := tunnel.Read(buf)
	if err != nil {
		return
	}
	local, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", c.originPort))
	if err != nil {
		return
	}
	defer local.Close()
	if _, err := local.Write(buf[:n]); err != nil {
		return
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		_, _ = pool.Copy(local, tunnel)
		_ = local.Close()
	})
	wg.Go(func() {
		_, _ = pool.Copy(tunnel, local)
		_ = tunnel.Close()
	})
	wg.Wait()
}

func (c *demoClient) disconnect() {
	if c.controlConn != nil {
		_ = c.controlConn.Close()
	}
}

// visitorGet issues a raw HTTP/1.1 request with a subdomain Host header.
func visitorGet(publicAddr, subdomain string) (string, int) {
	conn, err := net.Dial("tcp", publicAddr)
	if err != nil {
		log.Fatalf("visitor dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	req := fmt.Sprintf("GET / HTTP/1.1\r\nHost: %s.localhost\r\nConnection: close\r\n\r\n", subdomain)
	if _, err := conn.Write([]byte(req)); err != nil {
		log.Fatalf("visitor write: %v", err)
	}
	raw, err := io.ReadAll(conn)
	if err != nil {
		log.Fatalf("visitor read: %v", err)
	}
	text := string(raw)
	code := 0
	if _, err := fmt.Sscanf(text, "HTTP/1.1 %d", &code); err != nil {
		log.Fatalf("parse status: %v (raw=%q)", err, text)
	}
	// Body follows the blank line.
	body := text
	if idx := indexBlankLine(text); idx >= 0 {
		body = text[idx:]
	}
	return body, code
}

func indexBlankLine(s string) int {
	marker := "\r\n\r\n"
	for i := 0; i+len(marker) <= len(s); i++ {
		if s[i:i+len(marker)] == marker {
			return i + len(marker)
		}
	}
	return -1
}

func waitUntilReleased(srv *server.Server, subdomain string, budget time.Duration) error {
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		if !srv.IsRegistered(subdomain) {
			return nil
		}
		time.Sleep(2 * time.Millisecond)
	}
	return fmt.Errorf("subdomain %q still registered after %s", subdomain, budget)
}

// originServer is a tiny loopback HTTP server used as the demo's local app.
type originServer struct {
	listener net.Listener
	server   *http.Server
}

func newOriginServer(h http.Handler) *originServer {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatalf("origin listen: %v", err)
	}
	s := &http.Server{Handler: h}
	go func() { _ = s.Serve(ln) }()
	return &originServer{listener: ln, server: s}
}

func (o *originServer) close() { _ = o.server.Close() }

func init() {
	// Keep demo output clean and deterministic.
	log.SetOutput(os.Stdout)
	log.SetFlags(log.Ltime)
}
