package main

import (
	"hash/fnv"
	"sync"
)

// Per-user locks serialize operations that change the authentication state of a
// single account (token refresh, login, logout, disable, delete). Using stripes
// keeps memory bounded while still ensuring that all mutations for one user are
// ordered. This makes refresh-vs-logout/disable/delete linearizable inside the
// process, so a token can never be created after the account has been
// invalidated.
const _userLockStripes = 1024

var _userLocks [_userLockStripes]sync.Mutex

// GetUserLock returns the mutex responsible for the given user ID.
func GetUserLock(userID string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(userID))
	return &_userLocks[h.Sum32()%_userLockStripes]
}
