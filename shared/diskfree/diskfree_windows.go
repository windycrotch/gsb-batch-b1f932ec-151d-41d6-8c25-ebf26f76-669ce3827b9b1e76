package diskfree

// Stat is only implemented on POSIX hosts. On Windows callers treat ok=false
// as "capacity unknown" and fall back to node routing defaults.
func Stat(path string) (free, total int64, ok bool) {
	return 0, 0, false
}
