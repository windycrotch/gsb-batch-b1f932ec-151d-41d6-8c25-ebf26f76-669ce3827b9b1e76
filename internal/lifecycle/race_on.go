//go:build race

package lifecycle

// RaceEnabled reports whether the test binary was built with the race
// detector. The RSS budget assertion is only meaningful in non-race builds
// because race instrumentation maps large shadow structures into the process
// working set.
const RaceEnabled = true
