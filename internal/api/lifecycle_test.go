package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/devlab-group/mcp-scanner/internal/policy"
	"github.com/devlab-group/mcp-scanner/pkg/analyzer"
	"github.com/devlab-group/mcp-scanner/pkg/model"
	"github.com/devlab-group/mcp-scanner/pkg/scanner"
)

// These tests drive the real HTTP handler and the real scanner with fake
// analyzers/preparers to lock the lifecycle contract from the task:
//   - cancel -> CANCELLED terminal record with partial results retained and
//     fail-closed decision, plus preparer resource release;
//   - Shutdown -> every queued/running record reaches CANCELLED and only the
//     scans that acquired a slot held resources;
//   - concurrent scans of one target never mix results.

type lifeBlockingAnalyzer struct {
	name        string
	started     chan struct{}
	startOnce   sync.Once
	withFinding bool
}

func (a *lifeBlockingAnalyzer) Name() string { return a.name }

func (a *lifeBlockingAnalyzer) Analyze(ctx context.Context, _ model.Target, _ *analyzer.AnalysisContext) model.AnalyzerResult {
	a.startOnce.Do(func() { close(a.started) })
	<-ctx.Done()
	res := model.AnalyzerResult{
		Analyzer: a.name,
		Status:   model.AnalyzerCompleted,
		Coverage: model.Coverage{CapabilitiesDiscovered: 1, CapabilitiesAnalyzed: 1},
	}
	if a.withFinding {
		res.Findings = []model.Finding{{
			RuleID: "life.partial", Category: "lifecycle", Title: "lifecycle partial finding",
			Severity: model.SeverityLow, Confidence: 0.5, EvidenceLevel: model.EvidenceStatic,
			Evidence: []model.Evidence{{Level: model.EvidenceStatic, Description: "produced before cancellation"}},
		}}
	}
	return res
}

// lifeSignalAnalyzer records every invocation on a buffered channel so tests
// can observe how many scans actually entered the analyzer pool.
type lifeSignalAnalyzer struct {
	name    string
	started chan struct{}
}

func (a *lifeSignalAnalyzer) Name() string { return a.name }

func (a *lifeSignalAnalyzer) Analyze(ctx context.Context, _ model.Target, _ *analyzer.AnalysisContext) model.AnalyzerResult {
	select {
	case a.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return model.AnalyzerResult{
		Analyzer: a.name, Status: model.AnalyzerCompleted,
		Coverage: model.Coverage{CapabilitiesDiscovered: 1, CapabilitiesAnalyzed: 1},
	}
}

type lifeMarkerAnalyzer struct {
	name   string
	marker string
}

func (a lifeMarkerAnalyzer) Name() string { return a.name }

func (a lifeMarkerAnalyzer) Analyze(context.Context, model.Target, *analyzer.AnalysisContext) model.AnalyzerResult {
	return model.AnalyzerResult{
		Analyzer: a.name, Status: model.AnalyzerCompleted,
		Coverage: model.Coverage{CapabilitiesDiscovered: 1, CapabilitiesAnalyzed: 1},
		Findings: []model.Finding{{
			RuleID: "life.marker", Category: "lifecycle", Title: "marker " + a.marker,
			Severity: model.SeverityLow, Confidence: 0.5, EvidenceLevel: model.EvidenceStatic,
			Evidence: []model.Evidence{{Level: model.EvidenceStatic, Description: a.marker}},
		}},
	}
}

type lifePreparer struct {
	mu     sync.Mutex
	cleans int
	dirs   []string
}

func (p *lifePreparer) Prepare(context.Context, model.Target) (*analyzer.AnalysisContext, func(), error) {
	dir, err := os.MkdirTemp("", "mcp-api-life-*")
	if err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "held"), []byte("x"), 0o644); err != nil {
		_ = os.RemoveAll(dir)
		return nil, nil, err
	}
	ac := &analyzer.AnalysisContext{Artifacts: analyzer.NewArtifacts()}
	cleanup := func() {
		p.mu.Lock()
		p.cleans++
		p.dirs = append(p.dirs, dir)
		p.mu.Unlock()
		_ = os.RemoveAll(dir)
	}
	return ac, cleanup, nil
}

func (p *lifePreparer) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cleans
}

func (p *lifePreparer) dirsGone() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, d := range p.dirs {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			return false
		}
	}
	return len(p.dirs) > 0
}

func lifeTestServer(t *testing.T, sc *scanner.Scanner, opts Options) (*Server, *httptest.Server) {
	t.Helper()
	srv, err := NewServer(sc, opts)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	return srv, ts
}

func lifeSubmitErr(ts *httptest.Server, body map[string]any) (string, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	resp, err := http.Post(ts.URL+"/v1/scans", "application/json", bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusAccepted {
		return "", fmt.Errorf("submit status=%d body=%s", resp.StatusCode, string(raw))
	}
	var sub submitResponse
	if err := json.Unmarshal(raw, &sub); err != nil {
		return "", err
	}
	return sub.ID, nil
}

func lifeSubmit(t *testing.T, ts *httptest.Server, body map[string]any) string {
	t.Helper()
	id, err := lifeSubmitErr(ts, body)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func lifeGet(t *testing.T, ts *httptest.Server, id string) getResponse {
	t.Helper()
	resp, err := http.Get(ts.URL + "/v1/scans/" + id)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status=%d body=%s", id, resp.StatusCode, string(raw))
	}
	var env getResponse
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	return env
}

func lifeWaitStatus(t *testing.T, ts *httptest.Server, id, want string, timeout time.Duration) getResponse {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var env getResponse
	for time.Now().Before(deadline) {
		env = lifeGet(t, ts, id)
		if terminalStatus(recordStatus(env.Status)) {
			if env.Status != want {
				t.Fatalf("record %s terminal status=%s want %s (message=%s)", id, env.Status, want, env.Message)
			}
			return env
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("record %s never reached %s (last=%s)", id, want, env.Status)
	return env
}

// TestCancelScanLifecycle verifies the cancel endpoint end to end.
func TestCancelScanLifecycle(t *testing.T) {
	prep := &lifePreparer{}
	slow := &lifeBlockingAnalyzer{name: "life-slow", started: make(chan struct{}), withFinding: true}
	reg := analyzer.NewRegistry()
	reg.Register(fakeAnalyzer{name: "life-quick"})
	reg.Register(slow)
	sc := scanner.New(reg, prep, nil)
	_, ts := lifeTestServer(t, sc, Options{
		Policy:             policy.Default(),
		AllowedTargetKinds: []model.TargetKind{model.TargetRemote},
		MaxConcurrentScans: 4,
		MaxInFlight:        32,
		CancelAwaitTimeout: 5 * time.Second,
	})

	id := lifeSubmit(t, ts, map[string]any{
		"target":    map[string]any{"kind": "remote", "url": "http://127.0.0.1:1/mcp"},
		"analyzers": []string{"life-quick", "life-slow"},
	})

	select {
	case <-slow.started:
	case <-time.After(5 * time.Second):
		t.Fatal("slow analyzer never started")
	}

	resp, err := http.Post(ts.URL+"/v1/scans/"+id+"/cancel", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cancel status=%d body=%s", resp.StatusCode, string(raw))
	}
	var cancelled getResponse
	if err := json.Unmarshal(raw, &cancelled); err != nil {
		t.Fatal(err)
	}
	if cancelled.Status != string(statusCancelled) {
		t.Fatalf("cancel response status=%s want CANCELLED", cancelled.Status)
	}
	if cancelled.Result == nil || cancelled.Result.Status != model.StatusPartial || cancelled.Result.Verdict != model.VerdictUnknown {
		t.Fatalf("cancelled record must retain PARTIAL/UNKNOWN result, got %+v", cancelled.Result)
	}
	found := false
	for _, f := range cancelled.Result.Findings {
		if f.Title == "lifecycle partial finding" {
			found = true
		}
	}
	if !found {
		t.Fatal("the partial finding produced before cancellation was lost")
	}
	if cancelled.Pass == nil || *cancelled.Pass || cancelled.ExitCode == nil || *cancelled.ExitCode != policy.ExitIncomplete {
		t.Fatalf("cancelled scan decision must be fail-closed exit=3, got pass=%v exit=%v", cancelled.Pass, cancelled.ExitCode)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && prep.count() != 1 {
		time.Sleep(10 * time.Millisecond)
	}
	if prep.count() != 1 || !prep.dirsGone() {
		t.Fatalf("preparer cleanup not run / scratch not removed: cleans=%d gone=%v", prep.count(), prep.dirsGone())
	}

	again := lifeWaitStatus(t, ts, id, string(statusCancelled), 3*time.Second)
	if again.Result == nil || len(again.Result.Analyzers) != 2 {
		t.Fatalf("subsequent GET must keep the partial result set: %+v", again.Result)
	}
}

// TestShutdownDrainLifecycle verifies Server.Shutdown cancels queued and
// running scans into CANCELLED records and releases only held resources.
func TestShutdownDrainLifecycle(t *testing.T) {
	prep := &lifePreparer{}
	slow := &lifeSignalAnalyzer{name: "life-shutdown-slow", started: make(chan struct{}, 6)}
	reg := analyzer.NewRegistry()
	reg.Register(slow)
	sc := scanner.New(reg, prep, nil)
	srv, ts := lifeTestServer(t, sc, Options{
		Policy:             policy.Default(),
		AllowedTargetKinds: []model.TargetKind{model.TargetRemote},
		MaxConcurrentScans: 2,
		MaxInFlight:        32,
		CancelAwaitTimeout: time.Second,
	})

	const total = 6
	ids := make([]string, total)
	for i := range ids {
		ids[i] = lifeSubmit(t, ts, map[string]any{
			"target":    map[string]any{"kind": "remote", "url": "http://127.0.0.1:1/mcp"},
			"analyzers": []string{"life-shutdown-slow"},
		})
	}
	for i := 0; i < 2; i++ {
		select {
		case <-slow.started:
		case <-time.After(5 * time.Second):
			t.Fatalf("expected %d running analyzers, got %d", 2, i)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	for _, id := range ids {
		env := lifeWaitStatus(t, ts, id, string(statusCancelled), 5*time.Second)
		if env.Result != nil && env.Result.Status != model.StatusPartial {
			t.Fatalf("running scan %s result status=%s want PARTIAL", id, env.Result.Status)
		}
	}
	if prep.count() != 2 || !prep.dirsGone() {
		t.Fatalf("exactly the two slot holders must release resources: cleans=%d gone=%v", prep.count(), prep.dirsGone())
	}
}

// TestConcurrentSameTargetIsolation submits eight scans of one target, each
// with its own marker analyzer, and asserts records never mix results.
func TestConcurrentSameTargetIsolation(t *testing.T) {
	const n = 8
	reg := analyzer.NewRegistry()
	for i := 0; i < n; i++ {
		marker := lifeMarkerAnalyzer{name: "life-marker-" + string(rune('a'+i)), marker: "iso-" + string(rune('a'+i))}
		reg.Register(marker)
	}
	sc := scanner.New(reg, nil, nil)
	_, ts := lifeTestServer(t, sc, Options{
		Policy:             policy.Default(),
		AllowedTargetKinds: []model.TargetKind{model.TargetRemote},
		MaxConcurrentScans: n,
		MaxInFlight:        n * 2,
	})

	var wg sync.WaitGroup
	ids := make([]string, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := "life-marker-" + string(rune('a'+i))
			id, err := lifeSubmitErr(ts, map[string]any{
				"target":    map[string]any{"kind": "remote", "url": "http://127.0.0.1:1/mcp"},
				"analyzers": []string{name},
			})
			ids[i] = id
			errs[i] = err
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent submission %d failed: %v", i, err)
		}
	}

	scanIDs := map[string]bool{}
	for i, id := range ids {
		env := lifeWaitStatus(t, ts, id, string(statusDone), 15*time.Second)
		if env.Result == nil {
			t.Fatalf("scan %d has no result", i)
		}
		scanIDs[env.Result.ScanID] = true
		wantAnalyzer := "life-marker-" + string(rune('a'+i))
		if len(env.Result.Analyzers) != 1 || env.Result.Analyzers[0].Analyzer != wantAnalyzer {
			t.Fatalf("scan %d analyzers = %+v want only %s", i, env.Result.Analyzers, wantAnalyzer)
		}
		titles := []string{}
		for _, f := range env.Result.Findings {
			titles = append(titles, f.Title)
		}
		wantTitle := "marker iso-" + string(rune('a'+i))
		if len(titles) != 1 || titles[0] != wantTitle {
			t.Fatalf("scan %d findings = %v want only %q", i, titles, wantTitle)
		}
	}
	if len(scanIDs) != n {
		t.Fatalf("got %d distinct scan ids, want %d", len(scanIDs), n)
	}
}
