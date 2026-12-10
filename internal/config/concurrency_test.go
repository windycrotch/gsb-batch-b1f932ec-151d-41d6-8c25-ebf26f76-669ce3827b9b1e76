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
	"strings"
	"sync"
	"testing"
	"time"
)

// TestSaveConcurrentNeverCorrupts exercises the real write contract: writers
// perform the same locked reload-mutate-save transaction the CLI uses, while
// readers continuously load the file. A reader must never observe a truncated or
// unparseable document because Save publishes via a unique temp file and an
// atomic rename.
func TestSaveConcurrentNeverCorrupts(t *testing.T) {
	clearEnv(t)
	path := filepath.Join(t.TempDir(), "config.json")
	seed := &Config{Current: "default", Profiles: map[string]*Profile{
		"default": {Endpoint: "https://example.com", Organization: "org", AccessToken: "seed"},
	}, path: path}
	if err := seed.Save(); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	var readerWG sync.WaitGroup
	readErr := make(chan error, 16)
	for r := 0; r < 2; r++ {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				c, err := LoadFile(path)
				if err != nil {
					select {
					case readErr <- err:
					default:
					}
					return
				}
				if c.Profiles["default"] == nil {
					select {
					case readErr <- fmt.Errorf("default profile missing while reading"):
					default:
					}
					return
				}
				time.Sleep(2 * time.Millisecond)
			}
		}()
	}

	const writers = 8
	var writerWG sync.WaitGroup
	writeErr := make(chan error, writers*2)
	for w := 0; w < writers; w++ {
		writerWG.Add(1)
		go func(w int) {
			defer writerWG.Done()
			for iter := 0; iter < 2; iter++ {
				token := fmt.Sprintf("token-%d-%d", w, iter)
				err := WithLock(path, LockTimeout, func() error {
					c, err := LoadFile(path)
					if err != nil {
						return err
					}
					c.Profiles["default"].AccessToken = token
					return c.Save()
				})
				if err != nil {
					writeErr <- err
					return
				}
			}
		}(w)
	}
	writerWG.Wait()
	close(stop)
	readerWG.Wait()
	close(writeErr)
	close(readErr)

	for err := range writeErr {
		t.Fatalf("locked save: %v", err)
	}
	for err := range readErr {
		t.Fatalf("a concurrent reader observed an unreadable config: %v", err)
	}

	loaded, err := LoadFile(path)
	if err != nil {
		t.Fatalf("the config after the concurrent run is unreadable: %v", err)
	}
	if loaded.Profiles["default"] == nil {
		t.Fatal("the default profile disappeared")
	}

	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".config.json-") {
			t.Errorf("a temporary config file was left behind: %s", e.Name())
		}
	}
}

// TestLockedReadModifyWriteNoLostProfiles runs the same reload-mutate-save
// transaction the CLI uses, concurrently from many goroutines. Because every
// transaction holds the cross-process lock and re-reads the file, every added
// profile must survive.
func TestLockedReadModifyWriteNoLostProfiles(t *testing.T) {
	clearEnv(t)
	path := filepath.Join(t.TempDir(), "config.json")
	seed := &Config{Current: "default", Profiles: map[string]*Profile{
		"default": {Endpoint: "https://example.com", Organization: "org", AccessToken: "seed"},
	}, path: path}
	if err := seed.Save(); err != nil {
		t.Fatal(err)
	}

	const n = 12
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := fmt.Sprintf("profile-%02d", i)
			err := WithLock(path, LockTimeout, func() error {
				c, err := LoadFile(path)
				if err != nil {
					return err
				}
				c.Profiles[name] = &Profile{Endpoint: "https://example.com", Organization: "org", AccessToken: name}
				return c.Save()
			})
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("locked update: %v", err)
	}

	loaded, err := LoadFile(path)
	if err != nil {
		t.Fatalf("final config unreadable: %v", err)
	}
	if len(loaded.Profiles) != n+1 {
		t.Fatalf("expected %d profiles, got %d: %s", n+1, len(loaded.Profiles), loaded.Names())
	}
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("profile-%02d", i)
		if loaded.Profiles[name] == nil {
			t.Errorf("profile %q was lost", name)
		}
	}
}

// TestLockIsExclusive verifies a second lock attempt fails while the first is
// held (using a short timeout so the test stays fast).
func TestLockIsExclusive(t *testing.T) {
	clearEnv(t)
	path := filepath.Join(t.TempDir(), "config.json")
	held, err := AcquireLock(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Release() }()

	if _, err := AcquireLock(path, 150*time.Millisecond); err == nil {
		t.Fatal("the lock must not be acquirable while it is held")
	}

	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	again, err := AcquireLock(path, time.Second)
	if err != nil {
		t.Fatalf("the lock must be reacquirable after release: %v", err)
	}
	_ = again.Release()
}
