//go:build windows

package server

import "testing"

// sendSelfTermPlatform is not available on Windows: there is no kill(2) to
// deliver SIGTERM to the current process, and console CTRL events would also
// reach the surrounding test runner. The graceful drain path is covered
// cross-platform by TestOrderShutdown_* which calls Server.Shutdown directly
// (the exact method Run invokes from its SIGTERM/SIGINT handler).
func sendSelfTermPlatform(t *testing.T) {
	t.Helper()
	t.Skip("SIGTERM self-delivery is unsupported on Windows; covered by direct Shutdown tests")
}
