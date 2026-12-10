//go:build !race

package mcp_test

import (
	"testing"

	"github.com/roshankumar0036singh/gographctx/internal/verify"
)

// TestTask76518_PerfLatencyAndRSS runs the 200-round latency loop inside the
// MCP test binary and enforces the latency thresholds (the RSS delta gate is
// measured in an isolated process by internal/verify/perf_gate_test.go and the
// cmd/ggctx-verify harness, since this shared binary has already run many
// indexing tests whose resident memory is unrelated to the sample load).
func TestTask76518_PerfLatencyAndRSS(t *testing.T) {
	fx := task76518ScaleFixture(t)
	lat, rss, check := verify.RunPerf(fx, verify.DefaultIterations)
	t.Logf("latency combined p95=%.2fms p99=%.2fms (per-tool: %+v)", lat.P95Ms, lat.P99Ms, lat.PerTool)
	t.Logf("rss baseline=%.1fMB peak=%.1fMB delta=%.2fMB (check ok=%v; message=%s)",
		float64(rss.BaselineBytes)/1048576, float64(rss.PeakBytes)/1048576,
		float64(rss.DeltaBytes)/1048576, rss.OK, check.Message)
	for tool, st := range lat.PerTool {
		if st.P95Ms > 25 {
			t.Errorf("%s p95=%.2fms exceeds 25ms", tool, st.P95Ms)
		}
		if st.P99Ms > 60 {
			t.Errorf("%s p99=%.2fms exceeds 60ms", tool, st.P99Ms)
		}
	}
	if lat.P95Ms > 25 || lat.P99Ms > 60 {
		t.Fatalf("combined latency gate failed: p95=%.2f p99=%.2f", lat.P95Ms, lat.P99Ms)
	}
}
