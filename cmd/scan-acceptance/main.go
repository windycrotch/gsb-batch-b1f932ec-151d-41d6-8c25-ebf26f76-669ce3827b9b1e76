// Command scan-acceptance is the reproducible acceptance harness for the
// scan-lifecycle guarantees: required-analyzer failure, explicit coverage
// gaps (including real inventory truncation), concurrency isolation and
// stable output order, cancellation/shutdown terminalization with partial
// results and resource release, and the performance/determinism budget.
//
// It drives the real entry points - pkg/scanner.Scanner.Scan and the
// internal/api HTTP server mounted exactly as cmd/mcp-scanner-api mounts
// it - with locally generated fake targets (deterministic source trees) and
// fake analyzers that exercise real coverage and cancellation paths rather
// than returning fixed conclusions.
//
// Run:
//
//	go run ./cmd/scan-acceptance                # full budget
//	go run ./cmd/scan-acceptance -quick          # small fast smoke
//	go run ./cmd/scan-acceptance -report r.json  # write a JSON summary
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/devlab-group/mcp-scanner/internal/api"
	"github.com/devlab-group/mcp-scanner/internal/policy"
	"github.com/devlab-group/mcp-scanner/internal/source"
	"github.com/devlab-group/mcp-scanner/pkg/analyzer"
	"github.com/devlab-group/mcp-scanner/pkg/model"
	"github.com/devlab-group/mcp-scanner/pkg/scanner"
)

type config struct {
	Files      int    `json:"files"`
	Analyzers  int    `json:"analyzers"`
	Concurrent int    `json:"concurrent"`
	Repeat     int    `json:"repeat"`
	Quick      bool   `json:"quick"`
	PerfOnly   bool   `json:"perf_only"`
	ReportPath string `json:"report_path,omitempty"`
}

func main() {
	cfg := config{}
	flag.IntVar(&cfg.Files, "files", 500, "number of source files in the fake target tree")
	flag.IntVar(&cfg.Analyzers, "analyzers", 10, "number of fake analyzers per scan")
	flag.IntVar(&cfg.Concurrent, "concurrent", 20, "number of concurrent scans in the perf wave")
	flag.IntVar(&cfg.Repeat, "repeat", 50, "number of consecutive scans for the determinism check")
	flag.BoolVar(&cfg.Quick, "quick", false, "use small counts for a fast smoke run")
	flag.BoolVar(&cfg.PerfOnly, "perf-only", false, "run only the performance/determinism scenario")
	flag.StringVar(&cfg.ReportPath, "report", "", "write the JSON acceptance summary to this path")
	flag.Parse()
	if cfg.Quick {
		cfg.Files, cfg.Analyzers, cfg.Concurrent, cfg.Repeat = 64, 4, 4, 5
	}

	rep := newReporter(cfg)
	h := &harness{cfg: cfg, rep: rep, http: &http.Client{Timeout: 60 * time.Second}}

	if cfg.PerfOnly {
		h.scenarioPerformanceAndDeterminism()
	} else {
		h.scenarioRequiredFailures()
		h.scenarioCoverageGaps()
		h.scenarioConcurrentIsolation()
		h.scenarioCancelPreservesPartial()
		h.scenarioShutdownDrain()
		h.scenarioPerformanceAndDeterminism()
	}

	summary := rep.summary()
	if cfg.ReportPath != "" {
		if err := writeReport(cfg.ReportPath, summary); err != nil {
			fmt.Fprintf(os.Stderr, "write report: %v\n", err)
		}
	}
	rep.print()
	if rep.fail > 0 {
		fmt.Printf("\nACCEPTANCE FAILED: %d check(s) failed\n", rep.fail)
		os.Exit(1)
	}
	fmt.Printf("\nACCEPTANCE PASSED: %d check(s) across %d scenario(s)\n", rep.pass, len(summary.Scenarios))
}

// ---------------------------------------------------------------------------
// reporting
// ---------------------------------------------------------------------------

type check struct {
	Name   string `json:"name"`
	Pass   bool   `json:"pass"`
	Detail string `json:"detail,omitempty"`
}

type scenarioReport struct {
	Name    string         `json:"name"`
	Pass    bool           `json:"pass"`
	Checks  []check        `json:"checks"`
	Metrics map[string]any `json:"metrics,omitempty"`
}

type report struct {
	StartedAt time.Time        `json:"started_at"`
	Host      string           `json:"host"`
	Config    config           `json:"config"`
	Scenarios []scenarioReport `json:"scenarios"`
	Pass      int              `json:"pass_checks"`
	Fail      int              `json:"fail_checks"`
}

type reporter struct {
	mu        sync.Mutex
	cfg       config
	pass      int
	fail      int
	scenarios []scenarioReport
	cur       *scenarioReport
}

func newReporter(cfg config) *reporter {
	return &reporter{cfg: cfg}
}

func (r *reporter) begin(name string) *scenarioReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.scenarios = append(r.scenarios, scenarioReport{Name: name, Checks: []check{}, Metrics: map[string]any{}})
	r.cur = &r.scenarios[len(r.scenarios)-1]
	return r.cur
}

func (r *reporter) add(c check) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur != nil {
		r.cur.Checks = append(r.cur.Checks, c)
	}
	if c.Pass {
		r.pass++
		fmt.Printf("  [PASS] %s%s\n", c.Name, detailSuffix(c.Detail))
	} else {
		r.fail++
		fmt.Printf("  [FAIL] %s%s\n", c.Name, detailSuffix(c.Detail))
	}
}

func (r *reporter) metric(key string, value any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur != nil {
		r.cur.Metrics[key] = value
	}
}

func (r *reporter) end() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur != nil {
		r.cur.Pass = true
		for _, c := range r.cur.Checks {
			if !c.Pass {
				r.cur.Pass = false
				break
			}
		}
	}
	r.cur = nil
}

func (r *reporter) print() {
	r.mu.Lock()
	defer r.mu.Unlock()
	fmt.Println("\n=== scenario summary ===")
	for _, s := range r.scenarios {
		mark := "PASS"
		if !s.Pass {
			mark = "FAIL"
		}
		fmt.Printf("  [%s] %s (%d checks)\n", mark, s.Name, len(s.Checks))
		for k, v := range s.Metrics {
			fmt.Printf("         %s = %v\n", k, v)
		}
	}
}

func (r *reporter) summary() report {
	r.mu.Lock()
	defer r.mu.Unlock()
	sc := make([]scenarioReport, len(r.scenarios))
	copy(sc, r.scenarios)
	return report{
		StartedAt: time.Now().UTC(),
		Host:      hostInfo(),
		Config:    r.cfg,
		Scenarios: sc,
		Pass:      r.pass,
		Fail:      r.fail,
	}
}

func detailSuffix(d string) string {
	if d == "" {
		return ""
	}
	return " — " + d
}

func writeReport(path string, rep report) error {
	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

func hostInfo() string {
	host, _ := os.Hostname()
	return fmt.Sprintf("%s/%s cpus=%d", runtime.GOOS, host, runtime.NumCPU())
}

// ---------------------------------------------------------------------------
// harness + fake analyzers
// ---------------------------------------------------------------------------

type harness struct {
	cfg  config
	rep  *reporter
	http *http.Client
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// fnAnalyzer is a scripted analyzer for the acceptance scenarios.
type fnAnalyzer struct {
	name string
	fn   func(ctx context.Context, target model.Target, ac *analyzer.AnalysisContext) model.AnalyzerResult
}

func (a fnAnalyzer) Name() string { return a.name }

func (a fnAnalyzer) Analyze(ctx context.Context, target model.Target, ac *analyzer.AnalysisContext) model.AnalyzerResult {
	return a.fn(ctx, target, ac)
}

// okCoverage is a complete, honestly-accounted result for one file.
func okCoverage(name string) model.AnalyzerResult {
	return model.AnalyzerResult{
		Analyzer: name,
		Status:   model.AnalyzerCompleted,
		Coverage: model.Coverage{FilesDiscovered: 1, FilesParsed: 1},
	}
}

func markerFinding(marker, analyzerName string) model.Finding {
	return model.Finding{
		RuleID:        "acceptance.marker",
		Category:      "acceptance",
		Title:         "acceptance marker " + marker,
		Severity:      model.SeverityLow,
		Confidence:    0.5,
		EvidenceLevel: model.EvidenceStatic,
		Evidence:      []model.Evidence{{Level: model.EvidenceStatic, Description: "synthetic marker from fake analyzer " + analyzerName}},
	}
}

// sourcePreparer runs the REAL source inventory + build (walk, size limits,
// tree-sitter parse, registration discovery) once per scan and publishes the
// graph and its walk coverage exactly like internal/app does.
type sourcePreparer struct{ root string }

func (p sourcePreparer) Prepare(ctx context.Context, _ model.Target) (*analyzer.AnalysisContext, func(), error) {
	ac := &analyzer.AnalysisContext{Artifacts: analyzer.NewArtifacts()}
	g, cov, err := source.Build(ctx, p.root)
	if err != nil {
		return nil, nil, err
	}
	source.Publish(ac.Artifacts, g, cov)
	return ac, func() {}, nil
}

// coverageAnalyzer folds the real walk coverage into its own result, so the
// fake analyzer reports the genuine files/limits the target build saw.
type coverageAnalyzer struct{ name string }

func (a coverageAnalyzer) Name() string { return a.name }

func (a coverageAnalyzer) Analyze(_ context.Context, _ model.Target, ac *analyzer.AnalysisContext) model.AnalyzerResult {
	cov := source.FoldWalkCoverage(ac.Artifacts, model.Coverage{})
	return model.AnalyzerResult{Analyzer: a.name, Status: model.AnalyzerCompleted, Coverage: cov}
}

// trackingPreparer creates a real scratch directory and a closable resource
// handle, and records that the scanner invoked the cleanup. It stands in for
// a live MCP connection plus its temp/package directory.
type trackingPreparer struct {
	mu      sync.Mutex
	cleans  int
	dirs    []string
	closed  atomic.Int32
	prepare atomic.Int32
}

func (p *trackingPreparer) Prepare(_ context.Context, _ model.Target) (*analyzer.AnalysisContext, func(), error) {
	p.prepare.Add(1)
	dir, err := os.MkdirTemp("", "mcp-accept-prep-*")
	if err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "resource.marker"), []byte("held resource"), 0o644); err != nil {
		_ = os.RemoveAll(dir)
		return nil, nil, err
	}
	ac := &analyzer.AnalysisContext{Artifacts: analyzer.NewArtifacts()}
	cleanup := func() {
		p.closed.Add(1)
		p.mu.Lock()
		p.cleans++
		p.dirs = append(p.dirs, dir)
		p.mu.Unlock()
		_ = os.RemoveAll(dir)
	}
	return ac, cleanup, nil
}

func (p *trackingPreparer) cleanupCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cleans
}

func (p *trackingPreparer) dirsRemoved() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, d := range p.dirs {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			return false
		}
	}
	return len(p.dirs) > 0
}

// blockingAnalyzer blocks until its context is done and then returns a
// completed-looking result with an optional partial finding. The scanner's
// deadline/cancellation override is what downgrades it.
type blockingAnalyzer struct {
	name        string
	withFinding bool
	started     chan struct{}
	startOnce   sync.Once
	running     atomic.Int64
}

func (a *blockingAnalyzer) Name() string { return a.name }

func (a *blockingAnalyzer) Analyze(ctx context.Context, _ model.Target, _ *analyzer.AnalysisContext) model.AnalyzerResult {
	a.running.Add(1)
	a.startOnce.Do(func() { close(a.started) })
	<-ctx.Done()
	res := model.AnalyzerResult{
		Analyzer: a.name,
		Status:   model.AnalyzerCompleted,
		Coverage: model.Coverage{CapabilitiesDiscovered: 1, CapabilitiesAnalyzed: 1},
	}
	if a.withFinding {
		res.Findings = []model.Finding{markerFinding("partial-work", a.name)}
	}
	return res
}

// ---------------------------------------------------------------------------
// fake target trees
// ---------------------------------------------------------------------------

// writePerfTree writes exactly n deterministic, syntactically simple Go files
// into dir. file_000 carries a recognized MCP SDK registration so the real
// source build reports a discovered capability and no "no registration" gap.
func writePerfTree(dir string, n int) error {
	if n < 1 {
		n = 1
	}
	for i := 0; i < n; i++ {
		var b strings.Builder
		fmt.Fprintf(&b, "package faketarget\n\n")
		if i == 0 {
			b.WriteString("import \"github.com/modelcontextprotocol/go-sdk/mcp\"\n\n")
			b.WriteString("func PerfEchoHandler(ctx context.Context, args struct{ Text string }) (string, error) {\n")
			b.WriteString("\treturn args.Text, nil\n}\n\n")
			b.WriteString("func RegisterPerf(s *mcp.Server) {\n")
			b.WriteString("\ts.AddTool(&mcp.Tool{Name: \"perf_echo\", Description: \"deterministic acceptance target\"}, PerfEchoHandler)\n")
			b.WriteString("}\n")
		} else {
			fmt.Fprintf(&b, "// File %03d is deterministic fake source for the acceptance budget.\n", i)
			fmt.Fprintf(&b, "func FakeFunction%03d(input string) string {\n", i)
			fmt.Fprintf(&b, "\tout := input\n")
			for k := 0; k < 4; k++ {
				fmt.Fprintf(&b, "\tout = fmt.Sprintf(\"%%s-%d\", out)\n", k)
			}
			b.WriteString("\treturn out\n}\n")
			b.WriteString("\nvar fakeValue" + itoa(i) + " = FakeFunction" + itoaPad(i) + "(\"seed\")\n")
		}
		name := fmt.Sprintf("file_%03d.go", i)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(b.String()), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func itoa(i int) string    { return fmt.Sprintf("%d", i) }
func itoaPad(i int) string { return fmt.Sprintf("%03d", i) }

// writeTruncationTree writes a small tree plus one file larger than the
// inventory's per-file size cap, so the real walk records a truncation limit.
func writeTruncationTree(dir string) error {
	for i := 0; i < 12; i++ {
		src := fmt.Sprintf("package trunctarget\n\nfunc Small%d() int { return %d }\n", i, i)
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("small_%02d.go", i)), []byte(src), 0o644); err != nil {
			return err
		}
	}
	var big strings.Builder
	big.WriteString("package trunctarget\n\n// Oversized file: the inventory truncates reads at 512KiB and must record it.\n")
	big.WriteString("var oversizedComment = `")
	big.WriteString(strings.Repeat("x", 700*1024))
	big.WriteString("`\n")
	return os.WriteFile(filepath.Join(dir, "big_oversized.go"), []byte(big.String()), 0o644)
}

// ---------------------------------------------------------------------------
// HTTP helpers
// ---------------------------------------------------------------------------

type submitResponse struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

type scanEnvelope struct {
	ID        string            `json:"id"`
	Status    string            `json:"status"`
	Message   string            `json:"message,omitempty"`
	Result    *model.ScanResult `json:"result,omitempty"`
	Pass      *bool             `json:"pass,omitempty"`
	ExitCode  *int              `json:"exit_code,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
}

func (h *harness) postJSON(base, path string, body any) (int, []byte, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	resp, err := h.http.Post(base+path, "application/json", bytesReader(b))
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, nil
}

func bytesReader(b []byte) *strings.Reader { return strings.NewReader(string(b)) }

func (h *harness) getRaw(base, id string) (int, []byte, error) {
	resp, err := h.http.Get(base + "/v1/scans/" + id)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, err
}

func (h *harness) getScan(base, id string) (*scanEnvelope, []byte, error) {
	code, raw, err := h.getRaw(base, id)
	if err != nil {
		return nil, raw, err
	}
	var env scanEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, raw, fmt.Errorf("decode envelope (http %d): %w", code, err)
	}
	return &env, raw, nil
}

func isTerminalStatus(s string) bool {
	return s == "DONE" || s == "ERROR" || s == "CANCELLED"
}

func (h *harness) waitTerminal(base, id string, timeout time.Duration) (*scanEnvelope, error) {
	deadline := time.Now().Add(timeout)
	var last *scanEnvelope
	for time.Now().Before(deadline) {
		env, _, err := h.getScan(base, id)
		if err == nil {
			last = env
			if isTerminalStatus(env.Status) {
				return env, nil
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if last != nil {
		return last, fmt.Errorf("scan %s did not reach a terminal state within %s (last=%s)", id, timeout, last.Status)
	}
	return nil, fmt.Errorf("scan %s never became readable within %s", id, timeout)
}

func newAPIServer(sc *scanner.Scanner, opts api.Options) (*api.Server, *httptest.Server) {
	srv, err := api.NewServer(sc, opts)
	if err != nil {
		panic(fmt.Sprintf("NewServer: %v", err))
	}
	ts := httptest.NewServer(srv.Handler())
	return srv, ts
}

func baseAPIOptions() api.Options {
	return api.Options{
		Policy:             policy.Default(),
		AllowedTargetKinds: []model.TargetKind{model.TargetRemote},
		MaxConcurrentScans: 32,
		MaxInFlight:        128,
		CancelAwaitTimeout: 8 * time.Second,
		Logger:             discardLogger(),
		ScanOptions:        scanner.Options{Concurrency: 10},
	}
}

// ---------------------------------------------------------------------------
// Scenario 1: required analyzer timeout / crash / error never reads safe
// ---------------------------------------------------------------------------

func (h *harness) scenarioRequiredFailures() {
	h.rep.begin("required-analyzer-failure")
	defer h.rep.end()

	reg := analyzer.NewRegistry()
	for i := 0; i < 9; i++ {
		name := fmt.Sprintf("good-%02d", i)
		n := name
		reg.Register(fnAnalyzer{name: n, fn: func(context.Context, model.Target, *analyzer.AnalysisContext) model.AnalyzerResult {
			return okCoverage(n)
		}})
	}
	reg.Register(fnAnalyzer{name: "slow", fn: func(ctx context.Context, _ model.Target, _ *analyzer.AnalysisContext) model.AnalyzerResult {
		<-ctx.Done()
		return okCoverage("slow") // claims success despite the deadline
	}})
	names := make([]string, 0, 10)
	for i := 0; i < 9; i++ {
		names = append(names, fmt.Sprintf("good-%02d", i))
	}
	names = append(names, "slow")

	sc := scanner.New(reg, nil, discardLogger())
	res, err := sc.Scan(context.Background(), model.Target{Kind: model.TargetSource, Path: "acceptance-fake-target"},
		scanner.Options{Analyzers: names, AnalyzerTimeout: 80 * time.Millisecond, Concurrency: 10})
	h.rep.add(check{"timeout scan returns no error", err == nil, errText(err)})
	if err == nil {
		h.rep.add(check{"timeout: record not COMPLETED", res.Status != model.StatusCompleted, string(res.Status)})
		h.rep.add(check{"timeout: verdict is UNKNOWN", res.Verdict == model.VerdictUnknown, string(res.Verdict)})
		var slow *model.AnalyzerResult
		for i := range res.Analyzers {
			if res.Analyzers[i].Analyzer == "slow" {
				slow = &res.Analyzers[i]
			}
		}
		h.rep.add(check{"timeout: slow analyzer downgraded PARTIAL", slow != nil && slow.Status == model.AnalyzerPartial, statusOf(slow)})
		h.rep.add(check{"timeout: deadline recorded in coverage limits", slow != nil && hasLimitText(slow.Coverage, "deadline"), limitText(slow)})
		preserved := 0
		for i := range res.Analyzers {
			if strings.HasPrefix(res.Analyzers[i].Analyzer, "good-") && res.Analyzers[i].Status == model.AnalyzerCompleted {
				preserved++
			}
		}
		h.rep.add(check{"timeout: the 9 healthy analyzers keep their results", preserved == 9, fmt.Sprintf("%d/9", preserved)})
	}

	// Panic becomes an ERROR result, never takes the scan down and never safe.
	reg2 := analyzer.NewRegistry()
	reg2.Register(fnAnalyzer{name: "good", fn: func(context.Context, model.Target, *analyzer.AnalysisContext) model.AnalyzerResult {
		return okCoverage("good")
	}})
	reg2.Register(fnAnalyzer{name: "boom", fn: func(context.Context, model.Target, *analyzer.AnalysisContext) model.AnalyzerResult {
		panic("acceptance injected crash")
	}})
	sc2 := scanner.New(reg2, nil, discardLogger())
	res2, err := sc2.Scan(context.Background(), model.Target{Kind: model.TargetSource, Path: "x"},
		scanner.Options{Analyzers: []string{"good", "boom"}, Concurrency: 2})
	h.rep.add(check{"panic scan returns no error", err == nil, errText(err)})
	if err == nil {
		h.rep.add(check{"panic: scan STATUS=ERROR", res2.Status == model.StatusError, string(res2.Status)})
		h.rep.add(check{"panic: verdict UNKNOWN", res2.Verdict == model.VerdictUnknown, string(res2.Verdict)})
		boom := analyzerByName(res2, "boom")
		h.rep.add(check{"panic: boom is ERROR with panic message", boom != nil && boom.Status == model.AnalyzerFailed && containsAny(analyzerErrorText(boom), "panicked", "acceptance injected crash"), analyzerErrorText(boom)})
	}

	// Explicit fatal analyzer error.
	reg3 := analyzer.NewRegistry()
	reg3.Register(fnAnalyzer{name: "dead", fn: func(context.Context, model.Target, *analyzer.AnalysisContext) model.AnalyzerResult {
		return model.Errorf("dead", "timeout", "required analyzer timed out")
	}})
	sc3 := scanner.New(reg3, nil, discardLogger())
	res3, err := sc3.Scan(context.Background(), model.Target{Kind: model.TargetSource, Path: "x"},
		scanner.Options{Analyzers: []string{"dead"}})
	h.rep.add(check{"error scan returns no error", err == nil, errText(err)})
	if err == nil {
		h.rep.add(check{"fatal error: not safe", res3.Status != model.StatusCompleted && res3.Verdict == model.VerdictUnknown,
			fmt.Sprintf("%s/%s", res3.Status, res3.Verdict)})
	}
}

// ---------------------------------------------------------------------------
// Scenario 2: unknown truncation and limits are explicit coverage gaps
// ---------------------------------------------------------------------------

func (h *harness) scenarioCoverageGaps() {
	h.rep.begin("coverage-gaps")
	defer h.rep.end()

	// (a) Unexplained accounting: 100 discovered, only 80 parsed -> the 20
	// unaccounted files are a gap even though the analyzer said COMPLETED.
	reg := analyzer.NewRegistry()
	reg.Register(fnAnalyzer{name: "mystery", fn: func(context.Context, model.Target, *analyzer.AnalysisContext) model.AnalyzerResult {
		return model.AnalyzerResult{
			Analyzer: "mystery", Status: model.AnalyzerCompleted,
			Coverage: model.Coverage{FilesDiscovered: 100, FilesParsed: 80},
		}
	}})
	sc := scanner.New(reg, nil, discardLogger())
	res, err := sc.Scan(context.Background(), model.Target{Kind: model.TargetSource, Path: "x"},
		scanner.Options{Analyzers: []string{"mystery"}})
	h.rep.add(check{"unaccounted: scan runs", err == nil, errText(err)})
	if err == nil {
		joined := strings.Join(res.VerdictReasons, " | ")
		h.rep.add(check{"unaccounted: PARTIAL/UNKNOWN", res.Status == model.StatusPartial && res.Verdict == model.VerdictUnknown,
			fmt.Sprintf("%s/%s", res.Status, res.Verdict)})
		h.rep.add(check{"unaccounted: gap names never-accounted files", strings.Contains(joined, "never accounted for"), joined})
	}

	// (b) An explicit limit hit is always a gap.
	reg2 := analyzer.NewRegistry()
	reg2.Register(fnAnalyzer{name: "capped", fn: func(context.Context, model.Target, *analyzer.AnalysisContext) model.AnalyzerResult {
		cov := model.Coverage{FilesDiscovered: 500, FilesParsed: 500}
		cov.LimitsHit = []string{"file count limit reached (500 files)"}
		return model.AnalyzerResult{Analyzer: "capped", Status: model.AnalyzerCompleted, Coverage: cov}
	}})
	sc2 := scanner.New(reg2, nil, discardLogger())
	res2, err := sc2.Scan(context.Background(), model.Target{Kind: model.TargetSource, Path: "x"},
		scanner.Options{Analyzers: []string{"capped"}})
	h.rep.add(check{"limit: scan runs", err == nil, errText(err)})
	if err == nil {
		joined := strings.Join(res2.VerdictReasons, " | ")
		h.rep.add(check{"limit: PARTIAL/UNKNOWN", res2.Status == model.StatusPartial && res2.Verdict == model.VerdictUnknown,
			fmt.Sprintf("%s/%s", res2.Status, res2.Verdict)})
		h.rep.add(check{"limit: reason names the scanner limit", strings.Contains(joined, "scanner limit stopped the analysis"), joined})
	}

	// (c) Real inventory truncation of an oversized file through the real
	// source.Build + Scanner entry, with fake coverage analyzers.
	dir, err := os.MkdirTemp("", "mcp-accept-trunc-*")
	if err != nil {
		h.rep.add(check{"truncation tree created", false, err.Error()})
		return
	}
	defer os.RemoveAll(dir)
	if err := writeTruncationTree(dir); err != nil {
		h.rep.add(check{"truncation tree written", false, err.Error()})
		return
	}
	reg3 := analyzer.NewRegistry()
	reg3.Register(coverageAnalyzer{name: "cov-a"})
	reg3.Register(coverageAnalyzer{name: "cov-b"})
	sc3 := scanner.New(reg3, sourcePreparer{root: dir}, discardLogger())
	res3, err := sc3.Scan(context.Background(), model.Target{Kind: model.TargetSource, Path: dir},
		scanner.Options{Analyzers: []string{"cov-a", "cov-b"}, Concurrency: 2, Timeout: 60 * time.Second})
	h.rep.add(check{"real truncation scan runs", err == nil, errText(err)})
	if err == nil {
		allLimits := collectLimits(res3)
		joined := strings.Join(res3.VerdictReasons, " | ") + " || " + strings.Join(allLimits, " | ")
		h.rep.add(check{"real truncation: size-limit recorded as coverage gap", strings.Contains(joined, "byte size limit"), joined})
		h.rep.add(check{"real truncation: scan is PARTIAL/UNKNOWN (not safe)", res3.Status == model.StatusPartial && res3.Verdict == model.VerdictUnknown,
			fmt.Sprintf("%s/%s", res3.Status, res3.Verdict)})
		h.rep.add(check{"real truncation: files were actually parsed", res3.Coverage.FilesParsed > 0,
			fmt.Sprintf("parsed=%d discovered=%d", res3.Coverage.FilesParsed, res3.Coverage.FilesDiscovered)})
		h.rep.metric("truncation_limits", allLimits)
	}
}

// ---------------------------------------------------------------------------
// Scenario 3: 20 concurrent scans of one target stay isolated and ordered
// ---------------------------------------------------------------------------

func (h *harness) scenarioConcurrentIsolation() {
	h.rep.begin("concurrent-isolation-order")
	defer h.rep.end()

	const n = 20
	reg := analyzer.NewRegistry()
	for i := 0; i < n; i++ {
		marker := fmt.Sprintf("iso-%02d", i)
		name := "marker-" + marker
		mk := marker
		reg.Register(fnAnalyzer{name: name, fn: func(context.Context, model.Target, *analyzer.AnalysisContext) model.AnalyzerResult {
			return model.AnalyzerResult{
				Analyzer: name, Status: model.AnalyzerCompleted, Required: true,
				Coverage: model.Coverage{CapabilitiesDiscovered: 1, CapabilitiesAnalyzed: 1},
				Findings: []model.Finding{markerFinding(mk, name)},
			}
		}})
	}
	sc := scanner.New(reg, nil, discardLogger())
	srv, ts := newAPIServer(sc, baseAPIOptions())
	defer ts.Close()
	defer srv.Shutdown(context.Background())

	base := ts.URL
	target := map[string]any{"kind": "remote", "url": "http://127.0.0.1:1/mcp"}

	type submission struct {
		index int
		id    string
	}
	var wg sync.WaitGroup
	subs := make([]submission, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := map[string]any{
				"target":    target,
				"analyzers": []string{fmt.Sprintf("marker-iso-%02d", i)},
			}
			code, raw, err := h.postJSON(base, "/v1/scans", body)
			if err != nil {
				errs[i] = err
				return
			}
			if code != http.StatusAccepted {
				errs[i] = fmt.Errorf("submit %d status=%d body=%s", i, code, string(raw))
				return
			}
			var sr submitResponse
			if err := json.Unmarshal(raw, &sr); err != nil {
				errs[i] = err
				return
			}
			subs[i] = submission{index: i, id: sr.ID}
		}(i)
	}
	wg.Wait()

	submitOK := true
	for i, err := range errs {
		if err != nil {
			submitOK = false
			h.rep.add(check{fmt.Sprintf("submission %02d accepted", i), false, err.Error()})
		}
	}
	h.rep.add(check{"all 20 concurrent submissions accepted (202)", submitOK, ""})
	if !submitOK {
		return
	}

	envs := make([]*scanEnvelope, n)
	raws1 := make([][]byte, n)
	raws2 := make([][]byte, n)
	scanIDs := map[string]bool{}
	isolationOK := true
	orderOK := true
	for i, sub := range subs {
		env, err := h.waitTerminal(base, sub.id, 30*time.Second)
		if err != nil {
			h.rep.add(check{fmt.Sprintf("scan %02d terminal", i), false, err.Error()})
			isolationOK = false
			continue
		}
		envs[i] = env
		if env.Status != "DONE" {
			h.rep.add(check{fmt.Sprintf("scan %02d record DONE", i), false, "status=" + env.Status + " msg=" + env.Message})
			isolationOK = false
		}
		if env.Result == nil {
			h.rep.add(check{fmt.Sprintf("scan %02d has result", i), false, "nil result"})
			isolationOK = false
			continue
		}
		scanIDs[env.Result.ScanID] = true
		// Exactly one analyzer, and it must be this scan's own marker.
		if len(env.Result.Analyzers) != 1 || env.Result.Analyzers[0].Analyzer != fmt.Sprintf("marker-iso-%02d", i) {
			orderOK = false
			h.rep.add(check{fmt.Sprintf("scan %02d analyzer identity", i), false, analyzerList(env.Result)})
		}
		titles := findingTitles(env.Result)
		want := "acceptance marker iso-" + fmt.Sprintf("%02d", i)
		if len(titles) != 1 || titles[0] != want {
			isolationOK = false
			h.rep.add(check{fmt.Sprintf("scan %02d contains only its own marker", i), false, strings.Join(titles, ",")})
		}
		// Two consecutive GETs must return byte-identical envelopes.
		_, r1, err1 := h.getRaw(base, sub.id)
		_, r2, err2 := h.getRaw(base, sub.id)
		if err1 == nil && err2 == nil {
			raws1[i], raws2[i] = r1, r2
			if string(r1) != string(r2) {
				orderOK = false
				h.rep.add(check{fmt.Sprintf("scan %02d repeated GET byte-stable", i), false, "responses differ"})
			}
		}
	}
	h.rep.add(check{"20 records carry 20 distinct scanner scan_ids", len(scanIDs) == n, fmt.Sprintf("%d distinct", len(scanIDs))})
	h.rep.add(check{"no marker results leaked across records", isolationOK, "each record contained exactly its own marker"})
	h.rep.add(check{"analyzer/result order stable and repeated GETs byte-identical", orderOK, ""})
	h.rep.metric("concurrent_scans", n)
}

// ---------------------------------------------------------------------------
// Scenario 4: cancel mid-run -> CANCELLED terminal, partial kept, resources
// released; repeated to prove the path is stable.
// ---------------------------------------------------------------------------

func (h *harness) scenarioCancelPreservesPartial() {
	h.rep.begin("cancel-partial-results-resources")
	defer h.rep.end()

	const rounds = 5
	allOK := true
	for round := 0; round < rounds; round++ {
		prep := &trackingPreparer{}
		canceler := &blockingAnalyzer{name: "canceler", withFinding: true, started: make(chan struct{})}
		quickName := "quick"
		reg := analyzer.NewRegistry()
		reg.Register(fnAnalyzer{name: quickName, fn: func(context.Context, model.Target, *analyzer.AnalysisContext) model.AnalyzerResult {
			return okCoverage(quickName)
		}})
		reg.Register(canceler)
		sc := scanner.New(reg, prep, discardLogger())
		srv, ts := newAPIServer(sc, baseAPIOptions())

		body := map[string]any{
			"target":    map[string]any{"kind": "remote", "url": "http://127.0.0.1:1/mcp"},
			"analyzers": []string{quickName, "canceler"},
		}
		code, raw, err := h.postJSON(ts.URL, "/v1/scans", body)
		if err != nil || code != http.StatusAccepted {
			h.rep.add(check{fmt.Sprintf("round %d submit", round), false, fmt.Sprintf("code=%d err=%v body=%s", code, err, string(raw))})
			ts.Close()
			srv.Shutdown(context.Background())
			allOK = false
			continue
		}
		var sr submitResponse
		_ = json.Unmarshal(raw, &sr)

		// Wait until the canceler is actually running.
		select {
		case <-canceler.started:
		case <-time.After(5 * time.Second):
			h.rep.add(check{fmt.Sprintf("round %d canceler started", round), false, "timeout"})
			allOK = false
		}

		// Cancel through the real HTTP action; the handler waits for the
		// terminal record and returns the final envelope.
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/v1/scans/"+sr.ID+"/cancel", nil)
		resp, err := h.http.Do(req)
		if err != nil {
			h.rep.add(check{fmt.Sprintf("round %d cancel request", round), false, err.Error()})
			ts.Close()
			srv.Shutdown(context.Background())
			allOK = false
			continue
		}
		cancelRaw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		var env scanEnvelope
		_ = json.Unmarshal(cancelRaw, &env)

		ok := resp.StatusCode == http.StatusOK && env.Status == "CANCELLED"
		detail := fmt.Sprintf("http=%d status=%s body=%s", resp.StatusCode, env.Status, truncate(string(cancelRaw), 200))
		h.rep.add(check{fmt.Sprintf("round %d cancel returns CANCELLED terminal", round), ok, detail})
		allOK = allOK && ok

		ok = env.Result != nil && env.Result.Status == model.StatusPartial && env.Result.Verdict == model.VerdictUnknown
		h.rep.add(check{fmt.Sprintf("round %d partial result preserved and fail-closed", round), ok, resultBrief(env.Result)})
		allOK = allOK && ok

		hasPartialFinding := env.Result != nil && hasFindingTitle(env.Result, "acceptance marker partial-work")
		h.rep.add(check{fmt.Sprintf("round %d produced finding survives cancellation", round), hasPartialFinding, ""})
		allOK = allOK && hasPartialFinding

		ok = env.Pass != nil && !*env.Pass && env.ExitCode != nil && *env.ExitCode == policy.ExitIncomplete
		h.rep.add(check{fmt.Sprintf("round %d decision is non-pass exit=3", round), ok, decisionBrief(env.Pass, env.ExitCode)})
		allOK = allOK && ok

		// The preparer cleanup (connection/scratch release) must have run.
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && prep.cleanupCount() != 1 {
			time.Sleep(10 * time.Millisecond)
		}
		ok = prep.cleanupCount() == 1 && prep.dirsRemoved()
		h.rep.add(check{fmt.Sprintf("round %d preparer cleanup ran and scratch dir removed", round), ok,
			fmt.Sprintf("cleans=%d dirsRemoved=%v", prep.cleanupCount(), prep.dirsRemoved())})
		allOK = allOK && ok

		// A later GET still reads the terminal CANCELLED record.
		again, err := h.waitTerminal(ts.URL, sr.ID, 2*time.Second)
		ok = err == nil && again.Status == "CANCELLED"
		h.rep.add(check{fmt.Sprintf("round %d GET after cancel stays CANCELLED", round), ok, errText(err)})
		allOK = allOK && ok

		ts.Close()
		_ = srv.Shutdown(context.Background())
	}
	h.rep.metric("cancel_rounds", rounds)
	h.rep.add(check{"all cancel rounds satisfied the lifecycle contract", allOK, ""})
}

// ---------------------------------------------------------------------------
// Scenario 5: server shutdown cancels and drains every scan to a terminal
// record; running scans keep partial results and release resources.
// ---------------------------------------------------------------------------

func (h *harness) scenarioShutdownDrain() {
	h.rep.begin("shutdown-drain-terminalizes")
	defer h.rep.end()

	const total = 12
	prep := &trackingPreparer{}
	slow := &blockingAnalyzer{name: "slow-shutdown", started: make(chan struct{})}
	reg := analyzer.NewRegistry()
	reg.Register(slow)
	sc := scanner.New(reg, prep, discardLogger())

	opts := baseAPIOptions()
	opts.MaxConcurrentScans = 2
	opts.MaxInFlight = 64
	srv, ts := newAPIServer(sc, opts)
	defer ts.Close()

	ids := make([]string, total)
	for i := 0; i < total; i++ {
		body := map[string]any{
			"target":    map[string]any{"kind": "remote", "url": "http://127.0.0.1:1/mcp"},
			"analyzers": []string{"slow-shutdown"},
		}
		code, raw, err := h.postJSON(ts.URL, "/v1/scans", body)
		if err != nil || code != http.StatusAccepted {
			h.rep.add(check{fmt.Sprintf("shutdown submit %d", i), false, fmt.Sprintf("code=%d err=%v", code, err)})
			return
		}
		var sr submitResponse
		_ = json.Unmarshal(raw, &sr)
		ids[i] = sr.ID
	}

	// Wait until two scans are actually running inside analyzers (the
	// concurrency cap), with the rest queued.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && slow.running.Load() < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	h.rep.add(check{"two scans are running when shutdown begins", slow.running.Load() >= 2,
		fmt.Sprintf("running=%d", slow.running.Load())})

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	start := time.Now()
	err := srv.Shutdown(shutdownCtx)
	drain := time.Since(start)
	h.rep.add(check{"Shutdown drains within budget", err == nil, fmt.Sprintf("drain=%s err=%v", drain, err)})

	allCancelled := true
	withPartial := 0
	for _, id := range ids {
		env, err := h.waitTerminal(ts.URL, id, 3*time.Second)
		if err != nil {
			allCancelled = false
			h.rep.add(check{"shutdown record readable " + id, false, err.Error()})
			continue
		}
		if env.Status != "CANCELLED" {
			allCancelled = false
			h.rep.add(check{"record " + id + " CANCELLED", false, "status=" + env.Status})
		}
		if env.Result != nil && env.Result.Status == model.StatusPartial {
			withPartial++
		}
	}
	h.rep.add(check{"all 12 records reached CANCELLED after shutdown", allCancelled, ""})
	h.rep.add(check{"the 2 running scans retained PARTIAL results", withPartial >= 2,
		fmt.Sprintf("partial_results=%d", withPartial)})

	// Only the scans that entered the scanner acquired preparer resources;
	// with the deterministic slot re-check that is exactly the two holders.
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && prep.cleanupCount() < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	h.rep.add(check{"running scans released preparer resources", prep.cleanupCount() == 2 && prep.dirsRemoved(),
		fmt.Sprintf("cleans=%d dirsRemoved=%v prepares=%d", prep.cleanupCount(), prep.dirsRemoved(), prep.prepare.Load())})
	h.rep.metric("submitted_scans", total)
	h.rep.metric("drain_duration", drain.String())
}

// ---------------------------------------------------------------------------
// Scenario 6: performance budget + 50-run byte determinism + memory stability
// ---------------------------------------------------------------------------

func (h *harness) scenarioPerformanceAndDeterminism() {
	h.rep.begin("performance-determinism-memory")
	defer h.rep.end()

	dir, err := os.MkdirTemp("", "mcp-accept-perf-*")
	if err != nil {
		h.rep.add(check{"perf tree created", false, err.Error()})
		return
	}
	defer os.RemoveAll(dir)
	if err := writePerfTree(dir, h.cfg.Files); err != nil {
		h.rep.add(check{"perf tree written", false, err.Error()})
		return
	}
	if n, _ := filepath.Glob(filepath.Join(dir, "*.go")); len(n) != h.cfg.Files {
		h.rep.add(check{"perf tree has exactly the requested files", false, fmt.Sprintf("got %d want %d", len(n), h.cfg.Files)})
	} else {
		h.rep.add(check{fmt.Sprintf("fake target has %d source files", h.cfg.Files), true, dir})
	}

	reg := analyzer.NewRegistry()
	analyzerNames := make([]string, h.cfg.Analyzers)
	for i := 0; i < h.cfg.Analyzers; i++ {
		name := fmt.Sprintf("perf-%02d", i)
		analyzerNames[i] = name
		a := coverageAnalyzer{name: name}
		reg.Register(a)
	}
	sc := scanner.New(reg, sourcePreparer{root: dir}, discardLogger())
	target := model.Target{Kind: model.TargetSource, Path: dir}
	opts := scanner.Options{
		Analyzers:   analyzerNames,
		Concurrency: h.cfg.Analyzers,
		Timeout:     60 * time.Second,
	}

	// --- concurrent wave: P95 latency and peak resident memory ----------
	var waveWG sync.WaitGroup
	durations := make([]time.Duration, h.cfg.Concurrent)
	var maxWS atomic.Uint64
	stopSampler := make(chan struct{})
	var samplerWG sync.WaitGroup
	samplerWG.Add(1)
	go func() {
		defer samplerWG.Done()
		t := time.NewTicker(25 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stopSampler:
				return
			case <-t.C:
				ws := processWorkingSetBytes()
				for {
					cur := maxWS.Load()
					if ws <= cur || maxWS.CompareAndSwap(cur, ws) {
						break
					}
				}
			}
		}
	}()

	waveStart := time.Now()
	for i := 0; i < h.cfg.Concurrent; i++ {
		waveWG.Add(1)
		go func(i int) {
			defer waveWG.Done()
			start := time.Now()
			res, scanErr := sc.Scan(context.Background(), target, opts)
			durations[i] = time.Since(start)
			if scanErr != nil {
				h.rep.add(check{fmt.Sprintf("wave scan %02d succeeds", i), false, scanErr.Error()})
				return
			}
			if res == nil || res.Status != model.StatusCompleted || res.Verdict != model.VerdictSafe {
				h.rep.add(check{fmt.Sprintf("wave scan %02d complete/safe", i), false, resultBrief(res)})
			}
		}(i)
	}
	waveWG.Wait()
	close(stopSampler)
	samplerWG.Wait()
	waveWall := time.Since(waveStart)

	sorted := append([]time.Duration(nil), durations...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	p95idx := int(math.Ceil(0.95*float64(len(sorted)))) - 1
	if p95idx < 0 {
		p95idx = 0
	}
	p95 := sorted[p95idx]
	p50 := sorted[len(sorted)/2]
	peakWS := maxWS.Load()
	osPeak := processPeakWorkingSetBytes()
	const budgetP95 = 8 * time.Second
	const budgetMem = 512 << 20
	h.rep.add(check{"P95 single-scan latency <= 8s under 20 concurrent scans", p95 <= budgetP95,
		fmt.Sprintf("p50=%s p95=%s max=%s wave_wall=%s", p50, p95, sorted[len(sorted)-1], waveWall)})
	h.rep.add(check{"sampled peak resident memory <= 512MiB", peakWS <= budgetMem,
		fmt.Sprintf("sampled_peak=%s os_peak=%s", humanBytes(peakWS), humanBytes(osPeak))})
	h.rep.metric("p50", p50.String())
	h.rep.metric("p95", p95.String())
	h.rep.metric("max_scan", sorted[len(sorted)-1].String())
	h.rep.metric("wave_wall", waveWall.String())
	h.rep.metric("peak_working_set", humanBytes(peakWS))
	h.rep.metric("os_peak_working_set", humanBytes(osPeak))

	// --- 50 consecutive scans: byte-identical canonical results ------------
	runtime.GC()
	var ms0 runtime.MemStats
	runtime.ReadMemStats(&ms0)
	goroutines0 := runtime.NumGoroutine()
	var canonical []string
	mismatch := 0
	for i := 0; i < h.cfg.Repeat; i++ {
		res, err := sc.Scan(context.Background(), target, opts)
		if err != nil {
			h.rep.add(check{fmt.Sprintf("repeat scan %02d succeeds", i), false, err.Error()})
			continue
		}
		canon, err := canonicalResultBytes(res)
		if err != nil {
			h.rep.add(check{fmt.Sprintf("repeat scan %02d canonical encode", i), false, err.Error()})
			continue
		}
		if i == 0 {
			canonical = append(canonical, string(canon))
			continue
		}
		if string(canon) != canonical[0] {
			mismatch++
			if mismatch <= 3 {
				h.rep.add(check{fmt.Sprintf("repeat %02d byte-identical to first", i), false, "canonical bytes differ"})
			}
		}
	}
	h.rep.add(check{fmt.Sprintf("all %d consecutive scans produce byte-identical canonical results", h.cfg.Repeat), mismatch == 0,
		fmt.Sprintf("mismatches=%d", mismatch)})

	runtime.GC()
	var ms1 runtime.MemStats
	runtime.ReadMemStats(&ms1)
	goroutines1 := runtime.NumGoroutine()
	heapGrowth := int64(ms1.HeapAlloc) - int64(ms0.HeapAlloc)
	h.rep.add(check{"resident/heap memory does not grow across repeats", heapGrowth < 64<<20,
		fmt.Sprintf("heap_alloc before=%s after=%s growth=%s", humanBytes(ms0.HeapAlloc), humanBytes(ms1.HeapAlloc), humanBytes(uint64(maxInt64(heapGrowth))))})
	h.rep.add(check{"goroutine count stable across repeats", goroutines1 <= goroutines0+8,
		fmt.Sprintf("before=%d after=%d", goroutines0, goroutines1)})
	h.rep.metric("repeat_scans", h.cfg.Repeat)
	h.rep.metric("heap_growth", humanBytes(uint64(maxInt64(heapGrowth))))
	h.rep.metric("goroutines_before", goroutines0)
	h.rep.metric("goroutines_after", goroutines1)
}

// canonicalResultBytes marshals the result after removing the inherently
// per-run volatile fields (random scan id and wall-clock timings). Every
// content field - status, verdict, reasons, analyzer order, coverage,
// findings and their stable fingerprints - is compared byte for byte.
func canonicalResultBytes(res *model.ScanResult) ([]byte, error) {
	raw, err := json.Marshal(res)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	doc["scan_id"] = "SCAN_ID"
	doc["started_at"] = "TIME"
	doc["finished_at"] = "TIME"
	doc["duration_ns"] = float64(0)
	if as, ok := doc["analyzers"].([]any); ok {
		for _, a := range as {
			m, ok := a.(map[string]any)
			if !ok {
				continue
			}
			m["started_at"] = "TIME"
			m["finished_at"] = "TIME"
			m["duration_ns"] = float64(0)
		}
	}
	return json.Marshal(doc)
}

// ---------------------------------------------------------------------------
// small helpers
// ---------------------------------------------------------------------------

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func statusOf(a *model.AnalyzerResult) string {
	if a == nil {
		return "<missing>"
	}
	return string(a.Status)
}

func analyzerByName(res *model.ScanResult, name string) *model.AnalyzerResult {
	for i := range res.Analyzers {
		if res.Analyzers[i].Analyzer == name {
			return &res.Analyzers[i]
		}
	}
	return nil
}

func hasLimitText(cov model.Coverage, want string) bool {
	for _, l := range cov.LimitsHit {
		if strings.Contains(l, want) {
			return true
		}
	}
	return false
}

func limitText(a *model.AnalyzerResult) string {
	if a == nil {
		return ""
	}
	return strings.Join(a.Coverage.LimitsHit, " | ")
}

func analyzerErrorText(a *model.AnalyzerResult) string {
	if a == nil {
		return ""
	}
	parts := make([]string, 0, len(a.Errors))
	for _, e := range a.Errors {
		parts = append(parts, e.Kind+": "+e.Message)
	}
	return strings.Join(parts, "; ")
}

func containsAny(s string, wants ...string) bool {
	for _, w := range wants {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

func analyzerList(res *model.ScanResult) string {
	names := make([]string, 0, len(res.Analyzers))
	for _, a := range res.Analyzers {
		names = append(names, a.Analyzer)
	}
	return "[" + strings.Join(names, ",") + "]"
}

func findingTitles(res *model.ScanResult) []string {
	out := make([]string, 0, len(res.Findings))
	for _, f := range res.Findings {
		out = append(out, f.Title)
	}
	return out
}

func hasFindingTitle(res *model.ScanResult, want string) bool {
	for _, f := range res.Findings {
		if f.Title == want {
			return true
		}
	}
	return false
}

func collectLimits(res *model.ScanResult) []string {
	var out []string
	for i := range res.Analyzers {
		out = append(out, res.Analyzers[i].Coverage.LimitsHit...)
	}
	out = append(out, res.Coverage.LimitsHit...)
	return out
}

func resultBrief(res *model.ScanResult) string {
	if res == nil {
		return "nil result"
	}
	return fmt.Sprintf("%s/%s analyzers=%d findings=%d warnings=%d", res.Status, res.Verdict, len(res.Analyzers), len(res.Findings), len(res.Warnings))
}

func decisionBrief(pass *bool, code *int) string {
	return fmt.Sprintf("pass=%v exit=%v", boolPtr(pass), intPtr(code))
}

func boolPtr(p *bool) bool {
	if p == nil {
		return false
	}
	return *p
}

func intPtr(p *int) int {
	if p == nil {
		return -1
	}
	return *p
}

func truncate(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func humanBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	div := uint64(unit)
	exp := 0
	for n/div >= unit {
		div *= unit
		exp++
	}
	suffixes := []string{"KiB", "MiB", "GiB", "TiB"}
	suffix := suffixes[exp]
	if exp >= len(suffixes) {
		suffix = "PiB"
	}
	return fmt.Sprintf("%.1f%s", float64(n)/float64(div), suffix)
}

func maxInt64(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}
