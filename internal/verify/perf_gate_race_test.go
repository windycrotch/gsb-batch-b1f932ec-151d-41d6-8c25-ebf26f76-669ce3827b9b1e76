//go:build race

package verify

import "testing"

// The strict latency/RSS gate is evaluated in the optimized (non-race) build;
// under -race the detector inflates timings and memory. Concurrency race
// safety is covered by internal/mcp TestTask76518_ConcurrentHints.
func TestPerfGate_200Rounds_LatencyAndRSS(t *testing.T) {
	t.Skip("latency/RSS thresholds are evaluated in the non-race build")
}
