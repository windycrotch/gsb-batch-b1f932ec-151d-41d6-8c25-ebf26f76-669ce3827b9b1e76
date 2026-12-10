//go:build !windows
// +build !windows

package main

import (
	"os"
	"syscall"
)

// platformSignals returns the termination signals handled in addition to
// os.Interrupt (SIGINT).
func platformSignals() []os.Signal {
	return []os.Signal{syscall.SIGTERM}
}
