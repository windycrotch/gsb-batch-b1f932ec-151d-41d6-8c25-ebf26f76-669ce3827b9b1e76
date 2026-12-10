package mcp

import (
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/roshankumar0036singh/gographctx/internal/config"
	"github.com/roshankumar0036singh/gographctx/internal/graph"
	"github.com/roshankumar0036singh/gographctx/internal/storage"
)

// FormatterConfig controls token budgeting, path normalization, and metadata
// emitted by Formatter.
type FormatterConfig struct {
	RepoRoot           string         // Optional root path stripped from emitted file paths
	RepoName           string         // Display repository name in metadata
	DefaultTokenBudget int            // Defaults to config.DefaultTokenBudget (4000)
	ToolBudgets        map[string]int // Optional per-tool token budget overrides
	FixedTimestamp     string         // Optional deterministic RFC3339 timestamp for golden tests
}

// ConfidenceSummary summarizes tier certainty across edges or items in a response.
type ConfidenceSummary struct {
	Certain       int     `json:"certain"`
	Likely        int     `json:"likely"`
	Unresolved    int     `json:"unresolved"`
	OverallLabel  string  `json:"overall_label"`
	MinConfidence float32 `json:"min_confidence"`
	MaxConfidence float32 `json:"max_confidence"`
}

// ResponseMetadata carries index provenance and budget metrics on every MCP response.
type ResponseMetadata struct {
	Tool               string  `json:"tool"`
	IndexVersion       uint32  `json:"index_version"`
	RepoName           string  `json:"repo_name,omitempty"`
	Timestamp          string  `json:"timestamp"`
	ResolutionCoverage float64 `json:"resolution_coverage"`
	TokenBudget        int     `json:"token_budget"`
	EstimatedTokens    int     `json:"estimated_tokens"`
}

// FormattedResponse is the deterministic LLM-facing envelope emitted for tool calls.
type FormattedResponse struct {
	Tool              string            `json:"tool"`
	Summary           string            `json:"summary,omitempty"`
	Truncated         bool              `json:"truncated"`
	Total             int               `json:"total"`
	Returned          int               `json:"returned"`
	ConfidenceSummary ConfidenceSummary `json:"confidence_summary"`
	Metadata          ResponseMetadata  `json:"metadata"`
	Data              any               `json:"data"`
}

// ToolPayload supplies structured data alongside shrinkable slice rendering for
// token-budget enforcement.
type ToolPayload struct {
	Summary       string
	Total         int
	MaxItems      int
	PreTruncated  bool
	ItemTiers     []graph.ResolutionTier // Parallel to slice length when item-level confidence applies
	StaticTiers   []graph.ResolutionTier // Used when MaxItems == 0 (e.g. aggregate overview)
	BuildEnvelope func(limit int) (returned int, data any)

	// BuildBudgetEnvelope optionally renders the envelope with coordinated
	// budget caps: itemLimit shrinks the primary confidence-ranked collection
	// and hintSampleLimit shrinks any embedded unresolved-hint samples. When
	// set, Format uses it for every budget render and the returned tiers are
	// used verbatim for the confidence summary. When nil, BuildEnvelope is
	// used and only the item prefix is shrunk (legacy behavior).
	BuildBudgetEnvelope func(itemLimit, hintSampleLimit int) (returned int, data any, tiers []graph.ResolutionTier)
	// HintSampleCount is the full number of canonical hint samples embedded
	// when BuildBudgetEnvelope is called with hintSampleLimit == HintSampleCount.
	HintSampleCount int
}

// Formatter serializes tool results deterministically within token budgets.
type Formatter struct {
	cfg FormatterConfig
}

// NewFormatter constructs a Formatter with sensible defaults.
func NewFormatter(cfg FormatterConfig) *Formatter {
	if cfg.DefaultTokenBudget <= 0 {
		cfg.DefaultTokenBudget = config.DefaultTokenBudget
	}
	if cfg.RepoName == "" && cfg.RepoRoot != "" {
		cfg.RepoName = filepath.Base(filepath.Clean(cfg.RepoRoot))
	}
	return &Formatter{cfg: cfg}
}

// EstimateTokens estimates token count using ~4 characters per token for code/JSON.
func EstimateTokens(text string) int {
	n := len(text)
	if n == 0 {
		return 0
	}
	return (n + 3) / 4
}

// BudgetFor returns the configured token budget for toolName.
func (f *Formatter) BudgetFor(toolName string) int {
	if f == nil {
		return config.DefaultTokenBudget
	}
	if len(f.cfg.ToolBudgets) > 0 {
		if b, ok := f.cfg.ToolBudgets[toolName]; ok && b > 0 {
			return b
		}
	}
	if f.cfg.DefaultTokenBudget > 0 {
		return f.cfg.DefaultTokenBudget
	}
	return config.DefaultTokenBudget
}

// StripRepoPath converts rawPath to a clean forward-slash repository-relative path.
func (f *Formatter) StripRepoPath(rawPath string) string {
	repoRoot := ""
	if f != nil {
		repoRoot = f.cfg.RepoRoot
	}
	return StripRepoPath(repoRoot, rawPath)
}

// StripRepoPath strips repoRoot from rawPath and normalizes separators to '/'.
func StripRepoPath(repoRoot, rawPath string) string {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return ""
	}
	slashPath := strings.ReplaceAll(trimmed, "\\", "/")
	if strings.TrimSpace(repoRoot) != "" {
		normRoot := strings.TrimSuffix(strings.ReplaceAll(filepath.ToSlash(filepath.Clean(repoRoot)), "\\", "/"), "/")
		if normRoot != "" && normRoot != "." {
			if strings.EqualFold(slashPath, normRoot) {
				return "."
			}
			prefix := normRoot + "/"
			if len(slashPath) > len(prefix) && strings.EqualFold(slashPath[:len(prefix)], prefix) {
				slashPath = slashPath[len(prefix):]
			}
		}
	}
	cleaned := strings.TrimPrefix(path.Clean(slashPath), "./")
	if cleaned == "." {
		return "."
	}
	return cleaned
}

// Format renders payload into compact deterministic JSON strictly honoring the
// tool's token budget and recording explicit truncation + confidence metadata.
//
// Budget selection keeps the highest-confidence entries because the handlers
// present their primary collection in confidence-descending order and the
// shrink lever is a prefix. When the fixed envelope (target summary plus the
// canonical unresolved-hint samples) alone exceeds the budget, hint samples are
// shrunk first while the hint Count stays the true total. A minimal valid
// envelope is the final safety net so the returned body never contains an
// over-budget render whenever any render can fit.
func (f *Formatter) Format(toolName string, payload ToolPayload, coverage float64) ([]byte, error) {
	budget := f.BudgetFor(toolName)
	ts := f.cfg.FixedTimestamp
	if ts == "" {
		ts = time.Now().UTC().Format(time.RFC3339)
	}

	type rendered struct {
		resp FormattedResponse
		raw  []byte
		est  int
	}

	render := func(itemN, hintN int) (rendered, error) {
		var returned int
		var data any
		var tiers []graph.ResolutionTier

		if payload.BuildBudgetEnvelope != nil {
			r, d, t := payload.BuildBudgetEnvelope(itemN, hintN)
			returned, data, tiers = r, d, t
		} else {
			r, d := payload.BuildEnvelope(itemN)
			returned, data = r, d
			tiers = payload.StaticTiers
			if len(payload.ItemTiers) > 0 {
				end := min(returned, len(payload.ItemTiers))
				tiers = payload.ItemTiers[:end]
			}
		}

		total := payload.Total
		if total < returned {
			// Invariant: the reported total can never be smaller than the
			// number of returned items.
			total = returned
		}
		truncated := payload.PreTruncated || returned < total

		resp := FormattedResponse{
			Tool:              toolName,
			Summary:           payload.Summary,
			Truncated:         truncated,
			Total:             total,
			Returned:          returned,
			ConfidenceSummary: summarizeConfidence(tiers),
			Metadata: ResponseMetadata{
				Tool:               toolName,
				IndexVersion:       storage.FormatVersion,
				RepoName:           f.cfg.RepoName,
				Timestamp:          ts,
				ResolutionCoverage: roundCoverage(coverage),
				TokenBudget:        budget,
			},
			Data: data,
		}
		raw, est, err := marshalMeasured(&resp)
		if err != nil {
			return rendered{}, err
		}
		return rendered{resp: resp, raw: raw, est: est}, nil
	}

	// Fast path: the fully populated payload already fits. A payload with no
	// shrinkable primary items and no coordinated hint samples is returned
	// as-is (legacy behavior for tiny envelopes such as not-found responses).
	fullHint := payload.HintSampleCount
	first, err := render(payload.MaxItems, fullHint)
	if err != nil {
		return nil, err
	}
	if first.est <= budget {
		return first.raw, nil
	}
	if payload.MaxItems <= 0 && payload.HintSampleCount == 0 {
		return first.raw, nil
	}

	// Phase 1: largest confidence-prefix item count that fits while keeping
	// all canonical hint samples. Prefix order is confidence-descending by
	// handler contract, so the retained items are the highest-confidence ones.
	best, ok, err := searchLargestFit(payload.MaxItems, func(n int) (rendered, bool, error) {
		r, rerr := render(n, fullHint)
		if rerr != nil {
			return rendered{}, false, rerr
		}
		return r, r.est <= budget, nil
	})
	if err != nil {
		return nil, err
	}
	if ok {
		return best.raw, nil
	}

	// Phase 2: even the zero-item envelope with all hint samples overflows.
	// Shrink the hint sample set (Count is preserved) at zero items.
	if fullHint > 0 {
		bestHint, okHint, hintErr := searchLargestFit(fullHint, func(n int) (rendered, bool, error) {
			r, rerr := render(0, n)
			if rerr != nil {
				return rendered{}, false, rerr
			}
			return r, r.est <= budget, nil
		})
		if hintErr != nil {
			return nil, hintErr
		}
		if okHint {
			return bestHint.raw, nil
		}
	} else {
		// No secondary section to shrink: re-render the zero-item envelope and
		// return it if it fits (the binary search above only tracked positive
		// outcomes and may have discarded the zero render).
		zero, zerr := render(0, 0)
		if zerr != nil {
			return nil, zerr
		}
		if zero.est <= budget {
			return zero.raw, nil
		}
	}

	// Phase 3: pathological budget smaller than the fixed envelope skeleton.
	// Emit the smallest valid envelope that still reports truthful counts.
	return f.minimalBudgetRaw(toolName, payload, coverage, budget, ts), nil
}

// searchLargestFit binary-searches the largest n in [0, hi] for which fit
// returns a render with fits==true. The predicate must be monotonic (rendered
// size non-decreasing in n), which holds for prefix slices.
func searchLargestFit[T any](hi int, probe func(n int) (T, bool, error)) (T, bool, error) {
	var zero T
	lo := 0
	var best T
	found := false
	bestN := -1
	for lo <= hi {
		mid := lo + (hi-lo)/2
		r, fits, err := probe(mid)
		if err != nil {
			return zero, false, err
		}
		if fits {
			if mid > bestN {
				bestN = mid
				best = r
			}
			found = true
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return best, found, nil
}

// marshalMeasured marshals resp and converges the stamped EstimatedTokens with
// the returned bytes so budget decisions and metadata describe the exact body.
func marshalMeasured(resp *FormattedResponse) ([]byte, int, error) {
	raw, err := json.Marshal(resp)
	if err != nil {
		return nil, 0, err
	}
	for i := 0; i < 4; i++ {
		est := EstimateTokens(string(raw))
		if resp.Metadata.EstimatedTokens == est {
			return raw, est, nil
		}
		resp.Metadata.EstimatedTokens = est
		raw, err = json.Marshal(resp)
		if err != nil {
			return nil, 0, err
		}
	}
	return raw, EstimateTokens(string(raw)), nil
}

// minimalBudgetRaw renders the smallest well-formed envelope for an extreme
// budget. It keeps total/returned truthful and marks truncation explicitly.
func (f *Formatter) minimalBudgetRaw(toolName string, payload ToolPayload, coverage float64, budget int, ts string) []byte {
	total := payload.Total
	resp := FormattedResponse{
		Tool:      toolName,
		Summary:   payload.Summary,
		Truncated: true,
		Total:     total,
		Returned:  0,
		ConfidenceSummary: ConfidenceSummary{
			OverallLabel:  "certain",
			MinConfidence: 1.0,
			MaxConfidence: 0.0,
		},
		Metadata: ResponseMetadata{
			Tool:               toolName,
			IndexVersion:       storage.FormatVersion,
			RepoName:           f.cfg.RepoName,
			Timestamp:          ts,
			ResolutionCoverage: roundCoverage(coverage),
			TokenBudget:        budget,
		},
		Data: map[string]any{},
	}
	raw, _, err := marshalMeasured(&resp)
	if err != nil {
		// json.Marshal of this static structure cannot fail.
		return []byte(`{"tool":"` + toolName + `","truncated":true,"total":0,"returned":0,"confidence_summary":{"overall_label":"certain"},"metadata":{"tool":"` + toolName + `","token_budget":` + fmt.Sprintf("%d", budget) + `},"data":{}}`)
	}
	return raw
}

func summarizeConfidence(tiers []graph.ResolutionTier) ConfidenceSummary {
	if len(tiers) == 0 {
		return ConfidenceSummary{
			OverallLabel: "certain",
		}
	}
	cs := ConfidenceSummary{
		MinConfidence: 1.0,
		MaxConfidence: 0.0,
	}
	for _, t := range tiers {
		conf := t.Confidence()
		if conf < cs.MinConfidence {
			cs.MinConfidence = conf
		}
		if conf > cs.MaxConfidence {
			cs.MaxConfidence = conf
		}
		switch {
		case t.IsCertain():
			cs.Certain++
		case t == graph.TierTypeNarrowed:
			cs.Likely++
		default:
			cs.Unresolved++
		}
	}
	switch {
	case cs.Unresolved > 0 && cs.Certain == 0 && cs.Likely == 0:
		cs.OverallLabel = "unresolved"
	case cs.Likely > 0 || cs.Unresolved > 0:
		cs.OverallLabel = "mixed"
	default:
		cs.OverallLabel = "certain"
	}
	return cs
}

func roundCoverage(v float64) float64 {
	return float64(int(v*10000+0.5)) / 10000
}
