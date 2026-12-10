//go:build !windows

package server

import (
	"syscall"
	"testing"
)

// sendSelfTermPlatform delivers SIGTERM to the test process so the Run signal
// handler exercises the real termination path.
func sendSelfTermPlatform(t *testing.T) {
	t.Helper()
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
}
