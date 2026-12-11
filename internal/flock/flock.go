// Package flock provides a small cross-process advisory file lock that
// also serializes contenders inside a single process.
//
// Why both layers are needed: on Windows byte-range locks are owned by
// the process, so two handles in the *same* process do not block each
// other — an OS lock alone would let a bulk import and a single create
// interleave their rewrites of the posts file. On Unix flock(2) does
// block in-process, but keeping an explicit in-process mutex makes the
// behavior identical on every platform: one global, path-keyed mutex
// plus one OS-level lock (which handles the cross-process case and is
// auto-released by the kernel if the process dies).
package flock

import (
	"os"
	"sync"
)

// ErrLocked is returned by TryLock when the lock is already held.
var ErrLocked = errLocked

// registry maps a lock path to the mutex that serializes in-process
// contenders. registryMu guards the map itself (not the individual
// locks — once a mutex pointer is handed out it has a stable address).
var (
	registryMu sync.Mutex
	registry   = map[string]*sync.Mutex{}
)

func mutexFor(path string) *sync.Mutex {
	registryMu.Lock()
	defer registryMu.Unlock()
	m, ok := registry[path]
	if !ok {
		m = &sync.Mutex{}
		registry[path] = m
	}
	return m
}

// Locker is an acquired lock. Release must be called exactly once; the
// underlying file is closed along with it.
type Locker interface {
	Release() error
}

// Acquire blocks until the lock file can be exclusively locked. The
// file is created (empty) when missing. Contention is serialized both
// in-process (path-keyed mutex) and across processes (OS file lock).
func Acquire(path string) (Locker, error) {
	procMu := mutexFor(path)
	procMu.Lock()

	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		procMu.Unlock()
		return nil, err
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		procMu.Unlock()
		return nil, err
	}
	return &fileLocker{f: f, procMu: procMu}, nil
}

type fileLocker struct {
	f      *os.File
	procMu *sync.Mutex
}

func (l *fileLocker) Release() error {
	unlockErr := unlockFile(l.f)
	closeErr := l.f.Close()
	l.procMu.Unlock()
	if unlockErr != nil {
		return unlockErr
	}
	return closeErr
}
