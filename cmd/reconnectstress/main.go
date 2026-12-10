// Command reconnectstress runs the local, dependency-free reconnect pressure
// and recovery verification harness for the Meta<->Matrix bridge lifecycle.
//
// It drives pkg/connector/reconnect's simulated network and message source:
// 50 login sessions x 20 consecutive reconnects by default, with optional
// long soak mode (-duration=30m) for the resident-memory budget.
//
// Examples:
//
//	go run ./cmd/reconnectstress                      # 50x20 budget scenario
//	go run ./cmd/reconnectstress -json -out report.json
//	go run ./cmd/reconnectstress -duration=30m        # 30-minute memory soak
//	go run ./cmd/reconnectstress -sessions=8 -cycles=5 # fast smoke
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.mau.fi/mautrix-meta/pkg/connector/reconnect"
)

func main() {
	sessions := flag.Int("sessions", 50, "number of simulated login sessions")
	cycles := flag.Int("cycles", 20, "consecutive reconnects per session")
	threads := flag.Int("threads", 4, "message threads per session")
	messages := flag.Int("messages", 10, "messages per thread")
	replay := flag.Int("replay", 5, "trailing messages replayed on every sync (dedupe stress)")
	dialDelay := flag.Duration("dial-delay", 20*time.Millisecond, "simulated dial latency")
	dialJitter := flag.Duration("dial-jitter", 25*time.Millisecond, "simulated dial latency jitter")
	faults := flag.Bool("faults", true, "inject deterministic transient dial failures")
	duration := flag.Duration("duration", 0, "soak duration (e.g. 30m); 0 runs one sessions x cycles round")
	warmup := flag.Duration("warmup", 15*time.Second, "soak warmup churn before the memory baseline is taken")
	sampleInterval := flag.Duration("sample-interval", 30*time.Second, "RSS sample interval in soak mode")
	out := flag.String("out", "", "write JSON report to this file (in addition to stdout summary)")
	asJSON := flag.Bool("json", false, "print the full JSON report to stdout")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg := reconnect.StressConfig{
		Sessions:          *sessions,
		Cycles:            *cycles,
		ThreadsPerSession: *threads,
		MessagesPerThread: *messages,
		ReplayLastN:       *replay,
		DialDelay:         *dialDelay,
		DialJitter:        *dialJitter,
		FaultSchedule:     *faults,
		SoakDuration:      *duration,
		WarmupDuration:    *warmup,
		SampleInterval:    *sampleInterval,
	}

	fmt.Fprintf(os.Stderr, "reconnectstress: %d sessions x %d cycles%s (dial=%v+%v)\n",
		cfg.Sessions, cfg.Cycles, soakSuffix(cfg.SoakDuration), cfg.DialDelay, cfg.DialJitter)

	rep := reconnect.RunStress(ctx, cfg)

	if *out != "" {
		raw, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			fmt.Fprintf(os.Stderr, "encode report: %v\n", err)
			os.Exit(2)
		}
		if err := os.WriteFile(*out, raw, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "write report %s: %v\n", *out, err)
			os.Exit(2)
		}
		fmt.Fprintf(os.Stderr, "reconnectstress: JSON report written to %s\n", *out)
	}

	if *asJSON {
		raw, _ := json.MarshalIndent(rep, "", "  ")
		fmt.Println(string(raw))
	} else {
		printHumanReport(rep)
	}

	if !rep.BudgetPass() {
		fmt.Fprintln(os.Stderr, "reconnectstress: BUDGET/INVARIANT FAILURES:")
		for _, v := range rep.Violations {
			fmt.Fprintln(os.Stderr, "  -", v)
		}
		os.Exit(1)
	}
	fmt.Println("reconnectstress: PASS — all latency, memory and consistency budgets satisfied")
}

func soakSuffix(d time.Duration) string {
	if d > 0 {
		return fmt.Sprintf(" + soak=%s", d)
	}
	return ""
}

func printHumanReport(r *reconnect.StressReport) {
	fmt.Println("================ Reconnect stress report ================")
	fmt.Printf("sessions=%d cycles/session=%d total reconnect samples=%d wall=%s\n",
		r.Config.Sessions, r.Config.Cycles, r.Latency.Count, r.FinishedAt.Sub(r.StartedAt).Round(time.Millisecond))
	fmt.Printf("latency  min=%v p50=%v p95=%v p99=%v max=%v mean=%v\n",
		r.Latency.Min.Round(time.Microsecond), r.Latency.P50.Round(time.Microsecond),
		r.Latency.P95.Round(time.Microsecond), r.Latency.P99.Round(time.Microsecond),
		r.Latency.Max.Round(time.Microsecond), r.Latency.Mean.Round(time.Microsecond))
	fmt.Printf("budget   P95<=%v  P99<=%v\n", reconnect.BudgetP95, reconnect.BudgetP99)
	fmt.Printf("memory   RSS baseline=%s end=%s growth=%.2f%% (budget <=%.0f%%)\n",
		humanBytes(r.MemoryBefore), humanBytes(r.MemoryAfter), r.MemoryGrowth*100, reconnect.BudgetMemoryGrowth*100)
	fmt.Printf("         live heap baseline=%s end=%s growth=%.2f%% (post-GC HeapAlloc)\n",
		humanBytes(r.HeapBefore), humanBytes(r.HeapAfter), r.HeapGrowth*100)
	for _, sm := range r.MemorySamples {
		fmt.Printf("         RSS @%8s: %s\n", sm.At.Round(time.Second), humanBytes(sm.ResidentBytes))
	}
	fmt.Printf("consistency suppressed_redeliveries=%d leaks=%d busy_rejections=%d\n",
		r.TotalSuppressed, r.TotalLeaks, r.BusyRejections)

	var badSessions int
	for _, sr := range r.SessionReports {
		if len(sr.Duplicates) != 0 || sr.SinkDelivered != sr.SourceMessages || sr.LeakCount != 0 || len(sr.CycleErrors) != 0 || sr.ConnectError != "" {
			badSessions++
			fmt.Printf("  session %s: delivered=%d/%d dup=%v leaks=%d connectErr=%q cycleErrs=%d\n",
				sr.ID, sr.SinkDelivered, sr.SourceMessages, sr.Duplicates, sr.LeakCount, sr.ConnectError, len(sr.CycleErrors))
		}
	}
	if badSessions == 0 {
		fmt.Println("sessions all clean: exactly-once delivery, monotonic progress, zero leaks")
	}
	fmt.Println("========================================================")
}

func humanBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
