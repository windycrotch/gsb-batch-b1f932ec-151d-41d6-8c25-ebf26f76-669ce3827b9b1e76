package httpsign

import (
	"encoding/hex"
	"fmt"
	"hash/fnv"
	"net/http"
	"sync"
	"time"
)

// replayShardCount is the number of independent shards in a ReplayCache.
// Sharding keeps the check-and-record critical section short so that the
// verification path stays fast under high concurrency.
const replayShardCount = 64

// DefaultReplayTTL is the default retention for recorded signatures when a
// non-positive TTL is passed to NewReplayCache. It should be at least as long
// as the verifier's acceptance window (VerifyConfig.SetNotOlderThan).
const DefaultReplayTTL = time.Minute

// DefaultReplayMaxEntries bounds the number of recorded signatures when a
// non-positive limit is passed to NewReplayCache. Entries are small
// (a short key plus a timestamp), so 100k entries cost well under 64 MiB.
const DefaultReplayMaxEntries = 100000

// replayMinRetention is the minimum time a signature is remembered, even if
// its validity window is already (almost) over. It ensures that a retry that
// arrives immediately after the original is still recognized as a replay.
const replayMinRetention = 5 * time.Second

type replayShard struct {
	mu      sync.Mutex
	entries map[string]time.Time // dedup key -> retention deadline
}

// ReplayCache is a concurrency-safe, bounded store of recently processed
// signatures, used to prevent replay attacks: a given signature (identified
// by its key ID, nonce and created parameters, or by its raw value when no
// nonce is present) may be successfully processed at most once within its
// validity window.
//
// The cache only ever rejects; it must be consulted *after* the signature has
// been fully verified, so a forged or tampered signature can neither be
// admitted by the cache nor poison a legitimate client's nonce.
//
// Use Close to stop the background cleanup goroutine during shutdown. After
// Close, CheckAndRecord fails closed (reports every key as a replay).
type ReplayCache struct {
	shards   [replayShardCount]replayShard
	ttl      time.Duration
	maxShard int // per-shard entry limit
	now      func() time.Time

	stopCh    chan struct{}
	closeOnce sync.Once
	janitorWg sync.WaitGroup // 1 while janitor is running; Wait returns after it exits
	isClosed  chan struct{}  // closed exactly once by Close
}

// NewReplayCache creates a replay cache. ttl is the maximum time a signature
// is remembered (pass 0 for DefaultReplayTTL); entries recorded with a shorter
// validity deadline are dropped earlier. maxEntries bounds the total number of
// entries across all shards (pass 0 for DefaultReplayMaxEntries); when a shard
// is full, expired entries are evicted first, then the entries closest to
// expiry.
func NewReplayCache(ttl time.Duration, maxEntries int) *ReplayCache {
	if ttl <= 0 {
		ttl = DefaultReplayTTL
	}
	if maxEntries <= 0 {
		maxEntries = DefaultReplayMaxEntries
	}
	maxShard := maxEntries / replayShardCount
	if maxShard < 1 {
		maxShard = 1
	}
	c := &ReplayCache{
		ttl:      ttl,
		maxShard: maxShard,
		now:      time.Now,
		stopCh:   make(chan struct{}),
		isClosed: make(chan struct{}),
	}
	for i := range c.shards {
		c.shards[i].entries = make(map[string]time.Time)
	}
	c.janitorWg.Add(1)
	go c.janitor()
	return c
}

// janitor periodically evicts expired entries so memory stays bounded even if
// traffic stops. It exits when Close is called.
func (c *ReplayCache) janitor() {
	defer c.janitorWg.Done()
	interval := c.ttl / 2
	if interval < time.Second {
		interval = time.Second
	}
	if interval > 5*time.Minute {
		interval = 5 * time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-c.stopCh:
			return
		case now := <-ticker.C:
			c.evictExpired(now)
		}
	}
}

func (c *ReplayCache) evictExpired(now time.Time) {
	for i := range c.shards {
		shard := &c.shards[i]
		shard.mu.Lock()
		for k, deadline := range shard.entries {
			if !deadline.After(now) {
				delete(shard.entries, k)
			}
		}
		shard.mu.Unlock()
	}
}

// CheckAndRecord atomically checks whether key was already recorded and, if
// not, records it until the earlier of deadline and now+ttl. It returns true
// exactly once for each distinct key (the caller may proceed); every
// subsequent call with the same key within the retention window returns false
// (the request is a replay and must be rejected). Concurrent calls with the
// same key yield true for exactly one caller.
//
// Must only be called after the corresponding signature has been verified.
func (c *ReplayCache) CheckAndRecord(key string, deadline time.Time) bool {
	select {
	case <-c.isClosed:
		return false // fail closed after shutdown
	default:
	}
	now := c.now()
	if maxDeadline := now.Add(c.ttl); deadline.After(maxDeadline) {
		deadline = maxDeadline
	}
	if minDeadline := now.Add(replayMinRetention); deadline.Before(minDeadline) {
		deadline = minDeadline
	}
	shard := &c.shards[c.shardIndex(key)]
	shard.mu.Lock()
	defer shard.mu.Unlock()
	select {
	case <-c.isClosed:
		return false
	default:
	}
	if existing, seen := shard.entries[key]; seen && existing.After(now) {
		return false
	}
	shard.entries[key] = deadline
	if len(shard.entries) > c.maxShard {
		c.evictShardLocked(shard, now)
	}
	return true
}

// evictShardLocked brings a shard back under its entry limit: expired entries
// first, then those closest to expiry. The caller must hold shard.mu.
func (c *ReplayCache) evictShardLocked(shard *replayShard, now time.Time) {
	for k, deadline := range shard.entries {
		if len(shard.entries) <= c.maxShard {
			return
		}
		if !deadline.After(now) {
			delete(shard.entries, k)
		}
	}
	for len(shard.entries) > c.maxShard {
		var oldestKey string
		var oldestDeadline time.Time
		first := true
		for k, deadline := range shard.entries {
			if first || deadline.Before(oldestDeadline) {
				oldestKey, oldestDeadline = k, deadline
				first = false
			}
		}
		delete(shard.entries, oldestKey)
	}
}

func (c *ReplayCache) shardIndex(key string) int {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	return int(h.Sum64() % replayShardCount)
}

// Len returns the total number of entries currently held (for tests and
// monitoring).
func (c *ReplayCache) Len() int {
	total := 0
	for i := range c.shards {
		c.shards[i].mu.Lock()
		total += len(c.shards[i].entries)
		c.shards[i].mu.Unlock()
	}
	return total
}

// Close stops the background cleanup goroutine and waits for it to exit; it
// never blocks indefinitely and is safe to call multiple times. After Close,
// CheckAndRecord fails closed. In-flight requests that already passed
// CheckAndRecord are unaffected.
func (c *ReplayCache) Close() {
	c.closeOnce.Do(func() {
		close(c.isClosed)
		close(c.stopCh)
	})
	c.janitorWg.Wait()
}

// replayIdentity derives the dedup key and retention deadline for a verified
// request signature. When the signature carries a nonce, the key is
// (key ID, nonce, created); otherwise the raw signature value is used, which
// commits to created and to every covered component. The deadline is the end
// of the signature's validity window: created + notOlderThan (+ skew), or the
// expires parameter if earlier.
func replayIdentity(sigName string, psi *psiSignature, rawSig []byte, config *VerifyConfig, now time.Time) (key string, deadline time.Time) {
	var keyID, nonce string
	var created int64
	var hasCreated bool
	if k, ok := psi.params["keyid"].(string); ok {
		keyID = k
	}
	if n, ok := psi.params["nonce"].(string); ok {
		nonce = n
	}
	if cr, ok := psi.params["created"].(int64); ok {
		created, hasCreated = cr, true
	}
	if nonce != "" {
		key = fmt.Sprintf("nonce|%s|%s|%s|%d", sigName, keyID, nonce, created)
	} else if len(rawSig) > 0 {
		key = fmt.Sprintf("sig|%s|%s|%s", sigName, keyID, hex.EncodeToString(rawSig))
	} else {
		// No nonce and the raw signature is unavailable: fall back to the
		// canonicalized signature parameters (created, keyid, ...).
		key = fmt.Sprintf("params|%s|%s|%s", sigName, keyID, psi.origSigParams)
	}

	// Retention: keep the entry for as long as a replay could still verify.
	window := DefaultReplayTTL
	if config != nil {
		window = config.notOlderThan + config.notNewerThan
		if window <= 0 {
			window = DefaultReplayTTL
		}
	}
	if hasCreated {
		deadline = time.Unix(created, 0).Add(window)
	} else {
		deadline = now.Add(window)
	}
	if exp, ok := psi.params["expires"].(int64); ok {
		if expTime := time.Unix(exp, 0); expTime.Before(deadline) {
			deadline = expTime
		}
	}
	return key, deadline
}

// rawSignatureValue extracts the raw (decoded) bytes of the named signature
// from the request headers or trailers. Returns nil if the signature cannot be
// parsed; the caller falls back to parameter-based keys. The request body must
// already have been drained (it is only re-read if the signature lives in
// trailers), so this is cheap.
func rawSignatureValue(sigName string, r *http.Request) []byte {
	_, raw, _, err := extractSignatureFields(sigName, nil, r.Header, r.Trailer, &r.Body, 0)
	if err != nil {
		return nil
	}
	return raw
}
