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

//go:build windows

package config

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// readConfigBytes reads the config, retrying transient Windows sharing/access
// errors. While another process atomically replaces the file, or antivirus scans
// the newly renamed document, an open can briefly fail with
// ERROR_SHARING_VIOLATION / ERROR_LOCK_VIOLATION / ERROR_ACCESS_DENIED even
// though the file is intact. A parse error is never retried: atomic writes make
// a truncated document impossible, so a JSON failure must stay visible.
func readConfigBytes(path string) ([]byte, error) {
	const attempts = 12
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		data, err := os.ReadFile(path)
		if err == nil {
			return data, nil
		}
		lastErr = err
		if errors.Is(err, os.ErrNotExist) || !isTransientReadError(err) || attempt == attempts-1 {
			return nil, err
		}
		delay := time.Duration(5*(attempt+1)) * time.Millisecond
		if delay > 100*time.Millisecond {
			delay = 100 * time.Millisecond
		}
		time.Sleep(delay)
	}
	return nil, lastErr
}

func isTransientReadError(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION) ||
		errors.Is(err, windows.ERROR_ACCESS_DENIED)
}
