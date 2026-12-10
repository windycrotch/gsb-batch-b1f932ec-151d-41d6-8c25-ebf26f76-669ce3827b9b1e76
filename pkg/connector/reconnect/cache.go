package reconnect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ErrCacheMissing indicates no persisted reconnection cache exists. This is a
// normal condition: the session must fall back to the full connection path.
var ErrCacheMissing = errors.New("reconnect: reconnection cache missing")

// ErrCacheCorrupt indicates the cache bytes exist but cannot be decoded or fail
// validation. Callers must discard it and use the full connection path.
var ErrCacheCorrupt = errors.New("reconnect: reconnection cache corrupt")

// Cache is the persisted reconnection state (the analogue of
// MetaDB.PutReconnectionState + messagix dumped sync state). Implementations
// must be safe for concurrent use.
type Cache interface {
	// Load returns the raw checkpoint bytes. It returns ErrCacheMissing when
	// nothing was saved and ErrCacheCorrupt when the stored state is unusable.
	Load(ctx context.Context) ([]byte, error)
	// Save atomically persists the checkpoint.
	Save(ctx context.Context, raw []byte) error
	// Delete removes the checkpoint (full reconnect / permanent failure).
	Delete(ctx context.Context) error
}

// Checkpoint is the logical reconnection cache payload. The SyncCursor is the
// network sync position the cached socket state resumes from; Committed is the
// per-thread processing high-water mark snapshotted at the same commit point.
// Keeping both in one record makes the cache/progress relationship explicit.
type Checkpoint struct {
	Version    int              `json:"version"`
	SessionID  string           `json:"session_id"`
	SyncCursor int64            `json:"sync_cursor"`
	Committed  map[string]int64 `json:"committed,omitempty"`
	SavedAt    time.Time        `json:"saved_at"`
	Nonce      string           `json:"nonce,omitempty"`
}

const checkpointVersion = 1

// EncodeCheckpoint serializes a checkpoint.
func EncodeCheckpoint(cp *Checkpoint) ([]byte, error) {
	if cp == nil {
		return nil, fmt.Errorf("%w: nil checkpoint", ErrCacheCorrupt)
	}
	cp.Version = checkpointVersion
	if cp.SavedAt.IsZero() {
		cp.SavedAt = time.Now().UTC()
	}
	return json.Marshal(cp)
}

// DecodeCheckpoint validates and decodes checkpoint bytes.
func DecodeCheckpoint(raw []byte) (*Checkpoint, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: empty payload", ErrCacheCorrupt)
	}
	var cp Checkpoint
	if err := json.Unmarshal(raw, &cp); err != nil {
		return nil, fmt.Errorf("%w: json: %v", ErrCacheCorrupt, err)
	}
	if cp.Version != checkpointVersion {
		return nil, fmt.Errorf("%w: unsupported version %d", ErrCacheCorrupt, cp.Version)
	}
	if cp.SessionID == "" {
		return nil, fmt.Errorf("%w: missing session id", ErrCacheCorrupt)
	}
	if cp.SyncCursor < 0 {
		return nil, fmt.Errorf("%w: negative sync cursor", ErrCacheCorrupt)
	}
	return &cp, nil
}

// MemoryCache is an in-process Cache used by the stress scenario and unit
// tests. It also records every mutation for assertions.
type MemoryCache struct {
	mu      sync.Mutex
	raw     []byte
	saved   int
	deleted int
	loadErr error // optional injected failure (e.g. corruption at the store layer)
}

// NewMemoryCache creates an empty memory cache.
func NewMemoryCache() *MemoryCache { return &MemoryCache{} }

// SetRaw installs raw bytes directly (used to simulate a corrupt/foreign cache).
func (c *MemoryCache) SetRaw(raw []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.raw = append([]byte(nil), raw...)
}

// InjectLoadError makes Load return the given error (used for store faults).
func (c *MemoryCache) InjectLoadError(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loadErr = err
}

func (c *MemoryCache) Load(_ context.Context) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loadErr != nil {
		return nil, c.loadErr
	}
	if c.raw == nil {
		return nil, ErrCacheMissing
	}
	return append([]byte(nil), c.raw...), nil
}

func (c *MemoryCache) Save(_ context.Context, raw []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.raw = append([]byte(nil), raw...)
	c.saved++
	return nil
}

func (c *MemoryCache) Delete(_ context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.raw = nil
	c.deleted++
	return nil
}

// Counts returns save/delete invocation counts.
func (c *MemoryCache) Counts() (saved, deleted int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.saved, c.deleted
}

// FileCache persists checkpoint bytes in a single file under Dir. Writes go
// through a temp file + rename so a crash never leaves a half-written cache
// that looks valid. Corrupt contents are reported as ErrCacheCorrupt by the
// caller's DecodeCheckpoint; FileCache itself returns the raw bytes.
type FileCache struct {
	path string
	mu   sync.Mutex
}

// NewFileCache creates a file cache at <dir>/<sessionID>.checkpoint.json.
func NewFileCache(dir, sessionID string) (*FileCache, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create cache dir: %w", err)
	}
	// Keep the session id filename-safe without importing extra packages.
	safe := make([]rune, 0, len(sessionID))
	for _, r := range sessionID {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-' || r == '_':
			safe = append(safe, r)
		default:
			safe = append(safe, '_')
		}
	}
	return &FileCache{path: filepath.Join(dir, string(safe)+".checkpoint.json")}, nil
}

func (c *FileCache) Load(_ context.Context) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	raw, err := os.ReadFile(c.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrCacheMissing
		}
		return nil, err
	}
	return raw, nil
}

func (c *FileCache) Save(_ context.Context, raw []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	tmp, err := os.CreateTemp(filepath.Dir(c.path), ".checkpoint-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, c.path)
}

func (c *FileCache) Delete(_ context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := os.Remove(c.path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Path returns the backing file path (for tests that corrupt it directly).
func (c *FileCache) Path() string { return c.path }
