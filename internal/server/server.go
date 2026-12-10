// server.go defines Server and manages listener startup and shutdown.

package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Server manages the self-hosted tunnel server.
// holds the state of the server and handles incoming connections.
type Server struct {
	domain            string
	controlPort       int           // port for client connections
	publicPort        int           // port for public http connections
	token             string        // auth token required for tunnel registry(optional)
	controlTimeout    time.Duration // after this duration of no client activity, connection is closed
	handshakeTimeout  time.Duration
	poolWaitTimeout   time.Duration // max time a visitor waits for a data conn before 503
	shutdownTimeout   time.Duration // bounded time for tearing down all sessions on Stop
	maxHandshakeBytes int

	// tunnels maps a subdomain to its current *Session. A value exists only
	// while a registration is live; re-registration swaps in a fresh epoch.
	tunnels sync.Map // map[string]*Session

	// sessionSeq issues monotonically increasing, process-unique session IDs.
	sessionSeq atomic.Uint64

	controlListener net.Listener
	publicListener  net.Listener
	httpServer      *http.Server

	ready chan struct{}

	// shutdown gates every new registration and visitor request once Stop runs.
	shutdown atomic.Bool
	stopOnce sync.Once

	// inflight tracks live control-plane goroutines so Stop can wait for them.
	inflight sync.WaitGroup
}

const (
	defaultDataConnBuffer   = 10
	defaultControlTimeout   = 60 * time.Second // after this duration of no client activity, connection is closed
	defaultHandshakeTimeout = 5 * time.Second
	defaultPoolWaitTimeout  = 150 * time.Millisecond // visitors get a fast 503 instead of a long 504 wait (well inside the 200ms SLO)
	defaultShutdownTimeout  = 2 * time.Second        // all sessions must be gone within this budget
	maxHandshakeBytes       = 4 * 1024               // 4kb max handshake otherwise it can lead to buffer overflow
)

// ErrServerShuttingDown is returned to clients that try to register after the
// server has begun shutting down.
var ErrServerShuttingDown = errors.New("server is shutting down")

// NewServer creates a new server.
func NewServer(domain string, controlPort, publicPort int) *Server {
	return &Server{
		domain:            domain, // e.g. localtunnel.me
		controlPort:       controlPort,
		publicPort:        publicPort,
		controlTimeout:    defaultControlTimeout,
		handshakeTimeout:  defaultHandshakeTimeout,
		poolWaitTimeout:   defaultPoolWaitTimeout,
		shutdownTimeout:   defaultShutdownTimeout,
		maxHandshakeBytes: maxHandshakeBytes,
		ready:             make(chan struct{}), // Used by Listeners to signal readiness.
	}
}

func (s *Server) WithToken(token string) *Server {
	s.token = strings.TrimSpace(token)
	return s
}

// isShuttingDown reports whether the server has started shutting down.
func (s *Server) isShuttingDown() bool {
	return s.shutdown.Load()
}

// Start runs the server. It blocks until ctx is cancelled.
func (s *Server) Start(ctx context.Context) error {

	// 1. Bind the control listener
	ctrlAddr := fmt.Sprintf(":%d", s.controlPort)
	ctrlLn, err := net.Listen("tcp", ctrlAddr)
	if err != nil {
		return fmt.Errorf("failed to bind control server to port %d: %w", s.controlPort, err)
	}
	s.controlListener = ctrlLn

	// 2. Bind public listener
	pubAddr := fmt.Sprintf(":%d", s.publicPort)
	pubLn, err := net.Listen("tcp", pubAddr)

	if err != nil {
		_ = s.controlListener.Close()
		return fmt.Errorf("failed to bind public server to port %d: %w", s.publicPort, err)
	}
	s.publicListener = pubLn

	// 3. Signal ready
	close(s.ready)

	// 4. Setup error channel to catch startup/runtime errors
	errChan := make(chan error, 2)

	// start control plane
	go func() {
		if err := s.startControlPlane(); err != nil {
			errChan <- err
		}
	}()

	// start public server
	go func() {
		if err := s.startPublicServer(); err != nil {
			errChan <- err
		}
	}()

	// Wait for either error or ctx to be done
	select {
	case err := <-errChan:
		_ = s.Stop()
		return err
	case <-ctx.Done():
		return s.Stop()
	}
}

// Ready returns a channel that is closed when the server is ready.
func (s *Server) Ready() <-chan struct{} {
	return s.ready
}

// Stop gracefully shuts down the server:
//  1. It flips the shutdown gate so no new registration or visitor is accepted.
//  2. It closes both listeners, stopping further Accept() calls.
//  3. It closes every registered session (control + parked data connections)
//     and waits for in-flight control handlers to finish, bounded by
//     shutdownTimeout so the call always returns promptly.
//
// Stop is idempotent.
func (s *Server) Stop() error {
	s.stopOnce.Do(func() {
		// 1. Flip the gate first: every handler started afterwards bails out.
		s.shutdown.Store(true)

		// 2. Stop accepting new TCP connections on both planes.
		if s.controlListener != nil {
			_ = s.controlListener.Close()
		}
		if s.publicListener != nil {
			_ = s.publicListener.Close()
		}

		// 3. Stop the public HTTP server (no new requests; in-flight hijacked
		//    streams are owned by their sessions and closed below).
		if s.httpServer != nil {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), s.shutdownTimeout)
			_ = s.httpServer.Shutdown(shutdownCtx)
			cancel()
		}

		// 4. Tear down every registered session: closes control sockets and
		//    drains all parked data connections so clients observe a close.
		s.closeAllSessions()

		// 5. Wait for control-plane handlers, bounded so a stuck peer cannot
		//    extend shutdown past the configured budget.
		done := make(chan struct{})
		go func() {
			s.inflight.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(s.shutdownTimeout):
		}
	})
	return nil
}

// closeAllSessions removes and closes every currently registered session.
// After it returns, the tunnels map is empty: no subdomain registration is
// available to any new client.
func (s *Server) closeAllSessions() {
	s.tunnels.Range(func(key, value any) bool {
		sess := value.(*Session)
		// CompareAndDelete avoids removing a freshly re-registered session
		// that replaced this one concurrently.
		if s.tunnels.CompareAndDelete(key, sess) {
			sess.Close()
		}
		return true
	})
}

// removeSession unregisters a session only if the map still holds that exact
// session epoch. A newer session for the same subdomain is never deleted by an
// older one finishing up.
func (s *Server) removeSession(sess *Session) {
	s.tunnels.CompareAndDelete(sess.subdomain, sess)
	sess.Close()
}

// ControlAddr returns the address of the control plane.
func (s *Server) ControlAddr() string {
	if s.controlListener == nil {
		return ""
	}
	return s.controlListener.Addr().String()
}

// PublicAddr returns the address of the public HTTP entry point.
func (s *Server) PublicAddr() string {
	if s.publicListener == nil {
		return ""
	}
	return s.publicListener.Addr().String()
}

// IsRegistered reports whether subdomain currently has a live session.
func (s *Server) IsRegistered(subdomain string) bool {
	_, ok := s.tunnels.Load(subdomain)
	return ok
}

// SetControlTimeout sets the read deadline for the control connection.
func (s *Server) SetControlTimeout(d time.Duration) {
	s.controlTimeout = d
}

// SetHandshakeTimeout sets the handshake timeout.
func (s *Server) SetHandshakeTimeout(d time.Duration) {
	s.handshakeTimeout = d
}

// SetPoolWaitTimeout sets how long a visitor waits for a parked data
// connection before receiving a 503.
func (s *Server) SetPoolWaitTimeout(d time.Duration) {
	s.poolWaitTimeout = d
}

// SetShutdownTimeout bounds how long Stop waits for sessions and handlers.
func (s *Server) SetShutdownTimeout(d time.Duration) {
	s.shutdownTimeout = d
}
