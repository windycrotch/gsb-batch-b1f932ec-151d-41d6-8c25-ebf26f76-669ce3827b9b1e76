// proxy.go handles the public HTTP reverse proxy and subdomain routing.

package server

import (
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kernelshard/expose/internal/pool"
)

// startPublicServer listens for incoming public http connections from clients.
func (s *Server) startPublicServer() error {
	fmt.Printf("Public server listening on %s\n", s.publicListener.Addr().String())

	// A dedicated *http.Server lets Stop() use Shutdown to stop serving new
	// visitor requests while in-flight hijacked streams are closed via their
	// sessions. Idle keep-alive connections are closed promptly on shutdown so
	// the bounded shutdown budget is never spent waiting on idle sockets.
	s.httpServer = &http.Server{
		Handler:           s,
		IdleTimeout:       30 * time.Second,
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Use Go HTTP server
	return s.httpServer.Serve(s.publicListener)
}

// ServeHTTP enables the http package to serve the tunnels. It is called by the
// http.Serve and is responsible for forwarding the request to the client.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Refuse new visitor traffic once shutdown begins.
	if s.isShuttingDown() {
		http.Error(w, "503 Service Unavailable", http.StatusServiceUnavailable)
		return
	}

	subdomain := extractSubdomain(r.Host, s.domain)
	if err := ValidateSubdomain(subdomain); err != nil {
		http.Error(w, "Invalid subdomain", http.StatusBadRequest)
		return
	}

	val, ok := s.tunnels.Load(subdomain)
	if !ok {
		http.Error(w, "502 Bad Gateway", http.StatusBadGateway)
		return
	}
	sess := val.(*Session)

	// Wait at most poolWaitTimeout for a parked data connection. A drained pool
	// yields an explicit 503 quickly instead of a multi-second 504 stall.
	dataConn := sess.acquire(r.Context(), s.poolWaitTimeout)
	if dataConn == nil {
		// Distinguish a client-side cancellation from a genuinely busy pool.
		if r.Context().Err() != nil {
			return
		}
		http.Error(w, "503 Service Unavailable", http.StatusServiceUnavailable)
		return
	}

	defer dataConn.Close()

	// Hijack the underlying TCP connection from net/http.
	//
	// Normally, net/http owns the connection lifecycle and expects us
	// to write an HTTP response using ResponseWriter.
	//
	// By calling Hijack(), we are telling net/http:
	// "Stop managing this connection. Give me the raw TCP socket.
	//  I will handle all reads/writes manually from now on."
	//
	// After this call:
	// - We are no longer in HTTP abstraction land.
	// - We must handle the raw TCP stream ourselves.
	// - net/http will NOT send headers or manage keep-alive.
	//
	// Hijack only works for HTTP/1.x.
	// It does NOT work for HTTP/2.
	hj, ok := w.(http.Hijacker)
	if !ok {
		// we will send internal error to client with code and hide the details
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	// Hijack returns:
	// 1) The raw TCP connection
	// 2) The buffered reader/writer (we don't use it)
	// 3) The error
	visitorConn, _, err := hj.Hijack()
	if err != nil {
		return
	}

	defer visitorConn.Close()

	// Write the incoming HTTP request to the tunnel client.
	if err := r.Write(dataConn); err != nil {
		return
	}

	// Stream bidirectionally between the visitor and the laptop tunnel.
	// When either side disconnects, closing the socket immediately unblocks
	// the other routine so neither goroutine or socket hangs open.
	var wg sync.WaitGroup

	wg.Go(func() {
		// Response: Laptop (tunnel) -> Public Visitor
		_, _ = pool.Copy(visitorConn, dataConn)
		_ = visitorConn.Close() // when laptop response finishes, close visitor socket to signal EOF
	})

	wg.Go(func() {
		// Request: Public Visitor -> Laptop (tunnel)
		_, _ = pool.Copy(dataConn, visitorConn)
		_ = dataConn.Close() // when visitor request finishes (or disconnects), close laptop socket to unblock
	})

	wg.Wait()
}

// extractSubdomain parses the tenant subdomain from the incoming HTTP Host header.
// It returns an empty string if the host is invalid, an IP, or not a subdomain of baseDomain.
func extractSubdomain(host, baseDomain string) string {
	host = strings.ToLower(host)
	baseDomain = strings.ToLower(baseDomain)
	if baseDomain == "" {
		return ""
	}

	// when a request doesn't have a port, we strip it if present.
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}

	// A raw IP is not a domain name and cannot have subdomains
	if net.ParseIP(host) != nil {
		return ""
	}

	suffix := "." + baseDomain // e.g. ".example.com"
	if strings.HasSuffix(host, suffix) {
		return strings.TrimSuffix(host, suffix)
	}

	return ""
}
