package powerjob

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testReq(bmc, system string) Request {
	return Request{
		Target:    Target{BMC: bmc, System: system},
		Kind:      KindOperation,
		Operation: "on",
	}
}

func instantExecutor(calls *atomic.Int64) Executor {
	return ExecutorFunc(func(ctx context.Context, req Request) (*Result, error) {
		if calls != nil {
			calls.Add(1)
		}
		return &Result{Dispatched: true}, nil
	})
}

func waitForTerminal(t *testing.T, m *Manager, id string, timeout time.Duration) JobView {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last JobView
	for time.Now().Before(deadline) {
		v, err := m.Get(id)
		if err == nil {
			last = v
			if v.Terminal() {
				return v
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("job %s did not reach terminal within %v; last=%+v", id, timeout, last)
	return last
}

func TestSubmitValidationAndUnknownLookup(t *testing.T) {
	m := New(Config{Executor: instantExecutor(nil)})
	t.Cleanup(func() { _ = m.Close() })

	if _, _, err := m.Submit(context.Background(), Request{Kind: KindOperation}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("empty request err = %v, want ErrInvalidRequest", err)
	}
	if _, err := m.Get("does-not-exist"); !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("Get unknown err = %v, want ErrJobNotFound", err)
	}

	v, _, err := m.Submit(context.Background(), testReq("https://bmc-a", "N0"))
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if v.ID == "" || v.JobID != v.ID || v.Status != StatusQueued {
		t.Fatalf("unexpected initial view: %+v", v)
	}
	got, err := m.Get(v.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.ID != v.ID {
		t.Fatalf("Get id = %q, want %q", got.ID, v.ID)
	}
	term := waitForTerminal(t, m, v.ID, 2*time.Second)
	if term.Status != StatusSucceeded {
		t.Fatalf("status = %s, want succeeded (reason=%s err=%s)", term.Status, term.Reason, term.Error)
	}
}

func TestIdempotencySameKeyReturnsSameJobAndDispatchesOnce(t *testing.T) {
	var calls atomic.Int64
	m := New(Config{Executor: instantExecutor(&calls)})
	t.Cleanup(func() { _ = m.Close() })

	req := testReq("https://bmc-idem", "N0")
	req.IdempotencyKey = "key-1"

	v1, replayed1, err := m.Submit(context.Background(), req)
	if err != nil {
		t.Fatalf("first Submit: %v", err)
	}
	if replayed1 {
		t.Fatal("first submit must not be a replay")
	}
	// Sequential replay after completion.
	waitForTerminal(t, m, v1.ID, 2*time.Second)
	v2, replayed2, err := m.Submit(context.Background(), req)
	if err != nil {
		t.Fatalf("replay Submit: %v", err)
	}
	if !replayed2 || v2.ID != v1.ID {
		t.Fatalf("replay = (id=%s replayed=%v), want same id %s replayed=true", v2.ID, replayed2, v1.ID)
	}

	// Concurrent identical submissions must collapse to one job.
	const n = 16
	req2 := testReq("https://bmc-idem-conc", "N0")
	req2.IdempotencyKey = "key-conc"
	ids := make([]string, n)
	replays := make([]bool, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			v, rep, err := m.Submit(context.Background(), req2)
			if err != nil {
				t.Errorf("concurrent Submit %d: %v", i, err)
				return
			}
			ids[i] = v.ID
			replays[i] = rep
		}(i)
	}
	wg.Wait()
	first := ids[0]
	for i, id := range ids {
		if id != first {
			t.Fatalf("concurrent idempotent submit %d got %s, want %s", i, id, first)
		}
	}
	waitForTerminal(t, m, first, 2*time.Second)

	// The sequential key had one dispatch; the concurrent key exactly one.
	if got := calls.Load(); got != 2 {
		t.Fatalf("executor calls = %d, want exactly 2 (one per distinct idempotency scope)", got)
	}
}

func TestIdempotencyKeyScopedPerTarget(t *testing.T) {
	var calls atomic.Int64
	m := New(Config{Executor: instantExecutor(&calls)})
	t.Cleanup(func() { _ = m.Close() })

	base := Request{Kind: KindOperation, Operation: "on", IdempotencyKey: "shared-key"}
	r1 := base
	r1.Target = Target{BMC: "https://bmc-1", System: "N0"}
	r2 := base
	r2.Target = Target{BMC: "https://bmc-2", System: "N0"}
	v1, _, err := m.Submit(context.Background(), r1)
	if err != nil {
		t.Fatal(err)
	}
	v2, replayed, err := m.Submit(context.Background(), r2)
	if err != nil {
		t.Fatal(err)
	}
	if replayed || v2.ID == v1.ID {
		t.Fatalf("same key on different targets collapsed: v1=%s v2=%s replay=%v", v1.ID, v2.ID, replayed)
	}
	waitForTerminal(t, m, v1.ID, time.Second)
	waitForTerminal(t, m, v2.ID, time.Second)
	if got := calls.Load(); got != 2 {
		t.Fatalf("calls = %d, want 2", got)
	}
}

func TestSameTargetJobsSerializeNoOverlap(t *testing.T) {
	var (
		active    atomic.Int64
		maxActive atomic.Int64
		calls     atomic.Int64
	)
	exec := ExecutorFunc(func(ctx context.Context, req Request) (*Result, error) {
		calls.Add(1)
		cur := active.Add(1)
		for {
			old := maxActive.Load()
			if cur <= old || maxActive.CompareAndSwap(old, cur) {
				break
			}
		}
		defer active.Add(-1)
		select {
		case <-time.After(40 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &Result{Dispatched: true}, nil
	})
	m := New(Config{Executor: exec})
	t.Cleanup(func() { _ = m.Close() })

	const n = 8
	ids := make([]string, n)
	for i := 0; i < n; i++ {
		v, _, err := m.Submit(context.Background(), testReq("https://serial", "N0"))
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = v.ID
	}
	for _, id := range ids {
		v := waitForTerminal(t, m, id, 5*time.Second)
		if v.Status != StatusSucceeded {
			t.Fatalf("job %s status=%s reason=%s", id, v.Status, v.Reason)
		}
	}
	if got := maxActive.Load(); got != 1 {
		t.Fatalf("max concurrent executor jobs for one target = %d, want 1", got)
	}
	if got := calls.Load(); got != n {
		t.Fatalf("executor calls = %d, want %d", got, n)
	}
}

func TestDifferentTargetsRunConcurrently(t *testing.T) {
	var active, maxActive atomic.Int64
	started := make(chan struct{}, 32)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
	exec := ExecutorFunc(func(ctx context.Context, req Request) (*Result, error) {
		cur := active.Add(1)
		for {
			old := maxActive.Load()
			if cur <= old || maxActive.CompareAndSwap(old, cur) {
				break
			}
		}
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		active.Add(-1)
		return &Result{Dispatched: true}, nil
	})
	m := New(Config{Executor: exec})
	t.Cleanup(func() { releaseAll(); _ = m.Close() })

	const n = 20
	ids := make([]string, n)
	for i := 0; i < n; i++ {
		req := testReq(fmt.Sprintf("https://bmc-%d", i), "N0")
		v, _, err := m.Submit(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = v.ID
	}
	// All 20 distinct targets should be running simultaneously.
	deadline := time.Now().Add(2 * time.Second)
	for maxActive.Load() < n && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := maxActive.Load(); got < n {
		t.Fatalf("max concurrency across distinct targets = %d, want %d", got, n)
	}
	releaseAll()
	for _, id := range ids {
		waitForTerminal(t, m, id, 3*time.Second)
	}
}

func TestRetentionEvictsOldestAndReportsExpired(t *testing.T) {
	const cap = 10
	var calls atomic.Int64
	m := New(Config{Executor: instantExecutor(&calls), MaxCompleted: cap})
	t.Cleanup(func() { _ = m.Close() })

	var firstID string
	const total = cap + 5
	ids := make([]string, total)
	for i := 0; i < total; i++ {
		v, _, err := m.Submit(context.Background(), testReq("https://retention", "N0"))
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = v.ID
		if i == 0 {
			firstID = v.ID
		}
	}
	// Wait until eviction settles.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st := m.Stats()
		if st.CompletedRecords <= cap && st.EvictedIDs >= total-cap {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	st := m.Stats()
	if st.CompletedRecords > cap {
		t.Fatalf("completed records = %d, cap %d", st.CompletedRecords, cap)
	}
	if st.EvictedIDs < total-cap {
		t.Fatalf("evicted = %d, want >= %d", st.EvictedIDs, total-cap)
	}
	if _, err := m.Get(firstID); !errors.Is(err, ErrJobExpired) {
		t.Fatalf("evicted first job Get err = %v, want ErrJobExpired", err)
	}
	if _, err := m.Get("never-existed"); !errors.Is(err, ErrJobNotFound) {
		t.Fatalf("unknown Get err = %v, want ErrJobNotFound", err)
	}
	// The newest job is still queryable.
	if _, err := m.Get(ids[total-1]); err != nil {
		t.Fatalf("newest job Get: %v", err)
	}
}

func TestRetentionDefaultCapIs1000(t *testing.T) {
	// No MaxCompleted configured: the contract default of 1000 applies.
	var calls atomic.Int64
	m := New(Config{Executor: instantExecutor(&calls)})
	t.Cleanup(func() { _ = m.Close() })
	if m.cfg.MaxCompleted != DefaultMaxCompletedRecords {
		t.Fatalf("default cap = %d, want %d", m.cfg.MaxCompleted, DefaultMaxCompletedRecords)
	}

	const total = DefaultMaxCompletedRecords + 5
	firstID := ""
	ids := make([]string, total)
	for i := 0; i < total; i++ {
		v, _, err := m.Submit(context.Background(), testReq("https://default-cap", "N0"))
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = v.ID
		if i == 0 {
			firstID = v.ID
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		st := m.Stats()
		if st.CompletedRecords == DefaultMaxCompletedRecords && st.EvictedIDs >= total-DefaultMaxCompletedRecords {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	st := m.Stats()
	if st.CompletedRecords > DefaultMaxCompletedRecords {
		t.Fatalf("resident completed records = %d, must be <= 1000", st.CompletedRecords)
	}
	if st.CompletedRecords != DefaultMaxCompletedRecords {
		t.Fatalf("completed records = %d, want exactly the cap %d after eviction settles", st.CompletedRecords, DefaultMaxCompletedRecords)
	}
	if st.EvictedIDs < total-DefaultMaxCompletedRecords {
		t.Fatalf("evicted = %d, want >= %d", st.EvictedIDs, total-DefaultMaxCompletedRecords)
	}
	if _, err := m.Get(firstID); !errors.Is(err, ErrJobExpired) {
		t.Fatalf("oldest job Get err = %v, want ErrJobExpired (explicit expired, not 500)", err)
	}
	if _, err := m.Get(ids[total-1]); err != nil {
		t.Fatalf("newest job must still be queryable: %v", err)
	}
}

func TestShutdownTerminalizesInFlightAsUnconfirmed(t *testing.T) {
	started := make(chan struct{})
	block := make(chan struct{})
	exec := ExecutorFunc(func(ctx context.Context, req Request) (*Result, error) {
		close(started)
		select {
		case <-block:
			return &Result{Dispatched: true}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	m := New(Config{Executor: exec, DrainTimeout: 150 * time.Millisecond, Winddown: 100 * time.Millisecond})

	v, _, err := m.Submit(context.Background(), testReq("https://shutdown", "N0"))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("executor never started")
	}

	start := time.Now()
	sdCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := m.Shutdown(sdCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("shutdown took %v, exceeds 15s budget", d)
	}
	got, err := m.Get(v.ID)
	if err != nil {
		t.Fatalf("Get after shutdown: %v", err)
	}
	if got.Status != StatusUnconfirmed || got.Reason != ReasonShutdown {
		t.Fatalf("post-shutdown job = status=%s reason=%s, want unconfirmed/shutdown", got.Status, got.Reason)
	}
	// Shutdown is idempotent and Submit is rejected afterwards.
	if err := m.Shutdown(context.Background()); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
	if _, _, err := m.Submit(context.Background(), testReq("https://x", "N0")); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("Submit after shutdown err = %v, want ErrShuttingDown", err)
	}
	close(block) // release the (context-cancelled) executor goroutine
}

func TestShutdownTerminalizesQueuedJobs(t *testing.T) {
	release := make(chan struct{})
	exec := ExecutorFunc(func(ctx context.Context, req Request) (*Result, error) {
		<-release
		return &Result{Dispatched: true}, nil
	})
	m := New(Config{Executor: exec, DrainTimeout: 50 * time.Millisecond, Winddown: 50 * time.Millisecond})

	// First job occupies the single worker; the next two queue behind it.
	first, _, _ := m.Submit(context.Background(), testReq("https://q", "N0"))
	queued1, _, _ := m.Submit(context.Background(), testReq("https://q", "N0"))
	queued2, _, _ := m.Submit(context.Background(), testReq("https://q", "N0"))
	time.Sleep(50 * time.Millisecond) // let the runner pick up the first job

	if err := m.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	for id, wantReason := range map[string]string{
		first.ID:   ReasonShutdown,
		queued1.ID: ReasonShutdown,
		queued2.ID: ReasonShutdown,
	} {
		v, err := m.Get(id)
		if err != nil {
			t.Fatalf("Get %s: %v", id, err)
		}
		if v.Status != StatusUnconfirmed || v.Reason != wantReason {
			t.Fatalf("job %s = %s/%s, want unconfirmed/%s", id, v.Status, v.Reason, wantReason)
		}
	}
	close(release)
}

func TestUnsupportedOperationFailsWithoutRetry(t *testing.T) {
	var calls atomic.Int64
	exec := ExecutorFunc(func(ctx context.Context, req Request) (*Result, error) {
		calls.Add(1)
		return nil, &ExecutionError{
			Err:      fmt.Errorf("power operation %q is not supported", req.Operation),
			Code:     CodeUnsupported,
			Terminal: StatusFailed,
			Reason:   ReasonUnsupportedOperation,
		}
	})
	m := New(Config{Executor: exec})
	t.Cleanup(func() { _ = m.Close() })

	v, _, err := m.Submit(context.Background(), testReq("https://unsup", "N0"))
	if err != nil {
		t.Fatal(err)
	}
	got := waitForTerminal(t, m, v.ID, 2*time.Second)
	if got.Status != StatusFailed || got.ErrorCode != CodeUnsupported {
		t.Fatalf("job = %s/%s, want failed/%s", got.Status, got.ErrorCode, CodeUnsupported)
	}
	if got.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1 (no manager retry)", got.Attempts)
	}
	if calls.Load() != 1 {
		t.Fatalf("executor calls = %d, want 1", calls.Load())
	}
}

func TestConfirmationTimeoutBecomesUnconfirmed(t *testing.T) {
	exec := ExecutorFunc(func(ctx context.Context, req Request) (*Result, error) {
		return &Result{Dispatched: true, TransitionStatus: "timed-out", FinalState: "On"}, nil
	})
	m := New(Config{Executor: exec})
	t.Cleanup(func() { _ = m.Close() })

	req := testReq("https://slow", "N0")
	req.Wait = true
	v, _, err := m.Submit(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	got := waitForTerminal(t, m, v.ID, 2*time.Second)
	if got.Status != StatusUnconfirmed || got.Reason != ReasonConfirmationTimeout {
		t.Fatalf("job = %s/%s, want unconfirmed/%s", got.Status, got.Reason, ReasonConfirmationTimeout)
	}
	if got.Result == nil || got.Result.TransitionStatus != "timed-out" {
		t.Fatalf("result detail lost: %+v", got.Result)
	}
}

func TestJournalRecoveryReconcilesInterruptedAsUnconfirmed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	j, err := NewFileJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	crashID := "job_crashed_1"
	started := time.Now().Add(-time.Minute)
	running := JobView{
		ID: crashID, JobID: crashID, JobIDSnake: crashID,
		BMC: "https://bmc-crash", System: "N0", Kind: KindOperation, Operation: "on",
		Status: StatusRunning, State: StatusRunning, Attempts: 1,
		CreatedAt: time.Now().Add(-2 * time.Minute), StartedAt: &started,
	}
	if err := j.Append(JournalRecord{Event: "transition", View: running}); err != nil {
		t.Fatal(err)
	}
	// A completed record from the previous process must survive as success.
	okID := "job_done_1"
	completed := time.Now().Add(-time.Second)
	done := JobView{
		ID: okID, JobID: okID,
		BMC: "https://bmc-ok", System: "N0", Kind: KindOperation, Operation: "on",
		Status: StatusSucceeded, State: StatusSucceeded, Attempts: 1,
		CreatedAt: time.Now().Add(-time.Minute), CompletedAt: &completed,
	}
	if err := j.Append(JournalRecord{Event: "transition", View: done}); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	var execCalls atomic.Int64
	m2 := New(Config{
		JournalPath: path,
		Executor:    instantExecutor(&execCalls),
	})
	t.Cleanup(func() { _ = m2.Close() })

	crash, err := m2.Get(crashID)
	if err != nil {
		t.Fatalf("recovered crash job Get: %v", err)
	}
	if crash.Status != StatusUnconfirmed || crash.Reason != ReasonRestartRecovered {
		t.Fatalf("crash job = %s/%s, want unconfirmed/%s", crash.Status, crash.Reason, ReasonRestartRecovered)
	}
	ok, err := m2.Get(okID)
	if err != nil {
		t.Fatalf("recovered done job Get: %v", err)
	}
	if ok.Status != StatusSucceeded {
		t.Fatalf("previously completed job status = %s, want succeeded", ok.Status)
	}
	if execCalls.Load() != 0 {
		t.Fatalf("recovery re-executed %d jobs; recovered records must not dispatch", execCalls.Load())
	}
}

// percentileLatency is a tiny nearest-rank P95 helper for budget tests.
func percentileLatency(d []time.Duration, p float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), d...)
	sortDurations(sorted)
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}

func sortDurations(d []time.Duration) {
	for i := 1; i < len(d); i++ {
		for j := i; j > 0 && d[j] < d[j-1]; j-- {
			d[j], d[j-1] = d[j-1], d[j]
		}
	}
}
