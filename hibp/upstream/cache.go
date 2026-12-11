package upstream

import (
	"container/list"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultCacheCapacity is the default maximum number of distinct query keys
// retained by a Client. The bound prevents unbounded memory growth during
// long-running plugin sessions.
const DefaultCacheCapacity = 1024

// lruEntry is the value stored in the LRU list.
type lruEntry struct {
	key       string
	value     any
	expiresAt time.Time // zero means no expiry
}

// LRUCache is a fixed-capacity, thread-safe least-recently-used cache.
//
// The front of the list is the most recently used entry; the back is the
// eviction candidate. Every Get/Set on an existing key moves it to the front,
// so when capacity is exceeded the least recently used key is evicted.
type LRUCache struct {
	mu        sync.Mutex
	capacity  int
	ttl       time.Duration
	items     *list.List // *lruEntry, front = MRU
	index     map[string]*list.Element
	evictions atomic.Int64
}

// NewLRUCache creates an LRU cache with the given capacity. A capacity <= 0
// falls back to DefaultCacheCapacity. A non-zero ttl gives entries a maximum
// lifetime (expired entries are treated as misses and removed on access).
func NewLRUCache(capacity int, ttl time.Duration) *LRUCache {
	if capacity <= 0 {
		capacity = DefaultCacheCapacity
	}
	return &LRUCache{
		capacity: capacity,
		ttl:      ttl,
		items:    list.New(),
		index:    make(map[string]*list.Element, capacity),
	}
}

// Get returns the cached value for key and whether it was present and live.
func (c *LRUCache) Get(key string) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	el, ok := c.index[key]
	if !ok {
		return nil, false
	}
	entry := el.Value.(*lruEntry)
	if !entry.expiresAt.IsZero() && time.Now().After(entry.expiresAt) {
		c.removeElementLocked(el)
		return nil, false
	}
	c.items.MoveToFront(el)
	return entry.value, true
}

// Set stores (or refreshes) key with value. If the cache is at capacity the
// least recently used entry is evicted.
func (c *LRUCache) Set(key string, value any) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if el, ok := c.index[key]; ok {
		entry := el.Value.(*lruEntry)
		entry.value = value
		if c.ttl > 0 {
			entry.expiresAt = time.Now().Add(c.ttl)
		}
		c.items.MoveToFront(el)
		return
	}

	entry := &lruEntry{key: key, value: value}
	if c.ttl > 0 {
		entry.expiresAt = time.Now().Add(c.ttl)
	}
	el := c.items.PushFront(entry)
	c.index[key] = el

	for c.items.Len() > c.capacity {
		oldest := c.items.Back()
		if oldest == nil {
			break
		}
		c.removeElementLocked(oldest)
		c.evictions.Add(1)
	}
}

// Delete removes a key if present.
func (c *LRUCache) Delete(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.index[key]; ok {
		c.removeElementLocked(el)
	}
}

// Clear removes all entries.
func (c *LRUCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items.Init()
	c.index = make(map[string]*list.Element, c.capacity)
}

// Len returns the number of currently stored entries.
func (c *LRUCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.items.Len()
}

// Capacity returns the configured maximum number of entries.
func (c *LRUCache) Capacity() int { return c.capacity }

// Evictions returns the total number of entries evicted due to capacity.
func (c *LRUCache) Evictions() int64 { return c.evictions.Load() }

// Keys returns a snapshot of the cached keys, most-recently-used first.
// It is intended for diagnostics and tests.
func (c *LRUCache) Keys() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	keys := make([]string, 0, c.items.Len())
	for el := c.items.Front(); el != nil; el = el.Next() {
		keys = append(keys, el.Value.(*lruEntry).key)
	}
	return keys
}

func (c *LRUCache) removeElementLocked(el *list.Element) {
	entry := el.Value.(*lruEntry)
	delete(c.index, entry.key)
	c.items.Remove(el)
}
