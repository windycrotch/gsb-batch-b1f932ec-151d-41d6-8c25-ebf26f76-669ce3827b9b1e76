//go:build unix

package jamming

import (
	"errors"
	"os"
	"syscall"
)

// timelineLock is a cross-process advisory exclusive lock on a lock file.
type timelineLock struct {
	file *os.File
}

// acquireFileLock blocks until an exclusive advisory lock is held on path.
func acquireFileLock(path string) (*timelineLock, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, timelineFileMode)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX)
		if err == nil {
			return &timelineLock{file: file}, nil
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		_ = file.Close()
		return nil, err
	}
}

func (lock *timelineLock) release() {
	if lock == nil || lock.file == nil {
		return
	}
	_ = syscall.Flock(int(lock.file.Fd()), syscall.LOCK_UN)
	_ = lock.file.Close()
	lock.file = nil
}

// isRetryableRenameError reports whether a rename failure is transient. On
// POSIX systems rename over an existing file is atomic and never transient.
func isRetryableRenameError(err error) bool {
	return false
}
