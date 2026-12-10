//go:build !race

package reconnect

// RaceEnabled is false in normal (non-instrumented) builds.
const RaceEnabled = false
