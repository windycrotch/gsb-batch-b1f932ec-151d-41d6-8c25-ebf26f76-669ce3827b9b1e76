package harness

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Check is one asserted invariant within a scenario.
type Check struct {
	Name   string `json:"name"`
	Pass   bool   `json:"pass"`
	Detail string `json:"detail,omitempty"`
}

// Metric is an observable numeric result attached to a scenario.
type Metric struct {
	Name  string  `json:"name"`
	Value float64 `json:"value"`
	Unit  string  `json:"unit,omitempty"`
}

// ScenarioResult is the observable outcome of one verification scenario.
type ScenarioResult struct {
	ID      string   `json:"id"`
	Title   string   `json:"title"`
	Pass    bool     `json:"pass"`
	Elapsed string   `json:"elapsed"`
	Summary string   `json:"summary"`
	Checks  []Check  `json:"checks"`
	Metrics []Metric `json:"metrics,omitempty"`
	Lines   []string `json:"lines,omitempty"` // raw observable log lines
}

// Report is the full verification run.
type Report struct {
	GeneratedAt string           `json:"generated_at"`
	GoVersion   string           `json:"go_version"`
	Platform    string           `json:"platform"`
	OK          bool             `json:"ok"`
	Scenarios   []ScenarioResult `json:"scenarios"`
}

// AddCheck appends a check to a scenario.
func (s *ScenarioResult) AddCheck(name string, pass bool, detail string) {
	s.Checks = append(s.Checks, Check{Name: name, Pass: pass, Detail: detail})
	if !pass {
		s.Pass = false
	}
}

// AddMetric appends a metric.
func (s *ScenarioResult) AddMetric(name string, value float64, unit string) {
	s.Metrics = append(s.Metrics, Metric{Name: name, Value: value, Unit: unit})
}

// Log appends an observable line.
func (s *ScenarioResult) Log(format string, args ...any) {
	s.Lines = append(s.Lines, fmt.Sprintf(format, args...))
}

// NewReport creates a report with metadata.
func NewReport(goVersion, platform string) *Report {
	return &Report{
		GeneratedAt: time.Now().Format(time.RFC3339),
		GoVersion:   goVersion,
		Platform:    platform,
		OK:          true,
	}
}

// Add appends a scenario and updates overall OK.
func (r *Report) Add(s ScenarioResult) {
	if !s.Pass {
		r.OK = false
	}
	r.Scenarios = append(r.Scenarios, s)
}

// JSON renders the report as indented JSON.
func (r *Report) JSON() ([]byte, error) {
	return json.MarshalIndent(r, "", "  ")
}

// Markdown renders the report as a human-readable observable-results document.
func (r *Report) Markdown() string {
	var b strings.Builder
	b.WriteString("# Reliability Verification Report\n\n")
	fmt.Fprintf(&b, "- Generated: %s\n", r.GeneratedAt)
	fmt.Fprintf(&b, "- Go: %s | Platform: %s\n", r.GoVersion, r.Platform)
	if r.OK {
		b.WriteString("- **Overall result: PASS** — all invariants hold.\n\n")
	} else {
		b.WriteString("- **Overall result: FAIL** — see failing checks below.\n\n")
	}

	for _, s := range r.Scenarios {
		status := "PASS"
		if !s.Pass {
			status = "FAIL"
		}
		fmt.Fprintf(&b, "## %s [%s]\n\n", s.Title, status)
		fmt.Fprintf(&b, "Scenario id: `%s` | Duration: %s\n\n", s.ID, s.Elapsed)
		b.WriteString(s.Summary + "\n\n")

		if len(s.Metrics) > 0 {
			b.WriteString("### Observable metrics\n\n")
			b.WriteString("| Metric | Value | Unit |\n|---|---:|---|\n")
			for _, m := range s.Metrics {
				fmt.Fprintf(&b, "| %s | %s | %s |\n", m.Name, formatMetric(m.Value), m.Unit)
			}
			b.WriteString("\n")
		}

		b.WriteString("### Invariant checks\n\n")
		b.WriteString("| Check | Result | Detail |\n|---|---|---|\n")
		for _, c := range s.Checks {
			mark := "✅"
			if !c.Pass {
				mark = "❌"
			}
			detail := strings.ReplaceAll(c.Detail, "|", "\\|")
			fmt.Fprintf(&b, "| %s | %s | %s |\n", c.Name, mark, detail)
		}
		b.WriteString("\n")

		if len(s.Lines) > 0 {
			b.WriteString("### Observable output\n\n```\n")
			for _, l := range s.Lines {
				b.WriteString(l + "\n")
			}
			b.WriteString("```\n\n")
		}
	}
	return b.String()
}

func formatMetric(v float64) string {
	if v == float64(int64(v)) {
		return fmt.Sprintf("%d", int64(v))
	}
	return fmt.Sprintf("%.3f", v)
}
