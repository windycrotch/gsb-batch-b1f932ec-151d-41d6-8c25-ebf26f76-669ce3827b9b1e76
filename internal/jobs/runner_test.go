package jobs

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"Post_Analyzer_Webserver/internal/models"
)

// fakeAnalysis is a controllable AnalysisRunner.
type fakeAnalysis struct {
	calls   int32
	delay   time.Duration
	failErr error
	result  *models.AnalyticsResult
}

func (f *fakeAnalysis) RunAnalysis(ctx context.Context) (*models.AnalyticsResult, error) {
	atomic.AddInt32(&f.calls, 1)
	if f.delay > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(f.delay):
		}
	}
	if f.failErr != nil {
		return nil, f.failErr
	}
	if f.result != nil {
		return f.result, nil
	}
	return &models.AnalyticsResult{TotalPosts: 5}, nil
}

func TestRunner_HappyPathToSucceeded(t *testing.T) {
	store := newTestFileStore(t)
	svc := NewService(store)
	analysis := &fakeAnalysis{}
	runner := NewRunner(store, analysis)
	runner.PollInterval = 20 * time.Millisecond

	job, _, err := svc.Submit(context.Background(), "runner-ok", "alice")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { runner.Run(ctx); close(done) }()

	waitForStatus(t, store, job.JobID, models.JobStatusSucceeded, 3*time.Second)
	cancel()
	<-done

	final, _ := store.Get(context.Background(), job.JobID)
	if final.Status != models.JobStatusSucceeded || final.Result == nil || final.Result.TotalPosts != 5 {
		t.Fatalf("final job = %+v", final)
	}
	if atomic.LoadInt32(&analysis.calls) != 1 {
		t.Errorf("analysis calls = %d, want 1", analysis.calls)
	}
}

func TestRunner_FailureRecorded(t *testing.T) {
	store := newTestFileStore(t)
	svc := NewService(store)
	analysis := &fakeAnalysis{failErr: errors.New("boom")}
	runner := NewRunner(store, analysis)
	runner.PollInterval = 20 * time.Millisecond

	job, _, err := svc.Submit(context.Background(), "runner-fail", "alice")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { runner.Run(ctx); close(done) }()

	waitForStatus(t, store, job.JobID, models.JobStatusFailed, 3*time.Second)
	cancel()
	<-done

	final, _ := store.Get(context.Background(), job.JobID)
	if final.Status != models.JobStatusFailed || final.Error != "boom" {
		t.Fatalf("final job = %+v", final)
	}
}

// TestRunner_ShutdownThenRestartResumes is the core durability scenario:
// a job is running when the process is asked to stop. It must not be
// marked failed; after restart the recovery sweep requeues it and a new
// runner completes it.
func TestRunner_ShutdownThenRestartResumes(t *testing.T) {
	store := newTestFileStore(t)
	svc := NewService(store)
	analysis := &fakeAnalysis{delay: 400 * time.Millisecond}
	runner := NewRunner(store, analysis)
	runner.PollInterval = 20 * time.Millisecond

	job, _, err := svc.Submit(context.Background(), "runner-restart", "alice")
	if err != nil {
		t.Fatal(err)
	}

	// First process: start, wait until the job is visibly running, then
	// "kill" it (cancel) while the analysis is still sleeping.
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan struct{})
	go func() { runner.Run(ctx1); close(done1) }()
	waitForStatus(t, store, job.JobID, models.JobStatusRunning, 2*time.Second)
	cancel1()
	<-done1

	// The interrupted job must not have reached a terminal state.
	mid, _ := store.Get(context.Background(), job.JobID)
	if mid.IsTerminal() {
		t.Fatalf("interrupted job reached a terminal state: %+v", mid)
	}
	if mid.Status != models.JobStatusRunning {
		t.Fatalf("interrupted job status = %q, want running (stale, recoverable)", mid.Status)
	}

	// Simulate a hard crash leaving a stale heartbeat: backdate it beyond
	// the recovery threshold, exactly as a dead process would leave it.
	store.mu.Lock()
	doc := mustRead(t, store)
	for i := range doc.Jobs {
		if doc.Jobs[i].JobID == job.JobID {
			doc.Jobs[i].UpdatedAt = time.Now().UTC().Add(-StaleRunningThreshold - time.Second)
		}
	}
	mustPersist(t, store, doc)
	store.mu.Unlock()

	// Second process: a fresh runner recovers and completes the job.
	analysis2 := &fakeAnalysis{}
	runner2 := NewRunner(store, analysis2)
	runner2.PollInterval = 20 * time.Millisecond
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan struct{})
	go func() { runner2.Run(ctx2); close(done2) }()

	waitForStatus(t, store, job.JobID, models.JobStatusSucceeded, 3*time.Second)
	cancel2()
	<-done2

	final, _ := store.Get(context.Background(), job.JobID)
	if final.Status != models.JobStatusSucceeded {
		t.Fatalf("recovered job did not succeed: %+v", final)
	}
	if final.Attempt < 2 {
		t.Errorf("recovered job attempt = %d, want >= 2 so the restart is observable", final.Attempt)
	}
}

// TestRunner_TerminalJobSurvivesRestart verifies a finished job is never
// re-executed by a new runner.
func TestRunner_TerminalJobSurvivesRestart(t *testing.T) {
	store := newTestFileStore(t)
	svc := NewService(store)
	analysis := &fakeAnalysis{}
	runner := NewRunner(store, analysis)
	runner.PollInterval = 20 * time.Millisecond

	job, _, err := svc.Submit(context.Background(), "runner-terminal", "alice")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { runner.Run(ctx); close(done) }()
	waitForStatus(t, store, job.JobID, models.JobStatusSucceeded, 3*time.Second)
	cancel()
	<-done

	// A fresh runner over the same store must leave the finished job alone.
	analysis2 := &fakeAnalysis{}
	runner2 := NewRunner(store, analysis2)
	runner2.PollInterval = 10 * time.Millisecond
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan struct{})
	go func() { runner2.Run(ctx2); close(done2) }()
	time.Sleep(300 * time.Millisecond)
	cancel2()
	<-done2

	final, _ := store.Get(context.Background(), job.JobID)
	if final.Status != models.JobStatusSucceeded {
		t.Fatalf("terminal job changed after restart: %+v", final)
	}
	if atomic.LoadInt32(&analysis2.calls) != 0 {
		t.Errorf("terminal job was re-executed %d times after restart", analysis2.calls)
	}
}

func waitForStatus(t *testing.T, store Store, jobID, want string, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		job, err := store.Get(context.Background(), jobID)
		if err == nil && job.Status == want {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	job, err := store.Get(context.Background(), jobID)
	t.Fatalf("job %s did not reach %q within %s (last=%+v err=%v)",
		jobID, want, within, job, err)
}
