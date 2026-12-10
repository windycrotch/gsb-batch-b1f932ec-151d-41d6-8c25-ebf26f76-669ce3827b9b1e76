package hscore

import (
	"strconv"
	"sync"
)

// KeyedLocks provides mutual exclusion for named submission resources. The
// beatmap submission flow touches the same beatmapset from four HTTP entry
// points (genid, upload, topic, post); serializing mutations per resource
// makes the read-modify-write sequences and the artifact swap deterministic
// even when the client retries or double-clicks. Database row locks and
// transactions are the cross-process backstop; these in-process locks keep a
// single server process from interleaving its own requests.
//
// Each key gets its own mutex (rather than a fixed stripe) so that acquiring a
// draft lock and then the corresponding set lock cannot deadlock on an alias.
type KeyedLocks struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func NewKeyedLocks() *KeyedLocks {
	return &KeyedLocks{locks: make(map[string]*sync.Mutex)}
}

// Lock acquires the mutex for key and returns an unlock function. The caller
// MUST invoke the returned function exactly once (typically via defer).
func (locks *KeyedLocks) Lock(key string) func() {
	if locks == nil {
		return func() {}
	}

	locks.mu.Lock()
	mu, ok := locks.locks[key]
	if !ok {
		mu = &sync.Mutex{}
		locks.locks[key] = mu
	}
	locks.mu.Unlock()

	mu.Lock()
	return mu.Unlock
}

// submissionLockKey names the lock for a beatmapset's mutation pipeline.
func submissionLockKey(setId int) string {
	return "beatmapset:" + strconv.Itoa(setId)
}

// newDraftLockKey serializes concurrent first-time applications from one
// author so a burst of identical genid requests converges on one draft.
func newDraftLockKey(userId int) string {
	return "new-draft:" + strconv.Itoa(userId)
}
