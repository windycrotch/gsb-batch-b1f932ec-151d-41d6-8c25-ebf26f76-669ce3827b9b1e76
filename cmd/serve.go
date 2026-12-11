package cmd

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/sgaunet/jwt-cli/internal/verifyapi"
	"github.com/spf13/cobra"
)

// serveCmd represents the serve command.
var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Run an HTTP token verification service",
	Long: `Run a long-lived HTTP service that verifies JWT and PASETO tokens.

External systems submit a token together with the key material and the
verification options; the service replies with the token's claims or with a
stable, machine-readable rejection.

The service accepts POST /verify (and POST /validate, an alias) with a JSON body:

  {
    "token": "eyJhbGci...",
    "family": "jwt",                     // optional, inferred when omitted
    "algorithm": "hs256",                // JWT: hs256/384/512, rs256/384/512, es256/384/512
    "version": "v4",                     // PASETO: v2, v3, v4
    "purpose": "local",                  // PASETO: local, public
    "key": "<PEM, hex or base64>",       // key material
    "key_encoding": "pem",               // optional: pem (default), hex, base64
    "validate_claims": true,             // optional, default false
    "clock_tolerance_seconds": 30        // optional, default 0; negative refused
  }

A verified token yields HTTP 200 and {"success":true,"claims":{...}}. A rejected
token yields a 4xx status and {"success":false,"error":{"code":"...","message":"..."}},
where the code is one of:

  invalid_request        the request body is malformed
  unsupported_algorithm  the named algorithm, version or purpose is not supported
  token_malformed        the token is not structurally a token of the named family
  key_unusable           the key material could not be parsed
  signature_invalid      the signature or authentication tag did not verify
  claim_expired          the token's exp has been reached
  claim_not_yet_valid    the token's nbf has not been reached
  claim_unusable         a time claim is not a usable timestamp

The exp and nbf boundaries are identical for JWT and PASETO: exp is reached at
exp itself, nbf is valid from nbf itself, and a clock tolerance widens both ends.
A negative tolerance is refused. PASETO's iat is never checked; a JWT iat that
lies in the future is rejected.

The service stops accepting new requests on SIGINT or SIGTERM and waits for
in-flight requests to finish before exiting with status 0.`,
	Example: `  # Listen on port 8080, the default
  jwt-cli serve

  # Listen on a specific address
  jwt-cli serve --addr 127.0.0.1:9090

  # Verify a token against a local HMAC secret
  curl -s localhost:8080/verify -d '{
    "token": "'"$TOKEN"'",
    "algorithm": "hs256",
    "key": "'"$SECRET"'",
    "validate_claims": true
  }'`,
	Args: cobra.NoArgs,
	RunE: runServe,
}

// serveConfig holds the parsed serve flags.
type serveConfig struct {
	addr      string
	shutdown  time.Duration
	logFormat string
}

// serveFlags reads the serve command's flags.
func serveFlags(cmd *cobra.Command) (serveConfig, error) {
	addr, _ := cmd.Flags().GetString(flagAddr)
	shutdown, _ := cmd.Flags().GetDuration(flagShutdownTimeout)
	logFormat, _ := cmd.Flags().GetString(flagLogFormat)

	if shutdown < 0 {
		return serveConfig{}, userErrorf("--%s must not be negative: got %s", flagShutdownTimeout, shutdown)
	}
	if logFormat != "text" && logFormat != "json" {
		return serveConfig{}, userErrorf("--%s must be \"text\" or \"json\": got %q", flagLogFormat, logFormat)
	}
	return serveConfig{addr: addr, shutdown: shutdown, logFormat: logFormat}, nil
}

// runServe starts the HTTP service and blocks until a termination signal.
func runServe(cmd *cobra.Command, _ []string) error {
	cfg, err := serveFlags(cmd)
	if err != nil {
		return err
	}

	logger := newServeLogger(cfg.logFormat)

	// signal.NotifyContext cancels ctx on the first termination signal; a second
	// signal therefore falls back to the default handler and terminates the
	// process immediately, which is the right escape hatch for a wedged shutdown.
	ctx, stop := newServeContext(cmd.Context())
	defer stop()

	serverCfg := verifyapi.ServerConfig{
		Addr:   cfg.addr,
		Logger: logger,
	}
	if cfg.shutdown > 0 {
		serverCfg.ShutdownTimeout = cfg.shutdown
	}

	if err := verifyapi.Serve(ctx, serverCfg, func(addr net.Addr) {
		fmt.Fprintf(cmd.OutOrStdout(), "listening on http://%s\n", addr.String())
	}); err != nil {
		return fmt.Errorf("serve failed: %w", err)
	}
	// Returning nil after a clean shutdown is what makes `jwt-cli serve` exit 0,
	// which is the contract a supervisor relies on.
	return nil
}

// newServeContext returns a context cancelled on the first SIGINT, SIGTERM or (on
// Windows) Ctrl+Break.
//
// The Windows console has no SIGTERM: a termination request arrives as
// CTRL_C_EVENT and is delivered as os.Interrupt. A real SIGTERM sent to a Windows
// process - which is what `kill -TERM` from Git Bash or a service manager does -
// cannot be trapped by the Go runtime at all, and the process is terminated
// without running its shutdown path. Listening for every signal the runtime can
// deliver is therefore the most a process can do here; on Windows that is
// os.Interrupt, and on Unix it is SIGINT and SIGTERM.
func newServeContext(parent context.Context) (context.Context, context.CancelFunc) {
	signals := []os.Signal{os.Interrupt}
	// SIGTERM exists only on POSIX platforms. syscall.SIGTERM is defined on
	// Windows too, but delivering it is the runtime's choice, so it is included
	// for the platforms that do deliver it.
	signals = append(signals, syscall.SIGTERM)
	return signal.NotifyContext(parent, signals...)
}
