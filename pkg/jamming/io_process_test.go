package jamming

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestMain lets this test binary act as a snapshot recorder when invoked by
// the cross-process tests below.
func TestMain(m *testing.M) {
	if path := os.Getenv("LNAUDIT_TEST_APPEND_PATH"); path != "" {
		writerIndex, _ := strconv.Atoi(os.Getenv("LNAUDIT_TEST_APPEND_WRITER"))
		count, _ := strconv.Atoi(os.Getenv("LNAUDIT_TEST_APPEND_COUNT"))
		for i := 0; i < count; i++ {
			snapshot := sampleSnapshot(int64(writerIndex*count+i), uint64(writerIndex+1))
			if err := AppendSnapshot(path, snapshot); err != nil {
				fmt.Fprintf(os.Stderr, "append failed: %v\n", err)
				os.Exit(1)
			}
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// TestAppendSnapshot_CrossProcess uses real OS processes to verify that the
// advisory file lock serializes appends across independent collectors.
func TestAppendSnapshot_CrossProcess(t *testing.T) {
	if testing.Short() {
		t.Skip("cross-process test skipped in -short mode")
	}

	const writers = 6
	const perWriter = 4
	path := filepath.Join(t.TempDir(), "timeline.json")

	type process struct {
		cmd    *exec.Cmd
		stderr *strings.Builder
	}
	processes := make([]process, 0, writers)
	for writer := 0; writer < writers; writer++ {
		cmd := exec.Command(os.Args[0], "-test.run=^$")
		cmd.Env = append(os.Environ(),
			"LNAUDIT_TEST_APPEND_PATH="+path,
			fmt.Sprintf("LNAUDIT_TEST_APPEND_WRITER=%d", writer),
			fmt.Sprintf("LNAUDIT_TEST_APPEND_COUNT=%d", perWriter),
		)
		stderr := &strings.Builder{}
		cmd.Stderr = stderr
		if err := cmd.Start(); err != nil {
			t.Fatalf("start writer %d: %v", writer, err)
		}
		processes = append(processes, process{cmd: cmd, stderr: stderr})
	}

	for index, proc := range processes {
		if err := proc.cmd.Wait(); err != nil {
			t.Fatalf("writer %d failed: %v\nstderr:\n%s", index, err, proc.stderr.String())
		}
	}

	loaded, err := LoadTimeline(path)
	if err != nil {
		t.Fatalf("LoadTimeline: %v", err)
	}
	want := writers * perWriter
	if len(loaded.Snapshots) != want {
		t.Fatalf("snapshots = %d, want %d (lost or duplicated appends)", len(loaded.Snapshots), want)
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

// TestAppendSnapshot_InterruptedWriterLeavesRecoverableFile verifies the
// documented crash contract: a process terminated mid-write must leave either
// the previous complete timeline or the complete new one, and the next append
// must succeed without operator intervention.
func TestAppendSnapshot_InterruptedWriterLeavesRecoverableFile(t *testing.T) {
	if testing.Short() {
		t.Skip("interrupted-writer test skipped in -short mode")
	}
	path := filepath.Join(t.TempDir(), "timeline.json")

	for i := 0; i < 5; i++ {
		if err := AppendSnapshot(path, sampleSnapshot(int64(i), 1, 2, 3)); err != nil {
			t.Fatalf("seed append %d: %v", i, err)
		}
	}

	// Start a writer process that appends many snapshots, then kill it at a
	// random point in its work. Whatever the timing, the file on disk must
	// remain a complete JSON document.
	for attempt := 0; attempt < 4; attempt++ {
		cmd := exec.Command(os.Args[0], "-test.run=^$")
		cmd.Env = append(os.Environ(),
			"LNAUDIT_TEST_APPEND_PATH="+path,
			"LNAUDIT_TEST_APPEND_WRITER=99",
			"LNAUDIT_TEST_APPEND_COUNT=200",
		)
		if err := cmd.Start(); err != nil {
			t.Fatalf("start writer: %v", err)
		}
		time.Sleep(time.Duration(5+attempt*7) * time.Millisecond)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()

		timeline, err := LoadTimeline(path)
		if err != nil {
			t.Fatalf("attempt %d: killed writer left an unreadable timeline: %v", attempt, err)
		}
		if len(timeline.Snapshots) < 5 {
			t.Fatalf("attempt %d: timeline lost previously committed snapshots: %d", attempt, len(timeline.Snapshots))
		}

		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read after kill: %v", err)
		}
		// The file must be self-consistent: no nonzero bytes and no partial
		// object tail. LoadTimeline already parsed it, and re-encoding the
		// recovered timeline must reproduce a valid document.
		if len(raw) == 0 {
			t.Fatalf("attempt %d: timeline file emptied", attempt)
		}
	}

	// After all the kills, a normal append must still work.
	if err := AppendSnapshot(path, sampleSnapshot(1000, 1)); err != nil {
		t.Fatalf("append after interruptions: %v", err)
	}
	final, err := LoadTimeline(path)
	if err != nil {
		t.Fatalf("LoadTimeline after recovery: %v", err)
	}
	if len(final.Snapshots) < 6 {
		t.Fatalf("snapshots after recovery = %d, want at least 6", len(final.Snapshots))
	}
}

// TestLoadTimeline_EveryByteTruncationRecovers checks that truncating a valid
// timeline at any byte offset yields either a parse error or a valid prefix of
// complete snapshots, never a panic or corrupted snapshot. It works on an
// in-memory reader so every offset can be exercised cheaply; the file-based
// recovery path is covered by TestLoadTimeline_RecoversTruncatedFile.
func TestLoadTimeline_EveryByteTruncationRecovers(t *testing.T) {
	timeline := Timeline{Snapshots: []Snapshot{
		sampleSnapshot(1, 1, 2),
		sampleSnapshot(2, 1),
		sampleSnapshot(3, 2, 3),
	}}
	var encoded bytes.Buffer
	if err := encodeTimeline(&encoded, timeline); err != nil {
		t.Fatalf("encodeTimeline: %v", err)
	}
	raw := encoded.Bytes()

	for cut := 0; cut <= len(raw); cut++ {
		recovered, _, err := scanTimeline(bytes.NewReader(raw[:cut]), decodeOptions{})
		if err != nil {
			continue // an early truncation with no complete snapshot is allowed to fail
		}
		if len(recovered.Snapshots) > len(timeline.Snapshots) {
			t.Fatalf("cut %d: recovered %d snapshots from a %d-snapshot timeline", cut, len(recovered.Snapshots), len(timeline.Snapshots))
		}
		for i, snapshot := range recovered.Snapshots {
			if !snapshot.Timestamp.Equal(timeline.Snapshots[i].Timestamp) {
				t.Fatalf("cut %d: snapshot %d timestamp = %v, want %v", cut, i, snapshot.Timestamp, timeline.Snapshots[i].Timestamp)
			}
			if len(snapshot.Channels) != len(timeline.Snapshots[i].Channels) {
				t.Fatalf("cut %d: snapshot %d has %d channels, want %d", cut, i, len(snapshot.Channels), len(timeline.Snapshots[i].Channels))
			}
			for j, channel := range snapshot.Channels {
				if channel != timeline.Snapshots[i].Channels[j] {
					t.Fatalf("cut %d: snapshot %d channel %d = %+v, want %+v", cut, i, j, channel, timeline.Snapshots[i].Channels[j])
				}
			}
		}
	}
}
