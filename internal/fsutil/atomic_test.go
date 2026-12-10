package fsutil

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

func TestWriteFileAtomic_ConcurrentWritersLeaveOneWholeFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	payloads := [][]byte{
		[]byte(`{"writer":"a","padding":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`),
		[]byte(`{"writer":"b"}`),
	}

	var wg sync.WaitGroup
	for i := range 50 {
		wg.Go(func() {
			if err := WriteFileAtomic(path, payloads[i%2], 0o600); err != nil {
				t.Errorf("WriteFileAtomic: %v", err)
			}
		})
	}
	wg.Wait()

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(got) != string(payloads[0]) && string(got) != string(payloads[1]) {
		t.Fatalf("file holds interleaved content: %q", got)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if runtime.GOOS == "windows" {
		// Windows has no Unix mode bits: Chmod only toggles the read-only
		// attribute, and Stat reports 0666. A 0600 request must leave the
		// file writable (read-only bit clear).
		if info.Mode()&os.ModeDevice != 0 {
			t.Fatalf("unexpected non-regular file mode: %v", info.Mode())
		}
		if info.Mode().Perm()&0o200 == 0 {
			t.Fatalf("file is read-only after Chmod(0600): mode = %o", info.Mode().Perm())
		}
	} else if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("mode = %o, want 600", perm)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("temporary files left behind: %v", entries)
	}
}
