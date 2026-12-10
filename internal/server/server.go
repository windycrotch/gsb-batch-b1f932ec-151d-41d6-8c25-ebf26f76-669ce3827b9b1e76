package server

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/claytono/go-unifi-mcp/internal/config"
	"github.com/claytono/go-unifi-mcp/internal/lifecycle"
	"github.com/claytono/go-unifi-mcp/internal/meta"
	"github.com/claytono/go-unifi-mcp/internal/resolve"
	"github.com/claytono/go-unifi-mcp/internal/tools/generated"
	"github.com/claytono/go-unifi-mcp/internal/tools/registry"
	"github.com/filipowm/go-unifi/unifi"
	"github.com/mark3labs/mcp-go/server"
)

// Version is set at build time.
var Version = "dev"

var newUnifiClient = unifi.NewClient

const ServerName = "go-unifi-mcp"

// ShutdownTimeout bounds how long in-flight batch/execute calls get to
// converge after a termination signal before the process forces an exit.
const ShutdownTimeout = 5 * time.Second

// ErrShutdownTimeout is returned when in-flight work does not drain within
// ShutdownTimeout. The caller still exits successfully: the work has been
// canceled via its context and the process must not hang on a misbehaving
// underlying call.
var ErrShutdownTimeout = errors.New("shutdown timed out waiting for in-flight requests; forcing exit")

// Mode determines how tools are registered with the MCP server.
type Mode string

const (
	// ModeLazy registers only 3 meta-tools (~200 tokens context).
	ModeLazy Mode = "lazy"
	// ModeEager registers all 252 direct tools (~55K tokens context).
	ModeEager Mode = "eager"
)

// Options configures server creation.
type Options struct {
	Client    unifi.Client
	Mode      Mode   // defaults to ModeLazy if empty
	LogLevel  string // log level string for resolve debug logging
	Lifecycle *lifecycle.Lifecycle
}

// New creates a new MCP server with UniFi tools registered.
// In lazy mode (default), only 3 meta-tools are registered for reduced context.
// In eager mode, all 252 direct tools are registered.
func New(opts Options) (*server.MCPServer, *lifecycle.Lifecycle, error) {
	if opts.Client == nil {
		return nil, nil, fmt.Errorf("client is required")
	}

	lc := opts.Lifecycle
	if lc == nil {
		lc = lifecycle.New()
	}

	// Determine mode from options, environment, or default
	mode := opts.Mode
	if mode == "" {
		mode = Mode(os.Getenv("UNIFI_TOOL_MODE"))
	}
	if mode == "" {
		mode = ModeLazy
	}

	// Build resolver for ID reference resolution
	resourceIndex := resolve.BuildResourceIndex(generated.AllToolMetadata)
	logger := resolve.NewLogger(opts.LogLevel)
	resolver := resolve.New(opts.Client, resourceIndex, logger)

	s := server.NewMCPServer(
		ServerName,
		Version,
		server.WithToolCapabilities(true),
		// Convert any panic inside a tool handler (e.g. a go-unifi client
		// method panicking on a malformed request) into a clean tool-call
		// error instead of taking down the whole stdio connection. Applies
		// to every registered tool in both lazy and eager mode, since all
		// tool calls route through the same MCPServer.handleToolCall.
		server.WithRecovery(),
	)

	if mode == ModeEager {
		// Register all direct tools from metadata
		if err := registry.RegisterAllTools(s, opts.Client, resolver); err != nil {
			return nil, nil, fmt.Errorf("failed to register tools: %w", err)
		}
	} else {
		// Register 3 meta-tools for lazy mode
		meta.RegisterMetaTools(s, opts.Client, resolver, lc)
	}

	return s, lc, nil
}

// ParseLogLevel maps a config log level string to a unifi.LoggingLevel.
func ParseLogLevel(level string) unifi.LoggingLevel {
	switch level {
	case "disabled":
		return unifi.DisabledLevel
	case "trace":
		return unifi.TraceLevel
	case "debug":
		return unifi.DebugLevel
	case "info":
		return unifi.InfoLevel
	case "warn":
		return unifi.WarnLevel
	case "error":
		return unifi.ErrorLevel
	default:
		return unifi.ErrorLevel
	}
}

// NewClient creates a UniFi client from configuration.
func NewClient(cfg *config.Config) (unifi.Client, error) {
	clientCfg := &unifi.ClientConfig{
		URL:       cfg.Host,
		VerifySSL: cfg.VerifySSL,
		Logger:    unifi.NewDefaultLogger(ParseLogLevel(cfg.LogLevel)),
	}

	if cfg.UseAPIKey() {
		clientCfg.APIKey = cfg.APIKey
	} else {
		clientCfg.User = cfg.Username
		clientCfg.Password = cfg.Password
	}

	return newUnifiClient(clientCfg)
}

// stdin/stdout are package-level indirections so tests can run the full
// Serve/ServeWithSignals entry points over in-memory streams instead of the
// process's real standard streams. Production never overrides them.
var (
	processStdin  io.Reader = os.Stdin
	processStdout io.Writer = os.Stdout
)

// Serve starts the MCP server on stdio with the default OS signal handling.
func Serve(s *server.MCPServer, lc *lifecycle.Lifecycle) error {
	sigChan := make(chan os.Signal, 2)
	signal.Notify(sigChan, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigChan)
	return ServeWithSignals(s, lc, sigChan, log.Default())
}

// ServeWithSignals runs the stdio server and coordinates graceful shutdown.
// It is split out from Serve so tests can drive shutdown deterministically
// through a signal channel instead of raising real OS signals.
//
// On the first termination signal it:
//  1. flips the lifecycle so new batch/execute requests are rejected and
//     not-yet-started sub-calls return not-executed errors;
//  2. cancels the stdio context, which cancels every in-flight request
//     context (client-disconnect semantics) and stops reading new input;
//  3. waits up to ShutdownTimeout for in-flight work to converge naturally or
//     via its own per-item timeouts.
//
// A second signal forces an immediate return. A drain that exceeds
// ShutdownTimeout returns ErrShutdownTimeout; in both forced cases the caller
// is expected to exit with code 0, since all work has been asked to stop and
// no further useful progress is possible.
func ServeWithSignals(s *server.MCPServer, lc *lifecycle.Lifecycle, sigChan <-chan os.Signal, logger *log.Logger) error {
	return serveOnStreams(s, lc, sigChan, logger, processStdin, processStdout)
}
