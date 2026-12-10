package listener

import (
	"context"
	"net"
	"sync"
	"time"

	"github.com/user/pggate/internal/logging"
	"github.com/user/pggate/internal/metrics"
	"github.com/user/pggate/internal/proxy"
	"github.com/user/pggate/internal/ratelimit"
)

type ListenerConfig struct {
	Address        string
	MaxConnections int
	ReadTimeout    time.Duration
	WriteTimeout   time.Duration
}

type Server struct {
	cfg         ListenerConfig
	listener    net.Listener
	listenMu    sync.RWMutex
	ready       chan struct{}
	proxy       *proxy.Proxy
	rateLimiter *ratelimit.IPRateLimiter

	sem  chan struct{}
	wg   sync.WaitGroup
	quit chan struct{}
}

func NewServer(cfg ListenerConfig, p *proxy.Proxy, rl *ratelimit.IPRateLimiter) *Server {
	if cfg.MaxConnections <= 0 {
		cfg.MaxConnections = 1000
	}
	return &Server{
		cfg:         cfg,
		proxy:       p,
		rateLimiter: rl,
		sem:         make(chan struct{}, cfg.MaxConnections),
		quit:        make(chan struct{}),
		ready:       make(chan struct{}),
	}
}

// Ready returns a channel that is closed once the listener has bound its
// socket (or Start has returned with a bind error, in which case the channel
// is also closed and Addr stays nil).
func (s *Server) Ready() <-chan struct{} { return s.ready }

func (s *Server) Start() error {
	ln, err := net.Listen("tcp", s.cfg.Address)
	if err != nil {
		close(s.ready)
		return err
	}

	s.listenMu.Lock()
	s.listener = ln
	s.listenMu.Unlock()
	close(s.ready)

	log := logging.L()
	log.Info("listener started", "address", ln.Addr().String())

	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-s.quit:
				return nil
			default:
				log.Error("accept error", "error", err)
				continue
			}
		}

		// Rate limiting
		if s.rateLimiter != nil {
			ip, _, _ := net.SplitHostPort(conn.RemoteAddr().String())
			if !s.rateLimiter.Allow(ip) {
				metrics.RateLimitRejections.Inc()
				log.Warn("rate limit exceeded", "ip", ip)
				conn.Close()
				continue
			}
		}

		// Connection limit
		select {
		case s.sem <- struct{}{}:
		default:
			log.Warn("max connections reached, rejecting", "remote", conn.RemoteAddr())
			metrics.IncErrors("max_connections")
			conn.Close()
			continue
		}

		s.wg.Add(1)
		go s.handleConnection(conn)
	}
}

// Addr returns the underlying listener address once Start has bound it.
func (s *Server) Addr() net.Addr {
	s.listenMu.RLock()
	defer s.listenMu.RUnlock()
	if s.listener == nil {
		return nil
	}
	return s.listener.Addr()
}

func (s *Server) Stop(timeout time.Duration) {
	log := logging.L()
	close(s.quit)

	s.listenMu.RLock()
	ln := s.listener
	s.listenMu.RUnlock()
	if ln != nil {
		_ = ln.Close()
	}

	// Wait for existing connections with timeout
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		log.Info("all connections drained")
	case <-time.After(timeout):
		log.Warn("shutdown timeout reached, forcing close", "timeout", timeout)
	}

	log.Info("listener stopped")
}

func (s *Server) handleConnection(conn net.Conn) {
	metrics.IncActiveConnections()
	defer s.wg.Done()
	defer func() {
		metrics.DecActiveConnections()
		<-s.sem
		_ = conn.Close()
	}()

	// Idle read/write deadlines are applied per protocol read/write inside the
	// proxy session (renewed for every message), so a long-lived connection is
	// not killed by a single absolute deadline set at accept time.

	log := logging.L()
	log.Debug("accepted connection", "remote", conn.RemoteAddr())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Cancel context when quit signal is received
	go func() {
		select {
		case <-s.quit:
			cancel()
		case <-ctx.Done():
		}
	}()

	s.proxy.HandleClient(ctx, conn)
}
