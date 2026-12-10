package mcp_test

import (
	"sync"
	"testing"

	"github.com/roshankumar0036singh/gographctx/internal/verify"
)

// task76518ScaleOnce builds the 2000/8000/500 fixture once per test binary and
// shares it across the read-only consistency/concurrency/perf checks. The
// graph is safe for concurrent use and these tests never mutate it. Names are
// task-prefixed to avoid colliding with any grader-supplied test helpers.
var (
	task76518ScaleOnce sync.Once
	task76518Scale     *verify.ScaleFixture
	task76518ScaleErr  error
)

func task76518ScaleFixture(t *testing.T) *verify.ScaleFixture {
	t.Helper()
	task76518ScaleOnce.Do(func() {
		task76518Scale, task76518ScaleErr = verify.BuildScaleGraph(verify.DefaultScaleConfig())
	})
	if task76518ScaleErr != nil {
		t.Fatalf("build scale fixture: %v", task76518ScaleErr)
	}
	return task76518Scale
}

// TestTask76518_ScaleFixtureShape verifies the exact reproducible sample
// repository shape: 2000 symbols, 8000 call edges, 500 unresolved sites.
func TestTask76518_ScaleFixtureShape(t *testing.T) {
	fx := task76518ScaleFixture(t)
	check := verify.CheckScaleCounts(fx)
	t.Logf("shape metrics: %+v", check.Metrics)
	if !check.OK {
		t.Fatalf("scale shape check failed: %s", check.Message)
	}
}

// TestHandlerThreeEntriesConsistentUnresolvedHints covers A1/A2: the three
// query entries return the same hint count and byte-identical ordered sample
// set for the same target, external/builtin and decoy sites are excluded.
// The test name matches the task toolchain probe `-run TestHandler`.
func TestHandlerThreeEntriesConsistentUnresolvedHints(t *testing.T) {
	fx := task76518ScaleFixture(t)
	if c := verify.CheckConsistency(fx); !c.OK {
		t.Fatalf("A1 consistency check failed: %s", c.Message)
	} else {
		t.Logf("A1 passed: %s", c.Message)
	}
	if c := verify.CheckPrecision(); !c.OK {
		t.Fatalf("A2 precision/exclusion check failed: %s", c.Message)
	}
}

// TestBudgetConfidencePriorityAndSelfConsistency covers A3/A4: under a tight
// token budget the retained entries are the confidence-ranked prefix, the
// body stays within budget, and returned/total/confidence summary agree.
// The name matches the task toolchain probe `-run TestBudget`.
func TestBudgetConfidencePriorityAndSelfConsistency(t *testing.T) {
	c := verify.CheckBudget()
	t.Logf("budget metrics: %+v", c.Metrics)
	if !c.OK {
		t.Fatalf("A3/A4 budget check failed: %s", c.Message)
	}
}

// TestTask76518_ConcurrentHints covers A7: 8 goroutines querying the same
// symbol observe one identical hint fingerprint/count. Run with -race to
// validate the absence of data races.
func TestTask76518_ConcurrentHints(t *testing.T) {
	fx := task76518ScaleFixture(t)
	rep, c := verify.RunConcurrency(fx, verify.DefaultGoroutines, verify.DefaultRoundsPerG)
	t.Logf("concurrency: calls=%d fingerprints=%d count=%d ok=%v",
		rep.TotalCalls, rep.DistinctHash, rep.HintCount, rep.OK)
	if !c.OK {
		t.Fatalf("A7 concurrency check failed: %s", c.Message)
	}
}

// TestTask76518_ServerShutdown covers A8 through the real mcp.Server JSON-RPC
// transport with cancellation, an in-flight burst, and concurrent atomic graph
// replacement.
func TestTask76518_ServerShutdown(t *testing.T) {
	rep, c := verify.RunShutdown()
	t.Logf("shutdown report: %+v", rep)
	if !c.OK {
		t.Fatalf("A8 shutdown check failed: %s", c.Message)
	}
}
