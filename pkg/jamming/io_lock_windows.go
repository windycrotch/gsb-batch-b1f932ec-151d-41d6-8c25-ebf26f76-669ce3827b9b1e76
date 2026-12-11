//go:build windows

package jamming

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// timelineLock is a cross-process exclusive lock on a lock file.
type timelineLock struct {
	file       *os.File
	overlapped windows.Overlapped
}

// acquireFileLock blocks until an exclusive lock is held on path.
func acquireFileLock(path string) (*timelineLock, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, timelineFileMode)
	if err != nil {
		return nil, err
	}

	lock := &timelineLock{file: file}
	err = windows.LockFileEx(
		windows.Handle(file.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK,
		0,
		1,
		0,
		&lock.overlapped,
	)
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return lock, nil
}

func (lock *timelineLock) release() {
	if lock == nil || lock.file == nil {
		return
	}
	if err := windows.UnlockFileEx(windows.Handle(lock.file.Fd()), 0, 1, 0, &lock.overlapped); err != nil {
		// A failed unlock indicates the handle was already released; the
		// close below is still required.
		_ = err
	}
	_ = lock.file.Close()
	lock.file = nil
}

// isRetryableRenameError reports whether a rename failed because another
// process briefly held the destination open. Windows reports these as access
// or sharing violations and they resolve as soon as the reader closes.
func isRetryableRenameError(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}
