//go:build windows

package flock

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32             = windows.NewLazySystemDLL("kernel32.dll")
	procLockFileEx       = kernel32.NewProc("LockFileEx")
	procUnlockFileEx     = kernel32.NewProc("UnlockFileEx")
	lockfileExclusive    = uint32(0x00000002)
	lockfileFailImmed    = uint32(0x00000001)
)

func lockFile(f *os.File) error {
	var ol windows.Overlapped
	r1, _, err := procLockFileEx.Call(
		f.Fd(),
		uintptr(lockfileExclusive),
		0,
		1, 0,
		uintptr(unsafe.Pointer(&ol)),
	)
	if r1 == 0 {
		return err
	}
	return nil
}

func unlockFile(f *os.File) error {
	var ol windows.Overlapped
	r1, _, err := procUnlockFileEx.Call(
		f.Fd(),
		0,
		1, 0,
		uintptr(unsafe.Pointer(&ol)),
	)
	if r1 == 0 {
		return err
	}
	return nil
}
