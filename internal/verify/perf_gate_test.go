//go:build !race

package verify

import "testing"

// TestPerfGate_200Rounds_LatencyAndRSS runs the A5/A6 gate in a fresh test
// binary containing only the verify package, so the resident-memory delta is
// attributable to the scale fixture and the 200-round query loop.
func TestPerfGate_200Rounds_LatencyAndRSS(t *testing.T) {
	fx, err := BuildScaleGraph(DefaultScaleConfig())
	if err != nil {
		t.Fatalf("build scale fixture: %v", err)
	}
	lat, rss, check := RunPerf(fx, DefaultIterations)
	t.Logf("latency combined p50=%.2f p95=%.2f p99=%.2f ms", lat.P50Ms, lat.P95Ms, lat.P99Ms)
	for tool, st := range lat.PerTool {
		t.Logf("  %-15s p95=%.2f p99=%.2f max=%.2f", tool, st.P95Ms, st.P99Ms, st.MaxMs)
	}
	t.Logf("rss baseline=%.1fMB peak=%.1fMB delta=%.2fMB limit=40MB",
		float64(rss.BaselineBytes)/1048576, float64(rss.PeakBytes)/1048576,
		float64(rss.DeltaBytes)/1048576)
	if !check.OK {
		t.Fatalf("A5/A6 gate failed: %s", check.Message)
	}
}
