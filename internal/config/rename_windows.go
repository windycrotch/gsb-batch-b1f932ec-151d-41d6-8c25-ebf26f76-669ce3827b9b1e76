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
	"os"
	"time"
)

// renameReplace atomically replaces newpath with oldpath. On Windows a replace
// can transiently fail with ERROR_ACCESS_DENIED or a sharing violation when
// another replace is in flight, antivirus scans the new file, or a reader has
// the destination open. The CLI serializes its own writes with the config lock,
// but external scanners and readers are outside that lock, so every rename is
// retried with a bounded backoff. The source temporary file stays in place on a
// failed rename, so retrying the same rename is safe.
func renameReplace(oldpath, newpath string) error {
	const attempts = 20
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		lastErr = os.Rename(oldpath, newpath)
		if lastErr == nil {
			return nil
		}
		if attempt == attempts-1 {
			return lastErr
		}
		delay := time.Duration(10*(attempt+1)) * time.Millisecond
		if delay > 200*time.Millisecond {
			delay = 200 * time.Millisecond
		}
		time.Sleep(delay)
	}
	return lastErr
}
