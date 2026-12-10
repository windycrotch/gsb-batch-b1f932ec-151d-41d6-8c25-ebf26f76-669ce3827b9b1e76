//go:build windows

package reconnect

import (
	"runtime"
	"sync"
	"syscall"
	"unsafe"
)

var (
	psapiDLL                  = syscall.NewLazyDLL("psapi.dll")
	procGetProcessMemoryInfo  = psapiDLL.NewProc("GetProcessMemoryInfo")
	kernel32GetCurrentProcess = syscall.NewLazyDLL("kernel32.dll").NewProc("GetCurrentProcess")
	memSampleMu               sync.Mutex
)

// processMemoryCounters mirrors the Windows PROCESS_MEMORY_COUNTERS struct
// (the fields we need are the first ones; the struct size is passed to the API).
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

// ResidentMemory returns the current process working set (RSS) in bytes. It
// falls back to runtime MemStats Sys if the OS call is unavailable.
func ResidentMemory() uint64 {
	memSampleMu.Lock()
	defer memSampleMu.Unlock()
	var pmc processMemoryCounters
	pmc.cb = uint32(unsafe.Sizeof(pmc))
	handle, _, _ := kernel32GetCurrentProcess.Call()
	r1, _, _ := procGetProcessMemoryInfo.Call(handle, uintptr(unsafe.Pointer(&pmc)), uintptr(pmc.cb))
	if r1 == 0 {
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return ms.Sys
	}
	return uint64(pmc.workingSetSize)
}
