package flock

import (
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestLock_SerializesGoroutines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.lock")

	const n = 8
	var wg sync.WaitGroup
	inside := make(chan struct{}, n)
	concurrent := 0
	maxConcurrent := 0
	var mu sync.Mutex

	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l, err := Acquire(path)
			if err != nil {
				t.Errorf("Acquire: %v", err)
				return
			}
			mu.Lock()
			concurrent++
			if concurrent > maxConcurrent {
				maxConcurrent = concurrent
			}
			mu.Unlock()
			inside <- struct{}{}
			time.Sleep(20 * time.Millisecond)
			mu.Lock()
			concurrent--
			mu.Unlock()
			if err := l.Release(); err != nil {
				t.Errorf("Release: %v", err)
			}
		}()
	}
	wg.Wait()
	close(inside)
	if len(inside) != n {
		t.Fatalf("only %d of %d contenders entered the lock", len(inside), n)
	}
	if maxConcurrent != 1 {
		t.Fatalf("max concurrent lock holders = %d, want 1", maxConcurrent)
	}
}

func TestLock_ReacquireAfterRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.lock")
	l, err := Acquire(path)
	if err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	if err := l.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	l2, err := Acquire(path)
	if err != nil {
		t.Fatalf("re-acquire after release: %v", err)
	}
	if err := l2.Release(); err != nil {
		t.Fatalf("second Release: %v", err)
	}
}
