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

//go:build !windows

package config

import (
	"errors"
	"os"
	"syscall"
	"time"
)

// renameReplace atomically replaces newpath with oldpath. rename(2) replacement
// is atomic; only transient kernel interruptions are retried.
func renameReplace(oldpath, newpath string) error {
	const attempts = 5
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		lastErr = os.Rename(oldpath, newpath)
		if lastErr == nil {
			return nil
		}
		if !errors.Is(lastErr, syscall.EINTR) || attempt == attempts-1 {
			return lastErr
		}
		time.Sleep(time.Duration(2*(attempt+1)) * time.Millisecond)
	}
	return lastErr
}
