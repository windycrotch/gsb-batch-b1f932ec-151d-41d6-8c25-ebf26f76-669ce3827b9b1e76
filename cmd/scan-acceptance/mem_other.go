//go:build !windows

package main

import "runtime"

// processWorkingSetBytes is a portable fallback: runtime MemStats.Sys is the
// total memory obtained from the OS, not the resident set. The acceptance
// budget is enforced on the Windows host the task targets.
func processWorkingSetBytes() uint64 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.Sys
}

func processPeakWorkingSetBytes() uint64 { return processWorkingSetBytes() }
