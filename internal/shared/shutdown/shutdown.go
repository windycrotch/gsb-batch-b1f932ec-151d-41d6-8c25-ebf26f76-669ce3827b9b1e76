package shutdown

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

/* Hook releases a resource (DB pool, Redis client, ...) once the HTTP server has drained */
type Hook struct {
	Name  string
	Close func(ctx context.Context) error
}

// Serve starts srv and blocks until SIGINT/SIGTERM is received or the
// server fails.
//
// On exit it stops accepting new requests, waits up to timeout for
// in-flight requests to finish, then runs hooks in the order given so
// dependencies (e.g. the database) stay available while requests drain.
//
// Serve returns a joined error of everything that failed, or nil on a
// clean shutdown.
func Serve(log *slog.Logger, srv *http.Server, timeout time.Duration, hooks ...Hook) error {
	/* Bind before logging so "listening" is only reported once the port is actually ours */
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		log.Error("HTTP server failed", "error", err)

		hookCtx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()

		return errors.Join(fmt.Errorf("http server: %w", err), runHooks(log, hookCtx, hooks))
	}

	/* Cancelled on SIGINT (Ctrl+C) or SIGTERM (docker stop / k8s) */
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	serverErr := make(chan error, 1)

	go func() {
		log.Info("HTTP server listening", "addr", srv.Addr)

		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	var errs []error

	select {
	case <-ctx.Done():
		log.Info("Shutdown signal received")
	case err := <-serverErr:
		log.Error("HTTP server failed", "error", err)
		errs = append(errs, fmt.Errorf("http server: %w", err))
	}

	/* Restore default signal handling so a second Ctrl+C force-quits */
	stop()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Error("HTTP server shutdown failed", "error", err)
		errs = append(errs, fmt.Errorf("http server shutdown: %w", err))
	}

	errs = append(errs, runHooks(log, shutdownCtx, hooks))

	return errors.Join(errs...)
}

func runHooks(log *slog.Logger, ctx context.Context, hooks []Hook) error {
	var errs []error

	for _, hook := range hooks {
		if err := hook.Close(ctx); err != nil {
			log.Error("Shutdown hook failed", "hook", hook.Name, "error", err)
			errs = append(errs, fmt.Errorf("%s: %w", hook.Name, err))
			continue
		}

		log.Info("Shutdown hook completed", "hook", hook.Name)
	}

	return errors.Join(errs...)
}
