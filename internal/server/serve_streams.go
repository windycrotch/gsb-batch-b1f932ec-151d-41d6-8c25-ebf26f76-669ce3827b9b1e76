package server

import (
	"context"
	"io"
	"log"
	"os"

	"github.com/claytono/go-unifi-mcp/internal/lifecycle"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// serveOnStreams mirrors ServeWithSignals but lets the caller supply the
// stdin/stdout streams. It exists so graceful-shutdown behavior can be driven
// deterministically over in-memory pipes in tests; production always uses
// os.Stdin/os.Stdout via Serve.
func serveOnStreams(
	s *mcpserver.MCPServer,
	lc *lifecycle.Lifecycle,
	sigChan <-chan os.Signal,
	logger *log.Logger,
	stdin io.Reader,
	stdout io.Writer,
) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	listenErr := make(chan error, 1)
	go func() {
		listenErr <- mcpserver.NewStdioServer(s).Listen(ctx, stdin, stdout)
	}()

	awaitDrain := func(force <-chan struct{}) error {
		drainCtx, drainCancel := context.WithTimeout(context.Background(), ShutdownTimeout)
		defer drainCancel()

		select {
		case <-lc.WaitChan():
			return nil
		case <-force:
			return ErrShutdownTimeout
		case <-drainCtx.Done():
			if logger != nil {
				logger.Printf("in-flight requests did not converge within %s; forcing exit", ShutdownTimeout)
			}
			return ErrShutdownTimeout
		}
	}

	select {
	case err := <-listenErr:
		lc.BeginShutdown()
		if drainErr := awaitDrain(nil); drainErr != nil {
			return drainErr
		}
		return err

	case sig := <-sigChan:
		if logger != nil {
			logger.Printf("received signal %v, beginning graceful shutdown", sig)
		}
		lc.BeginShutdown()
		cancel()

		force := make(chan struct{})
		go func() {
			if second, ok := <-sigChan; ok {
				if logger != nil {
					logger.Printf("received second signal %v, forcing exit", second)
				}
				close(force)
			}
		}()

		if drainErr := awaitDrain(force); drainErr != nil {
			return drainErr
		}

		drainCtx, drainCancel := context.WithTimeout(context.Background(), ShutdownTimeout)
		defer drainCancel()
		select {
		case <-listenErr:
			return nil
		case <-force:
			return ErrShutdownTimeout
		case <-drainCtx.Done():
			return ErrShutdownTimeout
		}
	}
}
