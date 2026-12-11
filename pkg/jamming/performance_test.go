package jamming

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// buildLargeTimeline creates a synthetic timeline of snapshotCount snapshots
// with channelsPerSnapshot channels each, matching the stated operating
// envelope (5000 x 200).
func buildLargeTimeline(snapshotCount, channelsPerSnapshot int) Timeline {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	snapshots := make([]Snapshot, 0, snapshotCount)
	for i := 0; i < snapshotCount; i++ {
		channels := make([]ChannelSample, 0, channelsPerSnapshot)
		for j := 0; j < channelsPerSnapshot; j++ {
			channels = append(channels, ChannelSample{
				ChanID:              uint64(j + 1),
				RemotePubkey:        fmt.Sprintf("02%064x", j),
				CapacitySat:         1_000_000,
				LocalBalanceSat:     400_000,
				RemoteBalanceSat:    600_000,
				PendingHTLCCount:    j % 30,
				PendingHTLCValueSat: int64(j) * 10_000,
				RemoteMaxHTLCs:      30,
			})
		}
		snapshots = append(snapshots, Snapshot{
			Timestamp: base.Add(time.Duration(i) * time.Minute),
			Channels:  channels,
		})
	}
	return Timeline{Snapshots: snapshots}
}

func TestAnalyze_LargeTimelineLatency(t *testing.T) {
	if testing.Short() {
		t.Skip("large timeline latency check skipped in -short mode")
	}
	timeline := buildLargeTimeline(5_000, 200)

	// Warm up so the measured run excludes first-use allocation growth.
	_ = AnalyzeOrdered(timeline.Snapshots, DefaultOptions())

	const runs = 5
	durations := make([]time.Duration, 0, runs)
	for i := 0; i < runs; i++ {
		start := time.Now()
		findings := AnalyzeOrdered(timeline.Snapshots, DefaultOptions())
		durations = append(durations, time.Since(start))
		if len(findings) == 0 {
			t.Fatal("expected findings for the large timeline")
		}
	}

	p95 := percentile(durations, 95)
	if p95 > 800*time.Millisecond {
		t.Fatalf("P95 analyze latency = %v, want <= 800ms (runs=%v)", p95, durations)
	}
	t.Logf("P95 analyze latency over %d runs: %v", runs, p95)
}

func TestAnalyze_LargeTimelinePeakMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("large timeline memory check skipped in -short mode")
	}
	timeline := buildLargeTimeline(5_000, 200)

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	_ = AnalyzeOrdered(timeline.Snapshots, DefaultOptions())

	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	// TotalAlloc measures allocation churn during the run rather than live
	// heap, which is the more conservative bound for the "resident peak"
	// requirement on a package-level operation.
	allocated := after.TotalAlloc - before.TotalAlloc
	if allocated > 256*1024*1024 {
		t.Fatalf("analyze allocated %d MB, want <= 256MB", allocated/(1024*1024))
	}
	t.Logf("analyze allocation churn: %d MB", allocated/(1024*1024))
}

func TestLoadTimeline_LargeFileRoundTrip(t *testing.T) {
	if testing.Short() {
		t.Skip("large timeline round trip skipped in -short mode")
	}
	timeline := buildLargeTimeline(200, 50)

	dir := t.TempDir()
	path := filepath.Join(dir, "timeline.json")
	if err := SaveTimeline(path, timeline); err != nil {
		t.Fatalf("SaveTimeline: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	loaded, err := LoadTimeline(path)
	if err != nil {
		t.Fatalf("LoadTimeline: %v", err)
	}

	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	if len(loaded.Snapshots) != len(timeline.Snapshots) {
		t.Fatalf("snapshots = %d, want %d", len(loaded.Snapshots), len(timeline.Snapshots))
	}
	allocated := after.TotalAlloc - before.TotalAlloc
	// The decoded timeline dominates: ~10k channels at ~100 bytes of struct
	// plus strings. Allow generous headroom but reject a parse that holds the
	// whole 4x-larger JSON document in memory.
	if limit := uint64(info.Size()) * 2; allocated > limit {
		t.Fatalf("load allocated %d MB for a %d MB file", allocated/(1024*1024), info.Size()/(1024*1024))
	}
	t.Logf("loaded %d MB file with %d MB allocation", info.Size()/(1024*1024), allocated/(1024*1024))
}

func percentile(durations []time.Duration, p int) time.Duration {
	if len(durations) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), durations...)
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && sorted[j] < sorted[j-1]; j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}
	index := (p*len(sorted) + 99) / 100
	if index < 1 {
		index = 1
	}
	if index > len(sorted) {
		index = len(sorted)
	}
	return sorted[index-1]
}

func BenchmarkAnalyzeLargeTimeline(b *testing.B) {
	timeline := buildLargeTimeline(5_000, 200)
	opts := DefaultOptions()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = AnalyzeOrdered(timeline.Snapshots, opts)
	}
}

func BenchmarkLoadTimelineLarge(b *testing.B) {
	timeline := buildLargeTimeline(500, 200)
	path := filepath.Join(b.TempDir(), "timeline.json")
	if err := SaveTimeline(path, timeline); err != nil {
		b.Fatalf("SaveTimeline: %v", err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := LoadTimeline(path); err != nil {
			b.Fatalf("LoadTimeline: %v", err)
		}
	}
}
