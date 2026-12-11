//go:build !windows

package tests

import (
	"os/exec"
	"syscall"
)

// configureProcessGroup is a no-op on POSIX: the child inherits the parent's
// process group, and the signal is sent to its pid directly.
func configureProcessGroup(_ *exec.Cmd) {}

// sendTermination sends SIGTERM, the conventional request for a graceful stop.
func sendTermination(cmd *exec.Cmd) error {
	return cmd.Process.Signal(syscall.SIGTERM)
}
