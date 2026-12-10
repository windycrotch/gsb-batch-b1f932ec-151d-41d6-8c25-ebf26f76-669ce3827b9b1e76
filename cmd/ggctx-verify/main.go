// Command ggctx-verify runs the task acceptance suite against a deterministic
// local sample graph shaped as 2000 symbols / 8000 call edges / 500 unresolved
// call sites. It exercises the real mcp.Handler + Formatter and, for shutdown,
// the real mcp.Server JSON-RPC transport.
//
// Usage:
//
//	go run ./cmd/ggctx-verify [flags]
//	go build -o ggctx-verify ./cmd/ggctx-verify && ./ggctx-verify --json-out report.json
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/roshankumar0036singh/gographctx/internal/verify"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	fs := flag.NewFlagSet("ggctx-verify", flag.ContinueOnError)
	iterations := fs.Int("iterations", verify.DefaultIterations, "warm query rounds (each round calls all three tools)")
	goroutines := fs.Int("goroutines", verify.DefaultGoroutines, "concurrent request goroutines for the consistency check")
	rounds := fs.Int("rounds", verify.DefaultRoundsPerG, "per-goroutine rounds in the concurrency check")
	skipPerf := fs.Bool("skip-perf", false, "skip the latency/RSS load loop")
	skipShutdown := fs.Bool("skip-shutdown", false, "skip the real-server shutdown exercise")
	jsonOut := fs.String("json-out", "", "write the full JSON report to this path")
	writeRepo := fs.String("write-source-repo", "", "also generate a reproducible on-disk Go sample repository at this directory")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	if *writeRepo != "" {
		abs, err := filepath.Abs(*writeRepo)
		if err != nil {
			fmt.Fprintf(os.Stderr, "resolve source repo path: %v\n", err)
			return 1
		}
		if err := verify.WriteSampleSourceRepo(abs); err != nil {
			fmt.Fprintf(os.Stderr, "generate sample source repo: %v\n", err)
			return 1
		}
		fmt.Printf("generated reproducible sample source repository at %s\n", abs)
	}

	fx, err := verify.BuildScaleGraph(verify.DefaultScaleConfig())
	if err != nil {
		fmt.Fprintf(os.Stderr, "build scale fixture: %v\n", err)
		return 1
	}
	fmt.Printf("scale fixture: nodes=%d edges=%d callsites=%d target=%s\n",
		fx.Graph.NodeCount(), fx.Graph.EdgeCount(), fx.Graph.CallSiteCount(), verify.TargetQName)

	report, err := verify.RunAll(context.Background(), fx, *iterations, *goroutines, *rounds, !*skipPerf, !*skipShutdown)
	if err != nil {
		fmt.Fprintf(os.Stderr, "run verification: %v\n", err)
		return 1
	}

	if *jsonOut != "" {
		data, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			fmt.Fprintf(os.Stderr, "marshal report: %v\n", err)
			return 1
		}
		if err := os.WriteFile(*jsonOut, append(data, '\n'), 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "write report: %v\n", err)
			return 1
		}
		fmt.Printf("JSON report written to %s\n", *jsonOut)
	}

	printHumanReport(report)
	if !report.AllOK {
		fmt.Fprintln(os.Stderr, "\nVERIFICATION FAILED")
		return 1
	}
	fmt.Println("\nALL ACCEPTANCE CHECKS PASSED")
	return 0
}

func printHumanReport(r *verify.Report) {
	fmt.Printf("\n=== ggctx task acceptance report (%s, %s) ===\n", r.StartedAt, r.GoVersion)
	fmt.Printf("scale: %d symbols, %d edges, %d unresolved sites\n", r.Scale.Symbols, r.Scale.Edges, r.Scale.UnresolvedSites)
	for _, c := range r.Checks {
		mark := "PASS"
		if !c.OK {
			mark = "FAIL"
		}
		fmt.Printf("[%s] %-8s %s\n", mark, c.ID, c.Title)
		if c.Message != "" {
			fmt.Printf("        %s\n", c.Message)
		}
		for k, v := range c.Metrics {
			fmt.Printf("        metric %s=%.3f\n", k, v)
		}
	}
	if r.Latency != nil {
		fmt.Printf("\nlatency combined(%d calls): p50=%.2fms p95=%.2fms p99=%.2fms max=%.2fms\n",
			r.Latency.Iterations, r.Latency.P50Ms, r.Latency.P95Ms, r.Latency.P99Ms, r.Latency.MaxMs)
		for tool, st := range r.Latency.PerTool {
			fmt.Printf("  %-15s n=%d p50=%.2f p95=%.2f p99=%.2f max=%.2f ms\n",
				tool, st.Iterations, st.P50Ms, st.P95Ms, st.P99Ms, st.MaxMs)
		}
	}
	if r.RSS != nil {
		fmt.Printf("RSS: baseline=%.1fMB peak=%.1fMB delta=%.2fMB (limit 40MB, ok=%v)\n",
			float64(r.RSS.BaselineBytes)/1048576, float64(r.RSS.PeakBytes)/1048576,
			float64(r.RSS.DeltaBytes)/1048576, r.RSS.OK)
	}
	if r.Concurrency != nil {
		fmt.Printf("concurrency: %d goroutines x %d calls; fingerprints=%d counts consistent=%v\n",
			r.Concurrency.Goroutines, r.Concurrency.CallsPerG, r.Concurrency.DistinctHash, r.Concurrency.OK)
	}
	if r.Shutdown != nil {
		s := r.Shutdown
		fmt.Printf("shutdown: responses=%d tool=%d rpcErrors=%d serveReturned=%v postOK=%v cancelErr=%v consistent=%v noPanic=%v\n",
			s.Responses, s.ToolResponses, s.RPCErrors, s.ServeReturned, s.PostShutdownOK, s.CancelReturned, s.IndexConsistent, s.NoPanic)
		if s.ServeErr != "" {
			fmt.Printf("  serve error: %s\n", s.ServeErr)
		}
	}
}
