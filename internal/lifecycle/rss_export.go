package lifecycle

// ProcessRSSBytes returns the process resident set size in bytes using the
// platform-native metric (Windows working set / Linux VmRSS). It returns 0
// on platforms where the metric is unavailable; callers should fall back to
// runtime.MemStats.
func ProcessRSSBytes() uint64 {
	return processRSSBytes()
}
