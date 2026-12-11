//go:build !unix && !windows

package jamming

import "os"

// timelineLock is a cross-process lock. Platforms without a supported advisory
// locking primitive fall back to the in-process mutex; single-process appends
// remain serialized.
type timelineLock struct {
	file *os.File
}

func acquireFileLock(path string) (*timelineLock, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, timelineFileMode)
	if err != nil {
		return nil, err
	}
	return &timelineLock{file: file}, nil
}

func (lock *timelineLock) release() {
	if lock == nil || lock.file == nil {
		return
	}
	_ = lock.file.Close()
	lock.file = nil
}

func isRetryableRenameError(err error) bool {
	return false
}
