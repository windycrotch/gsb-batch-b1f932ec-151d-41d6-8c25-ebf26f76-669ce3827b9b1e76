package verify

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"runtime/debug"
	"sync"
	"time"
)

// RunPerf executes the mandated warmup + 200-round three-query latency loop
// against the exact-scale fixture and samples resident memory growth.
// Thresholds: per-tool P95 <= 25ms and P99 <= 60ms; peak RSS delta <= 40MB.
func RunPerf(fx *ScaleFixture, iterations int) (*LatencyStats, *RSSReport, CheckResult) {
	if iterations <= 0 {
		iterations = DefaultIterations
	}
	h := newHandler(fx.Graph, nil)
	tools := []string{ToolCallers, ToolImpact, ToolReferences}
	args := json.RawMessage(argsFor(TargetName))
	ctx := context.Background()

	callOnce := func(tool string) error {
		_, err := h.HandleCall(ctx, tool, args)
		return err
	}

	// Warmup: exercise all three entries repeatedly so caches and allocator
	// state reflect steady (post-warm) query latency.
	for r := 0; r < 30; r++ {
		for _, tool := range tools {
			if err := callOnce(tool); err != nil {
				return nil, nil, CheckResult{ID: "A5", Title: "scale perf 200 rounds", OK: false, Message: "warmup " + tool + ": " + err.Error()}
			}
		}
	}
	runtime.GC()
	runtime.GC()
	// Return idle heap pages to the OS so the baseline reflects the live
	// graph footprint rather than garbage left by fixture construction.
	debug.FreeOSMemory()

	baseline := currentRSSBytes()
	var peakMu sync.Mutex
	peak := baseline
	stopRSS := make(chan struct{})
	var rssWg sync.WaitGroup
	rssWg.Add(1)
	go func() {
		defer rssWg.Done()
		ticker := time.NewTicker(2 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if rss := currentRSSBytes(); rss > 0 {
					peakMu.Lock()
					if rss > peak {
						peak = rss
					}
					peakMu.Unlock()
				}
			case <-stopRSS:
				return
			}
		}
	}()

	all := make([]float64, 0, iterations*len(tools))
	perToolSamples := make(map[string][]float64, len(tools))
	var callErr error
	for i := 0; i < iterations; i++ {
		for _, tool := range tools {
			start := time.Now()
			if err := callOnce(tool); err != nil {
				callErr = err
				break
			}
			d := float64(time.Since(start).Microseconds()) / 1000.0
			all = append(all, d)
			perToolSamples[tool] = append(perToolSamples[tool], d)
		}
		if callErr != nil {
			break
		}
	}
	close(stopRSS)
	rssWg.Wait()

	runtime.GC()
	debug.FreeOSMemory()
	after := currentRSSBytes()
	peakMu.Lock()
	peakVal := peak
	peakMu.Unlock()
	if peakVal == 0 {
		peakVal = after
	}

	if callErr != nil {
		return nil, nil, CheckResult{ID: "A5", Title: "scale perf 200 rounds", OK: false, Message: "measured call failed: " + callErr.Error()}
	}

	overall := statsFromSamples(all)
	lat := &LatencyStats{
		Iterations: overall.Iterations,
		P50Ms:      overall.P50Ms,
		P95Ms:      overall.P95Ms,
		P99Ms:      overall.P99Ms,
		MaxMs:      overall.MaxMs,
		PerTool:    make(map[string]Latency, len(tools)),
	}
	var problems []string
	for _, tool := range tools {
		st := statsFromSamples(perToolSamples[tool])
		lat.PerTool[tool] = st
		if st.P95Ms > 25.0 {
			problems = append(problems, fmt.Sprintf("%s p95=%.2fms > 25ms", tool, st.P95Ms))
		}
		if st.P99Ms > 60.0 {
			problems = append(problems, fmt.Sprintf("%s p99=%.2fms > 60ms", tool, st.P99Ms))
		}
	}
	// Combined series is reported too; the gate is applied per entry (the
	// stricter interpretation of "上述三个查询 ... P95 单次耗时").
	if overall.P95Ms > 25.0 {
		problems = append(problems, fmt.Sprintf("all p95=%.2fms > 25ms", overall.P95Ms))
	}
	if overall.P99Ms > 60.0 {
		problems = append(problems, fmt.Sprintf("all p99=%.2fms > 60ms", overall.P99Ms))
	}

	const rssLimit = uint64(40 * 1024 * 1024)
	delta := uint64(0)
	if peakVal > baseline {
		delta = peakVal - baseline
	}
	rss := &RSSReport{
		BaselineBytes: baseline,
		PeakBytes:     peakVal,
		DeltaBytes:    delta,
		LimitBytes:    rssLimit,
		OK:            delta <= rssLimit,
	}
	if !rss.OK {
		problems = append(problems, fmt.Sprintf("RSS peak delta %.1fMB > 40MB (baseline=%d peak=%d)", float64(delta)/1048576.0, baseline, peakVal))
	}

	ok := len(problems) == 0
	metrics := map[string]float64{
		"combined_p95_ms": lat.P95Ms,
		"combined_p99_ms": lat.P99Ms,
		"rss_delta_mb":    float64(delta) / 1048576.0,
	}
	for t, st := range lat.PerTool {
		metrics[t+"_p95_ms"] = st.P95Ms
		metrics[t+"_p99_ms"] = st.P99Ms
	}
	return lat, rss, CheckResult{
		ID:      "A5/A6",
		Title:   "200-round warm latency P95<=25ms/P99<=60ms and RSS delta<=40MB",
		OK:      ok,
		Message: joinProblems(problems),
		Metrics: metrics,
	}
}

// RunConcurrency fires goroutines concurrent identical queries at the same
// target and asserts every request observes the same hint fingerprint/count.
// The Go race detector validates absence of data races when the test runs with
// -race.
func RunConcurrency(fx *ScaleFixture, goroutines, roundsPerG int) (*ConcurrencyReport, CheckResult) {
	if goroutines <= 0 {
		goroutines = DefaultGoroutines
	}
	if roundsPerG <= 0 {
		roundsPerG = DefaultRoundsPerG
	}
	h := newHandler(fx.Graph, nil)
	tools := []string{ToolCallers, ToolImpact, ToolReferences}
	args := argsFor(TargetName)
	ctx := context.Background()

	var wg sync.WaitGroup
	var mu sync.Mutex
	fingerprints := make(map[string]int)
	counts := make(map[int]int)
	var errs []string
	start := make(chan struct{})

	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			<-start
			for r := 0; r < roundsPerG; r++ {
				for _, tool := range tools {
					w, _, err := invoke(ctx, h, tool, args)
					if err != nil {
						mu.Lock()
						errs = append(errs, fmt.Sprintf("g%d r%d %s: %v", gid, r, tool, err))
						mu.Unlock()
						return
					}
					_, hints, fp, err := hintFragment(w)
					if err != nil {
						mu.Lock()
						errs = append(errs, fmt.Sprintf("g%d r%d %s: %v", gid, r, tool, err))
						mu.Unlock()
						return
					}
					mu.Lock()
					fingerprints[fp]++
					counts[hints.Count]++
					mu.Unlock()
				}
			}
		}(g)
	}
	close(start)
	wg.Wait()

	distinctFP := len(fingerprints)
	distinctCounts := len(counts)
	expectedCalls := goroutines * roundsPerG * len(tools)
	report := &ConcurrencyReport{
		Goroutines:   goroutines,
		CallsPerG:    roundsPerG * len(tools),
		TotalCalls:   expectedCalls,
		DistinctHash: distinctFP,
		HintCount:    fx.HintCount,
		OK:           len(errs) == 0 && distinctFP == 1 && distinctCounts == 1 && counts[fx.HintCount] == expectedCalls,
	}
	var problems []string
	if len(errs) > 0 {
		problems = append(problems, errs[0])
	}
	if distinctFP != 1 {
		problems = append(problems, fmt.Sprintf("distinct hint fingerprints=%d (expected 1)", distinctFP))
	}
	if distinctCounts != 1 {
		problems = append(problems, fmt.Sprintf("distinct hint counts=%v", counts))
	}
	if counts[fx.HintCount] != expectedCalls {
		problems = append(problems, fmt.Sprintf("only %d/%d calls observed count %d", counts[fx.HintCount], expectedCalls, fx.HintCount))
	}
	return report, CheckResult{
		ID:      "A7",
		Title:   fmt.Sprintf("%d concurrent requests return identical hint counts/samples (race-clean)", goroutines),
		OK:      report.OK,
		Message: joinProblems(problems),
		Metrics: map[string]float64{
			"total_calls":     float64(expectedCalls),
			"distinct_hashes": float64(distinctFP),
			"hint_count":      float64(fx.HintCount),
		},
	}
}
