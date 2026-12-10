//go:build !race

package mcp

// raceEnabled reports whether the test binary was built with the race
// detector, so timing-sensitive tests can relax their bounds: race
// instrumentation multiplies every operation's cost several times over.
const raceEnabled = false
