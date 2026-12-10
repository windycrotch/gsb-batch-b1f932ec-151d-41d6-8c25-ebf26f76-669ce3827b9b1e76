//go:build windows

package lifecycle

import (
	"syscall"
	"unsafe"
)

// processMemoryCounters mirrors PROCESS_MEMORY_COUNTERS (the first field is
// cb, the size used by GetProcessMemoryInfo).
type processMemoryCounters struct {
	CB                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
}

// processRSSBytes returns the current resident set size (working set) of the
// test process via the Windows PSAPI. It is the platform-native "常驻内存"
// metric used by the 64MB budget.
func processRSSBytes() uint64 {
	var counters processMemoryCounters
	counters.CB = uint32(unsafe.Sizeof(counters))

	psapi := syscall.NewLazyDLL("psapi.dll")
	proc := psapi.NewProc("GetProcessMemoryInfo")
	// ^uintptr(0) is the pseudo handle for the current process.
	r1, _, _ := proc.Call(
		^uintptr(0),
		uintptr(unsafe.Pointer(&counters)),
		uintptr(counters.CB),
	)
	if r1 == 0 {
		return 0
	}
	return uint64(counters.WorkingSetSize)
}
