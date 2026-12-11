//go:build windows

package main

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// processMemoryCounters is the subset of the Win32 PROCESS_MEMORY_COUNTERS
// structure needed for the working-set measurements.
type processMemoryCounters struct {
	Cb                         uint32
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

var (
	psapiDLL              = windows.NewLazySystemDLL("psapi.dll")
	procGetMemoryInfo     = psapiDLL.NewProc("GetProcessMemoryInfo")
	kernel32DLL           = windows.NewLazySystemDLL("kernel32.dll")
	procGetCurrentProcess = kernel32DLL.NewProc("GetCurrentProcess")
)

// memoryCounters queries GetProcessMemoryInfo for this process.
func memoryCounters() (processMemoryCounters, bool) {
	var c processMemoryCounters
	c.Cb = uint32(unsafe.Sizeof(c))
	handle, _, _ := procGetCurrentProcess.Call()
	if handle == 0 {
		return c, false
	}
	r1, _, _ := procGetMemoryInfo.Call(
		handle,
		uintptr(unsafe.Pointer(&c)),
		uintptr(c.Cb),
	)
	return c, r1 != 0
}

// processWorkingSetBytes returns the current resident set size (working set)
// of this process, in bytes.
func processWorkingSetBytes() uint64 {
	if c, ok := memoryCounters(); ok {
		return uint64(c.WorkingSetSize)
	}
	return 0
}

// processPeakWorkingSetBytes returns the peak resident set size reached by
// this process since start.
func processPeakWorkingSetBytes() uint64 {
	if c, ok := memoryCounters(); ok {
		return uint64(c.PeakWorkingSetSize)
	}
	return 0
}
