//go:build race

package mcp_test

import "testing"

// TestTask76518_PerfLatencyAndRSS is skipped under the race detector: timing
// thresholds are measured in the optimized build (see task_perf_test.go).
// Race safety of concurrent querying is asserted by
// TestTask76518_ConcurrentHints under `go test -race`.
func TestTask76518_PerfLatencyAndRSS(t *testing.T) {
	t.Skip("strict latency/RSS thresholds are evaluated in the non-race build")
}
