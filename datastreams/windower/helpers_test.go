package windower

import (
	"runtime"
	"testing"
	"time"
)

// numGoroutines returns the current number of goroutines in the process.
func numGoroutines() int {
	return runtime.NumGoroutine()
}

// waitForGoroutines waits (bounded) for the goroutine count to return to at
// most baseline+slack and fails the test if it does not.
func waitForGoroutines(t *testing.T, baseline int) {
	t.Helper()
	const slack = 2
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if numGoroutines() <= baseline+slack {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf(
		"goroutines did not return to baseline: before=%d after=%d (slack %d)",
		baseline, numGoroutines(), slack,
	)
}
