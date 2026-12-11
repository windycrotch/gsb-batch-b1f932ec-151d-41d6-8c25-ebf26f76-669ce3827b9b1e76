package verifyapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// DefaultShutdownTimeout bounds how long a graceful shutdown waits for in-flight
// requests before forcing the listener closed. It is generous enough for a
// verification - milliseconds of CPU - to finish, and short enough that a stuck
// connection cannot hold the process open indefinitely.
const DefaultShutdownTimeout = 30 * time.Second

// ServerConfig configures the HTTP service.
type ServerConfig struct {
	// Addr is the listen address, e.g. "127.0.0.1:8080" or ":8080".
	Addr string
	// ShutdownTimeout bounds how long a graceful shutdown waits for in-flight
	// requests before forcing the connection closed. Zero means
	// DefaultShutdownTimeout.
	ShutdownTimeout time.Duration
	// ReadHeaderTimeout bounds how long a client may take to send its headers.
	// It is the first line of defence against slowloris-style connections that
	// would otherwise occupy a file descriptor indefinitely.
	ReadHeaderTimeout time.Duration
	// ReadTimeout bounds how long the whole request may take to arrive.
	ReadTimeout time.Duration
	// WriteTimeout bounds how long the response may take to be written.
	WriteTimeout time.Duration
	// IdleTimeout bounds how long an idle keep-alive connection is held open.
	IdleTimeout time.Duration
	// MaxHeaderBytes bounds the request header size.
	MaxHeaderBytes int
	// Logger receives lifecycle messages. A nil logger discards them.
	Logger *slog.Logger
}

// withDefaults fills in the timeouts a caller left at zero.
func (c ServerConfig) withDefaults() ServerConfig {
	if c.ReadHeaderTimeout == 0 {
		c.ReadHeaderTimeout = 10 * time.Second
	}
	if c.ReadTimeout == 0 {
		c.ReadTimeout = 30 * time.Second
	}
	if c.WriteTimeout == 0 {
		c.WriteTimeout = 30 * time.Second
	}
	if c.IdleTimeout == 0 {
		c.IdleTimeout = 120 * time.Second
	}
	if c.MaxHeaderBytes == 0 {
		c.MaxHeaderBytes = 16 << 10
	}
	if c.ShutdownTimeout == 0 {
		c.ShutdownTimeout = DefaultShutdownTimeout
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.DiscardHandler)
	}
	return c
}

// Serve runs the verification service until ctx is cancelled.
//
// It starts listening immediately, serves until ctx is cancelled, then stops
// accepting new connections and waits for in-flight requests to finish, bounded
// by ShutdownTimeout. A clean shutdown returns nil, so the caller can exit 0; a
// failure to start or a forced shutdown returns a non-nil error.
//
// The listener is created before serving so a bind failure is reported to the
// caller rather than racing a goroutine, and Serve can be used in a test with an
// ephemeral address.
func Serve(ctx context.Context, cfg ServerConfig, ready func(addr net.Addr)) error {
	cfg = cfg.withDefaults()

	listener, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return fmt.Errorf("failed to listen on %q: %w", cfg.Addr, err)
	}

	return ServeListener(ctx, cfg, listener, ready)
}

// ServeListener is Serve over an already-bound listener, so a caller can learn
// the chosen address synchronously before the first request arrives.
func ServeListener(ctx context.Context, cfg ServerConfig, listener net.Listener, ready func(addr net.Addr)) error {
	cfg = cfg.withDefaults()

	mux := http.NewServeMux()
	NewHandler().Register(mux)

	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
		MaxHeaderBytes:    cfg.MaxHeaderBytes,
	}

	if ready != nil {
		ready(listener.Addr())
	}
	cfg.Logger.Info("verification service listening", "addr", listener.Addr().String())

	serveErr := make(chan error, 1)
	go func() {
		// ErrServerClosed is the normal outcome of Shutdown, not a failure.
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
			return
		}
		serveErr <- nil
	}()

	select {
	case err := <-serveErr:
		// The server stopped on its own: a bind-time or accept-time failure.
		return err
	case <-ctx.Done():
		cfg.Logger.Info("shutdown requested; draining in-flight requests")
	}

	// Stop accepting new requests, then wait for those already being served.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()

	if err := server.Shutdown(shutdownCtx); err != nil {
		// A shutdown that overran the deadline leaves requests in flight; close
		// the listener forcibly so the process can still exit.
		_ = server.Close()
		return fmt.Errorf("graceful shutdown did not finish within %s: %w", cfg.ShutdownTimeout, err)
	}

	// Serve has returned by now; collect its result so a genuine error is not
	// swallowed.
	if err := <-serveErr; err != nil {
		return err
	}

	cfg.Logger.Info("verification service stopped cleanly")
	return nil
}
