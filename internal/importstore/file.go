package importstore

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"Post_Analyzer_Webserver/internal/flock"
	"Post_Analyzer_Webserver/internal/logger"
	"Post_Analyzer_Webserver/internal/models"
	"Post_Analyzer_Webserver/internal/storage"
)

// FileStore implements idempotent bulk imports on top of the same JSON
// posts file used by storage.FileStorage, plus a snapshots directory.
//
// On-disk layout (all paths derived from the posts file path):
//
//	<dir>/posts.json                      — posts, same schema as FileStorage
//	<dir>/posts.json.lock                 — cross-process advisory lock
//	<dir>/import-snapshots/<reqid>.json   — one frozen outcome per request id
//
// Every mutating batch takes the lock, re-reads state from disk (never
// trusts a cached view), performs the writes, fsyncs via rename, and only
// then writes the snapshot — also under the lock. Concurrent same-key
// submissions block on the lock and, once acquired, find the snapshot and
// replay it instead of writing.
type FileStore struct {
	postsPath    string
	lockPath     string
	snapshotDir  string

	// mu serializes goroutines inside this process; the file lock
	// serializes across processes.
	mu sync.Mutex
}

// NewFileStore derives all paths from the configured posts JSON file.
func NewFileStore(postsFilePath string) (*FileStore, error) {
	dir := filepath.Dir(postsFilePath)
	snapDir := filepath.Join(dir, "import-snapshots")
	if err := os.MkdirAll(snapDir, 0755); err != nil {
		return nil, fmt.Errorf("create import snapshot directory: %w", err)
	}
	return &FileStore{
		postsPath:   postsFilePath,
		lockPath:    postsFilePath + ".lock",
		snapshotDir: snapDir,
	}, nil
}

func (s *FileStore) snapshotPath(requestID string) string {
	return filepath.Join(s.snapshotDir, sanitizeFilename(requestID)+".json")
}

// GetSnapshot reads a frozen outcome without taking the write lock (a
// read-only advisory lock would be ideal, but snapshots are immutable
// once written, so a plain read is safe).
func (s *FileStore) GetSnapshot(_ context.Context, requestID string) (*Snapshot, error) {
	data, err := os.ReadFile(s.snapshotPath(requestID))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var snap Snapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, err
	}
	return &snap, nil
}

func (s *FileStore) IdempotentBatchCreate(ctx context.Context, requestID string, valid []ValidatedPost, failed []models.BulkItemResult) (*Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	lock, err := flock.Acquire(s.lockPath)
	if err != nil {
		return nil, fmt.Errorf("acquire store lock: %w", err)
	}
	defer func() { _ = lock.Release() }()

	// Fast path: another goroutine/process already finished this request.
	if existing, err := s.readSnapshotLocked(requestID); err == nil && existing != nil {
		return &Result{Snapshot: *existing, Replayed: true}, nil
	}

	// Recovery path: a previous attempt crashed after writing the journal
	// (and possibly the posts) but before publishing the snapshot. Finish
	// the interrupted commit rather than re-executing and duplicating.
	if recovered, err := s.recoverJournal(requestID); err != nil {
		return nil, err
	} else if recovered != nil {
		logger.InfoContext(ctx, "recovered interrupted import from journal", "request_id", requestID)
		return &Result{Snapshot: *recovered, Replayed: true}, nil
	}

	posts, err := readPostsFile(s.postsPath)
	if err != nil {
		return nil, err
	}

	// Assign sequential ids continuing the existing sequence, matching
	// storage.FileStorage.Create semantics.
	maxID := 0
	for _, p := range posts {
		if p.Id > maxID {
			maxID = p.Id
		}
	}

	now := time.Now().UTC()
	items := make([]models.BulkItemResult, 0, len(valid)+len(failed))
	for _, vp := range valid {
		maxID++
		p := storage.Post{
			Id:        maxID,
			UserId:    vp.UserID,
			Title:     vp.Title,
			Body:      vp.Body,
			CreatedAt: now,
			UpdatedAt: now,
		}
		posts = append(posts, p)
		items = append(items, models.BulkItemResult{Index: vp.ItemIndex, Success: true, PostID: p.Id})
	}
	items = append(items, failed...)

	// Items must report back in submitted order; Index was stamped by the
	// service layer for every entry.
	sort.SliceStable(items, func(i, j int) bool { return items[i].Index < items[j].Index })

	snap := Snapshot{
		RequestID: requestID,
		Submitted: len(valid) + len(failed),
		Created:   len(valid),
		Failed:    len(failed),
		Items:     items,
		CreatedAt: now.Format(time.RFC3339Nano),
	}

	// Crash-consistency ordering. The two durable effects (new posts, and
	// the snapshot that makes this request id a replay) must not leave a
	// window where posts exist but the request is still "unknown" — that
	// would let a post-crash retry insert duplicates. We therefore:
	//   1. journal the full intended snapshot (with assigned post ids);
	//   2. atomically rewrite the posts file;
	//   3. atomically publish the snapshot;
	//   4. delete the journal.
	// A crash after step 1 but before 3 is healed by recoverJournal at
	// the top of the next call for this key: it finishes publishing the
	// already-assigned snapshot instead of re-executing.
	if err := s.writeJournal(requestID, &snap); err != nil {
		return nil, err
	}
	if err := writePostsFileAtomic(s.postsPath, posts); err != nil {
		return nil, err
	}
	if err := writeSnapshotAtomic(s.snapshotPath(requestID), &snap); err != nil {
		return nil, err
	}
	if err := s.removeJournal(requestID); err != nil {
		// Non-fatal: the snapshot is authoritative; a stale journal with
		// a matching published snapshot is ignored on recovery.
		logger.WarnContext(ctx, "could not remove import journal", "request_id", requestID, "error", err)
	}

	logger.InfoContext(ctx, "idempotent batch import committed",
		"request_id", requestID, "created", snap.Created, "failed", snap.Failed)
	return &Result{Snapshot: snap, Replayed: false}, nil
}

// journalPath is the write-ahead journal for one in-flight request.
func (s *FileStore) journalPath(requestID string) string {
	return filepath.Join(s.snapshotDir, "."+sanitizeFilename(requestID)+".journal")
}

func (s *FileStore) writeJournal(requestID string, snap *Snapshot) error {
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(s.journalPath(requestID), data)
}

func (s *FileStore) removeJournal(requestID string) error {
	if err := os.Remove(s.journalPath(requestID)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// recoverJournal finishes a batch whose journal survived a crash. It
// returns the recovered snapshot when the journal describes this request
// id, or nil when no journal exists. A journal is only trusted once the
// posts file already contains every post id it references; otherwise the
// caller treats the request as not-yet-committed and re-executes under
// the lock (the journal is overwritten atomically in that case).
func (s *FileStore) recoverJournal(requestID string) (*Snapshot, error) {
	data, err := os.ReadFile(s.journalPath(requestID))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var journal Snapshot
	if err := json.Unmarshal(data, &journal); err != nil {
		// Corrupt journal: do not guess — remove it so the request can be
		// retried cleanly rather than wedging forever.
		_ = os.Remove(s.journalPath(requestID))
		return nil, nil
	}
	if journal.RequestID != requestID {
		return nil, nil
	}

	posts, err := readPostsFile(s.postsPath)
	if err != nil {
		return nil, err
	}
	have := make(map[int]bool, len(posts))
	for _, p := range posts {
		have[p.Id] = true
	}
	for _, item := range journal.Items {
		if item.Success && !have[item.PostID] {
			// Posts never committed: the journal predates the rewrite.
			// Re-execution is safe (no rows exist for this request).
			return nil, nil
		}
	}

	// Posts are present but the snapshot may not be published yet —
	// finish step 3, then clear the journal.
	if existing, gErr := s.readSnapshotLocked(requestID); gErr == nil && existing != nil {
		_ = s.removeJournal(requestID)
		return existing, nil
	}
	if err := writeSnapshotAtomic(s.snapshotPath(requestID), &journal); err != nil {
		return nil, err
	}
	_ = s.removeJournal(requestID)
	return &journal, nil
}

// Close is a no-op: the file store holds no persistent handles beyond
// the lock, which is always released per-operation.
func (s *FileStore) Close() error { return nil }

func (s *FileStore) readSnapshotLocked(requestID string) (*Snapshot, error) {
	data, err := os.ReadFile(s.snapshotPath(requestID))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var snap Snapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, err
	}
	return &snap, nil
}

func readPostsFile(path string) ([]storage.Post, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return []storage.Post{}, nil
	}
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return []storage.Post{}, nil
	}
	var posts []storage.Post
	if err := json.Unmarshal(data, &posts); err != nil {
		return nil, fmt.Errorf("parse posts file %s: %w", path, err)
	}
	return posts, nil
}

// writePostsFileAtomic writes to a temp file in the same directory and
// renames it over the target, so readers never observe a half-written
// file and a crash during write cannot corrupt the existing data.
//
// Compact (non-indented) JSON is deliberate: the import hot path rewrites
// the whole document per batch, and MarshalIndent on a multi-megabyte
// file roughly triples both CPU and bytes written. Human inspection isn't
// a requirement for this machine-owned data file.
func writePostsFileAtomic(path string, posts []storage.Post) error {
	data, err := json.Marshal(posts)
	if err != nil {
		return err
	}
	return atomicWrite(path, data)
}

func writeSnapshotAtomic(path string, snap *Snapshot) error {
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(path, data)
}

func atomicWrite(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// sanitizeFilename keeps request ids (client-supplied strings) safe to
// use as filenames on every OS.
func sanitizeFilename(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" {
		out = "request"
	}
	return out
}
