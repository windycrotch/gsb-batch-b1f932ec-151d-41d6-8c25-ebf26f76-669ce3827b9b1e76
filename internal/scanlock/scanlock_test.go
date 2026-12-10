package scanlock

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAcquireAndRelease(t *testing.T) {
	dir := t.TempDir()
	lock := New(dir)

	if err := lock.Acquire(0); err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	if !lock.acquired {
		t.Fatal("lock should mark itself acquired")
	}
	if _, err := os.Stat(filepath.Join(dir, ".scan-lock", "holder.json")); err != nil {
		t.Fatalf("holder record not written: %v", err)
	}

	if err := lock.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".scan-lock")); !os.IsNotExist(err) {
		t.Fatalf("lock directory should be gone after Release, stat err=%v", err)
	}

	// A released lock is immediately re-acquirable.
	if err := lock.Acquire(0); err != nil {
		t.Fatalf("re-Acquire after Release: %v", err)
	}
}

func TestSecondAcquireIsRejected(t *testing.T) {
	dir := t.TempDir()
	holder := New(dir)
	if err := holder.Acquire(0); err != nil {
		t.Fatalf("holder Acquire: %v", err)
	}
	t.Cleanup(func() { _ = holder.Release() })

	other := New(dir)
	if err := other.Acquire(0); err != ErrLocked {
		t.Fatalf("contending Acquire = %v, want ErrLocked", err)
	}
	if other.acquired {
		t.Fatal("rejected lock must not mark itself acquired; its Release would remove the holder's lock")
	}
}

func TestAcquireWaitsForRelease(t *testing.T) {
	dir := t.TempDir()
	holder := New(dir)
	if err := holder.Acquire(0); err != nil {
		t.Fatalf("holder Acquire: %v", err)
	}

	// Before release the lock is genuinely held: a non-blocking attempt fails.
	other := New(dir)
	if err := other.Acquire(0); err != ErrLocked {
		t.Fatalf("pre-release Acquire = %v, want ErrLocked", err)
	}

	released := make(chan struct{})
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = holder.Release()
		close(released)
	}()

	// The waiting attempt returns success, but only once the holder released.
	// The generous budget is test tolerance for a saturated CI machine, not a
	// product timing requirement; the ordering relative to release is asserted
	// explicitly below.
	if err := other.Acquire(30 * time.Second); err != nil {
		t.Fatalf("Acquire while waiting: %v", err)
	}
	t.Cleanup(func() { _ = other.Release() })

	select {
	case <-released:
	default:
		t.Fatal("Acquire returned before the holder released the lock")
	}
}

func TestStaleLockFromDeadProcessIsReclaimed(t *testing.T) {
	dir := t.TempDir()

	// Fabricate a lock whose owner pid cannot exist on any platform.
	lockDir := filepath.Join(dir, ".scan-lock")
	if err := os.MkdirAll(lockDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dead := holder{PID: 2_000_000_000, Process: "gone", AcquiredAt: time.Now()}
	data, err := json.MarshalIndent(dead, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lockDir, "holder.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}

	lock := New(dir)
	if err := lock.Acquire(time.Second); err != nil {
		t.Fatalf("dead-owner lock should be reclaimed, got %v", err)
	}
	_ = lock.Release()
}

func TestUnreadableButFreshLockIsNotReclaimed(t *testing.T) {
	dir := t.TempDir()
	lockDir := filepath.Join(dir, ".scan-lock")
	if err := os.MkdirAll(lockDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// A lock directory with no holder record and a fresh modification time.
	lock := New(dir)
	if err := lock.Acquire(0); err != ErrLocked {
		if err == nil {
			_ = lock.Release()
		}
		t.Fatalf("fresh lock without holder record = %v, want ErrLocked", err)
	}
}

func TestLiveOwnerKeepsLock(t *testing.T) {
	dir := t.TempDir()
	holder := New(dir)
	if err := holder.Acquire(0); err != nil {
		t.Fatalf("holder Acquire: %v", err)
	}
	t.Cleanup(func() { _ = holder.Release() })

	// The current process is certainly alive: its lock can never be reclaimed.
	other := New(dir)
	if err := other.Acquire(300 * time.Millisecond); err != ErrLocked {
		t.Fatalf("live-owner lock = %v, want ErrLocked", err)
	}
}
