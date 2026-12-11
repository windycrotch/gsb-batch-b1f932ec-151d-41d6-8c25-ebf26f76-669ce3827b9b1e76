package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"Post_Analyzer_Webserver/internal/models"
)

func newTestFileStore(t *testing.T) *FileStore {
	t.Helper()
	dir := t.TempDir()
	s, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestSubmit_IdempotentReplay(t *testing.T) {
	store := newTestFileStore(t)
	svc := NewService(store)
	ctx := context.Background()

	job1, replayed1, err := svc.Submit(ctx, "req-123", "alice")
	if err != nil {
		t.Fatalf("first submit: %v", err)
	}
	if replayed1 {
		t.Fatal("first submit must not be a replay")
	}
	if job1.Status != models.JobStatusQueued {
		t.Fatalf("new job status = %q, want queued", job1.Status)
	}

	job2, replayed2, err := svc.Submit(ctx, "req-123", "alice")
	if err != nil {
		t.Fatalf("second submit: %v", err)
	}
	if !replayed2 {
		t.Error("second submit with same request id must be a replay")
	}
	if job2.JobID != job1.JobID {
		t.Errorf("replay job id = %q, want %q", job2.JobID, job1.JobID)
	}

	// A different key yields a different job.
	job3, _, err := svc.Submit(ctx, "req-456", "alice")
	if err != nil {
		t.Fatalf("third submit: %v", err)
	}
	if job3.JobID == job1.JobID {
		t.Error("distinct request ids must map to distinct job ids")
	}
}

func TestLifecycle_HappyPathOneWay(t *testing.T) {
	store := newTestFileStore(t)
	svc := NewService(store)
	ctx := context.Background()

	job, _, err := svc.Submit(ctx, "req-lifecycle", "bob")
	if err != nil {
		t.Fatal(err)
	}

	claimed, err := store.ClaimNext(ctx)
	if err != nil {
		t.Fatalf("ClaimNext: %v", err)
	}
	if claimed == nil || claimed.JobID != job.JobID {
		t.Fatalf("claim returned %+v, want %s", claimed, job.JobID)
	}
	if claimed.Status != models.JobStatusRunning || claimed.Attempt != 1 {
		t.Fatalf("claimed job = %+v, want running attempt 1", claimed)
	}

	result := &models.AnalyticsResult{TotalPosts: 3, TotalCharacters: 42}
	if err := store.Succeed(ctx, job.JobID, result); err != nil {
		t.Fatalf("Succeed: %v", err)
	}

	final, err := store.Get(ctx, job.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if final.Status != models.JobStatusSucceeded || final.Result == nil || final.Result.TotalPosts != 3 {
		t.Fatalf("final job = %+v", final)
	}
	if final.FinishedAt.IsZero() {
		t.Error("FinishedAt must be set on terminal jobs")
	}

	// Terminal states cannot move again: re-claiming must skip it, and a
	// second Succeed must conflict.
	again, err := store.ClaimNext(ctx)
	if err != nil {
		t.Fatalf("ClaimNext after terminal: %v", err)
	}
	if again != nil {
		t.Errorf("terminal job must not be claimable, got %+v", again)
	}
	if err := store.Succeed(ctx, job.JobID, result); !errors.Is(err, ErrConflict) {
		t.Errorf("re-succeed error = %v, want ErrConflict", err)
	}
	if err := store.Fail(ctx, job.JobID, "nope"); !errors.Is(err, ErrConflict) {
		t.Errorf("fail-after-succeed error = %v, want ErrConflict", err)
	}
}

func TestLifecycle_FailureIsTerminal(t *testing.T) {
	store := newTestFileStore(t)
	ctx := context.Background()
	svc := NewService(store)

	job, _, err := svc.Submit(ctx, "req-fail", "bob")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClaimNext(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.Fail(ctx, job.JobID, "analysis exploded"); err != nil {
		t.Fatalf("Fail: %v", err)
	}
	got, err := store.Get(ctx, job.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != models.JobStatusFailed || got.Error != "analysis exploded" {
		t.Fatalf("job = %+v", got)
	}
	// A failed job is not claimable and cannot be overwritten.
	if next, _ := store.ClaimNext(ctx); next != nil {
		t.Errorf("failed job must not be claimable, got %+v", next)
	}
	if err := store.Succeed(ctx, job.JobID, &models.AnalyticsResult{}); !errors.Is(err, ErrConflict) {
		t.Errorf("succeed-after-fail error = %v, want ErrConflict", err)
	}
}

func TestRecovery_StaleRunningRequeued(t *testing.T) {
	store := newTestFileStore(t)
	ctx := context.Background()
	svc := NewService(store)

	job, _, err := svc.Submit(ctx, "req-stale", "carol")
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := store.ClaimNext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if claimed.Attempt != 1 {
		t.Fatalf("first attempt = %d, want 1", claimed.Attempt)
	}

	// Simulate a worker that died: backdate the running job's heartbeat
	// beyond the stale threshold.
	store.mu.Lock()
	doc := mustRead(t, store)
	for i := range doc.Jobs {
		if doc.Jobs[i].JobID == job.JobID {
			doc.Jobs[i].UpdatedAt = time.Now().UTC().Add(-StaleRunningThreshold - time.Second)
		}
	}
	mustPersist(t, store, doc)
	store.mu.Unlock()

	recovered, err := store.ClaimNext(ctx)
	if err != nil {
		t.Fatalf("recovery claim: %v", err)
	}
	if recovered == nil || recovered.JobID != job.JobID {
		t.Fatalf("expected the stale job to be reclaimed, got %+v", recovered)
	}
	if recovered.Status != models.JobStatusRunning {
		t.Errorf("recovered status = %q, want running", recovered.Status)
	}
	if recovered.Attempt != 2 {
		t.Errorf("recovered attempt = %d, want 2 (restart must be observable)", recovered.Attempt)
	}
}

func TestRecovery_FreshRunningNotRequeued(t *testing.T) {
	store := newTestFileStore(t)
	ctx := context.Background()
	svc := NewService(store)

	if _, _, err := svc.Submit(ctx, "req-fresh", "carol"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClaimNext(ctx); err != nil {
		t.Fatal(err)
	}
	// The running job's heartbeat is fresh: nothing should be claimable.
	next, err := store.ClaimNext(ctx)
	if err != nil {
		t.Fatalf("ClaimNext: %v", err)
	}
	if next != nil {
		t.Errorf("fresh running job must not be requeued, got %+v", next)
	}
}

func TestFSM_Transitions(t *testing.T) {
	cases := []struct {
		from, to string
		want     bool
	}{
		{models.JobStatusQueued, models.JobStatusRunning, true},
		{models.JobStatusQueued, models.JobStatusSucceeded, false},
		{models.JobStatusRunning, models.JobStatusSucceeded, true},
		{models.JobStatusRunning, models.JobStatusFailed, true},
		{models.JobStatusRunning, models.JobStatusQueued, true}, // recovery only
		{models.JobStatusSucceeded, models.JobStatusRunning, false},
		{models.JobStatusSucceeded, models.JobStatusFailed, false},
		{models.JobStatusFailed, models.JobStatusRunning, false},
		{models.JobStatusFailed, models.JobStatusQueued, false},
	}
	for _, c := range cases {
		if got := CanTransition(c.from, c.to); got != c.want {
			t.Errorf("CanTransition(%s -> %s) = %v, want %v", c.from, c.to, got, c.want)
		}
	}
}

func TestGet_NotFound(t *testing.T) {
	store := newTestFileStore(t)
	if _, err := store.Get(context.Background(), "rj-missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get missing job error = %v, want ErrNotFound", err)
	}
}

// mustRead/mustPersist give the recovery test controlled access to the
// on-disk document without weakening the production API.
func mustRead(t *testing.T, s *FileStore) *fileDocument {
	t.Helper()
	doc, err := s.read()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return doc
}

func mustPersist(t *testing.T, s *FileStore, doc *fileDocument) {
	t.Helper()
	if err := s.persist(doc); err != nil {
		t.Fatalf("persist: %v", err)
	}
}
