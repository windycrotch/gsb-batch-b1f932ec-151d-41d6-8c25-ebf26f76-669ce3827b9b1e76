package reconnect

import (
	"sync"
	"sync/atomic"
)

// Gate is a non-queueing single-flight latch: TryEnter succeeds for exactly
// one caller at a time; every concurrent caller gets false immediately. There
// is no wait queue, so contending reconnect triggers never pile up.
type Gate struct {
	mu     sync.Mutex
	active bool
	// generations counts successful acquisitions (monotonic, for diagnostics).
	acquisitions atomic.Uint64
	rejections   atomic.Uint64
}

// TryEnter attempts to acquire the gate. It returns true when the caller owns
// the single active attempt and must call Leave when done.
func (g *Gate) TryEnter() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active {
		g.rejections.Add(1)
		return false
	}
	g.active = true
	g.acquisitions.Add(1)
	return true
}

// Leave releases the gate. It must be called exactly once after a successful
// TryEnter, typically via defer.
func (g *Gate) Leave() {
	g.mu.Lock()
	g.active = false
	g.mu.Unlock()
}

// Active reports whether an attempt currently owns the gate.
func (g *Gate) Active() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active
}

// Stats returns cumulative acquisition/rejection counts.
func (g *Gate) Stats() (acquisitions, rejections uint64) {
	return g.acquisitions.Load(), g.rejections.Load()
}
