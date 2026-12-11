package jamming

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	lngrpc "github.com/0xciph3r/lnaudit/pkg/grpc"
)

func sampleSnapshot(seconds int64, chanIDs ...uint64) Snapshot {
	channels := make([]ChannelSample, 0, len(chanIDs))
	for _, chanID := range chanIDs {
		channels = append(channels, ChannelSample{
			ChanID:              chanID,
			RemotePubkey:        fmt.Sprintf("02chan%04d", chanID),
			CapacitySat:         1_000_000,
			LocalBalanceSat:     400_000,
			RemoteBalanceSat:    600_000,
			PendingHTLCCount:    3,
			PendingHTLCValueSat: 12_000,
			RemoteMaxHTLCs:      30,
		})
	}
	return Snapshot{Timestamp: time.Unix(seconds, 0).UTC(), Channels: channels}
}

func TestSnapshotFromChannels_MapsPendingValue(t *testing.T) {
	snapshot := SnapshotFromChannels(time.Unix(1, 0).UTC(), []lngrpc.Channel{
		{
			ChanID:              42,
			RemotePubkey:        "abc",
			Capacity:            1_000_000,
			LocalBalance:        400_000,
			RemoteBalance:       600_000,
			NumPendingHTLCs:     3,
			PendingHTLCValueSat: 12_000,
			RemoteMaxHTLCs:      30,
		},
	})

	if len(snapshot.Channels) != 1 {
		t.Fatalf("channels = %d, want 1", len(snapshot.Channels))
	}
	if snapshot.Channels[0].PendingHTLCValueSat != 12_000 {
		t.Fatalf("pending value = %d, want 12000", snapshot.Channels[0].PendingHTLCValueSat)
	}
}

func TestAppendSnapshot_CreatesTimelineFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.json")
	snapshot := sampleSnapshot(100, 1)

	if err := AppendSnapshot(path, snapshot); err != nil {
		t.Fatalf("AppendSnapshot error: %v", err)
	}

	loaded, err := LoadTimeline(path)
	if err != nil {
		t.Fatalf("LoadTimeline error: %v", err)
	}
	if len(loaded.Snapshots) != 1 {
		t.Fatalf("snapshots = %d, want 1", len(loaded.Snapshots))
	}
	if !loaded.Snapshots[0].Timestamp.Equal(snapshot.Timestamp) {
		t.Fatalf("timestamp = %v, want %v", loaded.Snapshots[0].Timestamp, snapshot.Timestamp)
	}
}

func TestAppendSnapshot_PreservesAllFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.json")
	snapshot := Snapshot{
		Timestamp: time.Date(2026, 3, 1, 12, 30, 15, 123456789, time.UTC),
		Channels: []ChannelSample{{
			ChanID:              123456789012345,
			RemotePubkey:        "02abcdef",
			CapacitySat:         2_000_000,
			LocalBalanceSat:     900_000,
			RemoteBalanceSat:    1_100_000,
			PendingHTLCCount:    17,
			PendingHTLCValueSat: 500_000,
			RemoteMaxHTLCs:      483,
		}},
	}
	if err := AppendSnapshot(path, snapshot); err != nil {
		t.Fatalf("AppendSnapshot: %v", err)
	}
	loaded, err := LoadTimeline(path)
	if err != nil {
		t.Fatalf("LoadTimeline: %v", err)
	}
	if len(loaded.Snapshots) != 1 || len(loaded.Snapshots[0].Channels) != 1 {
		t.Fatalf("unexpected round trip shape: %+v", loaded)
	}
	got := loaded.Snapshots[0]
	if !got.Timestamp.Equal(snapshot.Timestamp) {
		t.Fatalf("timestamp = %v, want %v", got.Timestamp, snapshot.Timestamp)
	}
	if got.Channels[0] != snapshot.Channels[0] {
		t.Fatalf("channel = %+v, want %+v", got.Channels[0], snapshot.Channels[0])
	}
}

func TestAppendSnapshot_ConcurrentAppendsKeepEverySnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.json")

	const writers = 24
	const perWriter = 5

	var wg sync.WaitGroup
	errs := make(chan error, writers*perWriter)
	for writer := 0; writer < writers; writer++ {
		wg.Add(1)
		go func(writer int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				snapshot := sampleSnapshot(int64(writer*perWriter+i), uint64(writer+1))
				if err := AppendSnapshot(path, snapshot); err != nil {
					errs <- err
					return
				}
			}
		}(writer)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent append failed: %v", err)
	}

	loaded, err := LoadTimeline(path)
	if err != nil {
		t.Fatalf("LoadTimeline: %v", err)
	}
	if len(loaded.Snapshots) != writers*perWriter {
		t.Fatalf("snapshots = %d, want %d", len(loaded.Snapshots), writers*perWriter)
	}

	seen := make(map[string]struct{}, len(loaded.Snapshots))
	for _, snapshot := range loaded.Snapshots {
		key := snapshot.Timestamp.Format(time.RFC3339Nano)
		if _, exists := seen[key]; exists {
			t.Fatalf("duplicate snapshot retained: %s", key)
		}
		seen[key] = struct{}{}
	}
}

func TestLoadTimeline_RecoversTruncatedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "timeline.json")

	for i := 0; i < 3; i++ {
		if err := AppendSnapshot(path, sampleSnapshot(int64(i), 1, 2)); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	// Simulate a writer killed mid-document: drop the final closing bytes.
	truncated := raw[:len(raw)-40]
	if err := os.WriteFile(path, truncated, 0o600); err != nil {
		t.Fatalf("write truncated: %v", err)
	}

	loaded, err := LoadTimeline(path)
	if err != nil {
		t.Fatalf("LoadTimeline on truncated file: %v", err)
	}
	if len(loaded.Snapshots) != 2 {
		t.Fatalf("recovered snapshots = %d, want 2", len(loaded.Snapshots))
	}
}

func TestLoadTimeline_RejectsUnrecoverableFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.json")
	if err := os.WriteFile(path, []byte("this is not json at all"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := LoadTimeline(path); err == nil {
		t.Fatal("expected error for unrecoverable timeline")
	}
}

func TestLoadTimeline_EmptyFileIsEmptyTimeline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.json")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	loaded, err := LoadTimeline(path)
	if err != nil {
		t.Fatalf("LoadTimeline: %v", err)
	}
	if len(loaded.Snapshots) != 0 {
		t.Fatalf("snapshots = %d, want 0", len(loaded.Snapshots))
	}
}

func TestAppendSnapshot_RepairsCorruptTail(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "timeline.json")

	if err := AppendSnapshot(path, sampleSnapshot(1, 1)); err != nil {
		t.Fatalf("first append: %v", err)
	}
	if err := AppendSnapshot(path, sampleSnapshot(2, 1)); err != nil {
		t.Fatalf("second append: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	// Simulate a half-written append: a complete document followed by an
	// unterminated object fragment.
	corrupted := append(append([]byte(nil), raw...), []byte("\n{\"snapshots\":[{\"timestamp\":\"2026-")...)
	if err := os.WriteFile(path, corrupted, 0o600); err != nil {
		t.Fatalf("write corrupt: %v", err)
	}

	if err := AppendSnapshot(path, sampleSnapshot(3, 1)); err != nil {
		t.Fatalf("append over corrupt file: %v", err)
	}

	loaded, err := LoadTimeline(path)
	if err != nil {
		t.Fatalf("LoadTimeline after repair: %v", err)
	}
	if len(loaded.Snapshots) != 3 {
		t.Fatalf("snapshots after repair = %d, want 3", len(loaded.Snapshots))
	}

	if _, err := os.Stat(path + timelineCorruptSuffix); err != nil {
		t.Fatalf("expected corrupt backup to be preserved: %v", err)
	}
	// The repaired file must be valid JSON from end to end.
	repaired, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read repaired: %v", err)
	}
	var roundTrip Timeline
	if err := json.Unmarshal(repaired, &roundTrip); err != nil {
		t.Fatalf("repaired timeline is not valid JSON: %v", err)
	}
	if len(roundTrip.Snapshots) != 3 {
		t.Fatalf("round trip snapshots = %d, want 3", len(roundTrip.Snapshots))
	}
}

func TestTimelineFilePermissionsOwnerOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits are not meaningful on Windows")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "timeline.json")
	if err := AppendSnapshot(path, sampleSnapshot(1, 1)); err != nil {
		t.Fatalf("append: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("mode = %o, want 600", mode)
	}
}

func TestAppendSnapshot_LeavesNoTemporaryFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "timeline.json")
	for i := 0; i < 3; i++ {
		if err := AppendSnapshot(path, sampleSnapshot(int64(i), 1)); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	for _, entry := range entries {
		if entry.Name() == filepath.Base(path) || entry.Name() == filepath.Base(path)+timelineLockSuffix {
			continue
		}
		t.Fatalf("unexpected leftover file: %s", entry.Name())
	}
}

func TestAppendSnapshot_RejectsDirectoryDestination(t *testing.T) {
	dir := t.TempDir()
	err := AppendSnapshot(dir, sampleSnapshot(1, 1))
	if err == nil {
		t.Fatal("expected appending to a directory to fail")
	}
	if !strings.Contains(err.Error(), "directory") {
		t.Fatalf("error should say the destination is a directory: %v", err)
	}
}

func TestAppendSnapshot_SweepsStaleTempFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "timeline.json")
	if err := AppendSnapshot(path, sampleSnapshot(1, 1)); err != nil {
		t.Fatalf("append: %v", err)
	}

	stale := filepath.Join(dir, ".lnaudit-timeline-999999.tmp")
	if err := os.WriteFile(stale, []byte("half written garbage"), 0o600); err != nil {
		t.Fatalf("create stale temp: %v", err)
	}

	if err := AppendSnapshot(path, sampleSnapshot(2, 1)); err != nil {
		t.Fatalf("append after stale temp: %v", err)
	}
	if _, err := os.Stat(stale); err == nil {
		t.Fatal("stale temporary file was not cleaned up")
	}
	loaded, err := LoadTimeline(path)
	if err != nil {
		t.Fatalf("LoadTimeline: %v", err)
	}
	if len(loaded.Snapshots) != 2 {
		t.Fatalf("snapshots = %d, want 2", len(loaded.Snapshots))
	}
}

func TestDecodeTimeline_AcceptsUnknownFields(t *testing.T) {
	raw := []byte(`{"version":2,"snapshots":[{"timestamp":"2026-01-01T00:00:00Z","note":"x","channels":[{"chan_id":1,"extra":true,"capacity_sat":100}]}]}`)
	file := filepath.Join(t.TempDir(), "timeline.json")
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	loaded, err := LoadTimeline(file)
	if err != nil {
		t.Fatalf("LoadTimeline: %v", err)
	}
	if len(loaded.Snapshots) != 1 || loaded.Snapshots[0].Channels[0].ChanID != 1 {
		t.Fatalf("unexpected decode: %+v", loaded)
	}
}

func TestDecodeTimeline_HandlesEscapedStrings(t *testing.T) {
	raw := []byte("{\"snapshots\":[{\"timestamp\":\"2026-01-01T00:00:00Z\",\"channels\":[{\"chan_id\":7,\"remote_pubkey\":\"02\\u00e9\\\"quoted\\\"\"}]}]}")
	file := filepath.Join(t.TempDir(), "timeline.json")
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	loaded, err := LoadTimeline(file)
	if err != nil {
		t.Fatalf("LoadTimeline: %v", err)
	}
	want := "02é\"quoted\""
	if got := loaded.Snapshots[0].Channels[0].RemotePubkey; got != want {
		t.Fatalf("remote pubkey = %q, want %q", got, want)
	}
}
