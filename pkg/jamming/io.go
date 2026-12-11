package jamming

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	lngrpc "github.com/0xciph3r/lnaudit/pkg/grpc"
)

const (
	// timelineFileMode keeps timeline data readable and writable by the
	// owning user only; collectors can record channel state containing peer
	// identity and balance information.
	timelineFileMode os.FileMode = 0o600

	timelineTempPattern   = ".lnaudit-timeline-*.tmp"
	timelineLockSuffix    = ".lock"
	timelineCorruptSuffix = ".corrupt"

	// renameAttempts/renameDelay bound retries when replacing a timeline
	// file. On Windows a concurrent reader can briefly hold the destination
	// open, which makes the rename fail with a sharing violation. Retrying
	// for a few seconds covers that window without stalling a collector.
	renameAttempts = 200
	renameDelay    = 5 * time.Millisecond
)

// timelineAppendMu serializes appends inside a single process. Advisory file
// locks provide the cross-process guarantee; this mutex additionally covers
// goroutines and filesystems where advisory locks are silently ignored.
var timelineAppendMu sync.Mutex

// SnapshotFromChannels maps a live channel list into a jamming analysis snapshot.
func SnapshotFromChannels(ts time.Time, channels []lngrpc.Channel) Snapshot {
	samples := make([]ChannelSample, 0, len(channels))
	for _, ch := range channels {
		samples = append(samples, ChannelSample{
			ChanID:              ch.ChanID,
			RemotePubkey:        ch.RemotePubkey,
			CapacitySat:         ch.Capacity,
			LocalBalanceSat:     ch.LocalBalance,
			RemoteBalanceSat:    ch.RemoteBalance,
			PendingHTLCCount:    ch.NumPendingHTLCs,
			PendingHTLCValueSat: ch.PendingHTLCValueSat,
			RemoteMaxHTLCs:      ch.RemoteMaxHTLCs,
		})
	}
	sort.Slice(samples, func(i, j int) bool {
		return samples[i].ChanID < samples[j].ChanID
	})
	return Snapshot{
		Timestamp: ts.UTC(),
		Channels:  samples,
	}
}

// RecordSnapshot fetches channels from a live LND client and converts them to a snapshot.
func RecordSnapshot(client lngrpc.LndClient, now time.Time) (Snapshot, error) {
	channels, err := client.ListChannels()
	if err != nil {
		return Snapshot{}, fmt.Errorf("record snapshot: %w", err)
	}
	return SnapshotFromChannels(now, channels), nil
}

// LoadTimeline reads a timeline JSON file from disk.
//
// A timeline left truncated by an interrupted writer is recovered: every
// snapshot that is complete in the file is returned and the trailing partial
// data is ignored. Only a file with no recoverable snapshot is an error.
// Decoding is streamed, so memory use follows the decoded timeline rather than
// its textual encoding.
func LoadTimeline(path string) (Timeline, error) {
	file, err := os.Open(path)
	if err != nil {
		return Timeline{}, fmt.Errorf("read timeline %s: %w", path, err)
	}
	defer file.Close()

	timeline, _, decodeErr := scanTimeline(file, decodeOptions{})
	if decodeErr != nil && len(timeline.Snapshots) == 0 {
		return Timeline{}, fmt.Errorf("decode timeline %s: %w", path, decodeErr)
	}
	return timeline, nil
}

// LoadTimelineOrdered is LoadTimeline that also reports whether the snapshots
// are already in strictly increasing timestamp order with no duplicates. When
// ordered is true the analyzer can skip its sort/dedup pass.
func LoadTimelineOrdered(path string) (Timeline, bool, error) {
	timeline, err := LoadTimeline(path)
	if err != nil {
		return Timeline{}, false, err
	}
	return timeline, isCanonical(timeline.Snapshots), nil
}

var errOutOfOrder = errors.New("timeline snapshots are not in timestamp order")

// AnalyzeFile analyzes a timeline file without materializing it.
//
// This is the recommended entry point for the analyze command: snapshots are
// decoded one at a time and folded straight into the per-channel streak state,
// so memory use is O(distinct channels) and independent of how many samples
// the file contains.
//
// Snapshots that share a timestamp are collapsed into one observation.
// Timelines whose snapshots are not in timestamp order are re-read and
// canonicalized in memory, which keeps ordering semantics identical to
// Analyze at the cost of materializing only that (rare) case.
//
// A timeline left truncated by an interrupted writer is analyzed from its
// complete prefix rather than rejected.
func AnalyzeFile(path string, opts Options) ([]Finding, int, error) {
	findings, count, err := streamAnalyzeFile(path, opts)
	if err == nil {
		return findings, count, nil
	}
	if !errors.Is(err, errOutOfOrder) {
		return nil, 0, err
	}

	// Out-of-order timeline: canonicalize in memory. This keeps ordering
	// semantics identical to Analyze.
	timeline, loadErr := LoadTimeline(path)
	if loadErr != nil {
		return nil, 0, loadErr
	}
	canonical := canonicalSnapshots(timeline.Snapshots)
	return analyzeCanonical(canonical, normalizeOptions(opts)), len(canonical), nil
}

// streamAnalyzeFile folds a timeline while decoding it. It returns
// errOutOfOrder when a snapshot arrives earlier than the previous one, so the
// caller can fall back to the full canonicalization path.
func streamAnalyzeFile(path string, opts Options) ([]Finding, int, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, 0, fmt.Errorf("read timeline %s: %w", path, err)
	}
	defer file.Close()

	accumulator := newUnfolding(opts)
	collapser := &snapshotCollapser{add: accumulator.addAt}

	_, _, decodeErr := scanTimeline(file, decodeOptions{
		skipPubkey: true,
		visit: func(channels []ChannelSample, timestamp time.Time) error {
			if len(channels) == 0 {
				// An empty snapshot is a sampling point: it advances the
				// index so no channel's streak bridges across it.
				collapser.markEmpty(timestamp)
				return nil
			}
			collapser.visit(channels, timestamp)
			return nil
		},
	})
	if collapser.outOfOrder {
		return nil, 0, errOutOfOrder
	}
	collapser.finish()

	count := collapser.total()
	if decodeErr != nil {
		if count == 0 {
			return nil, 0, fmt.Errorf("decode timeline %s: %w", path, decodeErr)
		}
		// Truncated but recoverable: analyze the complete prefix.
	}
	return accumulator.findings(), count, nil
}

// snapshotCollapser folds snapshots into the accumulator, merging snapshots
// that share a timestamp into a single sampling point.
//
// It never retains channel data beyond a call: the decoded channel slice may
// be reused by the scanner, so each snapshot's channels are folded into the
// accumulator immediately. Merging is safe because the accumulator drops rows
// for a channel it has already observed at the same index.
type snapshotCollapser struct {
	add         func(snapshotIndex int, channels []ChannelSample)
	pendingTime time.Time
	started     bool
	index       int
	emitted     int
	outOfOrder  bool
}

func (c *snapshotCollapser) visit(channels []ChannelSample, timestamp time.Time) {
	if c.outOfOrder {
		return
	}
	if !c.started {
		c.started = true
		c.pendingTime = timestamp
		c.add(c.index, channels)
		return
	}
	if timestamp.Equal(c.pendingTime) {
		c.add(c.index, channels)
		return
	}
	if timestamp.Before(c.pendingTime) {
		c.outOfOrder = true
		return
	}
	c.index++
	c.pendingTime = timestamp
	c.add(c.index, channels)
}

// markEmpty records a distinct sampling point that listed no channels.
func (c *snapshotCollapser) markEmpty(timestamp time.Time) {
	if c.outOfOrder {
		return
	}
	if !c.started {
		c.started = true
		c.pendingTime = timestamp
		return
	}
	if timestamp.Equal(c.pendingTime) {
		return
	}
	if timestamp.Before(c.pendingTime) {
		c.outOfOrder = true
		return
	}
	c.index++
	c.pendingTime = timestamp
}

// finish flushes the last sampling point's accounting.
func (c *snapshotCollapser) finish() {
	if c.started {
		c.emitted = c.index + 1
	}
}

// total returns the number of distinct sampling points visited.
func (c *snapshotCollapser) total() int {
	return c.emitted
}

// SaveTimeline writes a timeline JSON file to disk with secure permissions.
//
// The write is atomic: the encoded timeline is written to a temporary file in
// the same directory and renamed into place, so a reader (or a process killed
// mid-write) never observes a partially written timeline. Encoding is streamed
// straight into the temporary file so large timelines do not require a second
// in-memory copy of the JSON document.
func SaveTimeline(path string, timeline Timeline) error {
	err := writeFileAtomic(path, func(w io.Writer) error {
		return encodeTimeline(w, timeline)
	})
	if err != nil {
		return fmt.Errorf("write timeline %s: %w", path, err)
	}
	return nil
}

// AppendSnapshot appends a snapshot to a timeline file, creating the file when
// missing.
//
// Appends are safe against concurrent collectors and against interruption:
//
//   - A per-file advisory lock (plus an in-process mutex) serializes the
//     read-modify-write cycle, so every concurrent appended snapshot is kept
//     exactly once.
//   - The new timeline is written atomically (temporary file + rename), so an
//     interrupted process leaves either the previous complete timeline or the
//     complete new timeline, never a half-written JSON document.
//   - A timeline left corrupt by an older or interrupted writer is repaired:
//     every complete snapshot is recovered, the unparsable bytes are preserved
//     in <path>.corrupt, and the new snapshot is appended instead of failing.
func AppendSnapshot(path string, snapshot Snapshot) error {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("record snapshot to %s: resolve path: %w", path, err)
	}

	timelineAppendMu.Lock()
	defer timelineAppendMu.Unlock()

	lock, err := acquireFileLock(absPath + timelineLockSuffix)
	if err != nil {
		return fmt.Errorf("record snapshot to %s: lock timeline: %w", path, err)
	}
	defer lock.release()

	// A process killed between creating its temporary file and renaming it
	// leaves the temporary file behind. Only one writer can hold the lock, so
	// sweeping now is safe: no peer is mid-write.
	sweepStaleTemporaryFiles(filepath.Dir(absPath))

	timeline, corrupt, err := readTimelineForAppend(absPath)
	if err != nil {
		return fmt.Errorf("record snapshot to %s: %w", path, err)
	}
	if corrupt {
		// Preserve the bytes that could not be parsed before repairing the
		// file. The backup is best effort: failing to write it must not stop
		// the collector from recording new snapshots.
		_ = copyFile(absPath, absPath+timelineCorruptSuffix)
	}

	timeline.Snapshots = append(timeline.Snapshots, snapshot)
	if err := SaveTimeline(absPath, timeline); err != nil {
		return fmt.Errorf("record snapshot to %s: %w", path, err)
	}
	return nil
}

// readTimelineForAppend reads the current timeline and reports whether the
// document had to be recovered from a partially written file. A missing file
// yields an empty timeline and no error.
func readTimelineForAppend(path string) (Timeline, bool, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return Timeline{}, false, nil
	}
	if err != nil {
		return Timeline{}, false, fmt.Errorf("read timeline: %w", err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return Timeline{}, false, fmt.Errorf("stat timeline: %w", err)
	}
	if info.IsDir() {
		return Timeline{}, false, fmt.Errorf("timeline path %s is a directory", path)
	}
	if !info.Mode().IsRegular() {
		return Timeline{}, false, fmt.Errorf("timeline path %s is not a regular file", path)
	}

	timeline, complete, decodeErr := scanTimeline(file, decodeOptions{})
	if decodeErr == nil && complete {
		return timeline, false, nil
	}
	return timeline, true, nil
}

// sweepStaleTemporaryFiles removes temporary files left by writers that were
// killed before they could rename their output into place.
func sweepStaleTemporaryFiles(dir string) {
	matches, err := filepath.Glob(filepath.Join(dir, timelineTempPattern))
	if err != nil {
		return
	}
	for _, match := range matches {
		_ = os.Remove(match)
	}
}

func copyFile(src, dst string) error {
	source, err := os.Open(src)
	if err != nil {
		return err
	}
	defer source.Close()

	return writeFileAtomic(dst, func(w io.Writer) error {
		_, copyErr := io.Copy(w, source)
		return copyErr
	})
}

// writeFileAtomic writes path by way of a temporary file in the same directory
// followed by an atomic rename. The file mode is restricted to the owner.
func writeFileAtomic(path string, write func(io.Writer) error) error {
	dir := filepath.Dir(path)
	temp, err := os.CreateTemp(dir, timelineTempPattern)
	if err != nil {
		return fmt.Errorf("create temporary file in %s: %w", dir, err)
	}
	tempName := temp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = temp.Close()
			_ = os.Remove(tempName)
		}
	}()

	if err := temp.Chmod(timelineFileMode); err != nil {
		return fmt.Errorf("set permissions on %s: %w", tempName, err)
	}
	if err := write(temp); err != nil {
		return fmt.Errorf("write temporary file %s: %w", tempName, err)
	}
	if err := temp.Sync(); err != nil {
		return fmt.Errorf("sync temporary file %s: %w", tempName, err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close temporary file %s: %w", tempName, err)
	}

	if err := renameWithRetry(tempName, path); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	committed = true

	// Re-apply the mode in case the destination previously had wider
	// permissions (rename keeps the temporary file's mode, but chmod also
	// normalizes platform-specific attributes).
	_ = os.Chmod(path, timelineFileMode)
	syncDir(dir)
	return nil
}

func renameWithRetry(oldPath, newPath string) error {
	var err error
	for attempt := 0; attempt < renameAttempts; attempt++ {
		err = os.Rename(oldPath, newPath)
		if err == nil {
			return nil
		}
		if !isRetryableRenameError(err) {
			return err
		}
		time.Sleep(renameDelay)
	}
	return err
}

func syncDir(dir string) {
	handle, err := os.Open(dir)
	if err != nil {
		return
	}
	defer handle.Close()
	_ = handle.Sync()
}
