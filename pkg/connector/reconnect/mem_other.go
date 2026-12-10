//go:build !windows

package reconnect

import (
	"os"
	"runtime"
	"strconv"
	"strings"
)

// ResidentMemory returns the current process resident set size in bytes by
// reading /proc/self/status (Linux) and falls back to runtime MemStats.
func ResidentMemory() uint64 {
	if data, err := os.ReadFile("/proc/self/status"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "VmRSS:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					if kb, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
						return kb * 1024
					}
				}
			}
		}
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.Sys
}
