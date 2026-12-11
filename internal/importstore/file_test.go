package importstore

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"Post_Analyzer_Webserver/internal/models"
	"Post_Analyzer_Webserver/internal/storage"
)

func newTestFileStore(t *testing.T) (*FileStore, string) {
	t.Helper()
	dir := t.TempDir()
	postsPath := filepath.Join(dir, "posts.json")
	if err := os.WriteFile(postsPath, []byte("[]"), 0644); err != nil {
		t.Fatalf("seed posts file: %v", err)
	}
	s, err := NewFileStore(postsPath)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, postsPath
}

func sampleBatch() (valid []ValidatedPost, failed []models.BulkItemResult) {
	valid = []ValidatedPost{
		{ItemIndex: 0, UserID: 1, Title: "first", Body: "body one"},
		{ItemIndex: 2, UserID: 1, Title: "third", Body: "body three"},
	}
	failed = []models.BulkItemResult{
		{Index: 1, Success: false, Reason: "body is required"},
	}
	return valid, failed
}

func TestFileImport_PerItemAccounting(t *testing.T) {
	s, postsPath := newTestFileStore(t)
	ctx := context.Background()
	valid, failed := sampleBatch()

	res, err := s.IdempotentBatchCreate(ctx, "req-1", valid, failed)
	if err != nil {
		t.Fatalf("IdempotentBatchCreate: %v", err)
	}
	if res.Replayed {
		t.Fatal("first execution must not be a replay")
	}
	snap := res.Snapshot
	if snap.Submitted != 3 || snap.Created != 2 || snap.Failed != 1 {
		t.Fatalf("counts = submitted %d created %d failed %d, want 3/2/1",
			snap.Submitted, snap.Created, snap.Failed)
	}
	if len(snap.Items) != 3 {
		t.Fatalf("items = %d, want 3 (one per submitted entry)", len(snap.Items))
	}
	for i, item := range snap.Items {
		if item.Index != i {
			t.Errorf("item %d has index %d, want submitted order", i, item.Index)
		}
	}
	if snap.Items[0].PostID == 0 || !snap.Items[0].Success {
		t.Errorf("first item should be a created post: %+v", snap.Items[0])
	}
	if snap.Items[1].Success || snap.Items[1].Reason == "" {
		t.Errorf("second item should carry a readable failure: %+v", snap.Items[1])
	}

	// Every successful item must correspond to a post actually on disk —
	// this is the "created == visible in the list" half of the contract.
	raw, err := os.ReadFile(postsPath)
	if err != nil {
		t.Fatal(err)
	}
	var posts []storage.Post
	if err := json.Unmarshal(raw, &posts); err != nil {
		t.Fatal(err)
	}
	if len(posts) != 2 {
		t.Fatalf("stored posts = %d, want 2", len(posts))
	}
	storedIDs := map[int]bool{}
	for _, p := range posts {
		storedIDs[p.Id] = true
	}
	for _, item := range snap.Items {
		if item.Success && !storedIDs[item.PostID] {
			t.Errorf("success item %d claims post %d which is not in the store", item.Index, item.PostID)
		}
	}
}

func TestFileImport_ReplayIsIdenticalAndWriteFree(t *testing.T) {
	s, postsPath := newTestFileStore(t)
	ctx := context.Background()
	valid, failed := sampleBatch()

	first, err := s.IdempotentBatchCreate(ctx, "req-dup", valid, failed)
	if err != nil {
		t.Fatal(err)
	}

	before, err := os.ReadFile(postsPath)
	if err != nil {
		t.Fatal(err)
	}

	second, err := s.IdempotentBatchCreate(ctx, "req-dup", valid, failed)
	if err != nil {
		t.Fatal(err)
	}
	if !second.Replayed {
		t.Error("second submission with same request id must be a replay")
	}
	if !snapshotsEqual(first.Snapshot, second.Snapshot) {
		t.Fatalf("replay snapshot differs:\nfirst=%+v\nsecond=%+v", first.Snapshot, second.Snapshot)
	}

	after, err := os.ReadFile(postsPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Error("replay must not modify the posts file")
	}

	// GetSnapshot agrees with the executed result.
	got, err := s.GetSnapshot(ctx, "req-dup")
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || !snapshotsEqual(*got, first.Snapshot) {
		t.Fatalf("GetSnapshot mismatch: %+v", got)
	}
	miss, err := s.GetSnapshot(ctx, "req-unknown")
	if err != nil {
		t.Fatal(err)
	}
	if miss != nil {
		t.Error("unknown request id should return nil snapshot")
	}
}

func TestFileImport_DifferentKeysAreIndependent(t *testing.T) {
	s, _ := newTestFileStore(t)
	ctx := context.Background()
	valid := []ValidatedPost{{ItemIndex: 0, UserID: 1, Title: "t", Body: "b"}}

	r1, err := s.IdempotentBatchCreate(ctx, "key-a", valid, nil)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := s.IdempotentBatchCreate(ctx, "key-b", valid, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r1.Replayed || r2.Replayed {
		t.Fatal("distinct request ids must both execute")
	}
	if r1.Snapshot.Items[0].PostID == r2.Snapshot.Items[0].PostID {
		t.Fatal("distinct batches must create distinct posts")
	}
}

// TestFileImport_ConcurrentSameKey is the in-process concurrency case.
func TestFileImport_ConcurrentSameKey(t *testing.T) {
	s, postsPath := newTestFileStore(t)
	ctx := context.Background()
	valid, failed := sampleBatch()

	const n = 16
	var wg sync.WaitGroup
	results := make([]*Result, n)
	errs := make([]error, n)
	start := make(chan struct{})
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = s.IdempotentBatchCreate(ctx, "hot-import", valid, failed)
		}(i)
	}
	close(start)
	wg.Wait()

	for _, err := range errs {
		if err != nil {
			t.Fatalf("concurrent import error: %v", err)
		}
	}
	executions, replays := 0, 0
	reference := results[0].Snapshot
	for _, r := range results {
		if r.Replayed {
			replays++
		} else {
			executions++
		}
		if !snapshotsEqual(r.Snapshot, reference) {
			t.Fatal("all callers must observe the same snapshot")
		}
	}
	if executions != 1 || replays != n-1 {
		t.Fatalf("executions = %d replays = %d, want 1 and %d", executions, replays, n-1)
	}

	raw, _ := os.ReadFile(postsPath)
	var posts []storage.Post
	if err := json.Unmarshal(raw, &posts); err != nil {
		t.Fatal(err)
	}
	if len(posts) != 2 {
		t.Fatalf("concurrent duplicates created %d posts, want exactly 2", len(posts))
	}
}

func snapshotsEqual(a, b Snapshot) bool {
	if a.RequestID != b.RequestID || a.Submitted != b.Submitted ||
		a.Created != b.Created || a.Failed != b.Failed || len(a.Items) != len(b.Items) {
		return false
	}
	for i := range a.Items {
		if a.Items[i] != b.Items[i] {
			return false
		}
	}
	return true
}
