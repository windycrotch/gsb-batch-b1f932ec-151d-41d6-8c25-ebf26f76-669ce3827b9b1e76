//go:build race

package reconnect

// RaceEnabled is true when the package is compiled with the race detector.
// RSS-based memory budgets are not meaningful under -race because the
// detector adds large shadow-memory and runtime working-set overhead.
const RaceEnabled = true
