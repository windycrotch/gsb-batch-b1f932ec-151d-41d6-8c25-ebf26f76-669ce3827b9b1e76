//go:build windows
// +build windows

package main

import (
	"os"
	"syscall"
)

// platformSignals returns the termination signals handled in addition to
// os.Interrupt (SIGINT). On Windows SIGTERM is accepted by signal.Notify so
// harnesses can request a graceful drain; the runtime maps it onto process
// termination.
func platformSignals() []os.Signal {
	return []os.Signal{syscall.SIGTERM}
}
