// Package sessiontoken manages opaque server-side sessions.
package sessiontoken

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Rahmannugar/authlier/token"
	"github.com/google/uuid"
)

const creationAttempts = 3

// maximumGuardedRevocations bounds the in-process revocation guard. It holds
// only credential hashes whose cached state may still outlive the durable
// revocation, so its size is bounded by the number of recent revocations rather
// than by the number of sessions.
const maximumGuardedRevocations = 1 << 16

var (
	ErrCacheMiss     = errors.New("session cache miss")
	ErrCacheSync     = errors.New("session cache synchronization failed")
	ErrConflict      = errors.New("session credential conflict")
	ErrInactive      = errors.New("session is inactive")
	ErrInvalidConfig = errors.New("invalid session configuration")
	ErrInvalidRecord = errors.New("invalid session record")
	ErrInvalidToken  = token.ErrInvalidToken
	ErrNotFound      = errors.New("session not found")
)

// TokenHash is the durable representation of a session token.
type TokenHash = token.Hash

// Record is the server-side state associated with an opaque session token.
type Record struct {
	ID         string
	SubjectID  string
	TokenHash  TokenHash
	CreatedAt  time.Time
	ExpiresAt  time.Time
	ExtendedAt *time.Time
	RevokedAt  *time.Time
}

// ActiveAt reports whether the record can authenticate at the supplied time.
// Expiry is exclusive: a record is inactive at its ExpiresAt boundary.
func (record Record) ActiveAt(at time.Time) bool {
	return record.RevokedAt == nil && at.Before(record.ExpiresAt)
}

// Issued contains a new raw token and its server-side record.
type Issued struct {
	Token  string
	Record Record
}

// Store is the durable authority for sessions.
//
// Extend only increases the expiry of an active record. Rotate atomically
// invalidates current and creates replacement. Revoke is idempotent.
type Store interface {
	Create(ctx context.Context, record Record) error
	FindByTokenHash(ctx context.Context, tokenHash TokenHash) (Record, error)
	ListBySubject(ctx context.Context, subjectID string) ([]Record, error)
	Extend(ctx context.Context, tokenHash TokenHash, extendedAt, expiresAt time.Time) (Record, error)
	Rotate(ctx context.Context, current TokenHash, replacement Record, rotatedAt time.Time) error
	Revoke(ctx context.Context, tokenHash TokenHash, revokedAt time.Time) error
	RevokeAll(ctx context.Context, subjectID string, revokedAt time.Time) ([]Record, error)
}

// Cache is an optional bounded-TTL acceleration layer.
type Cache interface {
	Get(ctx context.Context, tokenHash TokenHash) (Record, error)
	Set(ctx context.Context, record Record, ttl time.Duration) error
	Delete(ctx context.Context, tokenHash TokenHash) error
}

type ExtensionConfig struct {
	ExtendAfter      time.Duration
	AbsoluteLifetime time.Duration
}

type Config struct {
	Lifetime  time.Duration
	CacheTTL  time.Duration
	Extension *ExtensionConfig
	Now       func() time.Time
}

type Manager struct {
	store     Store
	cache     Cache
	lifetime  time.Duration
	cacheTTL  time.Duration
	extension *ExtensionConfig
	now       func() time.Time
	guard     *revocationGuard
}

// revocationGuard remembers durably revoked credentials whose cached copy could
// not be removed. Any cached entry for those credentials must be treated as
// inactive until the entry's own TTL has passed, so a failed cache delete can
// never re-authenticate a credential that the durable store already rejects.
//
// The guard is read on every resolution, so the hot path is a single atomic load
// whenever no revocation has ever been recorded. Writes publish a new map, and
// the mutex only coordinates concurrent writers and prunes.
type revocationGuard struct {
	count   atomic.Int64
	mutex   sync.Mutex
	entries atomic.Pointer[map[TokenHash]time.Time]
}

func newRevocationGuard() *revocationGuard {
	guard := &revocationGuard{}
	empty := make(map[TokenHash]time.Time)
	guard.entries.Store(&empty)
	return guard
}

func (guard *revocationGuard) block(tokenHash TokenHash, until time.Time) {
	if guard == nil {
		return
	}
	guard.mutex.Lock()
	defer guard.mutex.Unlock()
	current := *guard.entries.Load()
	if len(current) >= maximumGuardedRevocations {
		current = *guard.prune(current, time.Now().UTC())
	}
	if len(current) >= maximumGuardedRevocations {
		// Every entry is still live, so drop the one with the earliest barrier.
		// Losing a barrier only re-exposes a cache entry that a later durable
		// lookup still rejects, so this degrades to slower failure, never to
		// acceptance.
		earliestHash, earliestUntil := TokenHash{}, time.Time{}
		for hash, expiry := range current {
			if earliestUntil.IsZero() || expiry.Before(earliestUntil) {
				earliestHash, earliestUntil = hash, expiry
			}
		}
		delete(current, earliestHash)
	}
	updated := make(map[TokenHash]time.Time, len(current)+1)
	for hash, expiry := range current {
		updated[hash] = expiry
	}
	updated[tokenHash] = until
	guard.entries.Store(&updated)
	guard.count.Store(int64(len(updated)))
}

func (guard *revocationGuard) blocked(tokenHash TokenHash, now time.Time) bool {
	if guard == nil || guard.count.Load() == 0 {
		return false
	}
	current := guard.entries.Load()
	until, exists := (*current)[tokenHash]
	return exists && now.Before(until)
}

// prune copies the guard without entries whose barrier has already elapsed.
// It is called only under the guard mutex.
func (guard *revocationGuard) prune(current map[TokenHash]time.Time, now time.Time) *map[TokenHash]time.Time {
	remaining := make(map[TokenHash]time.Time, len(current))
	for tokenHash, until := range current {
		if now.Before(until) {
			remaining[tokenHash] = until
		}
	}
	guard.entries.Store(&remaining)
	guard.count.Store(int64(len(remaining)))
	return &remaining
}

func NewManager(store Store, cache Cache, config Config) (*Manager, error) {
	if store == nil {
		return nil, fmt.Errorf("%w: store is required", ErrInvalidConfig)
	}
	if config.Lifetime <= 0 {
		return nil, fmt.Errorf("%w: lifetime must be positive", ErrInvalidConfig)
	}
	if cache != nil && config.CacheTTL <= 0 {
		return nil, fmt.Errorf("%w: cache TTL must be positive when cache is configured", ErrInvalidConfig)
	}
	if config.Extension != nil && (config.Extension.ExtendAfter <= 0 ||
		config.Extension.ExtendAfter >= config.Lifetime ||
		config.Extension.AbsoluteLifetime <= config.Lifetime) {
		return nil, fmt.Errorf("%w: invalid extension settings", ErrInvalidConfig)
	}

	now := config.Now
	if now == nil {
		now = time.Now
	}

	manager := &Manager{
		store:    store,
		cache:    cache,
		lifetime: config.Lifetime,
		cacheTTL: config.CacheTTL,
		now:      now,
		guard:    newRevocationGuard(),
	}
	if config.Extension != nil {
		extension := *config.Extension
		manager.extension = &extension
	}
	return manager, nil
}

// Create commits a new session to durable storage before returning its raw
// credential. A cache population failure does not change durable success.
func (manager *Manager) Create(ctx context.Context, subjectID string) (Issued, error) {
	if strings.TrimSpace(subjectID) == "" {
		return Issued{}, fmt.Errorf("%w: subject ID is required", ErrInvalidRecord)
	}

	for range creationAttempts {
		issued, err := manager.newIssued(subjectID)
		if err != nil {
			return Issued{}, err
		}
		if err := manager.store.Create(ctx, issued.Record); err != nil {
			if errors.Is(err, ErrConflict) {
				continue
			}
			return Issued{}, fmt.Errorf("create durable session: %w", err)
		}

		manager.populateCache(ctx, issued.Record)
		return issued, nil
	}

	return Issued{}, fmt.Errorf("create unique session: %w", ErrConflict)
}

// Resolve validates a raw credential and resolves active server-side state.
// Cache failure or invalid cached state falls back to the durable authority.
func (manager *Manager) Resolve(ctx context.Context, rawToken string) (Record, error) {
	tokenHash, err := HashToken(rawToken)
	if err != nil {
		return Record{}, err
	}

	now := manager.now().UTC()
	if manager.cache != nil && !manager.guard.blocked(tokenHash, now) {
		cached, cacheErr := manager.cache.Get(ctx, tokenHash)
		// Re-check the guard after the read: a revocation may have landed
		// between the first check and this cache lookup, and the entry read
		// could be the stale copy that revocation is retiring.
		if cacheErr == nil && !manager.guard.blocked(tokenHash, manager.now().UTC()) &&
			validRecord(cached) == nil && cached.TokenHash == tokenHash {
			if cached.ActiveAt(now) {
				return manager.extendIfDue(ctx, cached, now)
			}
			_ = manager.cache.Delete(ctx, tokenHash)
		}
	}

	record, err := manager.store.FindByTokenHash(ctx, tokenHash)
	if err != nil {
		return Record{}, fmt.Errorf("find durable session: %w", err)
	}
	if err := validRecord(record); err != nil || record.TokenHash != tokenHash {
		return Record{}, ErrInvalidRecord
	}
	if !record.ActiveAt(now) {
		// Expiry needs no revocation barrier: no cache entry can outlive the
		// record's own expiry because cache TTLs are capped at it.
		manager.deleteCached(ctx, tokenHash)
		return Record{}, ErrInactive
	}

	record, err = manager.extendIfDue(ctx, record, now)
	if err != nil {
		return Record{}, err
	}
	manager.populateCache(ctx, record)
	return record, nil
}

// Rotate atomically replaces an active durable credential. A returned Issued
// value remains usable when the accompanying error is ErrCacheSync; that error
// means the durable rotation succeeded but old cache state needs retryable
// invalidation.
func (manager *Manager) Rotate(ctx context.Context, rawToken string) (Issued, error) {
	current, err := HashToken(rawToken)
	if err != nil {
		return Issued{}, err
	}

	record, err := manager.store.FindByTokenHash(ctx, current)
	if err != nil {
		return Issued{}, fmt.Errorf("find session to rotate: %w", err)
	}
	if err := validRecord(record); err != nil || record.TokenHash != current {
		return Issued{}, ErrInvalidRecord
	}
	now := manager.now().UTC()
	if !record.ActiveAt(now) {
		return Issued{}, ErrInactive
	}

	for range creationAttempts {
		replacement, err := manager.newIssued(record.SubjectID)
		if err != nil {
			return Issued{}, err
		}
		if err := manager.store.Rotate(ctx, current, replacement.Record, now); err != nil {
			if errors.Is(err, ErrConflict) {
				continue
			}
			return Issued{}, fmt.Errorf("rotate durable session: %w", err)
		}

		manager.populateCache(ctx, replacement.Record)
		if err := manager.invalidateCached(ctx, record); err != nil {
			return replacement, err
		}
		return replacement, nil
	}

	return Issued{}, fmt.Errorf("create unique replacement session: %w", ErrConflict)
}

// Revoke durably invalidates a credential, then removes its cached state. When
// the cache delete fails, the durable revocation still stands and the credential
// is added to a bounded local revocation guard so cached copies cannot
// re-authenticate it before their TTL expires.
func (manager *Manager) Revoke(ctx context.Context, rawToken string) error {
	tokenHash, err := HashToken(rawToken)
	if err != nil {
		return err
	}
	if err := manager.store.Revoke(ctx, tokenHash, manager.now().UTC()); err != nil {
		return fmt.Errorf("revoke durable session: %w", err)
	}
	return manager.invalidateCached(ctx, Record{TokenHash: tokenHash})
}

// RevokeByID revokes a session only when it belongs to the supplied subject.
func (manager *Manager) RevokeByID(ctx context.Context, subjectID, sessionID string) error {
	if strings.TrimSpace(subjectID) == "" || strings.TrimSpace(sessionID) == "" {
		return ErrInvalidRecord
	}
	records, err := manager.List(ctx, subjectID)
	if err != nil {
		return err
	}
	for _, record := range records {
		if record.ID != sessionID {
			continue
		}
		if err := manager.store.Revoke(ctx, record.TokenHash, manager.now().UTC()); err != nil {
			return fmt.Errorf("revoke durable session: %w", err)
		}
		return manager.invalidateCached(ctx, record)
	}
	return ErrNotFound
}

// List returns the durable sessions for a subject. Inactive sessions are
// included so callers can show session history and decide what to remove.
func (manager *Manager) List(ctx context.Context, subjectID string) ([]Record, error) {
	if strings.TrimSpace(subjectID) == "" {
		return nil, fmt.Errorf("%w: subject ID is required", ErrInvalidRecord)
	}
	records, err := manager.store.ListBySubject(ctx, subjectID)
	if err != nil {
		return nil, fmt.Errorf("list durable sessions: %w", err)
	}
	for _, record := range records {
		if err := validRecord(record); err != nil || record.SubjectID != subjectID {
			return nil, ErrInvalidRecord
		}
	}
	return records, nil
}

// RevokeAll durably invalidates every session for a subject, then removes
// cached state for the affected sessions. Durable success is retained when
// cache invalidation fails and ErrCacheSync is returned for retry handling.
func (manager *Manager) RevokeAll(ctx context.Context, subjectID string) error {
	if strings.TrimSpace(subjectID) == "" {
		return fmt.Errorf("%w: subject ID is required", ErrInvalidRecord)
	}
	records, err := manager.store.RevokeAll(ctx, subjectID, manager.now().UTC())
	if err != nil {
		return fmt.Errorf("revoke durable sessions: %w", err)
	}
	var cacheErr error
	for _, record := range records {
		if err := validRecord(record); err != nil || record.SubjectID != subjectID {
			return ErrInvalidRecord
		}
		if err := manager.invalidateCached(ctx, record); err != nil {
			if cacheErr == nil {
				cacheErr = err
			}
		}
	}
	return cacheErr
}

// HashToken validates and hashes a raw token for server-side lookup.
func HashToken(rawToken string) (TokenHash, error) {
	return token.HashToken(rawToken)
}

func (manager *Manager) newIssued(subjectID string) (Issued, error) {
	sessionID, err := uuid.NewV7()
	if err != nil {
		return Issued{}, fmt.Errorf("generate session ID: %w", err)
	}
	rawToken, tokenHash, err := token.Generate()
	if err != nil {
		return Issued{}, fmt.Errorf("generate session token: %w", err)
	}
	now := manager.now().UTC()

	return Issued{
		Token: rawToken,
		Record: Record{
			ID:        sessionID.String(),
			SubjectID: subjectID,
			TokenHash: tokenHash,
			CreatedAt: now,
			ExpiresAt: now.Add(manager.lifetime),
		},
	}, nil
}

func validRecord(record Record) error {
	if strings.TrimSpace(record.ID) == "" || strings.TrimSpace(record.SubjectID) == "" ||
		record.TokenHash == (TokenHash{}) ||
		record.CreatedAt.IsZero() ||
		!record.ExpiresAt.After(record.CreatedAt) {
		return ErrInvalidRecord
	}
	if record.RevokedAt != nil && record.RevokedAt.Before(record.CreatedAt) {
		return ErrInvalidRecord
	}
	if record.ExtendedAt != nil && (record.ExtendedAt.Before(record.CreatedAt) ||
		record.ExtendedAt.After(record.ExpiresAt)) {
		return ErrInvalidRecord
	}
	return nil
}

func (manager *Manager) extendIfDue(ctx context.Context, record Record, now time.Time) (Record, error) {
	if manager.extension == nil {
		return record, nil
	}
	lastExtendedAt := record.CreatedAt
	if record.ExtendedAt != nil {
		lastExtendedAt = *record.ExtendedAt
	}
	if now.Before(lastExtendedAt.Add(manager.extension.ExtendAfter)) {
		return record, nil
	}

	expiresAt := now.Add(manager.lifetime)
	absoluteExpiry := record.CreatedAt.Add(manager.extension.AbsoluteLifetime)
	if expiresAt.After(absoluteExpiry) {
		expiresAt = absoluteExpiry
	}
	if !expiresAt.After(record.ExpiresAt) {
		return record, nil
	}
	extended, err := manager.store.Extend(ctx, record.TokenHash, now, expiresAt)
	if err != nil {
		if errors.Is(err, ErrInactive) || errors.Is(err, ErrNotFound) {
			_ = manager.invalidateCached(ctx, record)
			return Record{}, err
		}
		return record, nil
	}
	if validRecord(extended) != nil || extended.TokenHash != record.TokenHash || !extended.ActiveAt(now) {
		return Record{}, ErrInvalidRecord
	}
	manager.populateCache(ctx, extended)
	return extended, nil
}

func (manager *Manager) populateCache(ctx context.Context, record Record) {
	if manager.cache == nil {
		return
	}
	if manager.guard.blocked(record.TokenHash, manager.now().UTC()) {
		return
	}
	remaining := record.ExpiresAt.Sub(manager.now().UTC())
	if remaining <= 0 {
		return
	}
	ttl := min(manager.cacheTTL, remaining)
	_ = manager.cache.Set(ctx, record, ttl)
}

func (manager *Manager) deleteCached(ctx context.Context, tokenHash TokenHash) {
	if manager.cache == nil {
		return
	}
	_ = manager.cache.Delete(ctx, tokenHash)
}

// invalidateCached removes a durably revoked record from the cache.
//
// Durable revocation is already committed when this runs, so a cache failure
// must never surface as a rollback. The credential is always added to the local
// revocation guard for a cache-TTL window, which stops both in-flight cache
// reads and unexpired cache entries from re-authenticating it. When the delete
// fails, the attempt is also rewritten as a revoked tombstone so other
// processes sharing the cache stop trusting it, and ErrCacheSync reports that
// cleanup still needs a retry.
func (manager *Manager) invalidateCached(ctx context.Context, record Record) error {
	if manager.cache == nil {
		return nil
	}
	now := manager.now().UTC()
	tokenHash := record.TokenHash
	manager.guard.block(tokenHash, now.Add(manager.cacheTTL))
	if err := manager.cache.Delete(ctx, tokenHash); err != nil {
		tombstone := record
		if tombstone.RevokedAt == nil {
			revokedAt := now
			tombstone.RevokedAt = &revokedAt
		}
		_ = manager.cache.Set(ctx, tombstone, manager.cacheTTL)
		return fmt.Errorf("%w: %w", ErrCacheSync, err)
	}
	return nil
}
