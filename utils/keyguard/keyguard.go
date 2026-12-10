// Package keyguard provides fine-grained, per-key mutual exclusion and a
// successful-completion registry.
//
// The guards are sharded with a fixed number of mutexes so that events for the
// same business key are serialized while unrelated keys keep running in
// parallel. A Guard is safe for concurrent use and is intended to be embedded
// (as a pointer/value) in handlers that coordinate join/idempotency decisions
// for a single order.
package keyguard

import (
	"hash/fnv"
	"sync"
)

// shardCount must be a power of two so the shard index can be derived with a
// bitmask.
const shardCount = 64

// Guard serializes critical sections by key and remembers keys whose
// protected operation has completed successfully.
type Guard struct {
	locks [shardCount]sync.Mutex

	doneMu sync.Mutex
	done   map[string]struct{}
}

// New returns an initialized Guard.
func New() *Guard {
	return &Guard{
		done: make(map[string]struct{}),
	}
}

func (g *Guard) shard(key string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))

	return h.Sum32() & (shardCount - 1)
}

// Lock acquires the shard mutex responsible for key. Every caller must pair
// Lock with an Unlock on the same key (typically via defer).
func (g *Guard) Lock(key string) {
	g.locks[g.shard(key)].Lock()
}

// Unlock releases the shard mutex responsible for key.
func (g *Guard) Unlock(key string) {
	g.locks[g.shard(key)].Unlock()
}

// MarkDone records that the protected operation for key completed
// successfully. It must be called while holding the key's lock (or from a
// single goroutine owning the critical section).
func (g *Guard) MarkDone(key string) {
	g.doneMu.Lock()
	if g.done == nil {
		g.done = make(map[string]struct{})
	}
	g.done[key] = struct{}{}
	g.doneMu.Unlock()
}

// IsDone reports whether key has been marked completed.
func (g *Guard) IsDone(key string) bool {
	g.doneMu.Lock()
	_, ok := g.done[key]
	g.doneMu.Unlock()

	return ok
}

// Reset removes the completion record for key. It is mainly useful for tests
// that reuse a Guard across scenarios.
func (g *Guard) Reset(key string) {
	g.doneMu.Lock()
	delete(g.done, key)
	g.doneMu.Unlock()
}
