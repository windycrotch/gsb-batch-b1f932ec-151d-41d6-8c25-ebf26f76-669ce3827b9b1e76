//go:build windows

package scanlock

import (
	"os"
	"path/filepath"
	"syscall"
)

// processQueryLimitedInformation asks only whether a process exists and can be
// queried; it does not require elevated rights.
const processQueryLimitedInformation = 0x1000

// processAlive reports whether a process with the given id still exists.
//
// OpenProcess fails with ERROR_INVALID_PARAMETER when no such process exists
// and with ERROR_ACCESS_DENIED when it exists but cannot be opened, so the
// denial case must be read as alive. A successful open is closed immediately:
// the handle proves existence and nothing more is needed from it.
func processAlive(pid int) bool {
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		if errno, ok := err.(syscall.Errno); ok && errno == syscall.ERROR_ACCESS_DENIED {
			return true
		}
		return false
	}
	_ = syscall.CloseHandle(h)
	return true
}

func processName() string {
	return filepath.Base(os.Args[0])
}
