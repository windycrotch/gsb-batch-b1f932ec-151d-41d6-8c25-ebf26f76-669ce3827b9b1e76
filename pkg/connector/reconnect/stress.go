package reconnect

import (
	"context"
	"fmt"
	"runtime"
	"runtime/debug"
	"sync"
	"time"
)

// StressConfig parameterizes the reproducible 50-session x 20-reconnect
// pressure scenario and the long soak.
type StressConfig struct {
	Sessions          int
	Cycles            int
	ThreadsPerSession int
	MessagesPerThread int
	// ReplayLastN makes every sync replay the trailing N messages (redelivery
	// stress for the dedupe/progress path).
	ReplayLastN int
	// DialDelay/Jitter simulate network handshake latency.
	DialDelay  time.Duration
	DialJitter time.Duration
	// FaultSchedule injects two deterministic transient dial failures per
	// session so the in-attempt retry path is exercised.
	FaultSchedule bool
	// ProcessDelay simulates per-message handling time.
	ProcessDelay time.Duration
	// SoakDuration, when >0, makes RunStress repeat cycle rounds until the
	// duration elapses instead of running a single Cycles round.
	SoakDuration time.Duration
	// WarmupDuration is the churn window run before the soak memory baseline is
	// taken, so allocator warmup and bounded diagnostic rings are full and the
	// 15% growth verdict measures leak-driven growth over the measured window.
	WarmupDuration time.Duration
	// SampleInterval controls RSS sampling during a soak.
	SampleInterval time.Duration
}

// DefaultStressConfig returns the task's acceptance scenario: 50 sessions,
// 20 consecutive reconnects each, with a realistic-but-budget-safe simulated
// network profile.
func DefaultStressConfig() StressConfig {
	return StressConfig{
		Sessions:          50,
		Cycles:            20,
		ThreadsPerSession: 4,
		MessagesPerThread: 10,
		ReplayLastN:       5,
		DialDelay:         20 * time.Millisecond,
		DialJitter:        25 * time.Millisecond,
		FaultSchedule:     true,
		ProcessDelay:      20 * time.Microsecond,
	}
}

// SessionReport is the per-session outcome.
type SessionReport struct {
	ID             string
	SourceMessages int
	SinkDelivered  int
	Duplicates     []string
	Suppressed     int64
	Regressions    int64
	FallbackCount  int64
	LeakCount      int64
	ConnectError   string
	CycleErrors    []string
}

// MemorySample is one RSS observation during a soak.
type MemorySample struct {
	At            time.Duration `json:"at"`
	ResidentBytes uint64        `json:"resident_bytes"`
}

// StressReport is the full scenario result with budget verdicts.
type StressReport struct {
	Config          StressConfig
	Latency         LatencySummary
	MemoryBefore    uint64
	MemoryAfter     uint64
	MemoryGrowth    float64 // RSS/working-set ratio (after-before)/before
	HeapBefore      uint64  // HeapAlloc after GC at baseline (live heap)
	HeapAfter       uint64  // HeapAlloc after GC at end (live heap)
	HeapGrowth      float64 // live-heap growth ratio
	MemorySamples   []MemorySample
	SessionReports  []SessionReport
	TotalReconnects int
	TotalSuppressed int64
	TotalLeaks      int64
	BusyRejections  uint64
	// Violations lists every failed acceptance invariant/budget. Empty means pass.
	Violations []string
	StartedAt  time.Time
	FinishedAt time.Time
}

// BudgetPass reports whether all latency/memory/consistency budgets hold.
func (r *StressReport) BudgetPass() bool { return len(r.Violations) == 0 }

// RunStress executes one 50x20-style scenario and evaluates every contract.
// It is the engine behind TestReconnectBudget and cmd/reconnectstress.
func RunStress(ctx context.Context, cfg StressConfig) *StressReport {
	if cfg.Sessions <= 0 {
		cfg.Sessions = 50
	}
	if cfg.Cycles <= 0 {
		cfg.Cycles = 20
	}
	if cfg.ThreadsPerSession <= 0 {
		cfg.ThreadsPerSession = 4
	}
	if cfg.MessagesPerThread <= 0 {
		cfg.MessagesPerThread = 10
	}

	rep := &StressReport{Config: cfg, StartedAt: time.Now()}
	// A long soak issues far more samples than the 1000-sample scenario; use
	// a small bounded ring so latency history cannot grow memory over 30 minutes.
	var recorder *LatencyRecorder
	if cfg.SoakDuration > 0 {
		recorder = NewBoundedLatencyRecorder(10_000)
	} else {
		recorder = NewLatencyRecorder()
	}

	type prepared struct {
		sess   *Session
		report SessionReport
	}
	preparedSessions := make([]*prepared, 0, cfg.Sessions)

	// Phase 1: build and initially connect every session (allocates the fixed
	// message pools, caches and progress state).
	for i := 0; i < cfg.Sessions; i++ {
		id := fmt.Sprintf("session-%03d", i)
		src := NewMessageSource(SourceConfig{
			SessionID:         id,
			ThreadCount:       cfg.ThreadsPerSession,
			MessagesPerThread: cfg.MessagesPerThread,
			ReplayLastN:       cfg.ReplayLastN,
			ReplayEvery:       1,
			Seed:              uint64(1000 + i),
		})
		plan := DialPlan{Delay: cfg.DialDelay, Jitter: cfg.DialJitter}
		if cfg.FaultSchedule {
			// Attempt #1 is the initial connect. Schedule two transient
			// failures on later global dial attempts; each failure is absorbed
			// by the in-attempt retry (which consumes the next attempt number).
			plan.FailAttempts = []int{5, 13}
		}
		net := NewSimNetwork(plan)
		sink := NewCollectingSink(cfg.ProcessDelay)
		sess := NewSession(SessionConfig{
			ID:               id,
			Network:          net,
			Source:           src,
			Cache:            NewMemoryCache(),
			Sink:             sink,
			Recorder:         recorder,
			ProcessDelay:     0, // per-message delay is applied in the sink above
			RetryBaseDelay:   2 * time.Millisecond,
			RetryMaxDelay:    20 * time.Millisecond,
			LoopGraceTimeout: time.Second,
			StateHistoryCap:  64,
		})
		p := &prepared{sess: sess, report: SessionReport{ID: id, SourceMessages: src.TotalMessages()}}
		if err := sess.Connect(ctx); err != nil {
			p.report.ConnectError = err.Error()
			rep.Violations = append(rep.Violations, fmt.Sprintf("%s: initial connect failed: %v", id, err))
		}
		preparedSessions = append(preparedSessions, p)
	}

	// runRound executes one Cycles-long reconnect round across all sessions:
	// sessions run concurrently while each session's cycles are sequential.
	runRound := func(recordErrors bool) {
		var wg sync.WaitGroup
		for _, p := range preparedSessions {
			wg.Add(1)
			go func(p *prepared) {
				defer wg.Done()
				for c := 0; c < cfg.Cycles; c++ {
					if err := p.sess.Reconnect(ctx); err != nil {
						if !recordErrors {
							continue
						}
						if err == ErrBusy {
							// Within a single session cycles are sequential, so
							// this must never happen; record if it does.
							p.report.CycleErrors = append(p.report.CycleErrors, fmt.Sprintf("cycle %d: busy", c))
							continue
						}
						p.report.CycleErrors = append(p.report.CycleErrors, fmt.Sprintf("cycle %d: %v", c, err))
					}
				}
			}(p)
		}
		wg.Wait()
	}

	// Baseline for the single-round scenario, captured after initial connects
	// and a forced scavenge. The TestReconnectBudget memory assertion spans the
	// measured round below with the stable go-test binary baseline.
	runtime.GC()
	debug.FreeOSMemory()
	var baseMem runtime.MemStats
	runtime.ReadMemStats(&baseMem)
	rep.MemoryBefore = ResidentMemory()
	rep.HeapBefore = baseMem.HeapAlloc

	// Phase 2: the measured 50x20 scenario round.
	runRound(true)

	// Phase 3: optional soak rounds until SoakDuration elapses (the 30-minute
	// memory budget verification). A warmup churn window fills the bounded
	// diagnostic rings and warms allocators; the soak baseline is captured only
	// afterwards so the 15% verdict measures leak-driven growth.
	if cfg.SoakDuration > 0 {
		warmup := cfg.WarmupDuration
		if warmup <= 0 {
			warmup = 15 * time.Second
		}
		warmupDeadline := time.Now().Add(warmup)
		for time.Now().Before(warmupDeadline) {
			runRound(false)
			select {
			case <-ctx.Done():
				return rep
			default:
			}
		}
		runtime.GC()
		debug.FreeOSMemory()
		var steadyMem runtime.MemStats
		runtime.ReadMemStats(&steadyMem)
		rep.MemoryBefore = ResidentMemory()
		rep.HeapBefore = steadyMem.HeapAlloc

		interval := cfg.SampleInterval
		if interval <= 0 {
			interval = 30 * time.Second
		}
		deadline := time.Now().Add(cfg.SoakDuration)
		rep.MemorySamples = append(rep.MemorySamples, MemorySample{At: 0, ResidentBytes: rep.MemoryBefore})
		lastSample := time.Now()
		for time.Now().Before(deadline) {
			runRound(false)
			runtime.GC()
			debug.FreeOSMemory()
			now := time.Now()
			if now.Sub(lastSample) >= interval || !now.Before(deadline) {
				rep.MemorySamples = append(rep.MemorySamples, MemorySample{
					At:            time.Since(rep.StartedAt),
					ResidentBytes: ResidentMemory(),
				})
				lastSample = now
			}
			select {
			case <-ctx.Done():
				return rep
			default:
			}
		}
	}

	// Phase 4: collect per-session invariants and tear everything down.
	runtime.GC()
	debug.FreeOSMemory()
	var endMem runtime.MemStats
	runtime.ReadMemStats(&endMem)
	rep.MemoryAfter = ResidentMemory()
	rep.HeapAfter = endMem.HeapAlloc
	if rep.MemoryBefore > 0 && rep.MemoryAfter >= rep.MemoryBefore {
		rep.MemoryGrowth = float64(rep.MemoryAfter-rep.MemoryBefore) / float64(rep.MemoryBefore)
	} else if rep.MemoryBefore > 0 {
		rep.MemoryGrowth = -float64(rep.MemoryBefore-rep.MemoryAfter) / float64(rep.MemoryBefore)
	}
	if rep.HeapBefore > 0 && rep.HeapAfter >= rep.HeapBefore {
		rep.HeapGrowth = float64(rep.HeapAfter-rep.HeapBefore) / float64(rep.HeapBefore)
	} else if rep.HeapBefore > 0 {
		rep.HeapGrowth = -float64(rep.HeapBefore-rep.HeapAfter) / float64(rep.HeapBefore)
	}
	rep.Latency = recorder.Summarize()
	rep.TotalReconnects = rep.Latency.Count

	var totalSuppressed int64
	var totalLeaks int64
	var totalBusy uint64
	for _, p := range preparedSessions {
		sess := p.sess
		_, busy := sess.gate.Stats()
		totalBusy += busy
		sink := sess.Sink().(*CollectingSink)
		p.report.SinkDelivered = sink.Count()
		p.report.Duplicates = sink.DuplicateIDs()
		p.report.Suppressed = sess.Progress().SuppressedCount()
		p.report.Regressions = sess.Progress().RegressionRejectedCount()
		p.report.FallbackCount = sess.CacheFallbackCount()
		p.report.LeakCount = sess.LeakCount()
		totalSuppressed += p.report.Suppressed
		totalLeaks += p.report.LeakCount

		// Consistency invariants.
		if len(p.report.Duplicates) != 0 {
			rep.Violations = append(rep.Violations, fmt.Sprintf("%s: duplicate deliveries: %v", p.report.ID, p.report.Duplicates))
		}
		if p.report.SinkDelivered != p.report.SourceMessages {
			rep.Violations = append(rep.Violations, fmt.Sprintf("%s: delivered %d messages, want %d", p.report.ID, p.report.SinkDelivered, p.report.SourceMessages))
		}
		if len(p.report.CycleErrors) != 0 {
			rep.Violations = append(rep.Violations, fmt.Sprintf("%s: cycle errors: %v", p.report.ID, p.report.CycleErrors[:min(3, len(p.report.CycleErrors))]))
		}
		if p.report.LeakCount != 0 {
			rep.Violations = append(rep.Violations, fmt.Sprintf("%s: generation cleanup leaks: %d", p.report.ID, p.report.LeakCount))
		}
		rep.SessionReports = append(rep.SessionReports, p.report)

		// Clean shutdown must release every connection and loop.
		sess.Close()
		if active, loops := sess.Resources(); active != 0 || loops != 0 {
			rep.Violations = append(rep.Violations, fmt.Sprintf("%s: after Close resources remain conns=%d loops=%d", p.report.ID, active, loops))
		}
	}
	rep.TotalSuppressed = totalSuppressed
	rep.TotalLeaks = totalLeaks
	rep.BusyRejections = totalBusy

	// Latency budgets apply to every successful sample retained by the recorder.
	if rep.Latency.Count > 0 {
		if rep.Latency.P95 > BudgetP95 {
			rep.Violations = append(rep.Violations, fmt.Sprintf("P95 latency %s exceeds budget %s", rep.Latency.P95, BudgetP95))
		}
		if rep.Latency.P99 > BudgetP99 {
			rep.Violations = append(rep.Violations, fmt.Sprintf("P99 latency %s exceeds budget %s", rep.Latency.P99, BudgetP99))
		}
	}
	// The 15% resident-memory budget is defined for the long soak (30 minutes
	// of continuous reconnects against a steady-state baseline). On the short
	// 50x20 round the RSS ratio on a small CLI baseline is dominated by
	// allocator/working-set warmup and is noisy; TestReconnectBudget enforces
	// the same threshold with the stable go-test binary baseline.
	if cfg.SoakDuration > 0 && !RaceEnabled && rep.MemoryGrowth > BudgetMemoryGrowth {
		rep.Violations = append(rep.Violations, fmt.Sprintf("soak resident memory growth %.2f%% exceeds budget %.0f%%", rep.MemoryGrowth*100, BudgetMemoryGrowth*100))
	}
	// A doubling of GC-live heap over a soak is a strong leak signal even if
	// RSS accounting lags.
	if cfg.SoakDuration > 0 && !RaceEnabled && rep.HeapGrowth > 1.0 {
		rep.Violations = append(rep.Violations, fmt.Sprintf("soak live heap growth %.2f%% indicates a retained-resource leak", rep.HeapGrowth*100))
	}
	rep.FinishedAt = time.Now()
	return rep
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
