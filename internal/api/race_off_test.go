//go:build !race

package api

// raceEnabled reports whether the test binary was built with the race
// detector, so the load test can skip its wall-clock budgets: detector
// instrumentation inflates latency several-fold and the budgets would
// measure the tool, not the service.
const raceEnabled = false
