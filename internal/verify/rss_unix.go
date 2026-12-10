//go:build !windows

package verify

import (
	"os"
	"strconv"
	"strings"
)

// currentRSSBytes returns the current resident set size in bytes by reading
// the Linux procfs status (VmRSS). On other Unix platforms it returns 0 and
// callers fall back to runtime.MemStats-based accounting.
func currentRSSBytes() uint64 {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				kb, err := strconv.ParseUint(fields[1], 10, 64)
				if err == nil {
					return kb * 1024
				}
			}
		}
	}
	return 0
}
