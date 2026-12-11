package cmd

import (
	"log/slog"
	"os"

	"github.com/spf13/cobra"
)

// Flags declared by the serve command.
const (
	flagAddr            = "addr"
	flagShutdownTimeout = "shutdown-timeout"
	flagLogFormat       = "log-format"
)

// serveFlagUsage holds the serve command's flag help text.
const (
	usageAddr            = "address to listen on (e.g. 127.0.0.1:8080, :8080)"
	usageShutdownTimeout = "how long to wait for in-flight requests during shutdown (e.g. 30s)"
	usageLogFormat       = "log output format: text or json"
)

// defaultServeAddr is the listen address used when --addr is not given. It binds
// every interface, matching how a containerised service is normally reached.
const defaultServeAddr = ":8080"

// registerServeFlags declares the flags the serve command reads.
func registerServeFlags(cmd *cobra.Command) {
	cmd.Flags().String(flagAddr, defaultServeAddr, usageAddr)
	cmd.Flags().Duration(flagShutdownTimeout, 0, usageShutdownTimeout)
	cmd.Flags().String(flagLogFormat, "text", usageLogFormat)
}

// newServeLogger builds the structured logger the service writes to stderr.
//
// Logs go to stderr so stdout stays available for the startup line a supervisor
// or test harness reads, and every record is structured rather than formatted,
// which keeps a token or key from being spliced into a message by accident.
func newServeLogger(format string) *slog.Logger {
	opts := &slog.HandlerOptions{Level: slog.LevelInfo}
	if format == "json" {
		return slog.New(slog.NewJSONHandler(os.Stderr, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stderr, opts))
}
