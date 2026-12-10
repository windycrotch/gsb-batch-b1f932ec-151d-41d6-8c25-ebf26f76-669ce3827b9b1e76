// Package verify: acceptance checks for cross-entry unresolved hints,
// confidence-priority budget trimming, scale performance, concurrency, and
// graceful shutdown.
package verify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"time"

	"github.com/roshankumar0036singh/gographctx/internal/graph"
	"github.com/roshankumar0036singh/gographctx/internal/mcp"
)

// Tool names under test.
const (
	ToolCallers       = "get_callers"
	ToolImpact        = "get_impact"
	ToolReferences    = "find_references"
	DefaultIterations = 200
	DefaultGoroutines = 8
	DefaultRoundsPerG = 25
)

// CheckResult is one named acceptance check outcome.
type CheckResult struct {
	ID      string             `json:"id"`
	Title   string             `json:"title"`
	OK      bool               `json:"ok"`
	Message string             `json:"message,omitempty"`
	Metrics map[string]float64 `json:"metrics,omitempty"`
}

// ScaleCounts records the exact fixture shape.
type ScaleCounts struct {
	Symbols         int `json:"symbols"`
	Edges           int `json:"edges"`
	UnresolvedSites int `json:"unresolved_sites"`
}

// LatencyStats is a percentile summary in milliseconds.
type LatencyStats struct {
	Iterations int                `json:"iterations"`
	P50Ms      float64            `json:"p50_ms"`
	P95Ms      float64            `json:"p95_ms"`
	P99Ms      float64            `json:"p99_ms"`
	MaxMs      float64            `json:"max_ms"`
	PerTool    map[string]Latency `json:"per_tool,omitempty"`
}

// Latency is a per-tool percentile summary.
type Latency struct {
	Iterations int     `json:"iterations"`
	P50Ms      float64 `json:"p50_ms"`
	P95Ms      float64 `json:"p95_ms"`
	P99Ms      float64 `json:"p99_ms"`
	MaxMs      float64 `json:"max_ms"`
}

// RSSReport captures resident-memory growth during the load loop.
type RSSReport struct {
	BaselineBytes uint64 `json:"baseline_bytes"`
	PeakBytes     uint64 `json:"peak_bytes"`
	DeltaBytes    uint64 `json:"delta_bytes"`
	LimitBytes    uint64 `json:"limit_bytes"`
	OK            bool   `json:"ok"`
}

// ConcurrencyReport summarizes the 8-goroutine consistency run.
type ConcurrencyReport struct {
	Goroutines   int  `json:"goroutines"`
	CallsPerG    int  `json:"calls_per_goroutine"`
	TotalCalls   int  `json:"total_calls"`
	DistinctHash int  `json:"distinct_hint_fingerprints"`
	HintCount    int  `json:"hint_count"`
	OK           bool `json:"ok"`
}

// ShutdownReport captures the real stdio-protocol shutdown exercise.
type ShutdownReport struct {
	Responses       int    `json:"responses"`
	ToolResponses   int    `json:"tool_responses"`
	RPCErrors       int    `json:"rpc_errors"`
	ServeReturned   bool   `json:"serve_returned"`
	ServeErr        string `json:"serve_err,omitempty"`
	PostShutdownOK  bool   `json:"post_shutdown_ok"`
	CancelReturned  bool   `json:"cancel_returned_error"`
	IndexConsistent bool   `json:"index_consistent"`
	NoPanic         bool   `json:"no_panic"`
	OK              bool   `json:"ok"`
}

// Report aggregates every verification check.
type Report struct {
	StartedAt   string             `json:"started_at"`
	GoVersion   string             `json:"go_version"`
	Platform    string             `json:"platform"`
	Checks      []CheckResult      `json:"checks"`
	Scale       ScaleCounts        `json:"scale"`
	Latency     *LatencyStats      `json:"latency,omitempty"`
	RSS         *RSSReport         `json:"rss,omitempty"`
	Concurrency *ConcurrencyReport `json:"concurrency,omitempty"`
	Shutdown    *ShutdownReport    `json:"shutdown,omitempty"`
	AllOK       bool               `json:"all_ok"`
}

// wireResponse is the subset of mcp.FormattedResponse needed by the checks,
// with raw Data fragments for exact hint comparison.
type wireResponse struct {
	Tool              string                     `json:"tool"`
	Summary           string                     `json:"summary"`
	Truncated         bool                       `json:"truncated"`
	Total             int                        `json:"total"`
	Returned          int                        `json:"returned"`
	ConfidenceSummary mcp.ConfidenceSummary      `json:"confidence_summary"`
	Metadata          mcp.ResponseMetadata       `json:"metadata"`
	Data              map[string]json.RawMessage `json:"data"`
}

func newHandler(g *graph.Graph, budgets map[string]int) *mcp.Handler {
	return mcp.NewHandler(g, mcp.FormatterConfig{
		RepoRoot:       ".",
		RepoName:       "scale-verify",
		ToolBudgets:    budgets,
		FixedTimestamp: "2026-12-11T00:00:00Z",
	})
}

func invoke(ctx context.Context, h *mcp.Handler, tool, argsJSON string) (*wireResponse, []byte, error) {
	raw, err := h.HandleCall(ctx, tool, json.RawMessage(argsJSON))
	if err != nil {
		return nil, raw, err
	}
	var w wireResponse
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, raw, fmt.Errorf("unmarshal %s response: %w", err, err)
	}
	return &w, raw, nil
}

func argsFor(symbol string) string {
	b, _ := json.Marshal(map[string]any{"symbol": symbol})
	return string(b)
}

// hintFragment returns the raw unresolved_hints JSON fragment and a stable
// fingerprint of the parsed hint set.
func hintFragment(w *wireResponse) (json.RawMessage, mcp.UnresolvedHints, string, error) {
	raw, ok := w.Data["unresolved_hints"]
	if !ok {
		return nil, mcp.UnresolvedHints{}, "", errors.New("response missing unresolved_hints")
	}
	var hints mcp.UnresolvedHints
	if err := json.Unmarshal(raw, &hints); err != nil {
		return raw, hints, "", fmt.Errorf("unmarshal unresolved_hints: %w", err)
	}
	fp := fingerprintHints(hints)
	return raw, hints, fp, nil
}

func fingerprintHints(h mcp.UnresolvedHints) string {
	b, _ := json.Marshal(h)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func statsFromSamples(samples []float64) Latency {
	if len(samples) == 0 {
		return Latency{}
	}
	sorted := append([]float64(nil), samples...)
	sort.Float64s(sorted)
	return Latency{
		Iterations: len(sorted),
		P50Ms:      percentile(sorted, 0.50),
		P95Ms:      percentile(sorted, 0.95),
		P99Ms:      percentile(sorted, 0.99),
		MaxMs:      sorted[len(sorted)-1],
	}
}

// CheckConsistency verifies A1/A2-style agreement on the exact-scale fixture:
// identical hint count and byte-identical sample fragment across all three
// entries, plus envelope self-consistency.
func CheckConsistency(fx *ScaleFixture) CheckResult {
	h := newHandler(fx.Graph, nil)
	symbol := TargetName
	tools := []string{ToolCallers, ToolImpact, ToolReferences}

	type observed struct {
		tool    string
		w       *wireResponse
		hintRaw json.RawMessage
		hints   mcp.UnresolvedHints
		fp      string
	}
	obs := make([]observed, 0, len(tools))
	var problems []string
	for _, tool := range tools {
		w, raw, err := invoke(context.Background(), h, tool, argsFor(symbol))
		if err != nil {
			return CheckResult{ID: "A1", Title: "three-entry hint consistency (scale)", OK: false, Message: fmt.Sprintf("%s failed: %v", tool, err)}
		}
		hintRaw, hints, fp, err := hintFragment(w)
		if err != nil {
			return CheckResult{ID: "A1", Title: "three-entry hint consistency (scale)", OK: false, Message: fmt.Sprintf("%s: %v; raw=%s", tool, err, string(raw))}
		}
		obs = append(obs, observed{tool: tool, w: w, hintRaw: hintRaw, hints: hints, fp: fp})

		if hints.Count != fx.HintCount {
			problems = append(problems, fmt.Sprintf("%s hint count=%d want %d", tool, hints.Count, fx.HintCount))
		}
		if len(hints.Samples) != graph.MaxUnresolvedHintSamples {
			problems = append(problems, fmt.Sprintf("%s sample count=%d want %d", tool, len(hints.Samples), graph.MaxUnresolvedHintSamples))
		}
		if w.Total < w.Returned {
			problems = append(problems, fmt.Sprintf("%s total=%d < returned=%d", tool, w.Total, w.Returned))
		}
		cs := w.ConfidenceSummary
		if cs.Certain+cs.Likely+cs.Unresolved != w.Returned {
			problems = append(problems, fmt.Sprintf("%s confidence counts %d+%d+%d != returned %d", tool, cs.Certain, cs.Likely, cs.Unresolved, w.Returned))
		}
		if w.Metadata.EstimatedTokens > w.Metadata.TokenBudget {
			problems = append(problems, fmt.Sprintf("%s est tokens %d > budget %d", tool, w.Metadata.EstimatedTokens, w.Metadata.TokenBudget))
		}
	}

	baseFP := obs[0].fp
	baseRaw := string(obs[0].hintRaw)
	for i := 1; i < len(obs); i++ {
		if obs[i].fp != baseFP {
			problems = append(problems, fmt.Sprintf("hint fingerprint mismatch: %s=%s vs %s=%s", obs[0].tool, baseFP, obs[i].tool, obs[i].fp))
		}
		if string(obs[i].hintRaw) != baseRaw {
			problems = append(problems, fmt.Sprintf("hint sample fragment bytes differ between %s and %s", obs[0].tool, obs[i].tool))
		}
	}

	// Canonical first sample must be the lexicographically first sorted site.
	first := obs[0].hints.Samples[0]
	wantFirst := mcp.UnresolvedSiteSample{
		File: "scale/unresolved/callers_00.go", Line: 100, Column: 8,
		CalleeExpr: TargetName, Status: graph.CallStatusUnresolved.String(),
	}
	if first.File != wantFirst.File || first.Line != wantFirst.Line || first.CalleeExpr != wantFirst.CalleeExpr || first.Status != wantFirst.Status {
		problems = append(problems, fmt.Sprintf("canonical first sample=%+v want %+v", first, wantFirst))
	}

	return CheckResult{
		ID:      "A1",
		Title:   "three entries share identical hint count and sample set (2000/8000/500)",
		OK:      len(problems) == 0,
		Message: joinProblems(problems),
		Metrics: map[string]float64{"hint_count": float64(fx.HintCount), "samples": float64(graph.MaxUnresolvedHintSamples)},
	}
}

// CheckPrecision verifies A2 and the precision clause on the decoy fixture.
func CheckPrecision() CheckResult {
	fx, err := BuildPrecisionFixture()
	if err != nil {
		return CheckResult{ID: "A2", Title: "external/decoy exclusion", OK: false, Message: err.Error()}
	}
	h := newHandler(fx.Graph, nil)
	tools := []string{ToolCallers, ToolImpact, ToolReferences}
	var fps []string
	var raws []string
	var counts []int
	var problems []string
	for _, tool := range tools {
		w, _, err := invoke(context.Background(), h, tool, argsFor(fx.Target.QName))
		if err != nil {
			return CheckResult{ID: "A2", Title: "external/decoy exclusion", OK: false, Message: fmt.Sprintf("%s: %v", tool, err)}
		}
		raw, hints, fp, err := hintFragment(w)
		if err != nil {
			return CheckResult{ID: "A2", Title: "external/decoy exclusion", OK: false, Message: fmt.Sprintf("%s: %v", tool, err)}
		}
		fps = append(fps, fp)
		raws = append(raws, string(raw))
		counts = append(counts, hints.Count)
		if hints.Count != fx.Expected {
			problems = append(problems, fmt.Sprintf("%s count=%d want %d", tool, hints.Count, fx.Expected))
		}
		joined := string(raw)
		for _, forbidden := range []string{`other.Helper`, `fmt.Helper`, `"status":"external"`, `builtins::Helper`} {
			if contains(joined, forbidden) {
				problems = append(problems, fmt.Sprintf("%s hint output contains excluded %q", tool, forbidden))
			}
		}
		if !contains(joined, `dyn.Helper`) {
			problems = append(problems, fmt.Sprintf("%s expected plausible dynamic-receiver hint dyn.Helper", tool))
		}
	}
	if fps[0] != fps[1] || fps[1] != fps[2] {
		problems = append(problems, fmt.Sprintf("fingerprints differ: %v", fps))
	}
	if raws[0] != raws[1] || raws[1] != raws[2] {
		problems = append(problems, "raw hint fragments differ across entries")
	}
	return CheckResult{
		ID:      "A2",
		Title:   "external builtins and wrong-qualifier/name decoys excluded; true hints consistent",
		OK:      len(problems) == 0,
		Message: joinProblems(problems),
		Metrics: map[string]float64{"hint_count": float64(counts[0])},
	}
}

// CheckBudget verifies A3/A4 on the mixed-confidence 120-edge fixture under a
// tight per-tool budget: body fits, top-confidence prefix retained, and
// returned/total/confidence summary are self-consistent across all entries.
func CheckBudget() CheckResult {
	fx, err := BuildBudgetFixture()
	if err != nil {
		return CheckResult{ID: "A3", Title: "confidence-priority budget trimming", OK: false, Message: err.Error()}
	}
	const budget = 512
	tight := newHandler(fx.Graph, map[string]int{ToolCallers: budget, ToolImpact: budget, ToolReferences: budget})
	full := newHandler(fx.Graph, map[string]int{ToolCallers: 200000, ToolImpact: 200000, ToolReferences: 200000})
	tools := []string{ToolCallers, ToolImpact, ToolReferences}
	listKey := map[string]string{ToolCallers: "callers", ToolImpact: "impacted", ToolReferences: "references"}

	var problems []string
	maxReturned := 0
	for _, tool := range tools {
		args := `{"symbol":"svc::Process","limit":200}`
		wT, rawT, err := invoke(context.Background(), tight, tool, args)
		if err != nil {
			return CheckResult{ID: "A3", Title: "confidence-priority budget trimming", OK: false, Message: fmt.Sprintf("tight %s: %v", tool, err)}
		}
		wF, _, err := invoke(context.Background(), full, tool, args)
		if err != nil {
			return CheckResult{ID: "A3", Title: "confidence-priority budget trimming", OK: false, Message: fmt.Sprintf("full %s: %v", tool, err)}
		}

		if wT.Metadata.EstimatedTokens > budget {
			problems = append(problems, fmt.Sprintf("%s: est=%d exceeds budget=%d (raw %d bytes)", tool, wT.Metadata.EstimatedTokens, budget, len(rawT)))
		}
		if wT.Total < wT.Returned {
			problems = append(problems, fmt.Sprintf("%s: total=%d < returned=%d", tool, wT.Total, wT.Returned))
		}
		cs := wT.ConfidenceSummary
		if cs.Certain+cs.Likely+cs.Unresolved != wT.Returned {
			problems = append(problems, fmt.Sprintf("%s: confidence sum %d != returned %d", tool, cs.Certain+cs.Likely+cs.Unresolved, wT.Returned))
		}
		if wT.Returned == 0 || wT.Returned >= wT.Total {
			problems = append(problems, fmt.Sprintf("%s: expected partial trim, returned=%d total=%d", tool, wT.Returned, wT.Total))
		}
		if !wT.Truncated {
			problems = append(problems, fmt.Sprintf("%s: truncated flag not set", tool))
		}
		maxReturned = max(maxReturned, wT.Returned)

		// Extract item identity + confidence sequences from both renders.
		tightItems, err := itemSeq(wT.Data[listKey[tool]])
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: decode tight list: %v", tool, err))
			continue
		}
		fullItems, err := itemSeq(wF.Data[listKey[tool]])
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: decode full list: %v", tool, err))
			continue
		}
		if len(fullItems) != fx.Total {
			problems = append(problems, fmt.Sprintf("%s: full list len=%d want %d", tool, len(fullItems), fx.Total))
		}
		if len(tightItems) != wT.Returned {
			problems = append(problems, fmt.Sprintf("%s: decoded items %d != returned %d", tool, len(tightItems), wT.Returned))
		}
		// The budget prefix must equal the first K entries of the
		// confidence-ranked full result (the handler order contract).
		for i, it := range tightItems {
			if i >= len(fullItems) || it.UID != fullItems[i].UID {
				problems = append(problems, fmt.Sprintf("%s: retained item %d is not the confidence-ranked prefix (got %s want %s)", tool, i, it.UID, fullItems[i].UID))
				break
			}
			if it.Confidence < 0.85 {
				problems = append(problems, fmt.Sprintf("%s: retained low-confidence item %s conf=%.2f", tool, it.UID, it.Confidence))
			}
		}
		// Confidence summary must describe exactly the retained prefix.
		wantCertain := 0
		for _, it := range tightItems {
			if it.Confidence >= 0.85 {
				wantCertain++
			}
		}
		if cs.Certain != wantCertain || cs.Likely != wT.Returned-wantCertain {
			problems = append(problems, fmt.Sprintf("%s: summary certain=%d likely=%d but items imply certain=%d", tool, cs.Certain, cs.Likely, wantCertain))
		}
	}

	return CheckResult{
		ID:      "A3/A4",
		Title:   "budget trim keeps confidence prefix, body fits, counts/summary self-consistent",
		OK:      len(problems) == 0,
		Message: joinProblems(problems),
		Metrics: map[string]float64{"budget_tokens": budget, "max_returned": float64(maxReturned)},
	}
}

type itemSeqEntry struct {
	UID        string  `json:"uid"`
	Confidence float32 `json:"confidence"`
}

func itemSeq(raw json.RawMessage) ([]itemSeqEntry, error) {
	if len(raw) == 0 {
		return nil, errors.New("list fragment missing")
	}
	var items []struct {
		Symbol *struct {
			UID string `json:"uid"`
		} `json:"symbol"`
		UID        string  `json:"uid"` // ImpactEntry has no top-level uid; symbol carries it
		Confidence float32 `json:"confidence"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	out := make([]itemSeqEntry, 0, len(items))
	for _, it := range items {
		uid := it.UID
		if it.Symbol != nil {
			uid = it.Symbol.UID
		}
		out = append(out, itemSeqEntry{UID: uid, Confidence: it.Confidence})
	}
	return out, nil
}

func joinProblems(ps []string) string {
	if len(ps) == 0 {
		return ""
	}
	out := ""
	for i, p := range ps {
		if i > 0 {
			out += "; "
		}
		out += p
	}
	if len(out) > 1200 {
		out = out[:1200] + "..."
	}
	return out
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && indexOf(s, sub) >= 0
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// RunAll executes every acceptance check and returns the aggregate report.
// perfIterations <= 0 uses DefaultIterations; runPerf may be skipped by the
// race-enabled Go test via build tags in the test file.
func RunAll(ctx context.Context, fx *ScaleFixture, perfIterations, goroutines, roundsPerG int, runPerf, runShutdown bool) (*Report, error) {
	if fx == nil {
		var err error
		fx, err = BuildScaleGraph(DefaultScaleConfig())
		if err != nil {
			return nil, err
		}
	}
	if perfIterations <= 0 {
		perfIterations = DefaultIterations
	}
	if goroutines <= 0 {
		goroutines = DefaultGoroutines
	}
	if roundsPerG <= 0 {
		roundsPerG = DefaultRoundsPerG
	}

	rep := &Report{
		StartedAt: time.Now().UTC().Format(time.RFC3339),
		GoVersion: runtime.Version(),
		Platform:  runtime.GOOS + "/" + runtime.GOARCH,
		Scale: ScaleCounts{
			Symbols:         fx.Graph.NodeCount(),
			Edges:           fx.Graph.EdgeCount(),
			UnresolvedSites: fx.Graph.CallSiteCount(),
		},
	}

	rep.Checks = append(rep.Checks, CheckConsistency(fx))
	rep.Checks = append(rep.Checks, CheckPrecision())
	rep.Checks = append(rep.Checks, CheckBudget())
	rep.Checks = append(rep.Checks, CheckScaleCounts(fx))

	if runPerf {
		lat, rss, perfCheck := RunPerf(fx, perfIterations)
		rep.Latency = lat
		rep.RSS = rss
		rep.Checks = append(rep.Checks, perfCheck)
	}
	conc, concCheck := RunConcurrency(fx, goroutines, roundsPerG)
	rep.Concurrency = conc
	rep.Checks = append(rep.Checks, concCheck)

	if runShutdown {
		sd, sdCheck := RunShutdown()
		rep.Shutdown = sd
		rep.Checks = append(rep.Checks, sdCheck)
	}

	rep.AllOK = true
	for _, c := range rep.Checks {
		if !c.OK {
			rep.AllOK = false
		}
	}
	return rep, nil
}

// CheckScaleCounts asserts the exact 2000/8000/500 reproduction shape.
func CheckScaleCounts(fx *ScaleFixture) CheckResult {
	var problems []string
	if fx.Graph.NodeCount() != 2000 {
		problems = append(problems, fmt.Sprintf("nodes=%d want 2000", fx.Graph.NodeCount()))
	}
	if fx.Graph.EdgeCount() != 8000 {
		problems = append(problems, fmt.Sprintf("edges=%d want 8000", fx.Graph.EdgeCount()))
	}
	if fx.Graph.CallSiteCount() != 500 {
		problems = append(problems, fmt.Sprintf("callsites=%d want 500", fx.Graph.CallSiteCount()))
	}
	if err := fx.Graph.VerifyIndexConsistency(); err != nil {
		problems = append(problems, "index consistency: "+err.Error())
	}
	return CheckResult{
		ID:      "A5-shape",
		Title:   "reproducible sample repo has exactly 2000 symbols / 8000 edges / 500 unresolved sites",
		OK:      len(problems) == 0,
		Message: joinProblems(problems),
		Metrics: map[string]float64{
			"symbols":          float64(fx.Graph.NodeCount()),
			"edges":            float64(fx.Graph.EdgeCount()),
			"unresolved_sites": float64(fx.Graph.CallSiteCount()),
		},
	}
}
