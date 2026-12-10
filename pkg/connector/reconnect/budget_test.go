package reconnect

import (
	"context"
	"testing"
	"time"
)

// TestReconnectBudget runs the acceptance pressure scenario — 50 simulated
// login sessions, each with 20 consecutive reconnects over a simulated network
// and message source — and enforces the performance/memory budgets:
//
//	P95 reconnect trigger->connected <= 800ms
//	P99 reconnect trigger->connected <= 2s
//	resident memory growth across the churn     <= 15%
//
// It also asserts the functional invariants across the whole storm (no
// duplicate delivery, no progress regression, no leaked loops/connections).
//
// Probe: go test ./pkg/connector/... -run TestReconnectBudget -count=3 \
//
//	-bench=Reconnect -benchtime=20x
func TestReconnectBudget(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	cfg := DefaultStressConfig()
	rep := RunStress(ctx, cfg)

	t.Logf("scenario: sessions=%d cycles/session=%d samples=%d",
		cfg.Sessions, cfg.Cycles, rep.Latency.Count)
	t.Logf("latency: min=%v p50=%v p95=%v p99=%v max=%v mean=%v",
		rep.Latency.Min, rep.Latency.P50, rep.Latency.P95, rep.Latency.P99, rep.Latency.Max, rep.Latency.Mean)
	t.Logf("memory RSS: baseline=%d bytes end=%d bytes growth=%.2f%%",
		rep.MemoryBefore, rep.MemoryAfter, rep.MemoryGrowth*100)
	t.Logf("consistency: suppressed_redeliveries=%d leaks=%d busy_rejections=%d",
		rep.TotalSuppressed, rep.TotalLeaks, rep.BusyRejections)

	if rep.Latency.Count != cfg.Sessions*cfg.Cycles {
		t.Errorf("latency samples = %d, want %d (every reconnect must succeed and be timed)",
			rep.Latency.Count, cfg.Sessions*cfg.Cycles)
	}
	if rep.Latency.P95 > BudgetP95 {
		t.Errorf("P95 reconnect latency %v exceeds budget %v", rep.Latency.P95, BudgetP95)
	}
	if rep.Latency.P99 > BudgetP99 {
		t.Errorf("P99 reconnect latency %v exceeds budget %v", rep.Latency.P99, BudgetP99)
	}
	// The RSS budget is a production-build metric; under -race the detector's
	// shadow memory inflates the working set and the 15% threshold is not
	// comparable. The official budget probe runs without -race.
	if !RaceEnabled && rep.MemoryGrowth > BudgetMemoryGrowth {
		t.Errorf("resident memory growth %.2f%% exceeds budget %.0f%%",
			rep.MemoryGrowth*100, BudgetMemoryGrowth*100)
	}
	if rep.TotalLeaks != 0 {
		t.Errorf("generation cleanup leaks across storm: %d", rep.TotalLeaks)
	}
	for _, v := range rep.Violations {
		t.Error(v)
	}
}

// TestReconnectMemoryGrowth runs a short compressed soak on top of the same
// long-lived 50-session fleet. The full 30-minute version is available via
// cmd/reconnectstress -duration=30m (see scripts/verify-reconnect.sh).
func TestReconnectMemoryGrowth(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode skips the soak churn")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	cfg := DefaultStressConfig()
	cfg.SoakDuration = 6 * time.Second
	cfg.WarmupDuration = time.Second
	cfg.SampleInterval = 2 * time.Second
	// Keep the compressed soak fast while still issuing thousands of reconnects.
	cfg.DialDelay = 2 * time.Millisecond
	cfg.DialJitter = 3 * time.Millisecond
	cfg.FaultSchedule = false

	rep := RunStress(ctx, cfg)
	t.Logf("soak samples=%d rounds-memory-points=%d growth=%.2f%%",
		rep.Latency.Count, len(rep.MemorySamples), rep.MemoryGrowth*100)
	for _, sm := range rep.MemorySamples {
		t.Logf("  RSS at %v: %d bytes", sm.At, sm.ResidentBytes)
	}
	for _, v := range rep.Violations {
		t.Error(v)
	}
	if !RaceEnabled && rep.MemoryGrowth > BudgetMemoryGrowth {
		t.Errorf("soak resident memory growth %.2f%% exceeds budget %.0f%%",
			rep.MemoryGrowth*100, BudgetMemoryGrowth*100)
	}
}

// BenchmarkReconnect times one serialized reconnect on an already connected
// session with the simulated network. The budget thresholds are enforced by
// TestReconnectBudget over the full 50x20 fleet; this benchmark gives
// alloc/op and per-call cost visibility under -bench.
func BenchmarkReconnect(b *testing.B) {
	src := NewMessageSource(SourceConfig{
		SessionID:         "bench",
		ThreadCount:       4,
		MessagesPerThread: 10,
		ReplayLastN:       5,
		ReplayEvery:       1,
		Seed:              99,
	})
	net := NewSimNetwork(DialPlan{Delay: time.Millisecond})
	s := NewSession(SessionConfig{
		ID:               "bench",
		Network:          net,
		Source:           src,
		Cache:            NewMemoryCache(),
		Sink:             NewCollectingSink(0),
		RetryBaseDelay:   time.Millisecond,
		LoopGraceTimeout: time.Second,
	})
	defer s.Close()
	ctx := context.Background()
	if err := s.Connect(ctx); err != nil {
		b.Fatalf("initial connect: %v", err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.Reconnect(ctx); err != nil {
			b.Fatalf("reconnect %d: %v", i, err)
		}
	}
	b.StopTimer()

	sum := s.Recorder().Summarize()
	b.ReportMetric(float64(sum.P95.Milliseconds()), "p95_ms")
	b.ReportMetric(float64(sum.P99.Milliseconds()), "p99_ms")
	b.ReportMetric(float64(s.Progress().SuppressedCount()), "suppressed_total")
}
