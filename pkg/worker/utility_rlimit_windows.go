//go:build windows

package worker

// The Windows platform does not expose the POSIX rlimit(2) interface, so the
// memory-limit utility degrades to a no-op there. Sync behaviour itself is
// unaffected.
type rlimit struct {
	w Worker
}

func newRlimit(w Worker) *rlimit {
	return &rlimit{w: w}
}

func (r *rlimit) preHook() error  { return nil }
func (r *rlimit) postHook() error { return nil }
