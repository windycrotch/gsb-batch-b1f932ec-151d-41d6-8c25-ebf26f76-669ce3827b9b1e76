// Package dedup provides short-lived idempotency windows for mutating
// requests. State lives in Redis so concurrent requests across goroutines and
// requests arriving after a process restart observe the same window.
package dedup

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

var (
	// ErrLockNotHeld is returned when unlocking a lock that expired or was
	// never acquired.
	ErrLockNotHeld = errors.New("dedup: lock not held")
	// ErrLockBusy is returned by TryAcquire when another caller owns the lock.
	ErrLockBusy = errors.New("dedup: lock busy")
)

// Locker serializes duplicate submissions inside the idempotency window and
// caches the first request's result so followers can return an identical
// response.
type Locker interface {
	// TryAcquire atomically takes the lock for key when it is free. It fails
	// with ErrLockBusy while another holder owns the key. Locks expire
	// automatically after ttl so a crashed holder cannot block followers.
	TryAcquire(ctx context.Context, key string, ttl time.Duration) (token string, err error)
	// Unlock releases a lock previously taken by TryAcquire. It returns
	// ErrLockNotHeld when the lock already expired or belongs to another token.
	Unlock(ctx context.Context, key, token string) error
	// SaveResult stores the serialized first response for followers.
	SaveResult(ctx context.Context, key string, payload []byte, ttl time.Duration) error
	// LoadResult returns the cached first response. A nil payload without an
	// error means no result has been published yet.
	LoadResult(ctx context.Context, key string) ([]byte, error)
}

// RedisLocker implements Locker on top of a go-redis client.
type RedisLocker struct {
	rdb redis.UniversalClient
}

// NewRedisLocker wraps a go-redis client.
func NewRedisLocker(rdb redis.UniversalClient) *RedisLocker {
	if rdb == nil {
		return nil
	}
	return &RedisLocker{rdb: rdb}
}

// Underlying exposes the wrapped client for callers that need it (tests).
func (l *RedisLocker) Underlying() redis.UniversalClient {
	if l == nil {
		return nil
	}
	return l.rdb
}

func lockKey(key string) string   { return "dedup:lock:" + key }
func resultKey(key string) string { return "dedup:result:" + key }

// TryAcquire implements Locker with SET key token NX EX ttl.
func (l *RedisLocker) TryAcquire(ctx context.Context, key string, ttl time.Duration) (string, error) {
	if l == nil || l.rdb == nil {
		return "", ErrLockNotHeld
	}
	token := key + ":" + time.Now().UTC().Format(time.RFC3339Nano)
	ok, err := l.rdb.SetNX(ctx, lockKey(key), token, ttl).Result()
	if err != nil {
		return "", err
	}
	if !ok {
		return "", ErrLockBusy
	}
	return token, nil
}

// Unlock releases the lock only when the stored token still matches, using a
// compare-and-delete Lua script so an expired lock is never removed on behalf
// of a different holder.
func (l *RedisLocker) Unlock(ctx context.Context, key, token string) error {
	if l == nil || l.rdb == nil {
		return ErrLockNotHeld
	}
	deleted, err := unlockScript.Run(ctx, l.rdb, []string{lockKey(key)}, token).Int64()
	if err != nil {
		return err
	}
	if deleted == 0 {
		return ErrLockNotHeld
	}
	return nil
}

// SaveResult stores the first response with a TTL covering the idempotency
// window plus a grace period.
func (l *RedisLocker) SaveResult(ctx context.Context, key string, payload []byte, ttl time.Duration) error {
	if l == nil || l.rdb == nil {
		return ErrLockNotHeld
	}
	return l.rdb.Set(ctx, resultKey(key), payload, ttl).Err()
}

// LoadResult returns the cached first response, or nil when none exists yet.
func (l *RedisLocker) LoadResult(ctx context.Context, key string) ([]byte, error) {
	if l == nil || l.rdb == nil {
		return nil, ErrLockNotHeld
	}
	payload, err := l.rdb.Get(ctx, resultKey(key)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return payload, nil
}

// unlockScript deletes the key only when its value equals the holder token.
var unlockScript = redis.NewScript(`
if redis.call("get", KEYS[1]) == ARGV[1] then
	return redis.call("del", KEYS[1])
end
return 0
`)
