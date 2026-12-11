package cmd

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// TestServeCommandRegistered checks that the serve command is reachable from the
// root command, so the documented entry point exists.
func TestServeCommandRegistered(t *testing.T) {
	cmd, _, err := rootCmd.Find([]string{"serve"})
	if err != nil {
		t.Fatalf("Expected to find the serve command, got: %v", err)
	}
	if cmd == nil || cmd.Name() != "serve" {
		t.Fatalf("Expected the serve command, got: %v", cmd)
	}
}

// TestServeCommandDeclaresItsFlags pins the flags serve reads, so a renamed flag
// cannot become a silently empty one.
func TestServeCommandDeclaresItsFlags(t *testing.T) {
	want := []string{flagAddr, flagShutdownTimeout, flagLogFormat}
	for _, name := range want {
		if serveCmd.LocalFlags().Lookup(name) == nil {
			t.Errorf("serve should declare --%s, but does not", name)
		}
	}
}

// TestServeRejectsNegativeShutdownTimeout checks that a negative drain timeout is
// refused instead of silently treated as zero.
func TestServeRejectsNegativeShutdownTimeout(t *testing.T) {
	_, err := serveFlagsAfterParse(t, serveCmd, "--shutdown-timeout", "-5s")
	if err == nil {
		t.Fatal("Expected a negative --shutdown-timeout to be refused, got nil")
	}
	if !strings.Contains(err.Error(), "must not be negative") {
		t.Errorf("Expected the error to explain the refusal, got: %v", err)
	}
}

// TestServeRejectsUnknownLogFormat checks the log-format guard.
func TestServeRejectsUnknownLogFormat(t *testing.T) {
	_, err := serveFlagsAfterParse(t, serveCmd, "--log-format", "xml")
	if err == nil {
		t.Fatal("Expected an unknown --log-format to be refused, got nil")
	}
	if !strings.Contains(err.Error(), "text") || !strings.Contains(err.Error(), "json") {
		t.Errorf("Expected the error to name the accepted formats, got: %v", err)
	}
}

// serveFlagsAfterParse parses args on a fresh copy of the serve command's flags
// and then reads them, so a prior test's values cannot leak in.
func serveFlagsAfterParse(t *testing.T, cmd *cobra.Command, args ...string) (serveConfig, error) {
	t.Helper()

	// Reset every flag to its default before parsing: serveCmd is a singleton.
	for _, name := range []string{flagAddr, flagShutdownTimeout, flagLogFormat} {
		flag := cmd.Flags().Lookup(name)
		if flag == nil {
			t.Fatalf("serve does not declare --%s", name)
		}
		if err := flag.Value.Set(flag.DefValue); err != nil {
			t.Fatalf("Failed to reset --%s: %v", name, err)
		}
		flag.Changed = false
	}

	if err := cmd.Flags().Parse(args); err != nil {
		t.Fatalf("Failed to parse %v: %v", args, err)
	}
	return serveFlags(cmd)
}
