// Command verify-reliability runs the local, reproducible reliability
// verification scenarios for the order/payment chains and writes an
// observable Markdown + JSON report. It needs no Docker, Kafka, PostgreSQL or
// external payment API: everything runs against file-backed SQLite and
// in-process fakes of the payment channel and event bus.
//
// Reproduce from the repository root:
//
//	go run ./cmd/verify-reliability
//
// or via the checked-in script:
//
//	bash scripts/verify-reliability.sh
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/rasadov/EcommerceAPI/verify/harness"
)

func main() {
	dataDir := flag.String("data-dir", filepath.Join("verify", "run-data"),
		"directory used for durable SQLite/channel state")
	reportMD := flag.String("report-md", filepath.Join("verify", "results", "verification-report.md"),
		"path of the Markdown report to write")
	reportJSON := flag.String("report-json", filepath.Join("verify", "results", "verification-results.json"),
		"path of the JSON report to write")
	flag.Parse()

	// Start from a clean durable state so repeated runs are deterministic
	// and each run's concurrency/restart counts are not polluted by a prior
	// run. The shutdown/restart scenario manages its own two runtimes inside
	// the directory.
	if err := os.RemoveAll(*dataDir); err != nil {
		fmt.Fprintf(os.Stderr, "clean data dir %s: %v\n", *dataDir, err)
		os.Exit(2)
	}
	if err := os.MkdirAll(*dataDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "create data dir %s: %v\n", *dataDir, err)
		os.Exit(2)
	}

	fmt.Println("=== EcommerceAPI reliability verification ===")
	fmt.Printf("data dir:   %s\n", *dataDir)
	fmt.Printf("report md:  %s\n", *reportMD)
	fmt.Printf("report json:%s\n\n", *reportJSON)

	rep, err := harness.RunAll(context.Background(), *dataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "verification run failed: %v\n", err)
		os.Exit(2)
	}

	if err := writeReport(*reportMD, []byte(rep.Markdown())); err != nil {
		fmt.Fprintf(os.Stderr, "write markdown report: %v\n", err)
		os.Exit(2)
	}
	jsonBytes, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "marshal json report: %v\n", err)
		os.Exit(2)
	}
	if err := writeReport(*reportJSON, jsonBytes); err != nil {
		fmt.Fprintf(os.Stderr, "write json report: %v\n", err)
		os.Exit(2)
	}

	for _, s := range rep.Scenarios {
		mark := "PASS"
		if !s.Pass {
			mark = "FAIL"
		}
		fmt.Printf("[%s] %s — %s (%s)\n", mark, s.Title, s.ID, s.Elapsed)
		for _, c := range s.Checks {
			cm := "ok  "
			if !c.Pass {
				cm = "FAIL"
			}
			fmt.Printf("    %s  %s\n", cm, c.Name)
			if !c.Pass && c.Detail != "" {
				fmt.Printf("         detail: %s\n", c.Detail)
			}
		}
		for _, l := range s.Lines {
			fmt.Printf("    | %s\n", l)
		}
		fmt.Println()
	}

	if rep.OK {
		fmt.Println("RESULT: ALL SCENARIOS PASSED")
		fmt.Printf("Reports written: %s , %s\n", *reportMD, *reportJSON)
		os.Exit(0)
	}
	fmt.Println("RESULT: FAILURES DETECTED — see report and failing checks above")
	os.Exit(1)
}

func writeReport(path string, data []byte) error {
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(path, data, 0o644)
}
