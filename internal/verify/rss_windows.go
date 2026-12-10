//go:build windows

package verify

import (
	"syscall"
	"unsafe"
)

var (
	modPsapi              = syscall.NewLazyDLL("psapi.dll")
	modKernel32           = syscall.NewLazyDLL("kernel32.dll")
	procGetProcessMemInfo = modPsapi.NewProc("GetProcessMemoryInfo")
	procGetCurrentProcess = modKernel32.NewProc("GetCurrentProcess")
)

type processMemoryCounters struct {
	cb                         uint32
	pageFaultCount             uint32
	peakWorkingSetSize         uintptr
	workingSetSize             uintptr
	quotaPeakPagedPoolUsage    uintptr
	quotaPagedPoolUsage        uintptr
	quotaPeakNonPagedPoolUsage uintptr
	quotaNonPagedPoolUsage     uintptr
	pagefileUsage              uintptr
	peakPagefileUsage          uintptr
}

// currentRSSBytes returns the current resident working set of the process.
func currentRSSBytes() uint64 {
	h, _, _ := procGetCurrentProcess.Call()
	var pmc processMemoryCounters
	pmc.cb = uint32(unsafe.Sizeof(pmc))
	ok, _, _ := procGetProcessMemInfo.Call(h, uintptr(unsafe.Pointer(&pmc)), uintptr(pmc.cb))
	if ok == 0 {
		return 0
	}
	return uint64(pmc.workingSetSize)
}
