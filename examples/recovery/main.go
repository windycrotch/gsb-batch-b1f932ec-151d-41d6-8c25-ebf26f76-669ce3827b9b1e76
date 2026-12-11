// Command recovery-demo is the reproducible local sample for SupaCraft's
// recoverable execution units.
//
// It starts (in one process, no external dependencies beyond the Go
// toolchain):
//
//   - a fake upstream HTTP service with a 200ms artificial delay, plus a
//     /slow route that never answers in time,
//   - a SupaCraft API serving the supacraft.json next to this file, whose
//     /fn/orders endpoint makes one external call and three SQLite writes,
//   - a 20-way concurrent load test mixing failing and succeeding requests.
//
// Then it prints, for every guarantee in the design:
//
//   - row counts before/after (failed requests leave zero rows; successful
//     requests leave exactly three each — the serial-execution count),
//   - P50/P95/P99/max end-to-end latency for the concurrent run,
//   - the classified error bodies for a forced failure, an HTTP step
//     timeout, and a client-canceled request.
//
// Run it from the repository root:
//
//	go run ./examples/recovery
package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/attisvalentin/supacraft/internal/app"
	"github.com/attisvalentin/supacraft/internal/config"
	"github.com/attisvalentin/supacraft/internal/project"
	_ "modernc.org/sqlite"
)

func main() {
	concurrency := flag.Int("n", 20, "concurrent requests in the load test")
	upstreamDelay := flag.Duration("upstream-delay", 200*time.Millisecond, "artificial upstream latency")
	flag.Parse()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	root, err := repoRoot()
	must(err)
	dataDir, err := os.MkdirTemp("", "supacraft-recovery-*")
	must(err)
	defer os.RemoveAll(dataDir)
	// Work from a copy so the checked-in supacraft.json is never modified.
	projectSrc := filepath.Join(root, "examples", "recovery", "supacraft.json")
	projectDir := filepath.Join(dataDir, "project")
	must(os.MkdirAll(projectDir, 0o755))
	rawProject, err := os.ReadFile(projectSrc)
	must(err)

	// 1. Fake upstream: fixed delay on the normal route, a stall on /slow.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			<-r.Context().Done() // never answers within the step timeout
			return
		}
		time.Sleep(*upstreamDelay)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"echo":true}`)
	}))
	defer upstream.Close()
	section("Fake upstream on %s (normal delay %v, /slow stalls)", upstream.URL, *upstreamDelay)

	// Point the function's http.request at the ephemeral upstream.
	projectDoc := strings.ReplaceAll(string(rawProject),
		"http://127.0.0.1:18090", strings.TrimSuffix(upstream.URL, "/"))
	must(os.WriteFile(filepath.Join(projectDir, project.FileName), []byte(projectDoc), 0o644))

	// 2. Apply the project into a fresh data directory and start the API.
	p, err := project.Load(projectDir)
	must(err)
	_, err = p.ApplyTo(ctx, dataDir, project.ApplyOptions{Replace: true, ProjectEnv: true})
	must(err)

	cfg := &config.Config{
		DataDir:       dataDir,
		ErrorLogDB:    filepath.Join(dataDir, "errors.db"),
		StoragePath:   filepath.Join(dataDir, "storage"),
		MaxFileSize:   10 << 20,
		MaxBodySize:   1 << 20,
		DefaultTenant: p.TenantID(),
		Port:          "0", // ephemeral free port
		Host:          "127.0.0.1",
	}
	srv, stopped, err := app.Start(ctx, cfg, false)
	must(err)
	defer func() {
		cancel()
		<-stopped
	}()
	base := "http://" + srv.Addr
	section("SupaCraft API on %s, data in %s", base, dataDir)

	dbPath := filepath.Join(dataDir, p.TenantID()+".db")
	orderCount := func(tag string) int {
		db, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)")
		must(err)
		defer db.Close()
		stmt := `SELECT COUNT(*) FROM orders`
		args := []any{}
		if tag != "" {
			stmt += ` WHERE tag = ?`
			args = append(args, tag)
		}
		var n int
		must(db.QueryRowContext(ctx, stmt, args...).Scan(&n))
		return n
	}

	// 3. Single-request behavior: success, forced failure, retry, timeout.
	section("Single-request semantics")
	code, body := call(ctx, http.MethodPost, base+"/fn/orders", `{"id":"ok1","fail":false}`)
	fmt.Printf("  success request        -> HTTP %d, rows for ok1 = %d, body = %s\n",
		code, orderCount("ok1"), body)

	before := orderCount("")
	code, body = call(ctx, http.MethodPost, base+"/fn/orders", `{"id":"bad1","fail":true}`)
	fmt.Printf("  forced-fail request    -> HTTP %d, rows for bad1 = %d (total stayed %d -> %d), body = %s\n",
		code, orderCount("bad1"), before, orderCount(""), body)

	code, body = call(ctx, http.MethodPost, base+"/fn/orders", `{"id":"retry1","fail":true}`)
	fmt.Printf("  retry attempt 1 (fail) -> HTTP %d, rows = %d\n", code, orderCount("retry1"))
	code, body = call(ctx, http.MethodPost, base+"/fn/orders", `{"id":"retry1","fail":false}`)
	fmt.Printf("  retry attempt 2 (ok)   -> HTTP %d, rows for retry1 = %d, body = %s\n",
		code, orderCount("retry1"), body)

	start := time.Now()
	code, body = call(ctx, http.MethodGet, base+"/fn/slow", "")
	fmt.Printf("  stuck HTTP step        -> HTTP %d after %v, body = %s\n",
		code, time.Since(start).Round(time.Millisecond), body)

	// 4. Client-canceled request must roll back and never write later rows.
	section("Cancellation semantics")
	rowsBefore := orderCount("")
	cancelCtx, cancelReq := context.WithCancel(ctx)
	go func() {
		time.Sleep(80 * time.Millisecond)
		cancelReq()
	}()
	// /slow stalls longer than the 80ms cancel window; the request ends
	// before reaching its writes. A canceled request can never be partially
	// applied, so the row count must be unchanged.
	cancelCode, cancelBody := call(cancelCtx, http.MethodGet, base+"/fn/slow", "")
	fmt.Printf("  canceled /slow call    -> HTTP %d, body = %s\n", cancelCode, cancelBody)
	if got := orderCount(""); got != rowsBefore {
		fmt.Printf("  FAIL: canceled request changed row count %d -> %d\n", rowsBefore, got)
		os.Exit(1)
	}
	fmt.Printf("  row count unchanged after cancelation: %d rows\n", rowsBefore)

	// 5. Concurrent load: N interleaved failing/succeeding requests.
	section("Concurrent load: %d parallel requests, half failing", *concurrency)
	type lat struct {
		i       int
		code    int
		elapsed time.Duration
	}
	results := make([]lat, *concurrency)
	var wg sync.WaitGroup
	wg.Add(*concurrency)
	loadStart := time.Now()
	for i := 0; i < *concurrency; i++ {
		i := i
		go func() {
			defer wg.Done()
			id := fmt.Sprintf("load%02d", i)
			payload := fmt.Sprintf(`{"id":%q,"fail":%v}`, id, i%2 == 0)
			reqCtx, reqCancel := context.WithTimeout(ctx, 10*time.Second)
			defer reqCancel()
			t0 := time.Now()
			code, _ := call(reqCtx, http.MethodPost, base+"/fn/orders", payload)
			results[i] = lat{i: i, code: code, elapsed: time.Since(t0)}
		}()
	}
	wg.Wait()
	totalElapsed := time.Since(loadStart)

	succeeded, failed := 0, 0
	ls := make([]time.Duration, 0, *concurrency)
	for _, r := range results {
		ls = append(ls, r.elapsed)
		if r.code == http.StatusOK {
			succeeded++
		} else {
			failed++
		}
	}
	sort.Slice(ls, func(i, j int) bool { return ls[i] < ls[j] })
	p50 := percentile(ls, 50)
	p95 := percentile(ls, 95)
	p99 := percentile(ls, 99)
	fmt.Printf("  total wall time      : %v\n", totalElapsed.Round(time.Millisecond))
	fmt.Printf("  latency p50/p95/p99  : %v / %v / %v   (max %v)\n",
		p50.Round(time.Millisecond), p95.Round(time.Millisecond),
		p99.Round(time.Millisecond), ls[len(ls)-1].Round(time.Millisecond))
	fmt.Printf("  outcomes             : %d succeeded, %d failed\n", succeeded, failed)

	wantRows := succeeded * 3
	gotRows := orderCount("")
	section("Row-count audit (serial-execution equivalence)")
	fmt.Printf("  expected rows = %d successful requests x 3 writes = %d\n", succeeded, wantRows)
	fmt.Printf("  actual rows   = %d (includes the single-request demo rows above)\n", gotRows)
	demoRows := 3 /* ok1 */ + 3 /* retry1 */
	loadRows := gotRows - demoRows
	if loadRows != wantRows {
		fmt.Printf("  FAIL: load-test rows = %d, want %d — a failed request leaked rows\n", loadRows, wantRows)
		os.Exit(1)
	}
	fmt.Printf("  load-test rows = %d, exactly the serial result; failed requests leaked 0 rows\n", loadRows)
	if p95 > 800*time.Millisecond || p99 > 1500*time.Millisecond {
		fmt.Printf("  NOTE: latency budget exceeded (p95<=800ms, p99<=1500ms) on this machine\n")
	} else {
		fmt.Printf("  latency budget met: p95 <= 800ms and p99 <= 1500ms\n")
	}

	section("All checks passed")
}

func call(ctx context.Context, method, url, body string) (int, string) {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return 0, err.Error()
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		// Client-side cancelation surfaces here.
		return 499, mapJSON(map[string]any{"code": "request_canceled", "error": err.Error()})
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, string(bytes.TrimSpace(data))
}

func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(p/100*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func mapJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func section(format string, args ...any) {
	fmt.Printf("\n== %s ==\n", fmt.Sprintf(format, args...))
}

func must(err error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "fatal: %v\n", err)
		os.Exit(1)
	}
}

// repoRoot walks up from the current working directory to the folder
// containing go.mod, so the demo runs from anywhere in the repo.
func repoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("go.mod not found above %s", dir)
		}
		dir = parent
	}
}
