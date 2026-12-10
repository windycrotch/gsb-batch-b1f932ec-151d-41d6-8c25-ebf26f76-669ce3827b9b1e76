// control.go handles the client control plane (registration, data-conn parking, heartbeats).

package server

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/kernelshard/expose/internal/server/protocol"
)

// isClosed checks if the error is due to listener being closed.
func (s *Server) isClosed(err error) bool {
	return errors.Is(err, net.ErrClosed)
}

// startControlPlane accepts incoming client connections (registrations and data sockets)
// and dispatches each to handleControlConnection in a separate goroutine.
func (s *Server) startControlPlane() error {
	fmt.Printf("Control plane listening on %s\n", s.controlListener.Addr().String())

	for {
		conn, err := s.controlListener.Accept()
		if err != nil {
			if s.isClosed(err) {
				return nil // Graceful shutdown
			}
			return err
		}
		s.inflight.Add(1)
		go func(c net.Conn) {
			defer s.inflight.Done()
			s.handleControlConnection(c)
		}(conn)
	}
}

// registerSubdomain reserves a custom or random subdomain for a new client and
// stores a fresh *Session (with a unique epoch) in the tunnels map. On failure
// no map entry is left behind, so there is never a half-registration.
func (s *Server) registerSubdomain(conn net.Conn, requested string) (string, string, *Session, error) {
	secret, err := generateSessionSecret()
	if err != nil {
		return "", "", nil, err
	}

	subdomain := strings.ToLower(strings.TrimSpace(requested))
	if subdomain != "" {
		if err := ValidateSubdomain(subdomain); err != nil {
			return "", "", nil, err
		}

		sess := newSession(s.nextSessionID(), subdomain, conn, secret, defaultDataConnBuffer)
		if _, loaded := s.tunnels.LoadOrStore(subdomain, sess); loaded {
			return "", "", nil, fmt.Errorf("subdomain '%s' is already in use", subdomain)
		}
		return subdomain, secret, sess, nil
	}

	// generate random subdomain, retry 5 times in case of collision
	for range 5 {
		sub, err := GenerateReadableSubdomain()
		if err != nil {
			return "", "", nil, err
		}
		sess := newSession(s.nextSessionID(), sub, conn, secret, defaultDataConnBuffer)
		if _, loaded := s.tunnels.LoadOrStore(sub, sess); !loaded {
			return sub, secret, sess, nil
		}
	}

	return "", "", nil, fmt.Errorf("failed to generate unique subdomain")
}

// handleControlConnection processes an incoming client socket.
// It handles two distinct connection types:
//  1. Data connection (TypeData): stores the socket in the tenant's dataConns buffer
//     for proxying incoming public HTTP visitors.
//  2. Control connection (default): registers the subdomain, replies with the public URL,
//     and stays open to monitor client lifecycle and detect disconnects.
func (s *Server) handleControlConnection(conn net.Conn) {
	req, err := s.readHandshake(conn)
	if err != nil {
		_ = conn.Close()
		return
	}

	if req.Type == protocol.TypeData {
		s.parkDataConnection(conn, req)
		return
	}

	s.handleControlRegistration(conn, req)
}

func (s *Server) readHandshake(conn net.Conn) (protocol.TunnelRequest, error) {
	_ = conn.SetReadDeadline(time.Now().Add(s.handshakeTimeout))
	limitedReader := io.LimitReader(conn, int64(s.maxHandshakeBytes))

	var req protocol.TunnelRequest
	if err := json.NewDecoder(limitedReader).Decode(&req); err != nil {
		return protocol.TunnelRequest{}, err
	}

	_ = conn.SetReadDeadline(time.Time{})
	return req, nil
}

// parkDataConnection validates and parks a data socket against the *current*
// session of the requested subdomain.
//
// The session lookup and the secret/epoch checks guarantee that a late socket
// opened by an old (already evicted) session can never enter a newer session's
// pool: the old secret no longer matches and, more importantly, the old session
// is gone from the map.
func (s *Server) parkDataConnection(conn net.Conn, req protocol.TunnelRequest) {
	// Reject new work once shutdown begins.
	if s.isShuttingDown() {
		_ = conn.Close()
		return
	}

	val, ok := s.tunnels.Load(req.Subdomain)
	if !ok {
		_ = conn.Close() // Subdomain not registered (or already released), reject
		return
	}

	sess := val.(*Session)

	// Verify that this data socket holds the secret for this exact session.
	if subtle.ConstantTimeCompare([]byte(req.SessionSecret), []byte(sess.sessionSecret)) != 1 {
		_ = conn.Close() // Invalid/old session secret
		return
	}

	if !sess.park(conn) {
		// Session closing or pool full: drop the socket so the client dials again.
		_ = conn.Close()
		return
	}
}

func (s *Server) handleControlRegistration(conn net.Conn, req protocol.TunnelRequest) {
	// Stop accepting new registrations as soon as shutdown begins.
	if s.isShuttingDown() {
		_ = json.NewEncoder(conn).Encode(protocol.TunnelResponse{Error: ErrServerShuttingDown.Error()})
		_ = conn.Close()
		return
	}

	if s.token != "" {
		matchedVal := subtle.ConstantTimeCompare([]byte(req.Token), []byte(s.token))
		if matchedVal != 1 {
			errUnauthorizedResp := protocol.TunnelResponse{Error: protocol.ErrUnauthorized}
			_ = json.NewEncoder(conn).Encode(&errUnauthorizedResp)
			_ = conn.Close()
			return
		}
	}

	subdomain, sessionSecret, sess, err := s.registerSubdomain(conn, req.Subdomain)
	if err != nil {
		_ = json.NewEncoder(conn).Encode(protocol.TunnelResponse{Error: err.Error()})
		_ = conn.Close()
		return
	}

	// Release the exact session epoch when this control connection ends.
	// CompareAndDelete inside removeSession guarantees a fast re-registration
	// (a newer epoch on the same subdomain) is never torn down by this handler.
	defer s.removeSession(sess)

	publicURL := fmt.Sprintf("http://%s.%s:%d", subdomain, s.domain, s.publicPort)
	resp := protocol.TunnelResponse{
		Subdomain:      subdomain,
		PublicURL:      publicURL,
		SessionSecret:  sessionSecret,
		MaxConnections: defaultDataConnBuffer,
	}
	if err := json.NewEncoder(conn).Encode(resp); err != nil {
		return
	}

	s.monitorHeartbeat(sess, conn)
}

// monitorHeartbeat blocks reading the control connection until the peer
// disconnects or stays silent past controlTimeout. Either way it returns, and
// the caller's deferred removeSession() releases the whole session.
func (s *Server) monitorHeartbeat(sess *Session, conn net.Conn) {
	buf := make([]byte, 1024)

	// keeping connection alive to detect disconnects
	// for other cases like ping we try to read again to check
	// that the connection is still alive
	for {
		_ = conn.SetReadDeadline(time.Now().Add(s.controlTimeout))
		if _, err := conn.Read(buf); err != nil {
			return
		}
	}
}

func generateSessionSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
