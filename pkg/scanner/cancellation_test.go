package scanner

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/devlab-group/mcp-scanner/pkg/model"
)

// TestCanceledPoolAccountsForEveryAnalyzer verifies cancellation with
// Concurrency=1 and two long-running analyzers: exactly one holds the slot
// (and is downgraded by runOne with a "stopped before finished" limit), the
// other is queued and is accounted for via the cancellable slot path with a
// "stopped before started" limit. Both stay required PARTIAL results, so the
// scan is PARTIAL/UNKNOWN and returns promptly. Which named analyzer wins the
// slot is scheduler-dependent, so the assertions are order-independent.
func TestCanceledPoolAccountsForEveryAnalyzer(t *testing.T) {
	started := make(chan struct{}, 2)
	mk := func(name string) fake {
		return fake{name: name, fn: func(ctx context.Context) model.AnalyzerResult {
			select {
			case started <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return okResult(name) // claims complete; runOne must downgrade it
		}}
	}
	s := newScanner(mk("alpha"), mk("beta"))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan *model.ScanResult, 1)
	go func() {
		res, err := s.Scan(ctx, srcTarget(), Options{
			Analyzers:       []string{"alpha", "beta"},
			Concurrency:     1,
			AnalyzerTimeout: time.Minute,
		})
		if err != nil {
			t.Errorf("Scan returned an error: %v", err)
		}
		done <- res
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("no analyzer reached the running state")
	}
	// Let the second goroutine reach the cancellable semaphore wait.
	time.Sleep(50 * time.Millisecond)
	cancel()

	var res *model.ScanResult
	select {
	case res = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Scan did not return promptly after cancellation")
	}

	if res.Status != model.StatusPartial || res.Verdict != model.VerdictUnknown {
		t.Fatalf("cancelled scan = %s/%s, want PARTIAL/UNKNOWN", res.Status, res.Verdict)
	}
	if len(res.Analyzers) != 2 {
		t.Fatalf("want both analyzers represented, got %d: %+v", len(res.Analyzers), res.Analyzers)
	}
	beforeStarted, stoppedFinished := 0, 0
	for _, a := range res.Analyzers {
		if a.Status != model.AnalyzerPartial {
			t.Errorf("analyzer %s status = %s, want PARTIAL", a.Analyzer, a.Status)
		}
		if !a.Required {
			t.Errorf("analyzer %s must stay required", a.Analyzer)
		}
		joined := strings.Join(a.Coverage.LimitsHit, " | ")
		if strings.Contains(joined, "before this analyzer started") {
			beforeStarted++
		}
		if strings.Contains(joined, "before this analyzer finished") {
			stoppedFinished++
		}
	}
	if beforeStarted != 1 || stoppedFinished != 1 {
		t.Fatalf("want one queued (before-started) and one running (stopped-finished) gap, got beforeStarted=%d stoppedFinished=%d",
			beforeStarted, stoppedFinished)
	}
}
