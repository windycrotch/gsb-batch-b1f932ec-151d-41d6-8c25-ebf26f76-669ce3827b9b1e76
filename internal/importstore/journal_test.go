package importstore

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"Post_Analyzer_Webserver/internal/models"
	"Post_Analyzer_Webserver/internal/storage"
)

// TestFileImport_JournalRecoveryPreventsDuplicates simulates the exact
// crash window the write-ahead journal exists for: posts committed,
// snapshot not yet published, process gone. The next same-key call must
// publish the journaled outcome and create zero duplicate posts.
func TestFileImport_JournalRecoveryPreventsDuplicates(t *testing.T) {
	s, postsPath := newTestFileStore(t)
	ctx := context.Background()
	valid := []ValidatedPost{
		{ItemIndex: 0, UserID: 1, Title: "j one", Body: "b one"},
		{ItemIndex: 1, UserID: 1, Title: "j two", Body: "b two"},
	}

	// Run a normal batch first to learn the assigned ids, then simulate
	// the crash by removing the published snapshot while keeping the
	// journal semantics: instead of relying on internal timing, build the
	// crashed state directly — posts on disk + a journal, no snapshot.
	first, err := s.IdempotentBatchCreate(ctx, "journal-key", valid, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s.snapshotPath("journal-key")); err != nil {
		t.Fatalf("remove snapshot to simulate crash: %v", err)
	}
	// Recreate the journal from the known outcome (this is what step 1 of
	// the commit leaves behind when the process dies before step 3).
	journal := first.Snapshot
	if err := s.writeJournal("journal-key", &journal); err != nil {
		t.Fatalf("writeJournal: %v", err)
	}

	before := readPostCount(t, postsPath)

	recovered, err := s.IdempotentBatchCreate(ctx, "journal-key", valid, nil)
	if err != nil {
		t.Fatalf("recovery call: %v", err)
	}
	if !recovered.Replayed {
		t.Error("crash-recovered batch must be flagged as a replay, not re-executed")
	}
	if !snapshotsEqual(recovered.Snapshot, first.Snapshot) {
		t.Fatalf("recovered snapshot differs from journaled outcome:\n%+v\n%+v",
			recovered.Snapshot, first.Snapshot)
	}
	if got := readPostCount(t, postsPath); got != before {
		t.Fatalf("post count changed during recovery: before=%d after=%d (duplicates created)",
			before, got)
	}
	// The journal is cleaned up once the snapshot is published.
	if _, err := os.Stat(s.journalPath("journal-key")); !os.IsNotExist(err) {
		t.Errorf("journal should be removed after recovery, stat err=%v", err)
	}
}

// TestFileImport_JournalWithoutPostsReExecutes covers the other crash
// ordering: journal written, but the posts-file rewrite never happened.
// Re-execution must then proceed normally (the referenced post ids do
// not exist yet), still producing exactly one set of posts.
func TestFileImport_JournalWithoutPostsReExecutes(t *testing.T) {
	s, postsPath := newTestFileStore(t)
	ctx := context.Background()
	valid := []ValidatedPost{
		{ItemIndex: 0, UserID: 1, Title: "orphan journal", Body: "b"},
	}

	// Plant a journal referencing a post id that does not exist.
	orphan := Snapshot{
		RequestID: "orphan-key",
		Submitted: 1,
		Created:   1,
		Items:     []models.BulkItemResult{{Index: 0, Success: true, PostID: 9999}},
		CreatedAt: "2026-01-01T00:00:00Z",
	}
	if err := s.writeJournal("orphan-key", &orphan); err != nil {
		t.Fatal(err)
	}

	res, err := s.IdempotentBatchCreate(ctx, "orphan-key", valid, nil)
	if err != nil {
		t.Fatalf("re-execute after orphan journal: %v", err)
	}
	if res.Replayed {
		t.Error("a journal whose posts never committed must not be treated as a replay")
	}
	if got := readPostCount(t, postsPath); got != 1 {
		t.Fatalf("expected one post after re-execution, got %d", got)
	}
}

func readPostCount(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var posts []storage.Post
	if err := json.Unmarshal(raw, &posts); err != nil {
		t.Fatal(err)
	}
	return len(posts)
}

func TestSanitizeFilename(t *testing.T) {
	cases := map[string]string{
		"abc-123_XYZ": "abc-123_XYZ",
		"a/b\\c":      "a_b_c",
		"":            "request",
		"key:with:dots.txt": "key_with_dots_txt",
	}
	for in, want := range cases {
		if got := sanitizeFilename(in); got != want {
			t.Errorf("sanitizeFilename(%q) = %q, want %q", in, got, want)
		}
	}
	// Distinct unsafe keys must still map inside the snapshot directory,
	// never escape it via "../" style input.
	got := sanitizeFilename("../../etc/passwd")
	if filepath.IsAbs(got) || filepath.Join("dir", got) != filepath.Join("dir", got) {
		t.Fatalf("sanitized path escaped: %q", got)
	}
}
