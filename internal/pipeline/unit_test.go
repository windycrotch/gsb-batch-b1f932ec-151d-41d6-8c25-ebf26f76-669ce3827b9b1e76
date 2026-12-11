package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/attisvalentin/supacraft/internal/tenant"
	_ "modernc.org/sqlite"
)

const unitDDL = `CREATE TABLE IF NOT EXISTS items (
	"id" TEXT PRIMARY KEY,
	"n"  INTEGER NOT NULL
)`

func newUnitDB(t *testing.T) (*tenant.DB, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "tenant.db") +
		"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(on)&_pragma=synchronous(normal)"
	sqlDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(tenant.MaxOpenConns)
	db := &tenant.DB{DB: sqlDB}
	if _, err := sqlDB.Exec(unitDDL); err != nil {
		t.Fatal(err)
	}
	// Close before t.TempDir's own removal and retry briefly: on Windows
	// a WAL connection can keep the file locked for a few ms after Close.
	t.Cleanup(func() {
		_ = sqlDB.Close()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if err := os.RemoveAll(dir); err == nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
	return db, dir
}

func unitSchema() *tenant.Schema {
	return &tenant.Schema{Tables: []tenant.SchemaTable{{
		Name: "items",
		Columns: []tenant.SchemaColumn{
			{Name: "id"}, {Name: "n"},
		},
	}}}
}

func unitDeps(db *tenant.DB) *StepDeps {
	return &StepDeps{
		DBPool:   db,
		Schema:   unitSchema(),
		Config:   &tenant.TenantConfig{DBName: "tenant"},
		MaxDepth: MaxCallDepth,
	}
}

func insertStep(id string, n int) tenant.FunctionStep {
	return tenant.FunctionStep{
		Type:  "db.insert",
		Table: "items",
		Data:  map[string]any{"id": id, "n": n},
	}
}

func countItems(t *testing.T, db *tenant.DB, where string) int {
	t.Helper()
	stmt := `SELECT COUNT(*) FROM items`
	args := []any{}
	if where != "" {
		stmt += ` WHERE ` + where
	}
	var n int
	if err := db.QueryRow(context.Background(), stmt, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// run executes steps inside a fresh unit, returning the finalized error.
func run(t *testing.T, db *tenant.DB, ctx context.Context, steps ...tenant.FunctionStep) error {
	t.Helper()
	deps := unitDeps(db)
	unitCtx := WithUnit(ctx, db)
	err := Execute(unitCtx, steps, NewPipelineContext(), deps)
	if errors.Is(err, ErrResponseSent) {
		err = nil
	}
	return UnitFrom(unitCtx).Finalize(unitCtx, err)
}

func TestUnit_FailedRequestRollsBackAllWrites(t *testing.T) {
	db, _ := newUnitDB(t)
	ctx := context.Background()

	err := run(t, db, ctx,
		insertStep("a", 1),
		insertStep("b", 2),
		tenant.FunctionStep{Type: "fail", Message: "boom"},
	)
	var fail *FailError
	if !errors.As(err, &fail) {
		t.Fatalf("want FailError, got %v", err)
	}
	if n := countItems(t, db, ""); n != 0 {
		t.Fatalf("failed request left %d rows, want 0", n)
	}
}

func TestUnit_RetryAfterFailureLeavesNoLeftovers(t *testing.T) {
	db, _ := newUnitDB(t)

	// First attempt fails after three writes.
	err := run(t, db, context.Background(),
		insertStep("a", 1),
		insertStep("b", 2),
		insertStep("c", 3),
		tenant.FunctionStep{Type: "fail", Message: "boom"},
	)
	if err == nil {
		t.Fatal("first run should fail")
	}
	if n := countItems(t, db, ""); n != 0 {
		t.Fatalf("failed attempt left %d rows", n)
	}

	// Same inputs again, this time succeeding: exactly 3 rows survive.
	err = run(t, db, context.Background(),
		insertStep("a", 1),
		insertStep("b", 2),
		insertStep("c", 3),
	)
	if err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if n := countItems(t, db, ""); n != 3 {
		t.Fatalf("retry left %d rows, want 3", n)
	}
}

func TestUnit_SuccessfulRequestCommits(t *testing.T) {
	db, _ := newUnitDB(t)
	err := run(t, db, context.Background(),
		insertStep("a", 1),
		insertStep("b", 2),
	)
	if err != nil {
		t.Fatal(err)
	}
	if n := countItems(t, db, ""); n != 2 {
		t.Fatalf("committed %d rows, want 2", n)
	}
}

func TestUnit_RollbackFailureIsExplicit(t *testing.T) {
	db, _ := newUnitDB(t)
	unitCtx := WithUnit(context.Background(), db)
	u := UnitFrom(unitCtx)
	// The injected failure replaces the real driver call, so release the
	// underlying transaction ourselves afterwards to free the connection.
	t.Cleanup(func() {
		if u.tx != nil {
			_ = u.tx.Rollback()
		}
	})
	u.rollbackTx = func(*tenant.Tx) error { return errors.New("disk I/O error") }

	deps := unitDeps(db)
	err := Execute(unitCtx, []tenant.FunctionStep{
		insertStep("a", 1),
		{Type: "fail", Message: "boom"},
	}, NewPipelineContext(), deps)
	err = u.Finalize(unitCtx, err)

	if !IsRollbackFailure(err) {
		t.Fatalf("want RollbackError, got %T %v", err, err)
	}
	var rb *RollbackError
	if !errors.As(err, &rb) || rb.Phase != "rollback" {
		t.Fatalf("wrong rollback error: %v", err)
	}
	if !strings.Contains(err.Error(), "disk I/O error") {
		t.Fatalf("error should explain the cleanup failure: %v", err)
	}
}

func TestUnit_CommitFailureIsExplicit(t *testing.T) {
	db, _ := newUnitDB(t)
	unitCtx := WithUnit(context.Background(), db)
	u := UnitFrom(unitCtx)
	t.Cleanup(func() {
		if u.tx != nil {
			_ = u.tx.Rollback()
		}
	})
	u.commitTx = func(*tenant.Tx) error { return errors.New("database is locked") }

	deps := unitDeps(db)
	err := Execute(unitCtx, []tenant.FunctionStep{insertStep("a", 1)}, NewPipelineContext(), deps)
	err = u.Finalize(unitCtx, err)

	var rb *RollbackError
	if !errors.As(err, &rb) || rb.Phase != "commit" {
		t.Fatalf("want commit RollbackError, got %v", err)
	}
}

func TestUnit_ExplicitTransactionStepIsSavepoint(t *testing.T) {
	db, _ := newUnitDB(t)

	// An outer write survives; the failed transaction step's writes don't.
	err := run(t, db, context.Background(),
		insertStep("outer", 0),
		tenant.FunctionStep{
			Type: "transaction",
			SubSteps: []tenant.FunctionStep{
				insertStep("inner", 1),
				{Type: "fail", Message: "boom"},
			},
		},
	)
	var fail *FailError
	if !errors.As(err, &fail) {
		t.Fatalf("want FailError, got %v", err)
	}
	if n := countItems(t, db, `id = 'inner'`); n != 0 {
		t.Fatalf("transaction step left %d inner rows", n)
	}
	// The whole request still rolls back (the fail escaped the step), so
	// the outer write must not survive either.
	if n := countItems(t, db, ""); n != 0 {
		t.Fatalf("request left %d rows after fail, want 0", n)
	}
}

func TestUnit_TryRollsBackOnlyItsWrites(t *testing.T) {
	db, _ := newUnitDB(t)

	err := run(t, db, context.Background(),
		insertStep("before", 1),
		tenant.FunctionStep{
			Type: "try",
			As:   "err",
			SubSteps: []tenant.FunctionStep{
				insertStep("tried", 1),
				{Type: "fail", Message: "boom"},
			},
			Catch: []tenant.FunctionStep{
				insertStep("caught", 1),
			},
		},
		insertStep("after", 1),
	)
	if err != nil {
		t.Fatalf("try should catch the failure: %v", err)
	}
	if n := countItems(t, db, ""); n != 3 {
		t.Fatalf("want 3 rows (before, caught, after), got %d", n)
	}
	if n := countItems(t, db, `id = 'tried'`); n != 0 {
		t.Fatal("rolled-back try row survived")
	}
}

func TestUnit_TryBeforeFirstWriteStillRollsBack(t *testing.T) {
	db, _ := newUnitDB(t)

	err := run(t, db, context.Background(),
		tenant.FunctionStep{
			Type: "try",
			SubSteps: []tenant.FunctionStep{
				insertStep("tried", 1),
				{Type: "fail", Message: "boom"},
			},
		},
		insertStep("after", 1),
	)
	if err != nil {
		t.Fatalf("try should catch the failure: %v", err)
	}
	if n := countItems(t, db, ""); n != 1 {
		t.Fatalf("want 1 row, got %d", n)
	}
}

func TestUnit_PostWriteExternalEffectFailsOpenWithExplicitReport(t *testing.T) {
	db, _ := newUnitDB(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer srv.Close()

	err := run(t, db, context.Background(),
		insertStep("a", 1),
		tenant.FunctionStep{
			Type: "http.request", HTTPMethod: "GET", URL: srv.URL, Assign: "up",
		},
		tenant.FunctionStep{Type: "fail", Message: "boom"},
	)
	// The request failed and its one write must be gone.
	if n := countItems(t, db, ""); n != 0 {
		t.Fatalf("rolled-back request left %d rows", n)
	}
	// But the HTTP call did happen — that must be reported, not hidden.
	pe, ok := IsPartialEffects(err)
	if !ok {
		t.Fatalf("want PartialEffectsError, got %T %v", err, err)
	}
	if len(pe.Effects) != 1 || pe.Effects[0].Type != "http.request" {
		t.Fatalf("want one http.request effect, got %+v", pe.Effects)
	}
}

func TestUnit_ExternalEffectInsideExplicitTransactionStillRejected(t *testing.T) {
	db, _ := newUnitDB(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()

	err := run(t, db, context.Background(),
		tenant.FunctionStep{
			Type: "transaction",
			SubSteps: []tenant.FunctionStep{
				insertStep("a", 1),
				{Type: "http.request", HTTPMethod: "GET", URL: srv.URL},
			},
		},
	)
	if err == nil || !strings.Contains(err.Error(), "not allowed inside a transaction") {
		t.Fatalf("want in-transaction rejection, got %v", err)
	}
	if n := countItems(t, db, ""); n != 0 {
		t.Fatalf("rejected request left %d rows", n)
	}
}

func TestUnit_HTTPTimeoutIsTypedAndWritesNothingToContext(t *testing.T) {
	db, _ := newUnitDB(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond)
		w.WriteHeader(200)
		// Dribble a body slower than the 1s step timeout to also cover
		// the body-read timeout path (not just the connect/headers path).
		flusher, _ := w.(http.Flusher)
		for i := 0; i < 20; i++ {
			fmt.Fprint(w, "part-")
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(100 * time.Millisecond)
		}
	}))
	defer srv.Close()

	pCtx := NewPipelineContext()
	deps := unitDeps(db)
	unitCtx, cancel := context.WithTimeout(WithUnit(context.Background(), db), 5*time.Second)
	defer cancel()

	err := Execute(unitCtx, []tenant.FunctionStep{{
		Type:           "http.request",
		HTTPMethod:     "GET",
		URL:            srv.URL,
		Assign:         "upstream",
		TimeoutSeconds: 1,
	}}, pCtx, deps)
	err = UnitFrom(unitCtx).Finalize(unitCtx, err)

	var to *StepTimeoutError
	if !errors.As(err, &to) {
		t.Fatalf("want StepTimeoutError, got %T %v", err, to)
	}
	if to.ContextDdl {
		t.Fatal("step timeout should be attributed to the step, not the request deadline")
	}
	if v, ok := pCtx.Get("upstream"); ok {
		t.Fatalf("timed-out step wrote partial response to context: %v", v)
	}
}

func TestUnit_RequestDeadlineCutsHTTPStep(t *testing.T) {
	db, _ := newUnitDB(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(2 * time.Second)
	}))
	defer srv.Close()

	unitCtx, cancel := context.WithTimeout(WithUnit(context.Background(), db), 120*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := run(t, db, unitCtx, tenant.FunctionStep{
		Type:       "http.request",
		HTTPMethod: "GET",
		URL:        srv.URL,
	})
	elapsed := time.Since(start)

	var to *StepTimeoutError
	if !errors.As(err, &to) || !to.ContextDdl {
		t.Fatalf("want request-deadline StepTimeoutError, got %v", err)
	}
	if elapsed > 700*time.Millisecond {
		t.Fatalf("stuck upstream was cut too late: %v", elapsed)
	}
}

func TestUnit_CanceledRequestRollsBack(t *testing.T) {
	db, _ := newUnitDB(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done() // hold until the client goes away
	}))
	defer srv.Close()

	unitCtx, cancel := context.WithCancel(WithUnit(context.Background(), db))
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()

	// HTTP first (no write yet, so it is allowed), then a write that must
	// never run: cancellation aborts the request before it.
	err := run(t, db, unitCtx,
		tenant.FunctionStep{Type: "http.request", HTTPMethod: "GET", URL: srv.URL},
		insertStep("a", 1),
	)
	if !IsCanceled(err) && !IsTimeout(err) {
		t.Fatalf("want CanceledError/timeout, got %v", err)
	}
	if n := countItems(t, db, ""); n != 0 {
		t.Fatalf("canceled request left %d rows, want 0", n)
	}
}

// TestUnit_ConcurrentIsolation is the heart of the concurrency contract:
// 20 requests interleave failing and succeeding; each failure rolls back
// only its own rows and the surviving row count equals the serial result.
func TestUnit_ConcurrentIsolation(t *testing.T) {
	db, _ := newUnitDB(t)
	const n = 20
	var wg sync.WaitGroup
	errs := make([]error, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		i := i
		go func() {
			defer wg.Done()
			id := fmt.Sprintf("r%d", i)
			steps := []tenant.FunctionStep{
				insertStep(id, i),
				insertStep(id+"-b", i),
				insertStep(id+"-c", i),
			}
			if i%2 == 0 {
				steps = append(steps, tenant.FunctionStep{Type: "fail", Message: "boom"})
			}
			errs[i] = run(t, db, context.Background(), steps...)
		}()
	}
	wg.Wait()

	failed, succeeded := 0, 0
	for i, err := range errs {
		if i%2 == 0 {
			var fail *FailError
			if !errors.As(err, &fail) {
				t.Errorf("request %d: want FailError, got %v", i, err)
			}
			failed++
		} else {
			if err != nil {
				t.Errorf("request %d: want success, got %v", i, err)
			}
			succeeded++
		}
	}
	want := succeeded * 3 // 3 writes per successful request
	if n := countItems(t, db, ""); n != want {
		t.Fatalf("rows = %d, want %d (%d successful requests x3)", n, want, succeeded)
	}
	if failed != n/2 || succeeded != n/2 {
		t.Fatalf("got %d failed / %d succeeded", failed, succeeded)
	}
}

// TestUnit_HTTPTimeoutBoundsBodyRead checks the body
// read is bounded too and the total stays well under request limits.
func TestUnit_HTTPTimeoutBoundsBodyRead(t *testing.T) {
	db, _ := newUnitDB(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(200)
		flusher, _ := w.(http.Flusher)
		for i := 0; i < 20; i++ {
			fmt.Fprint(w, "chunk")
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(100 * time.Millisecond)
		}
	}))
	defer srv.Close()

	unitCtx, cancel := context.WithTimeout(WithUnit(context.Background(), db), 5*time.Second)
	defer cancel()
	start := time.Now()
	err := run(t, db, unitCtx, tenant.FunctionStep{
		Type:           "http.request",
		HTTPMethod:     "GET",
		URL:            srv.URL,
		Assign:         "x",
		TimeoutSeconds: 1,
	})
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("body read not cut at step timeout: %v", elapsed)
	}
	var to *StepTimeoutError
	if !errors.As(err, &to) {
		t.Fatalf("want StepTimeoutError, got %v", err)
	}
}

func countJobs(t *testing.T, db *tenant.DB) int {
	t.Helper()
	if _, err := db.Exec(context.Background(),
		`CREATE TABLE IF NOT EXISTS "_supacraft_jobs" (
			"id" TEXT PRIMARY KEY, "function" TEXT NOT NULL, "args" TEXT NOT NULL,
			"status" TEXT NOT NULL, "run_at" INTEGER NOT NULL, "attempts" INTEGER NOT NULL DEFAULT 0,
			"max_attempts" INTEGER NOT NULL, "locked_until" INTEGER NOT NULL DEFAULT 0,
			"last_error" TEXT NOT NULL DEFAULT '', "created_at" INTEGER NOT NULL,
			"finished_at" INTEGER NOT NULL DEFAULT 0)`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(context.Background(), `SELECT COUNT(*) FROM "_supacraft_jobs"`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func jobDeps(db *tenant.DB) *StepDeps {
	d := unitDeps(db)
	d.Functions = map[string]tenant.Function{
		"bg": {Name: "bg", Route: tenant.FunctionRoute{Method: "PRIVATE"}},
	}
	return d
}

// TestUnit_DeferredJobEnqueueCommitsOrRollsBackWithTheRequest ensures a
// job.enqueue after writes appears exactly when the request commits and
// vanishes when the request rolls back.
func TestUnit_DeferredJobEnqueueCommitsOrRollsBackWithTheRequest(t *testing.T) {
	db, _ := newUnitDB(t)

	// Failing request: the job must not exist afterwards.
	failCtx := WithUnit(context.Background(), db)
	failDeps := jobDeps(db)
	err := Execute(failCtx, []tenant.FunctionStep{
		insertStep("a", 1),
		{Type: "job.enqueue", FunctionID: "bg"},
		{Type: "fail", Message: "boom"},
	}, NewPipelineContext(), failDeps)
	err = UnitFrom(failCtx).Finalize(failCtx, err)
	if err == nil {
		t.Fatal("expected failure")
	}
	if n := countJobs(t, db); n != 0 {
		t.Fatalf("rolled-back request left %d job rows", n)
	}

	// Successful request: the job appears after commit.
	okCtx := WithUnit(context.Background(), db)
	okDeps := jobDeps(db)
	err = Execute(okCtx, []tenant.FunctionStep{
		insertStep("b", 1),
		{Type: "job.enqueue", FunctionID: "bg", Assign: "job"},
	}, NewPipelineContext(), okDeps)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if err := UnitFrom(okCtx).Finalize(okCtx, err); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if n := countJobs(t, db); n != 1 {
		t.Fatalf("committed request should enqueue 1 job, got %d", n)
	}
}

// TestUnit_SandboxHTTPTimeoutExercisesSamePath verifies the sandbox
// transport used by `supacraft test` honors the per-step timeout too.
func TestUnit_SandboxHTTPTimeoutExercisesSamePath(t *testing.T) {
	db, _ := newUnitDB(t)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release // stall until the client has timed out
	}))
	defer srv.Close()
	defer close(release)

	sandboxed := WithSandbox(context.Background(), &Sandbox{
		HTTP: http.DefaultTransport,
	})
	unitCtx, cancel := context.WithTimeout(WithUnit(sandboxed, db), 5*time.Second)
	defer cancel()

	err := run(t, db, unitCtx, tenant.FunctionStep{
		Type:           "http.request",
		HTTPMethod:     "GET",
		URL:            srv.URL,
		TimeoutSeconds: 1,
	})
	var to *StepTimeoutError
	if !errors.As(err, &to) {
		t.Fatalf("want StepTimeoutError under sandbox, got %v", err)
	}
}
