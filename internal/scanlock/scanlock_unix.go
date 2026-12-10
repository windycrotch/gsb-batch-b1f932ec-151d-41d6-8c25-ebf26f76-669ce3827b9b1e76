//go:build !windows

package scanlock

import (
	"os"
	"path/filepath"
	"syscall"
)

// processAlive reports whether a process with the given id still exists.
//
// Signal 0 performs no delivery; it only checks whether a signal could be
// sent. ESRCH means the process is gone, EPERM means it exists but belongs to
// another user (still alive), and a nil error means it is alive and reachable.
func processAlive(pid int) bool {
	err := syscall.Kill(pid, syscall.Signal(0))
	if err == nil {
		return true
	}
	return err != syscall.ESRCH
}

func processName() string {
	return filepath.Base(os.Args[0])
}
