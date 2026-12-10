// Package scanlock provides a cross-process mutual-exclusion lock for scans.
//
// The web server and a CLI command can run as separate processes sharing one
// data directory. An in-process mutex cannot keep the two from scanning at the
// same time, and two processes merging into the same device file is how the
// inventory ends up with duplicate records and with an older scan's results
// overwriting a newer scan's. This lock makes the whole scan-and-commit
// sequence exclusive across processes as well as inside one process.
//
// The lock is a directory: directory creation is atomic on every supported
// platform, so exactly one Acquire wins when two processes race. A lock left
// behind by a process that was killed (it could not run its deferred Release)
// is reclaimed only once the process named inside it is provably gone, so a
// live scan never has its lock stolen.
package scanlock

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// ErrLocked means another process holds the scan lock. Callers treat it as an
// explicit, expected rejection rather than retrying forever.
var ErrLocked = errors.New("a scan is already running in another process")

// staleLockAge is how long a lock with an unreadable or malformed owner
// record must have been untouched before it may be reclaimed. A healthy owner
// writes a readable record at Acquire, so a lock older than this without one
// was left by a crash mid-Acquire or by corruption, not by a live scan.
const staleLockAge = time.Minute

// holder is the owner record written inside the lock directory.
type holder struct {
	PID        int       `json:"pid"`
	Process    string    `json:"process"`
	AcquiredAt time.Time `json:"acquired_at"`
}

// ScanLock serializes scans that touch a shared data directory. A zero value
// is not usable; create one with New.
type ScanLock struct {
	path       string
	holderPath string
	acquired   bool
}

// New returns a lock backed by a directory inside dataDir. It does not touch
// the filesystem; call Acquire to take it.
func New(dataDir string) *ScanLock {
	dir := filepath.Join(dataDir, ".scan-lock")
	return &ScanLock{
		path:       dir,
		holderPath: filepath.Join(dir, "holder.json"),
	}
}

// Acquire takes the lock, waiting at most wait for another process to release
// it. A wait of zero makes one attempt and returns ErrLocked immediately when
// held. A lock whose recorded owner is no longer alive, or whose owner record
// is unreadable and which has sat untouched past staleLockAge, is reclaimed.
func (l *ScanLock) Acquire(wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		err := os.Mkdir(l.path, 0o755)
		if err == nil {
			// The directory is ours. Record who we are while we still hold it,
			// so a later Acquire can tell a live owner from a stale lock.
			l.writeHolder()
			l.acquired = true
			return nil
		}
		if !os.IsExist(err) {
			return err
		}

		// The lock exists. Reclaim it only when its owner is provably gone.
		if l.reclaimIfStale() {
			continue
		}
		if time.Now().After(deadline) {
			return ErrLocked
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// reclaimIfStale removes an existing lock directory whose owner has died (or
// whose record is unusable and old enough), reporting whether the caller may
// retry the Acquire. It never removes a lock a live process holds.
func (l *ScanLock) reclaimIfStale() bool {
	owner, err := l.readHolder()
	if err == nil {
		if processAlive(owner.PID) {
			return false // a live scan keeps its lock
		}
	} else {
		// No readable owner record. Trust only an old modification time: a lock
		// created moments ago might belong to a process still writing its
		// record, and removing it would break mutual exclusion.
		info, statErr := os.Stat(l.path)
		if statErr != nil || time.Since(info.ModTime()) < staleLockAge {
			return false
		}
	}
	_ = os.RemoveAll(l.path)
	return true
}

func (l *ScanLock) readHolder() (holder, error) {
	var h holder
	data, err := os.ReadFile(l.holderPath)
	if err != nil {
		return h, err
	}
	if err := json.Unmarshal(data, &h); err != nil {
		return h, err
	}
	if h.PID <= 0 {
		return h, errors.New("lock holder record has no pid")
	}
	return h, nil
}

func (l *ScanLock) writeHolder() {
	h := holder{
		PID:        os.Getpid(),
		Process:    processName(),
		AcquiredAt: time.Now(),
	}
	data, err := json.MarshalIndent(h, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(l.holderPath, data, 0o644)
}

// Release frees the lock. It is safe to call on a lock Acquire never gave to
// this caller; such a call does nothing.
func (l *ScanLock) Release() error {
	if !l.acquired {
		return nil
	}
	l.acquired = false
	return os.RemoveAll(l.path)
}
