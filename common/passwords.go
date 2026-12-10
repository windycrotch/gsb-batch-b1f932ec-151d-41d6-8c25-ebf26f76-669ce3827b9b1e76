package common

import (
	"crypto/sha512"
	"encoding/hex"
	"sync"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/sync/singleflight"
)

// passwordCache caches verification results keyed by the hex-encoded SHA-512
// digest of the supplied password. It is safe for concurrent use: the beatmap
// submission endpoints authenticate many concurrent requests with the same
// credentials, and the previous plain map could race (or run bcrypt N times
// for the same password).
var (
	passwordCacheMu sync.RWMutex
	passwordCache   = map[string]bool{}
	passwordGroup   singleflight.Group
)

func GetPasswordCache() map[string]bool {
	passwordCacheMu.RLock()
	defer passwordCacheMu.RUnlock()

	// Return a copy so callers cannot mutate the live cache without the lock.
	cache := make(map[string]bool, len(passwordCache))
	for key, value := range passwordCache {
		cache[key] = value
	}
	return cache
}

func ClearPasswordCache() {
	passwordCacheMu.Lock()
	defer passwordCacheMu.Unlock()
	passwordCache = map[string]bool{}
}

func CreatePasswordHash(password string) (string, error) {
	hashedPassword := GetSHA512Hash(password)
	hashedBytes, err := bcrypt.GenerateFromPassword(
		hashedPassword,
		bcrypt.DefaultCost,
	)

	return string(hashedBytes), err
}

func CheckPassword(input string, bcryptString string) bool {
	return CheckPasswordHashed(GetSHA512Hash(input), bcryptString)
}

func CheckPasswordHashed(inputHashed []byte, bcryptString string) bool {
	if len(inputHashed) != sha512.Size {
		return false
	}

	// The cache key must include the stored bcrypt hash: the same submitted
	// digest can be valid for one account and invalid for another, and a
	// verdict cached against one hash must never be reused for another.
	key := hex.EncodeToString(inputHashed) + "|" + bcryptString

	passwordCacheMu.RLock()
	if result, ok := passwordCache[key]; ok {
		passwordCacheMu.RUnlock()
		return result
	}
	passwordCacheMu.RUnlock()

	// Coalesce concurrent verifications of the same credentials: only one
	// bcrypt comparison runs, every waiter receives the cached result.
	value, _, _ := passwordGroup.Do(key, func() (any, error) {
		passwordCacheMu.RLock()
		if result, ok := passwordCache[key]; ok {
			passwordCacheMu.RUnlock()
			return result, nil
		}
		passwordCacheMu.RUnlock()

		err := bcrypt.CompareHashAndPassword(
			[]byte(bcryptString),
			inputHashed,
		)

		result := err == nil

		passwordCacheMu.Lock()
		passwordCache[key] = result
		passwordCacheMu.Unlock()

		return result, nil
	})

	return value.(bool)
}

func CheckPasswordHashedHex(inputHex string, bcryptString string) bool {
	inputHashed, err := hex.DecodeString(inputHex)
	if err != nil {
		return false
	}

	return CheckPasswordHashed(inputHashed, bcryptString)
}

func GetSHA512Hash(input string) []byte {
	hash := sha512.New()
	hash.Write([]byte(input))
	hashedBytes := hash.Sum(nil)
	return hashedBytes
}
