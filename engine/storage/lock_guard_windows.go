//go:build windows

package storage

import (
	"fmt"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

const lockFileExclusiveLock = 0x00000002

func lockGuardFile(file *os.File) (func() error, error) {
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	lockFileEx := kernel32.NewProc("LockFileEx")
	unlockFileEx := kernel32.NewProc("UnlockFileEx")
	overlapped := new(syscall.Overlapped)
	result, _, callErr := lockFileEx.Call(
		file.Fd(),
		lockFileExclusiveLock,
		0,
		1,
		0,
		uintptr(unsafe.Pointer(overlapped)),
	)
	runtime.KeepAlive(overlapped)
	if result == 0 {
		return nil, fmt.Errorf("LockFileEx: %w", callErr)
	}
	return func() error {
		result, _, callErr := unlockFileEx.Call(
			file.Fd(),
			0,
			1,
			0,
			uintptr(unsafe.Pointer(overlapped)),
		)
		runtime.KeepAlive(overlapped)
		if result == 0 {
			return fmt.Errorf("UnlockFileEx: %w", callErr)
		}
		return nil
	}, nil
}
