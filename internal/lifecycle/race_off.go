//go:build !race

package lifecycle

// RaceEnabled is false for ordinary (non-race) test builds.
const RaceEnabled = false
