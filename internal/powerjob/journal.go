package powerjob

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// Journal is an append-only record of job snapshots used for restart
// recovery. The in-memory registry remains authoritative for query semantics
// (including the retention cap and "expired" responses); the journal only
// ensures that a process restart can reconcile jobs that were left
// non-terminal by a hard crash.
type Journal interface {
	// Append durably(ish) records a job snapshot at a lifecycle transition.
	Append(rec JournalRecord) error
	// ReadAll returns every record in append order.
	ReadAll() ([]JournalRecord, error)
	// Close releases the underlying file.
	Close() error
}

// JournalRecord is one JSONL line. Event is "created" or "transition".
type JournalRecord struct {
	Seq   uint64  `json:"seq"`
	Event string  `json:"event"`
	View  JobView `json:"view"`
}

// FileJournal is a line-delimited JSON journal. Each line is a full job
// snapshot; recovery simply takes the last record per job ID.
type FileJournal struct {
	mu   sync.Mutex
	path string
	f    *os.File
	w    *bufio.Writer
	seq  uint64
}

// NewFileJournal opens (creating if needed) the JSONL journal at path.
func NewFileJournal(path string) (*FileJournal, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	return &FileJournal{path: path, f: f, w: bufio.NewWriterSize(f, 64*1024)}, nil
}

// Append writes one record as a single JSON line and flushes the buffered
// writer. A file sync is intentionally not performed per record: the journal
// protects against process restart (the contract's restart requirement),
// not against machine power loss, and avoiding fsync keeps high-volume
// submission latency low.
func (j *FileJournal) Append(rec JournalRecord) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.seq++
	if rec.Seq == 0 {
		rec.Seq = j.seq
	}
	if rec.Event == "" {
		rec.Event = "transition"
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if _, err := j.w.Write(line); err != nil {
		return err
	}
	if err := j.w.WriteByte('\n'); err != nil {
		return err
	}
	return j.w.Flush()
}

// ReadAll reads and decodes every JSONL record. Corrupt trailing/blank lines
// are skipped so a partially written last line cannot block recovery.
func (j *FileJournal) ReadAll() ([]JournalRecord, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, err := j.f.Seek(0, 0); err != nil {
		return nil, err
	}
	var records []JournalRecord
	scanner := bufio.NewScanner(j.f)
	// Job snapshots are small; raise the scanner limit above the default 64KiB.
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var rec JournalRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			continue
		}
		records = append(records, rec)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return records, nil
}

// Close flushes and closes the journal file.
func (j *FileJournal) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.w != nil {
		_ = j.w.Flush()
	}
	if j.f != nil {
		return j.f.Close()
	}
	return nil
}

// nopJournal discards all records.
type nopJournal struct{}

func (nopJournal) Append(JournalRecord) error        { return nil }
func (nopJournal) ReadAll() ([]JournalRecord, error) { return nil, nil }
func (nopJournal) Close() error                      { return nil }
