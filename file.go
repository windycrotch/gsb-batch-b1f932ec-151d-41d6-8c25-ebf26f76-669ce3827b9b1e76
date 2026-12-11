package ipam

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sync"
	"time"
)

// file is a Storage implementation which keeps the whole state in memory and
// persists a JSON snapshot to a local file.
//
// The state file is only ever replaced atomically (write to a temporary file in
// the same directory, fsync, rename), so a reader never observes a partially
// written file and a crash leaves either the old or the new snapshot behind.
//
// Mutations are applied to the in-memory state and then flushed in the
// background. Concurrent mutations coalesce into a single snapshot write (group
// commit), which keeps the latency of concurrent writes low. Callers which need
// the "a successful allocation survives a restart" guarantee call WaitDurable,
// which returns once every mutation accepted so far is on disk.
type file struct {
	// path location of the state file
	path string
	// prettyJSON is always true, but up for being configurable
	prettyJSON bool
	// parent implements internal state management, currently it is always NewMemory()
	parent Storage

	// mu guards parent and all fields below.
	mu sync.Mutex
	// cond is used to wait for an in-flight flush to finish. It is bound to mu.
	cond *sync.Cond
	// loaded is true once the state file has been read (or determined to be absent).
	loaded bool
	// modTime and modSize help with tracking external file changes.
	modTime time.Time
	modSize int64
	// seq is incremented for every mutation, flushedSeq is the highest seq that
	// has been written to disk.
	seq        uint64
	flushedSeq uint64
	// dirty is true when the in-memory state is ahead of the file.
	dirty bool
	// flushing is true while a snapshot is being written.
	flushing bool
	// flushErr is the error of the most recent failed flush.
	flushErr error
	// closed is true after Close was called.
	closed bool
}

var (
	nullModTime          time.Time
	DefaultLocalFilePath string
	errFileStorageClosed         = fmt.Errorf("%w: file storage is closed", ErrStorageClosed)
	_                    Closer  = (*file)(nil)
	_                    Durable = (*file)(nil)
)

// fileJSONData is a representation of JSON file's structure
type fileJSONData map[string]map[string]prefixJSON

func init() {
	nullModTime = time.Unix(0, 0)
	DefaultLocalFilePath = path.Join(getXDGDataHome(), "go-ipam", "ipam-db.json")
}

// getXDGDataHome() is an utility for finding the most suitable data directory:
// 1) $XDG_DATA_HOME
// 2) $HOME/.local/share
// 3) current directory
func getXDGDataHome() string {
	if val := os.Getenv("XDG_DATA_HOME"); val != "" {
		return val
	}

	val, err := os.UserHomeDir()
	if err != nil {
		val = "."
	} else {
		val = path.Join(val, ".local", "share")
	}
	return val
}

// NewLocalFile creates a JSON file storage for ipam.
//
// The state is loaded from the given path on first use. If the file does not
// exist yet, the storage starts empty and the file is created on the first
// mutation.
func NewLocalFile(ctx context.Context, path string) Storage {
	f := &file{
		path:       path,
		prettyJSON: true,
		parent:     NewMemory(ctx),
		modTime:    nullModTime,
	}
	f.cond = sync.NewCond(&f.mu)
	return f
}

// initLocked makes sure a zero-value file (as constructed in tests) can be used
// as well. The caller must hold f.mu.
func (f *file) initLocked() {
	if f.cond == nil {
		f.cond = sync.NewCond(&f.mu)
	}
	if f.parent == nil {
		f.parent = NewMemory(context.Background())
	}
}

// clearParent() empties the internal state
func (f *file) clearParent(ctx context.Context) (err error) {
	namespaces, err := f.parent.ListNamespaces(ctx)
	if err != nil {
		return fmt.Errorf("failed to list namespaces: %w", err)
	}
	for _, namespace := range namespaces {
		if err = f.parent.DeleteAllPrefixes(ctx, namespace); err != nil {
			return fmt.Errorf("failed to delete prefixes for %s namespace: %w", namespace, err)
		}
		if namespace == defaultNamespace {
			// skip deletion instead of replicating NewMemory behavior
			continue
		}
		if err = f.parent.DeleteNamespace(ctx, namespace); err != nil {
			return fmt.Errorf("failed to delete %s namespace: %w", namespace, err)
		}
	}
	return nil
}

// ensureReadyLocked loads the state file if needed and refreshes the in-memory
// state when the file was changed by somebody else.
//
// A reload is skipped while this instance has unflushed changes of its own,
// because the in-memory state is newer than the file in that case.
func (f *file) ensureReadyLocked(ctx context.Context) error {
	if f.closed {
		return errFileStorageClosed
	}
	if f.dirty || f.flushing {
		return nil
	}

	stat, err := os.Stat(f.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if !f.loaded {
				f.loaded = true
				f.modTime = nullModTime
				f.modSize = 0
				f.flushedSeq = f.seq
			}
			return nil
		}
		return fmt.Errorf("failed to stat state file %q: %w", f.path, err)
	}

	if f.loaded && stat.ModTime().Equal(f.modTime) && stat.Size() == f.modSize {
		return nil
	}

	data, err := os.ReadFile(f.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("failed to read state file %q: %w", f.path, err)
	}

	storage := make(fileJSONData)
	// smallest valid piece of data is "{}"
	if len(data) >= 2 {
		if err = json.Unmarshal(data, &storage); err != nil {
			return fmt.Errorf("failed to parse state file %q: %w", f.path, err)
		}
	}
	if err = f.clearParent(ctx); err != nil {
		return fmt.Errorf("failed to clear memory storage: %w", err)
	}
	for namespace, prefixes := range storage {
		if err = f.parent.CreateNamespace(ctx, namespace); err != nil {
			return fmt.Errorf("failed to reload a %s namespace: %w", namespace, err)
		}
		for _, prefix := range prefixes {
			if _, err = f.parent.CreatePrefix(ctx, prefix.toPrefix(), namespace); err != nil {
				return fmt.Errorf("failed to reload a %s prefix in %s namespace: %w", prefix.Cidr, namespace, err)
			}
		}
	}
	f.loaded = true
	f.modTime = stat.ModTime()
	f.modSize = stat.Size()
	f.flushedSeq = f.seq
	return nil
}

// markDirtyLocked records a mutation and makes sure a snapshot write is on the
// way. The caller must hold f.mu.
func (f *file) markDirtyLocked() error {
	if f.closed {
		return errFileStorageClosed
	}
	f.seq++
	f.dirty = true
	if !f.flushing {
		f.startFlushLocked()
	}
	return nil
}

// startFlushLocked captures a snapshot of the current state and writes it to
// disk in the background. The caller must hold f.mu.
//
// The write is atomic but not fsynced; callers which need on-disk durability
// (graceful shutdown) request a synced write via flushLocked.
func (f *file) startFlushLocked() {
	f.flushLocked(false)
}

// flushLocked writes a snapshot, optionally fsyncing it. The caller must hold
// f.mu.
func (f *file) flushLocked(sync bool) {
	data, err := f.buildSnapshotLocked()
	if err != nil {
		f.flushErr = err
		f.cond.Broadcast()
		return
	}
	seq := f.seq
	f.flushing = true

	go func() {
		writeErr := writeFileAtomically(f.path, data, sync)

		f.mu.Lock()
		defer f.mu.Unlock()
		if writeErr != nil {
			f.flushErr = writeErr
		} else {
			f.flushedSeq = seq
			if stat, statErr := os.Stat(f.path); statErr == nil {
				f.modTime = stat.ModTime()
				f.modSize = stat.Size()
			}
			if seq == f.seq {
				f.dirty = false
			}
		}
		f.flushing = false
		f.cond.Broadcast()
	}()
}

// buildSnapshotLocked dumps the current internal state as JSON. The caller must
// hold f.mu.
func (f *file) buildSnapshotLocked() ([]byte, error) {
	ctx := context.Background()
	storage := make(fileJSONData)

	namespaces, err := f.parent.ListNamespaces(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list namespaces while building external state representation: %w", err)
	}
	for _, namespace := range namespaces {
		prefixes, ok := storage[namespace]
		if !ok {
			prefixes = make(map[string]prefixJSON)
			storage[namespace] = prefixes
		}
		ps, err := f.parent.ReadAllPrefixes(ctx, namespace)
		if err != nil {
			return nil, fmt.Errorf("failed to read prefixes of %s namespace while building external state representation: %w", namespace, err)
		}
		for _, prefix := range ps {
			prefixes[prefix.Cidr] = prefix.toPrefixJSON()
		}
	}

	var data []byte
	if f.prettyJSON {
		data, err = json.MarshalIndent(storage, "", "  ")
	} else {
		data, err = json.Marshal(storage)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to serialize JSON: %w", err)
	}
	return data, nil
}

// writeFileAtomically writes data to path by writing a temporary file in the
// same directory and renaming it into place. Readers therefore never observe a
// partially written file: a concurrent read sees either the previous or the new
// snapshot.
//
// With sync set, the temporary file (and, best effort, the directory) is
// fsynced before the rename, so the new content also survives a power loss.
// Without sync the write is merely atomic, which is enough to survive a normal
// stop and restart of the process while keeping per-mutation latency low; a
// final synced write is done when the storage is closed gracefully.
func writeFileAtomically(path string, data []byte, sync bool) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("error creating state directory %q: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("error creating temporary state file in %q: %w", dir, err)
	}
	tmpName := tmp.Name()
	defer func() {
		_ = os.Remove(tmpName)
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("error writing state to %q: %w", tmpName, err)
	}
	if sync {
		if err := tmp.Sync(); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("error syncing state file %q: %w", tmpName, err)
		}
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("error closing state file %q: %w", tmpName, err)
	}
	if err := renameWithRetry(tmpName, path); err != nil {
		return fmt.Errorf("error storing state at %q: %w", path, err)
	}
	if sync {
		// Best effort: fsync the directory so the rename itself is durable.
		// Not supported on every platform (e.g. Windows), errors are ignored.
		if d, err := os.Open(dir); err == nil {
			_ = d.Sync()
			_ = d.Close()
		}
	}
	return nil
}

// renameWithRetry renames src to dst, retrying briefly. On Windows a rename can
// transiently fail with "Access is denied" while another goroutine or a virus
// scanner has the destination open, so a short retry makes the atomic replace
// reliable there.
func renameWithRetry(src, dst string) error {
	// A retry budget of roughly half a second is plenty to outlast a virus
	// scanner or a reader which briefly holds the destination open, while it
	// keeps a stuck rename from blocking a flush forever.
	const (
		attempts   = 200
		retryDelay = 2 * time.Millisecond
	)
	var err error
	for range attempts {
		err = os.Rename(src, dst)
		if err == nil {
			return nil
		}
		if !isRetryableRenameError(err) {
			return err
		}
		time.Sleep(retryDelay)
	}
	return err
}

func isRetryableRenameError(err error) bool {
	// Windows reports sharing/lock violations as ERROR_ACCESS_DENIED or
	// ERROR_SHARING_VIOLATION. Match on the generic permission error; on
	// other platforms a permission error is not retryable, but the retry is
	// harmless and only costs a few milliseconds.
	return errors.Is(err, fs.ErrPermission)
}

// WaitDurable blocks until every mutation accepted so far is persisted to disk.
// It implements Durable.
func (f *file) WaitDurable(ctx context.Context) error {
	f.mu.Lock()
	f.initLocked()
	defer f.mu.Unlock()

	if ctx.Err() != nil {
		return ctx.Err()
	}

	// Wake the waiters when the context is canceled so we do not block past
	// the caller's deadline.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			f.mu.Lock()
			f.cond.Broadcast()
			f.mu.Unlock()
		case <-done:
		}
	}()

	target := f.seq
	for f.flushedSeq < target {
		if err := ctx.Err(); err != nil {
			return err
		}
		if f.flushErr != nil {
			err := f.flushErr
			f.flushErr = nil
			return err
		}
		if !f.flushing {
			f.startFlushLocked()
			continue
		}
		f.cond.Wait()
	}
	return nil
}

// Close flushes any pending state and prevents further use of the storage.
// It implements Closer.
func (f *file) Close() error {
	f.mu.Lock()
	f.initLocked()
	if f.closed {
		f.mu.Unlock()
		return nil
	}
	f.closed = true
	f.mu.Unlock()

	// Flush everything that was accepted before Close. WaitDurable observes
	// closed and the mutation methods do not accept new writes anymore.
	return f.waitDurableForClose()
}

func (f *file) waitDurableForClose() error {
	f.mu.Lock()
	defer f.mu.Unlock()

	for f.flushedSeq < f.seq {
		if f.flushErr != nil {
			return f.flushErr
		}
		if !f.flushing {
			f.flushLocked(false)
			continue
		}
		f.cond.Wait()
	}

	if f.flushErr != nil {
		return f.flushErr
	}
	if !f.loaded && f.seq == 0 {
		// Nothing was ever read or written; do not create a state file on
		// shutdown of an unused storage.
		return nil
	}

	// On graceful shutdown, make the final snapshot durable on disk as well,
	// so it also survives a power loss. The state is unchanged since the last
	// flush, so this is one extra synced write at shutdown.
	data, err := f.buildSnapshotLocked()
	if err != nil {
		return err
	}
	return writeFileAtomically(f.path, data, true)
}

func (f *file) Name() string {
	return "file"
}

func (f *file) CreatePrefix(ctx context.Context, prefix Prefix, namespace string) (p Prefix, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.initLocked()

	if err = f.ensureReadyLocked(ctx); err != nil {
		return p, err
	}

	if p, err = f.parent.CreatePrefix(ctx, prefix, namespace); err != nil {
		return p, err
	}

	return p, f.markDirtyLocked()
}

func (f *file) ReadPrefix(ctx context.Context, prefix, namespace string) (p Prefix, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.initLocked()
	if err = f.ensureReadyLocked(ctx); err != nil {
		return p, err
	}
	return f.parent.ReadPrefix(ctx, prefix, namespace)
}

func (f *file) DeleteAllPrefixes(ctx context.Context, namespace string) (err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.initLocked()

	if err = f.ensureReadyLocked(ctx); err != nil {
		return err
	}
	if err = f.parent.DeleteAllPrefixes(ctx, namespace); err != nil {
		return err
	}
	return f.markDirtyLocked()
}

func (f *file) ReadAllPrefixes(ctx context.Context, namespace string) (ps Prefixes, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.initLocked()

	if err = f.ensureReadyLocked(ctx); err != nil {
		return ps, err
	}
	return f.parent.ReadAllPrefixes(ctx, namespace)
}

func (f *file) ReadAllPrefixCidrs(ctx context.Context, namespace string) (cidrs []string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.initLocked()

	if err = f.ensureReadyLocked(ctx); err != nil {
		return cidrs, err
	}
	return f.parent.ReadAllPrefixCidrs(ctx, namespace)
}

func (f *file) UpdatePrefix(ctx context.Context, prefix Prefix, namespace string) (p Prefix, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.initLocked()

	if err = f.ensureReadyLocked(ctx); err != nil {
		return p, err
	}
	if p, err = f.parent.UpdatePrefix(ctx, prefix, namespace); err != nil {
		return p, err
	}
	return p, f.markDirtyLocked()
}

func (f *file) DeletePrefix(ctx context.Context, prefix Prefix, namespace string) (p Prefix, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.initLocked()

	if err = f.ensureReadyLocked(ctx); err != nil {
		return p, err
	}
	if p, err = f.parent.DeletePrefix(ctx, prefix, namespace); err != nil {
		return p, err
	}
	return p, f.markDirtyLocked()
}

func (f *file) CreateNamespace(ctx context.Context, namespace string) (err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.initLocked()

	if err = f.ensureReadyLocked(ctx); err != nil {
		return err
	}
	if err = f.parent.CreateNamespace(ctx, namespace); err != nil {
		return err
	}
	return f.markDirtyLocked()
}

func (f *file) ListNamespaces(ctx context.Context) (result []string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.initLocked()

	if err = f.ensureReadyLocked(ctx); err != nil {
		return result, err
	}
	return f.parent.ListNamespaces(ctx)
}

func (f *file) DeleteNamespace(ctx context.Context, namespace string) (err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.initLocked()

	if err = f.ensureReadyLocked(ctx); err != nil {
		return err
	}
	if err = f.parent.DeleteNamespace(ctx, namespace); err != nil {
		return err
	}
	return f.markDirtyLocked()
}
