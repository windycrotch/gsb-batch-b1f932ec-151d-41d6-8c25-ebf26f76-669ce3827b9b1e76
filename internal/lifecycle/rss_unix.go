//go:build !windows

package lifecycle

import (
	"os"
	"strconv"
	"strings"
)

// processRSSBytes returns the resident set size in bytes from /proc/self/status
// (Linux). On other unix-like platforms it returns 0 and callers fall back to
// runtime.MemStats.
func processRSSBytes() uint64 {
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
