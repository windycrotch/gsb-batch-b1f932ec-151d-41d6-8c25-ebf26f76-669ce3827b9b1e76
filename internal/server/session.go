// session.go defines the Session type: one registered subdomain lease with its
// control socket and parked data-connection pool. Every Session has a unique
// epoch so data connections opened by an old session can never enter a newer
// session's pool after a fast re-registration.

package server

import (
	"context"
	"net"
	"sync"
	"time"
)

// Session represents a single registered subdomain lease owned by one client.
//
// Lifecycle guarantees:
//   - Close() is idempotent and safe to call concurrently.
//   - Close() drains every parked data connection and shuts the control
//     socket, so no socket outlives the registration.
//   - Once closed, park() rejects every late data connection, including
//     sockets that were dialed against an older session of the same subdomain.
type Session struct {
	id            uint64        // unique per registration (session epoch)
	subdomain     string        // leased subdomain
	controlConn   net.Conn      // the client's long-lived control socket
	dataConns     chan net.Conn // parked data sockets, ready to serve visitors
	sessionSecret string        // secret required on every data connection

	mu          sync.Mutex
	closed      bool
	closeSignal chan struct{} // lazily allocated, closed once on teardown
}

// newSession builds a session with a freshly allocated data-conn pool.
func newSession(id uint64, subdomain string, controlConn net.Conn, secret string, poolSize int) *Session {
	return &Session{
		id:            id,
		subdomain:     subdomain,
		controlConn:   controlConn,
		dataConns:     make(chan net.Conn, poolSize),
		sessionSecret: secret,
	}
}

// ID returns the unique epoch of this registration.
func (s *Session) ID() uint64 { return s.id }

// Subdomain returns the leased subdomain.
func (s *Session) Subdomain() string { return s.subdomain }

// isClosed reports whether the session has already been torn down.
func (s *Session) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// park attempts to add a data connection to the session pool.
// It returns false (and leaves the caller responsible for closing the socket)
// when the session is closing/closed or the pool is already full.
//
// The closed check and the channel send happen under the same lock, which
// removes the send-on-drained-channel race against Close().
func (s *Session) park(conn net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return false
	}

	select {
	case s.dataConns <- conn:
		return true
	default:
		// Pool full: drop the excess socket rather than block the control loop.
		return false
	}
}

// acquire removes one parked data connection from the pool, blocking up to
// the supplied timeout. It returns nil if the pool stays empty, the session
// shuts down, or ctx is cancelled first.
func (s *Session) acquire(ctx context.Context, timeout time.Duration) net.Conn {
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case conn := <-s.dataConns:
		return conn
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return nil
	case <-s.done():
		return nil
	}
}

// done returns a channel that is closed once the session is torn down.
// It is allocated lazily so Session construction stays allocation-light.
func (s *Session) done() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return closedChan
	}
	if s.closeSignal == nil {
		s.closeSignal = make(chan struct{})
	}
	return s.closeSignal
}

// Close terminates the session exactly once. It marks the session closed,
// closes the control socket and drains (closes) every parked data connection.
// Data connections already handed off to a proxy are owned by that proxy and
// are not part of the pool, so they are not touched here.
func (s *Session) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	if s.closeSignal != nil {
		close(s.closeSignal)
	}
	s.mu.Unlock()

	if s.controlConn != nil {
		_ = s.controlConn.Close()
	}

	// Drain and close every connection still parked in the pool. Loop until
	// empty: park() is now rejected by the closed flag, so no new sends arrive.
	for {
		select {
		case conn := <-s.dataConns:
			if conn != nil {
				_ = conn.Close()
			}
		default:
			return
		}
	}
}

// closedChan is a reusable already-closed channel for done() calls on
// closed sessions.
var closedChan = func() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}()

// nextSessionID hands out monotonically increasing session epochs.
func (s *Server) nextSessionID() uint64 {
	return s.sessionSeq.Add(1)
}
