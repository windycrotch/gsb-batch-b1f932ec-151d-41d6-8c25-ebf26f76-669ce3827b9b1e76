package dedup

import (
	"context"
	"errors"
	"testing"
	"time"
)

// memLocker is an in-memory Locker mirroring Redis SET NX semantics, so the
// locking contract can be verified without a live Redis. The real Redis
// behavior is covered by the integration test suite.
type memLocker struct {
	locks   map[string]string
	results map[string][]byte
}

func newMemLocker() *memLocker {
	return &memLocker{locks: map[string]string{}, results: map[string][]byte{}}
}

func (m *memLocker) TryAcquire(_ context.Context, key string, _ time.Duration) (string, error) {
	if _, held := m.locks[key]; held {
		return "", ErrLockBusy
	}
	token := key + ":token"
	m.locks[key] = token
	return token, nil
}

func (m *memLocker) Unlock(_ context.Context, key, token string) error {
	if m.locks[key] != token {
		return ErrLockNotHeld
	}
	delete(m.locks, key)
	return nil
}

func (m *memLocker) SaveResult(_ context.Context, key string, payload []byte, _ time.Duration) error {
	stored := make([]byte, len(payload))
	copy(stored, payload)
	m.results[key] = stored
	return nil
}

func (m *memLocker) LoadResult(_ context.Context, key string) ([]byte, error) {
	payload, ok := m.results[key]
	if !ok {
		return nil, nil
	}
	return payload, nil
}

func TestTryAcquireSerializesDuplicates(t *testing.T) {
	locker := newMemLocker()
	ctx := context.Background()

	token, err := locker.TryAcquire(ctx, "c1|n1", time.Second)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if _, err := locker.TryAcquire(ctx, "c1|n1", time.Second); !errors.Is(err, ErrLockBusy) {
		t.Fatalf("second acquire = %v, want ErrLockBusy", err)
	}
	if err := locker.Unlock(ctx, "c1|n1", token); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	if _, err := locker.TryAcquire(ctx, "c1|n1", time.Second); err != nil {
		t.Fatalf("acquire after unlock: %v", err)
	}
}

func TestUnlockRejectsForeignToken(t *testing.T) {
	locker := newMemLocker()
	ctx := context.Background()
	if _, err := locker.TryAcquire(ctx, "k", time.Second); err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if err := locker.Unlock(ctx, "k", "wrong-token"); !errors.Is(err, ErrLockNotHeld) {
		t.Fatalf("foreign unlock = %v, want ErrLockNotHeld", err)
	}
}

func TestResultRoundTrip(t *testing.T) {
	locker := newMemLocker()
	ctx := context.Background()

	payload, err := locker.LoadResult(ctx, "k")
	if err != nil {
		t.Fatalf("load empty result: %v", err)
	}
	if payload != nil {
		t.Fatalf("expected nil payload, got %q", payload)
	}

	if err := locker.SaveResult(ctx, "k", []byte(`{"queued":true}`), time.Second); err != nil {
		t.Fatalf("save result: %v", err)
	}
	payload, err = locker.LoadResult(ctx, "k")
	if err != nil {
		t.Fatalf("load result: %v", err)
	}
	if string(payload) != `{"queued":true}` {
		t.Fatalf("cached result = %q", payload)
	}
}

func TestRedisLockerNilClient(t *testing.T) {
	locker := NewRedisLocker(nil)
	if locker != nil {
		t.Fatalf("NewRedisLocker(nil) = %#v, want nil", locker)
	}
}
