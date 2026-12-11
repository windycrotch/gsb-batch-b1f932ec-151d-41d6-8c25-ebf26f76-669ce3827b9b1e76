package jamming

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// TestEndToEndLargeTimeline measures the analyze-command path for a timeline
// at the stated operating envelope: 5000 snapshots x 200 channels. The
// streaming analyzer is expected to keep both latency and memory well inside
// the published budgets (P95 <= 800ms, peak <= 256MB).
func TestEndToEndLargeTimeline(t *testing.T) {
	if testing.Short() {
		t.Skip("end-to-end large timeline check skipped in -short mode")
	}
	timeline := buildLargeTimeline(5_000, 200)
	path := filepath.Join(t.TempDir(), "timeline.json")
	if err := SaveTimeline(path, timeline); err != nil {
		t.Fatalf("SaveTimeline: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	t.Logf("timeline file: %d MB", info.Size()/(1024*1024))

	timeline = Timeline{} // drop the in-memory fixture before measuring

	const runs = 5
	durations := make([]time.Duration, 0, runs)
	var maxAlloc uint64
	var findings int
	var samples int

	for i := 0; i < runs; i++ {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)

		start := time.Now()
		got, count, err := AnalyzeFile(path, DefaultOptions())
		durations = append(durations, time.Since(start))
		if err != nil {
			t.Fatalf("AnalyzeFile: %v", err)
		}

		runtime.ReadMemStats(&after)
		if allocated := after.TotalAlloc - before.TotalAlloc; allocated > maxAlloc {
			maxAlloc = allocated
		}
		findings = len(got)
		samples = count
	}

	p95 := percentile(durations, 95)
	t.Logf("runs=%v p95=%v peak_alloc=%dMB findings=%d samples=%d",
		durations, p95, maxAlloc/(1024*1024), findings, samples)

	if p95 > 800*time.Millisecond {
		t.Fatalf("P95 analyze latency = %v, want <= 800ms", p95)
	}
	if maxAlloc > 256*1024*1024 {
		t.Fatalf("peak allocation = %d MB, want <= 256MB", maxAlloc/(1024*1024))
	}
	if samples != 5_000 {
		t.Fatalf("samples = %d, want 5000", samples)
	}
	if findings == 0 {
		t.Fatal("expected findings for the synthetic timeline")
	}
}

// TestEndToEndMediumTimeline checks the same path on a smaller timeline so the
// envelope is exercised in every full test run.
func TestEndToEndMediumTimeline(t *testing.T) {
	if testing.Short() {
		t.Skip("end-to-end timeline check skipped in -short mode")
	}
	path := filepath.Join(t.TempDir(), "timeline.json")
	if err := SaveTimeline(path, buildLargeTimeline(1_000, 200)); err != nil {
		t.Fatalf("SaveTimeline: %v", err)
	}

	durations := make([]time.Duration, 0, 5)
	for i := 0; i < 5; i++ {
		start := time.Now()
		loaded, _, err := AnalyzeFile(path, DefaultOptions())
		durations = append(durations, time.Since(start))
		if err != nil {
			t.Fatalf("AnalyzeFile: %v", err)
		}
		_ = loaded
	}
	t.Logf("1000x200 AnalyzeFile runs: %v", durations)
	if p95 := percentile(durations, 95); p95 > 800*time.Millisecond {
		t.Fatalf("P95 = %v, want <= 800ms", p95)
	}
}
