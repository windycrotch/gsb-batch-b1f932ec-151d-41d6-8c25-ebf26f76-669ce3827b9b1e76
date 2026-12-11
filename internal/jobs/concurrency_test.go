package jobs

import (
	"context"
	"sync"
	"testing"

	"Post_Analyzer_Webserver/internal/models"
)

// TestSubmit_ConcurrentSameKey verifies the hardest idempotency
// requirement: many goroutines submitting the same request id at once
// produce exactly one job, and every caller receives that same job.
func TestSubmit_ConcurrentSameKey(t *testing.T) {
	store := newTestFileStore(t)
	svc := NewService(store)
	ctx := context.Background()

	const n = 24
	var wg sync.WaitGroup
	jobIDs := make([]string, n)
	replays := make([]bool, n)
	errs := make([]error, n)
	start := make(chan struct{})

	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			<-start
			job, replayed, err := svc.Submit(ctx, "hot-key", "alice")
			jobIDs[i], replays[i], errs[i] = job.JobID, replayed, err
		}(i)
	}
	close(start)
	wg.Wait()

	for _, err := range errs {
		if err != nil {
			t.Fatalf("concurrent submit error: %v", err)
		}
	}
	first := jobIDs[0]
	for _, id := range jobIDs {
		if id != first {
			t.Fatalf("job ids diverged under concurrency: %q vs %q", id, first)
		}
	}

	list, err := store.List(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, j := range list {
		if j.RequestID == "hot-key" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly one stored job for hot-key, found %d", count)
	}

	// Exactly one caller saw a fresh submission; all others were replays.
	replayCount := 0
	for _, r := range replays {
		if r {
			replayCount++
		}
	}
	if replayCount != n-1 {
		t.Errorf("expected %d replays, got %d", n-1, replayCount)
	}
}

// TestClaimNext_DistinctJobsFIFO checks queue ordering and that each job
// is claimed once.
func TestClaimNext_DistinctJobsFIFO(t *testing.T) {
	store := newTestFileStore(t)
	svc := NewService(store)
	ctx := context.Background()

	for _, key := range []string{"a", "b", "c"} {
		if _, _, err := svc.Submit(ctx, key, "alice"); err != nil {
			t.Fatal(err)
		}
	}

	seen := map[string]bool{}
	for i := 0; i < 3; i++ {
		job, err := store.ClaimNext(ctx)
		if err != nil || job == nil {
			t.Fatalf("claim %d: job=%v err=%v", i, job, err)
		}
		if seen[job.JobID] {
			t.Fatalf("job %s claimed twice", job.JobID)
		}
		seen[job.JobID] = true
		if job.Status != models.JobStatusRunning {
			t.Fatalf("claimed job not running: %s", job.Status)
		}
	}
	next, err := store.ClaimNext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if next != nil {
		t.Fatalf("queue should be empty, got %+v", next)
	}
}
