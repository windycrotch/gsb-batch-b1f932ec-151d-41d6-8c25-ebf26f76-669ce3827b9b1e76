package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/roshankumar0036singh/gographctx/internal/bench"
)

func TestCompareBaselineAndMarkdownReport(t *testing.T) {
	prev := FullBenchReport{
		Performance: bench.PerfSuiteResult{
			Flask:             bench.RepoIndexMetric{DurationMs: 400, PeakRSSMB: 40},
			Go1k:              bench.RepoIndexMetric{DurationMs: 1200, PeakRSSMB: 90},
			IncrementalBody:   bench.LatencySummary{P50Ms: 10},
			IncrementalExport: bench.LatencySummary{P50Ms: 20},
			MCPQueries:        bench.LatencySummary{P95Ms: 2.0},
			CLIStartupMs:      15,
			BinarySizeMB:      18,
		},
	}
	cur := prev
	cur.GeneratedAt = "2026-11-28T00:00:00Z"
	cur.GoVersion = "go1.25"
	cur.OSArch = "linux/amd64"
	cur.NumCPU = 8
	cur.Corpus = "flask-synth"
	cur.Targets = bench.DefaultSLATargets()
	cur.Performance.Flask.DurationMs = 500 // +25% regression!
	cur.Comparators = []ToolBenchmarkResult{
		{Tool: "gographctx", Category: "code-graph-mcp", Status: "ok", IndexDurationMs: 500, HasCallGraph: true, HasImpactAnalysis: true, HasConfidenceTiers: true},
		{Tool: "ctags", Category: "tag-indexer", Status: "skipped", Reason: "not installed"},
	}

	deltas, breaches := CompareBaseline(cur, prev, 0.20)
	if len(deltas) == 0 || len(breaches) != 1 || !strings.Contains(breaches[0], "flask_index_ms") {
		t.Fatalf("expected 1 regression breach for flask_index_ms, got deltas=%+v breaches=%v", deltas, breaches)
	}
	cur.BaselineDeltas = deltas
	cur.RegressionBreaches = breaches

	md := RenderMarkdownReport(cur)
	for _, want := range []string{"GoGraphCtx Comprehensive Benchmark Report", "Multi-Tool Comparison", "gographctx", "ctags", "REGRESSED"} {
		if !strings.Contains(md, want) {
			t.Fatalf("expected %q in rendered markdown report:\n%s", want, md)
		}
	}
}

func TestResolveCLIBinaryPath(t *testing.T) {
	tmpDir := t.TempDir()
	binDir := filepath.Join(tmpDir, "artifacts")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir artifacts: %v", err)
	}
	binFile := filepath.Join(binDir, "gographctx")
	if err := os.WriteFile(binFile, []byte("stub"), 0o755); err != nil {
		t.Fatalf("write stub binary: %v", err)
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(origWD)
	})

	resolved, err := resolveCLIBinaryPath("." + string(filepath.Separator) + filepath.Join("artifacts", "gographctx"))
	if err != nil {
		t.Fatalf("resolveCLIBinaryPath returned error: %v", err)
	}
	if !filepath.IsAbs(resolved) {
		t.Fatalf("expected absolute path, got %q", resolved)
	}
	gotInfo, err := os.Stat(resolved)
	if err != nil {
		t.Fatalf("stat resolved %q: %v", resolved, err)
	}
	wantInfo, err := os.Stat(binFile)
	if err != nil {
		t.Fatalf("stat target %q: %v", binFile, err)
	}
	if !os.SameFile(gotInfo, wantInfo) {
		t.Fatalf("resolved %q does not point to %q", resolved, binFile)
	}
}
