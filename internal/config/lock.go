// Copyright 2026 The Casdoor Authors. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package config

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// LockTimeout is how long a process waits for another process that is updating
// the same config. OS locks are released automatically when the holding process
// exits, even when it is killed, so a crashed holder never leaves a lock behind;
// the timeout only guards against a live but stuck holder.
const LockTimeout = 120 * time.Second

// lockRetryStart and lockRetryMax bound the polling interval while waiting for
// the lock.
const (
	lockRetryStart = 10 * time.Millisecond
	lockRetryMax   = 100 * time.Millisecond
)

// FileLock is an exclusive cross-process advisory lock backed by a byte-range
// lock (flock on Unix, LockFileEx on Windows) on the file "<config>.lock".
type FileLock struct {
	file *os.File
}

// AcquireLock acquires the exclusive lock for configPath. The lock file is
// created next to the config if it does not exist. It retries until timeout.
func AcquireLock(configPath string, timeout time.Duration) (*FileLock, error) {
	lockPath := configPath + ".lock"
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, fmt.Errorf("create the config directory for the lock: %w", err)
	}
	f, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open the config lock %s: %w", lockPath, err)
	}

	// A non-empty file makes the locked byte range well defined on every platform.
	if info, statErr := f.Stat(); statErr == nil && info.Size() == 0 {
		_, _ = f.Write([]byte("casdoor-cli config lock\n"))
	}

	deadline := time.Now().Add(timeout)
	interval := lockRetryStart
	for {
		acquired, err := tryLock(f)
		if err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("acquire the config lock %s: %w", lockPath, err)
		}
		if acquired {
			return &FileLock{file: f}, nil
		}
		if !time.Now().Before(deadline) {
			_ = f.Close()
			return nil, fmt.Errorf("timed out after %s waiting for the config lock %s; another casdoor process may be stuck", timeout, lockPath)
		}
		time.Sleep(interval)
		if interval < lockRetryMax {
			interval += 5 * time.Millisecond
			if interval > lockRetryMax {
				interval = lockRetryMax
			}
		}
	}
}

// Release unlocks and closes the lock file.
func (l *FileLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	err := unlockFile(l.file)
	_ = l.file.Close()
	l.file = nil
	return err
}

// WithLock runs fn while holding the exclusive lock for configPath. The lock is
// released when fn returns, including when fn returns an error or panics.
func WithLock(configPath string, timeout time.Duration, fn func() error) (err error) {
	lock, err := AcquireLock(configPath, timeout)
	if err != nil {
		return err
	}
	defer func() {
		_ = lock.Release()
	}()
	return fn()
}

// syncDirectory fsyncs the directory containing a renamed file so the rename is
// durable. It is a no-op on platforms where directory sync is not supported.
func syncDirectory(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}
