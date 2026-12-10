package mcp

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/roshankumar0036singh/gographctx/internal/graph"
	"github.com/roshankumar0036singh/gographctx/internal/parser"
)

var (
	// ErrUnknownTool indicates an unrecognized MCP tool name.
	ErrUnknownTool = errors.New("mcp: unknown tool")
	// ErrInvalidArgs indicates missing or malformed tool call arguments.
	ErrInvalidArgs = errors.New("mcp: invalid tool arguments")
)

const (
	defaultToolLimit      = 50
	maxToolLimit          = 200
	defaultMaxDepth       = 3
	maxImpactMaxDepth     = 10
	defaultHierarchyDepth = 5
	defaultTracePathDepth = 6
	maxTracePathDepth     = 12
	defaultTracePathLimit = 5
	maxTracePathLimit     = 20
)

// Handler dispatches the GoGraphCtx MCP tools against a *graph.Graph and
// formats responses through *Formatter.
type Handler struct {
	graph     *graph.Graph
	formatter *Formatter
}

// NewHandler constructs a Handler backed by g and fmtCfg.
func NewHandler(g *graph.Graph, fmtCfg FormatterConfig) *Handler {
	if g == nil {
		g = graph.New()
	}
	return &Handler{
		graph:     g,
		formatter: NewFormatter(fmtCfg),
	}
}

// Formatter returns the Handler's response formatter.
func (h *Handler) Formatter() *Formatter {
	return h.formatter
}

// Graph returns the underlying Graph queried by the Handler.
func (h *Handler) Graph() *graph.Graph {
	return h.graph
}

// SymbolSummary is the canonical LLM-facing representation of a graph.Node.
type SymbolSummary struct {
	UID        string   `json:"uid"`
	Kind       string   `json:"kind"`
	Name       string   `json:"name"`
	QName      string   `json:"qualified_name"`
	File       string   `json:"file,omitempty"`
	StartLine  uint32   `json:"start_line,omitempty"`
	EndLine    uint32   `json:"end_line,omitempty"`
	Language   string   `json:"language,omitempty"`
	Type       string   `json:"type,omitempty"`
	Receiver   string   `json:"receiver,omitempty"`
	ReturnType string   `json:"return_type,omitempty"`
	Exported   bool     `json:"exported,omitempty"`
	Complexity uint16   `json:"complexity,omitempty"`
	Docstring  string   `json:"docstring,omitempty"`
	Bases      []string `json:"bases,omitempty"`
	Decorators []string `json:"decorators,omitempty"`
}

// CallEdgeSummary describes one direct caller or callee relationship with tier metadata.
type CallEdgeSummary struct {
	Symbol          SymbolSummary       `json:"symbol"`
	EdgeKind        string              `json:"edge_kind"`
	Tier            string              `json:"tier"`
	Confidence      float32             `json:"confidence"`
	ConfidenceLabel string              `json:"confidence_label"`
	Reason          string              `json:"reason,omitempty"`
	Sites           []graph.CallSiteRef `json:"sites,omitempty"`
}

// ImpactEntry describes one symbol affected by changes to a target symbol.
type ImpactEntry struct {
	Symbol          SymbolSummary `json:"symbol"`
	Depth           int           `json:"depth"`
	EffectiveTier   string        `json:"effective_tier"`
	Confidence      float32       `json:"confidence"`
	ConfidenceLabel string        `json:"confidence_label"`
	Certain         bool          `json:"certain"`
	Via             []string      `json:"via,omitempty"`
}

// UnresolvedSiteSample summarizes one unresolved or ambiguous call site that might target the queried symbol.
type UnresolvedSiteSample struct {
	File       string `json:"file"`
	Line       uint32 `json:"line"`
	Column     uint16 `json:"column,omitempty"`
	CalleeExpr string `json:"callee_expr"`
	Status     string `json:"status"`
	Reason     string `json:"reason,omitempty"`
}

// UnresolvedHints discloses plausible unresolved/ambiguous call sites so agents are warned of incomplete call graphs.
type UnresolvedHints struct {
	Count   int                    `json:"count"`
	Samples []UnresolvedSiteSample `json:"samples,omitempty"`
}

// HierarchyItemSummary summarizes one ancestor or descendant type in get_hierarchy.
type HierarchyItemSummary struct {
	Symbol          SymbolSummary `json:"symbol"`
	Depth           int           `json:"depth"`
	Relation        string        `json:"relation"`
	Tier            string        `json:"tier"`
	Confidence      float32       `json:"confidence"`
	ConfidenceLabel string        `json:"confidence_label"`
	Direct          bool          `json:"direct"`
}

// MethodOverrideSummary summarizes an overridden/interface or implementing method in get_hierarchy.
type MethodOverrideSummary struct {
	Method    SymbolSummary `json:"method"`
	OwnerType SymbolSummary `json:"owner_type"`
	Depth     int           `json:"depth"`
	Relation  string        `json:"relation"`
}

// PathHopSummary summarizes one hop in trace_path.
type PathHopSummary struct {
	From            SymbolSummary       `json:"from"`
	To              SymbolSummary       `json:"to"`
	EdgeKind        string              `json:"edge_kind"`
	Tier            string              `json:"tier"`
	Confidence      float32             `json:"confidence"`
	ConfidenceLabel string              `json:"confidence_label"`
	Reason          string              `json:"reason,omitempty"`
	Sites           []graph.CallSiteRef `json:"sites,omitempty"`
}

// TracedPathSummary summarizes one complete source->target path in trace_path.
type TracedPathSummary struct {
	Length          int              `json:"length"`
	EffectiveTier   string           `json:"effective_tier"`
	Confidence      float32          `json:"confidence"`
	ConfidenceLabel string           `json:"confidence_label"`
	Certain         bool             `json:"certain"`
	Hops            []PathHopSummary `json:"hops"`
}

// HandleCall validates rawArgs, executes toolName against the graph, and returns
// token-budget-enforced JSON bytes.
func (h *Handler) HandleCall(ctx context.Context, toolName string, rawArgs json.RawMessage) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var payload ToolPayload
	var coverage float64
	var err error

	h.graph.View(func(v *graph.ReadView) {
		coverage = v.Stats().ResolutionCoverage
		switch toolName {
		case "find_symbol":
			payload, err = h.handleFindSymbol(v, rawArgs)
		case "get_callers":
			payload, err = h.handleCallNeighbor(v, rawArgs, true)
		case "get_callees":
			payload, err = h.handleCallNeighbor(v, rawArgs, false)
		case "get_impact":
			payload, err = h.handleGetImpact(v, rawArgs)
		case "file_outline":
			payload, err = h.handleFileOutline(v, rawArgs)
		case "search_code":
			payload, err = h.handleSearchCode(v, rawArgs)
		case "repo_overview":
			payload, err = h.handleRepoOverview(v, rawArgs)
		case "get_hierarchy":
			payload, err = h.handleGetHierarchy(v, rawArgs)
		case "trace_path":
			payload, err = h.handleTracePath(v, rawArgs)
		case "find_references":
			payload, err = h.handleFindReferences(v, rawArgs)
		case "find_dead_code":
			payload, err = h.handleFindDeadCode(v, rawArgs)
		case "get_dependencies":
			payload, err = h.handleGetDependencies(v, rawArgs)
		case "get_symbol_source":
			payload, err = h.handleGetSymbolSource(v, rawArgs)
		default:
			err = fmt.Errorf("%w: %q", ErrUnknownTool, toolName)
		}
	})
	if err != nil {
		return nil, err
	}

	return h.formatter.Format(toolName, payload, coverage)
}

func (h *Handler) handleFindSymbol(v *graph.ReadView, rawArgs json.RawMessage) (ToolPayload, error) {
	var args struct {
		Name         string `json:"name"`
		Kind         string `json:"kind"`
		File         string `json:"file"`
		Language     string `json:"language"`
		ExportedOnly bool   `json:"exported_only"`
		Limit        int    `json:"limit"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return ToolPayload{}, err
	}

	limit := clampLimit(args.Limit, defaultToolLimit, maxToolLimit)
	var kinds []graph.NodeKind
	if strings.TrimSpace(args.Kind) != "" {
		k, err := graph.ParseNodeKind(args.Kind)
		if err != nil {
			return ToolPayload{}, fmt.Errorf("%w: %v", ErrInvalidArgs, err)
		}
		kinds = []graph.NodeKind{k}
	}
	var langs []string
	if strings.TrimSpace(args.Language) != "" {
		langs = []string{parser.NormalizeLanguage(args.Language)}
	}

	sr := v.SearchWithStats(graph.SearchQuery{
		NamePattern:  args.Name,
		Kinds:        kinds,
		Languages:    langs,
		FilePattern:  h.formatter.StripRepoPath(args.File),
		ExportedOnly: args.ExportedOnly,
		Limit:        limit,
	})

	items := make([]SymbolSummary, len(sr.Nodes))
	for i, n := range sr.Nodes {
		items[i] = h.toSymbolSummary(n)
	}

	return ToolPayload{
		Summary:      fmt.Sprintf("Found %d matching symbol(s)", sr.Total),
		Total:        sr.Total,
		MaxItems:     len(items),
		PreTruncated: sr.Truncated,
		BuildEnvelope: func(n int) (int, any) {
			n = min(n, len(items))
			return n, map[string]any{"symbols": items[:n]}
		},
	}, nil
}

func (h *Handler) handleCallNeighbor(v *graph.ReadView, rawArgs json.RawMessage, isCallers bool) (ToolPayload, error) {
	var args struct {
		Symbol        string `json:"symbol"`
		File          string `json:"file"`
		IncludeLikely *bool  `json:"include_likely"`
		Limit         int    `json:"limit"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return ToolPayload{}, err
	}
	if strings.TrimSpace(args.Symbol) == "" {
		return ToolPayload{}, fmt.Errorf("%w: symbol is required", ErrInvalidArgs)
	}
	includeLikely := true
	if args.IncludeLikely != nil {
		includeLikely = *args.IncludeLikely
	}
	limit := clampLimit(args.Limit, defaultToolLimit, maxToolLimit)

	target, candidates, err := h.resolveTargetNode(v, args.Symbol, args.File)
	if err != nil {
		return ToolPayload{}, err
	}
	if len(candidates) > 1 {
		return h.buildAmbiguousPayload(args.Symbol, candidates), nil
	}
	if target.UID.IsZero() {
		return ToolPayload{
			Summary:  fmt.Sprintf("Symbol %q not found", args.Symbol),
			Total:    0,
			MaxItems: 0,
			BuildEnvelope: func(_ int) (int, any) {
				return 0, map[string]any{"found": false, "symbol": args.Symbol}
			},
		}, nil
	}

	var edges []graph.Edge
	if isCallers {
		edges = v.Callers(target.UID)
	} else {
		edges = v.Callees(target.UID)
	}

	var all []CallEdgeSummary
	var tiers []graph.ResolutionTier
	for _, e := range edges {
		if !includeLikely && !e.Tier.IsCertain() {
			continue
		}
		peerUID := e.Target
		if isCallers {
			peerUID = e.Source
		}
		peerNode, ok := v.GetNode(peerUID)
		if !ok {
			continue
		}
		all = append(all, CallEdgeSummary{
			Symbol:          h.toSymbolSummary(peerNode),
			EdgeKind:        e.Kind.String(),
			Tier:            e.Tier.String(),
			Confidence:      e.Confidence(),
			ConfidenceLabel: e.ConfidenceLabel(),
			Reason:          e.Label,
			Sites:           slices.Clone(e.Sites),
		})
		tiers = append(tiers, e.Tier)
	}

	total := len(all)
	capped := all
	preTruncated := false
	if len(capped) > limit {
		capped = capped[:limit]
		tiers = tiers[:limit]
		preTruncated = true
	}

	targetSummary := h.toSymbolSummary(target)
	key := "callees"
	dirWord := "callees of"
	if isCallers {
		key = "callers"
		dirWord = "callers of"
	}

	var hints UnresolvedHints
	if isCallers {
		hints = h.collectUnresolvedHints(v, target)
	}
	summary := fmt.Sprintf("%d %s %s", total, dirWord, target.QName)
	if isCallers && hints.Count > 0 {
		if total == 0 {
			summary = fmt.Sprintf("0 confirmed callers of %s (%d unresolved call site(s) might match)", target.QName, hints.Count)
		} else {
			summary = fmt.Sprintf("%d callers of %s (%d unresolved call site(s) might match)", total, target.QName, hints.Count)
		}
	}

	hintSampleTotal := 0
	if isCallers {
		hintSampleTotal = len(hints.Samples)
	}
	renderEnvelope := func(itemN, hintCap int) (int, any, []graph.ResolutionTier) {
		itemN = min(max(itemN, 0), len(capped))
		env := map[string]any{
			"found":  true,
			"target": targetSummary,
			key:      capped[:itemN],
		}
		if isCallers && hints.Count > 0 {
			renderedHints := hints
			if hintCap >= 0 && hintCap < len(renderedHints.Samples) {
				renderedHints.Samples = slices.Clone(hints.Samples[:hintCap])
			}
			env["unresolved_hints"] = renderedHints
		}
		return itemN, env, tiers[:itemN]
	}

	return ToolPayload{
		Summary:         summary,
		Total:           total,
		MaxItems:        len(capped),
		PreTruncated:    preTruncated,
		ItemTiers:       tiers,
		HintSampleCount: hintSampleTotal,
		BuildEnvelope: func(n int) (int, any) {
			r, d, _ := renderEnvelope(n, len(hints.Samples))
			return r, d
		},
		BuildBudgetEnvelope: renderEnvelope,
	}, nil
}

func (h *Handler) handleGetImpact(v *graph.ReadView, rawArgs json.RawMessage) (ToolPayload, error) {
	var args struct {
		Symbol   string `json:"symbol"`
		File     string `json:"file"`
		MaxDepth int    `json:"max_depth"`
		Limit    int    `json:"limit"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return ToolPayload{}, err
	}
	if strings.TrimSpace(args.Symbol) == "" {
		return ToolPayload{}, fmt.Errorf("%w: symbol is required", ErrInvalidArgs)
	}
	depth := args.MaxDepth
	if depth <= 0 {
		depth = defaultMaxDepth
	}
	if depth > maxImpactMaxDepth {
		depth = maxImpactMaxDepth
	}
	limit := clampLimit(args.Limit, defaultToolLimit, maxToolLimit)

	target, candidates, err := h.resolveTargetNode(v, args.Symbol, args.File)
	if err != nil {
		return ToolPayload{}, err
	}
	if len(candidates) > 1 {
		return h.buildAmbiguousPayload(args.Symbol, candidates), nil
	}
	if target.UID.IsZero() {
		return ToolPayload{
			Summary:  fmt.Sprintf("Symbol %q not found", args.Symbol),
			Total:    0,
			MaxItems: 0,
			BuildEnvelope: func(_ int) (int, any) {
				return 0, map[string]any{"found": false, "symbol": args.Symbol}
			},
		}, nil
	}

	impact := v.ImpactAnalysis(target.UID, depth)
	items := make([]ImpactEntry, 0, len(impact.Impacted))
	tiers := make([]graph.ResolutionTier, 0, len(impact.Impacted))
	for _, imp := range impact.Impacted {
		var viaPath []string
		for _, ve := range imp.Via {
			if srcNode, ok := v.GetNode(ve.Source); ok && srcNode.QName != "" {
				viaPath = append(viaPath, srcNode.QName)
			}
		}
		items = append(items, ImpactEntry{
			Symbol:          h.toSymbolSummary(imp.Node),
			Depth:           imp.Depth,
			EffectiveTier:   imp.EffectiveTier.String(),
			Confidence:      imp.EffectiveTier.Confidence(),
			ConfidenceLabel: imp.EffectiveTier.Label(),
			Certain:         imp.Certain,
			Via:             viaPath,
		})
		tiers = append(tiers, imp.EffectiveTier)
	}

	affectedFiles := make([]string, len(impact.AffectedFiles))
	for i, af := range impact.AffectedFiles {
		affectedFiles[i] = h.formatter.StripRepoPath(af)
	}

	// Present impacted rows confidence-descending so token-budget prefix
	// trimming retains the strongest edges first. Depth and source location
	// remain deterministic tie-breaks; each row still carries its depth.
	order := make([]int, len(items))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		if c := cmp.Compare(tiers[a], tiers[b]); c != 0 {
			return c // smaller ResolutionTier number = stronger confidence
		}
		if c := cmp.Compare(items[a].Depth, items[b].Depth); c != 0 {
			return c
		}
		if c := cmp.Compare(items[a].Symbol.File, items[b].Symbol.File); c != 0 {
			return c
		}
		if c := cmp.Compare(items[a].Symbol.StartLine, items[b].Symbol.StartLine); c != 0 {
			return c
		}
		return cmp.Compare(items[a].Symbol.QName, items[b].Symbol.QName)
	})
	sortedItems := make([]ImpactEntry, len(items))
	sortedTiers := make([]graph.ResolutionTier, len(tiers))
	for i, idx := range order {
		sortedItems[i] = items[idx]
		sortedTiers[i] = tiers[idx]
	}
	items, tiers = sortedItems, sortedTiers

	capped := items
	preTruncated := false
	if len(capped) > limit {
		capped = capped[:limit]
		tiers = tiers[:limit]
		preTruncated = true
	}
	targetSummary := h.toSymbolSummary(target)
	hints := h.collectUnresolvedHints(v, target)
	summary := fmt.Sprintf("%d impacted symbol(s) across %d file(s) within depth %d", impact.TotalImpacted, len(affectedFiles), depth)
	if hints.Count > 0 {
		if impact.TotalImpacted == 0 {
			summary = fmt.Sprintf("0 confirmed impacted symbols for %s (%d unresolved call site(s) might match)", target.QName, hints.Count)
		} else {
			summary = fmt.Sprintf("%s (%d unresolved call site(s) might match)", summary, hints.Count)
		}
	}

	renderEnvelope := func(itemN, hintCap int) (int, any, []graph.ResolutionTier) {
		itemN = min(max(itemN, 0), len(capped))
		env := map[string]any{
			"found":          true,
			"target":         targetSummary,
			"max_depth":      impact.MaxDepth,
			"direct_callers": impact.DirectCallers,
			"total_impacted": impact.TotalImpacted,
			"certain_count":  impact.CertainCount,
			"likely_count":   impact.LikelyCount,
			"affected_files": affectedFiles,
			"impacted":       capped[:itemN],
		}
		if hints.Count > 0 {
			renderedHints := hints
			if hintCap >= 0 && hintCap < len(renderedHints.Samples) {
				renderedHints.Samples = slices.Clone(hints.Samples[:hintCap])
			}
			env["unresolved_hints"] = renderedHints
		}
		return itemN, env, tiers[:itemN]
	}

	return ToolPayload{
		Summary:         summary,
		Total:           impact.TotalImpacted,
		MaxItems:        len(capped),
		PreTruncated:    preTruncated,
		ItemTiers:       tiers,
		HintSampleCount: len(hints.Samples),
		BuildEnvelope: func(n int) (int, any) {
			r, d, _ := renderEnvelope(n, len(hints.Samples))
			return r, d
		},
		BuildBudgetEnvelope: renderEnvelope,
	}, nil
}

// maxUnresolvedHintSamples mirrors graph.MaxUnresolvedHintSamples and is the
// number of canonical samples embedded in every query response.
const maxUnresolvedHintSamples = graph.MaxUnresolvedHintSamples

// collectUnresolvedHints returns the ONE canonical hint set for target. All
// three call-oriented entries (get_callers, get_impact, find_references) call
// this same function against the same ReadView, guaranteeing identical counts
// and identical ordered sample sets. Matching excludes CallStatusExternal
// (stdlib/builtins/third-party) and rejects sites whose qualified identity
// resolves to a different known symbol.
func (h *Handler) collectUnresolvedHints(v *graph.ReadView, target graph.Node) UnresolvedHints {
	set := v.UnresolvedHintsFor(target, maxUnresolvedHintSamples)
	hints := UnresolvedHints{Count: set.Count}
	for _, s := range set.Samples {
		hints.Samples = append(hints.Samples, UnresolvedSiteSample{
			File:       h.formatter.StripRepoPath(s.File),
			Line:       s.Line,
			Column:     s.Column,
			CalleeExpr: s.CalleeExpr,
			Status:     s.Status.String(),
			Reason:     s.Reason,
		})
	}
	return hints
}

func (h *Handler) handleFileOutline(v *graph.ReadView, rawArgs json.RawMessage) (ToolPayload, error) {
	var args struct {
		File           string `json:"file"`
		IncludePrivate *bool  `json:"include_private"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return ToolPayload{}, err
	}
	relPath := h.formatter.StripRepoPath(args.File)
	if relPath == "" {
		return ToolPayload{}, fmt.Errorf("%w: file is required", ErrInvalidArgs)
	}
	includePrivate := true
	if args.IncludePrivate != nil {
		includePrivate = *args.IncludePrivate
	}

	nodes := v.FileNodes(relPath)
	if len(nodes) == 0 {
		return ToolPayload{
			Summary:  fmt.Sprintf("File %q not indexed", relPath),
			Total:    0,
			MaxItems: 0,
			BuildEnvelope: func(_ int) (int, any) {
				return 0, map[string]any{"found": false, "file": relPath}
			},
		}, nil
	}

	var fileLang, moduleName string
	var fileUID graph.UID
	var symbols []SymbolSummary

	for _, n := range nodes {
		switch n.Kind {
		case graph.KindFile:
			fileUID = n.UID
			if fileLang == "" {
				fileLang = n.Language
			}
		case graph.KindModule:
			moduleName = n.Name
		case graph.KindExternal:
			continue
		default:
			if !includePrivate && !n.Exported {
				continue
			}
			if fileLang == "" {
				fileLang = n.Language
			}
			symbols = append(symbols, h.toSymbolSummary(n))
		}
	}

	var imports []string
	if !fileUID.IsZero() {
		for _, e := range v.GetOutgoingEdges(fileUID, graph.EdgeImports) {
			if e.Label != "" {
				imports = append(imports, e.Label)
			} else if tgt, ok := v.GetNode(e.Target); ok {
				imports = append(imports, h.formatter.StripRepoPath(tgt.Name))
			}
		}
	}
	slices.Sort(imports)

	return ToolPayload{
		Summary:  fmt.Sprintf("Outline for %s: %d symbol(s), %d import(s)", relPath, len(symbols), len(imports)),
		Total:    len(symbols),
		MaxItems: len(symbols),
		BuildEnvelope: func(n int) (int, any) {
			n = min(n, len(symbols))
			return n, map[string]any{
				"found":    true,
				"file":     relPath,
				"language": fileLang,
				"module":   moduleName,
				"imports":  imports,
				"symbols":  symbols[:n],
			}
		},
	}, nil
}

func (h *Handler) handleSearchCode(v *graph.ReadView, rawArgs json.RawMessage) (ToolPayload, error) {
	var args struct {
		NamePattern   string   `json:"name_pattern"`
		QNamePattern  string   `json:"qname_pattern"`
		Kinds         []string `json:"kinds"`
		Languages     []string `json:"languages"`
		FilePattern   string   `json:"file_pattern"`
		ExportedOnly  bool     `json:"exported_only"`
		MinComplexity uint16   `json:"min_complexity"`
		MaxComplexity uint16   `json:"max_complexity"`
		Offset        int      `json:"offset"`
		Limit         int      `json:"limit"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return ToolPayload{}, err
	}

	limit := clampLimit(args.Limit, defaultToolLimit, maxToolLimit)
	var kinds []graph.NodeKind
	for _, rawKind := range args.Kinds {
		k, err := graph.ParseNodeKind(rawKind)
		if err != nil {
			return ToolPayload{}, fmt.Errorf("%w: %v", ErrInvalidArgs, err)
		}
		kinds = append(kinds, k)
	}
	var langs []string
	for _, rawLang := range args.Languages {
		if norm := parser.NormalizeLanguage(rawLang); norm != "" {
			langs = append(langs, norm)
		}
	}

	sr := v.SearchWithStats(graph.SearchQuery{
		NamePattern:   args.NamePattern,
		QNamePattern:  args.QNamePattern,
		Kinds:         kinds,
		Languages:     langs,
		FilePattern:   h.formatter.StripRepoPath(args.FilePattern),
		ExportedOnly:  args.ExportedOnly,
		MinComplexity: args.MinComplexity,
		MaxComplexity: args.MaxComplexity,
		Offset:        args.Offset,
		Limit:         limit,
	})

	items := make([]SymbolSummary, len(sr.Nodes))
	for i, n := range sr.Nodes {
		items[i] = h.toSymbolSummary(n)
	}

	return ToolPayload{
		Summary:      fmt.Sprintf("Search matched %d symbol(s)", sr.Total),
		Total:        sr.Total,
		MaxItems:     len(items),
		PreTruncated: sr.Truncated,
		BuildEnvelope: func(n int) (int, any) {
			n = min(n, len(items))
			return n, map[string]any{"results": items[:n]}
		},
	}, nil
}

func (h *Handler) handleRepoOverview(v *graph.ReadView, rawArgs json.RawMessage) (ToolPayload, error) {
	var args struct {
		IncludeTopComplex *bool `json:"include_top_complex"`
		Limit             int   `json:"limit"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return ToolPayload{}, err
	}
	includeTop := true
	if args.IncludeTopComplex != nil {
		includeTop = *args.IncludeTopComplex
	}
	limit := clampLimit(args.Limit, 10, 50)

	stats := v.Stats()

	nodesByKind := make(map[string]int, len(stats.NodesByKind))
	for k, cnt := range stats.NodesByKind {
		nodesByKind[k.String()] = cnt
	}
	edgesByKind := make(map[string]int, len(stats.EdgesByKind))
	for k, cnt := range stats.EdgesByKind {
		edgesByKind[k.String()] = cnt
	}
	edgesByTier := make(map[string]int, len(stats.EdgesByTier))
	var tierSample []graph.ResolutionTier
	for t, cnt := range stats.EdgesByTier {
		edgesByTier[t.String()] = cnt
		if t != graph.TierStructural {
			for i := 0; i < min(cnt, 32); i++ {
				tierSample = append(tierSample, t)
			}
		}
	}

	type complexityDist struct {
		Low1To5     int `json:"low_1_5"`
		Medium6To10 int `json:"medium_6_10"`
		High11To20  int `json:"high_11_20"`
		VeryHigh21P int `json:"very_high_gt_20"`
	}
	var compDist complexityDist
	var fnNodes []graph.Node
	for _, n := range v.AllNodes() {
		if n.Kind != graph.KindFunction {
			continue
		}
		fnNodes = append(fnNodes, n)
		c := n.Complexity
		switch {
		case c <= 5:
			compDist.Low1To5++
		case c <= 10:
			compDist.Medium6To10++
		case c <= 20:
			compDist.High11To20++
		default:
			compDist.VeryHigh21P++
		}
	}

	var topComplex []SymbolSummary
	if includeTop && len(fnNodes) > 0 {
		slices.SortFunc(fnNodes, func(a, b graph.Node) int {
			if c := cmp.Compare(b.Complexity, a.Complexity); c != 0 {
				return c
			}
			return cmp.Compare(a.QName, b.QName)
		})
		capN := min(limit, len(fnNodes))
		topComplex = make([]SymbolSummary, capN)
		for i := 0; i < capN; i++ {
			topComplex[i] = h.toSymbolSummary(fnNodes[i])
		}
	}

	totalTop := len(topComplex)
	return ToolPayload{
		Summary:     fmt.Sprintf("%d file(s), %d symbol node(s), %d edge(s), %.1f%% resolution coverage", stats.FileCount, stats.NodeCount, stats.EdgeCount, stats.ResolutionCoverage*100),
		Total:       totalTop,
		MaxItems:    totalTop,
		StaticTiers: tierSample,
		BuildEnvelope: func(n int) (int, any) {
			n = min(n, len(topComplex))
			return n, map[string]any{
				"file_count":              stats.FileCount,
				"node_count":              stats.NodeCount,
				"edge_count":              stats.EdgeCount,
				"call_site_count":         stats.CallSiteCount,
				"resolution_coverage":     roundCoverage(stats.ResolutionCoverage),
				"nodes_by_kind":           nodesByKind,
				"edges_by_kind":           edgesByKind,
				"edges_by_tier":           edgesByTier,
				"nodes_by_language":       stats.NodesByLanguage,
				"complexity_distribution": compDist,
				"top_complex_functions":   topComplex[:n],
			}
		},
	}, nil
}

func (h *Handler) handleGetHierarchy(v *graph.ReadView, rawArgs json.RawMessage) (ToolPayload, error) {
	var args struct {
		Symbol    string `json:"symbol"`
		File      string `json:"file"`
		Direction string `json:"direction"`
		MaxDepth  int    `json:"max_depth"`
		Limit     int    `json:"limit"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return ToolPayload{}, err
	}
	if strings.TrimSpace(args.Symbol) == "" {
		return ToolPayload{}, fmt.Errorf("%w: symbol is required", ErrInvalidArgs)
	}

	var dir graph.HierarchyDirection
	switch strings.ToLower(strings.TrimSpace(args.Direction)) {
	case "", "both":
		dir = graph.HierarchyBoth
	case "ancestors":
		dir = graph.HierarchyAncestors
	case "descendants":
		dir = graph.HierarchyDescendants
	default:
		return ToolPayload{}, fmt.Errorf("%w: invalid direction %q (must be both, ancestors, or descendants)", ErrInvalidArgs, args.Direction)
	}

	depth := args.MaxDepth
	if depth <= 0 {
		depth = defaultHierarchyDepth
	}
	if depth > maxImpactMaxDepth {
		depth = maxImpactMaxDepth
	}
	limit := clampLimit(args.Limit, defaultToolLimit, maxToolLimit)

	target, candidates, err := h.resolveTargetNodeWithKinds(v, args.Symbol, args.File, []graph.NodeKind{
		graph.KindInterface, graph.KindStruct, graph.KindClass, graph.KindEnum, graph.KindTypeAlias, graph.KindFunction,
	})
	if err != nil {
		return ToolPayload{}, err
	}
	if len(candidates) > 1 {
		return h.buildAmbiguousPayload(args.Symbol, candidates), nil
	}
	if target.UID.IsZero() {
		return ToolPayload{
			Summary: fmt.Sprintf("Symbol %q not found", args.Symbol),
			BuildEnvelope: func(_ int) (int, any) {
				return 0, map[string]any{"found": false, "symbol": args.Symbol}
			},
		}, nil
	}

	hr := v.Hierarchy(target.UID, graph.HierarchyOptions{
		Direction: dir,
		MaxDepth:  depth,
	})

	toEntry := func(e graph.HierarchyEntry) HierarchyItemSummary {
		return HierarchyItemSummary{
			Symbol:          h.toSymbolSummary(e.Node),
			Depth:           e.Depth,
			Relation:        e.Relation.String(),
			Tier:            e.Tier.String(),
			Confidence:      e.Tier.Confidence(),
			ConfidenceLabel: e.Tier.Label(),
			Direct:          e.Direct,
		}
	}
	toOverride := func(m graph.MethodOverrideEntry) MethodOverrideSummary {
		return MethodOverrideSummary{
			Method:    h.toSymbolSummary(m.Method),
			OwnerType: h.toSymbolSummary(m.OwnerType),
			Depth:     m.Depth,
			Relation:  m.Relation.String(),
		}
	}

	ancestors := make([]HierarchyItemSummary, 0, len(hr.Ancestors))
	descendants := make([]HierarchyItemSummary, 0, len(hr.Descendants))
	overrides := make([]MethodOverrideSummary, 0, len(hr.Overrides))
	impls := make([]MethodOverrideSummary, 0, len(hr.Implementations))
	var tiers []graph.ResolutionTier

	for _, a := range hr.Ancestors {
		ancestors = append(ancestors, toEntry(a))
		tiers = append(tiers, a.Tier)
	}
	for _, d := range hr.Descendants {
		descendants = append(descendants, toEntry(d))
		tiers = append(tiers, d.Tier)
	}
	for _, o := range hr.Overrides {
		overrides = append(overrides, toOverride(o))
	}
	for _, im := range hr.Implementations {
		impls = append(impls, toOverride(im))
	}

	totalItems := len(ancestors) + len(descendants)
	if hr.IsMethod {
		totalItems = len(overrides) + len(impls) + len(ancestors) + len(descendants)
	}

	preTruncated := false
	capList := func(n int) (int, int, int, int) {
		rem := min(n, limit)
		aN := min(len(ancestors), rem)
		rem -= aN
		dN := min(len(descendants), rem)
		rem -= dN
		oN := min(len(overrides), rem)
		rem -= oN
		iN := min(len(impls), rem)
		return aN, dN, oN, iN
	}
	maxItems := min(totalItems, limit)
	if totalItems > limit {
		preTruncated = true
	}

	targetSummary := h.toSymbolSummary(target)
	var ownerSummary *SymbolSummary
	if hr.OwnerType != nil {
		os := h.toSymbolSummary(*hr.OwnerType)
		ownerSummary = &os
	}

	summary := fmt.Sprintf("Hierarchy for %s: %d ancestor(s), %d descendant(s)", target.QName, len(ancestors), len(descendants))
	if hr.IsMethod {
		summary = fmt.Sprintf("Method hierarchy for %s: %d override(s)/interface method(s), %d implementation(s)", target.QName, len(overrides), len(impls))
	}

	return ToolPayload{
		Summary:      summary,
		Total:        totalItems,
		MaxItems:     maxItems,
		PreTruncated: preTruncated,
		ItemTiers:    tiers,
		BuildEnvelope: func(n int) (int, any) {
			aN, dN, oN, iN := capList(n)
			env := map[string]any{
				"found":       true,
				"target":      targetSummary,
				"is_method":   hr.IsMethod,
				"ancestors":   ancestors[:aN],
				"descendants": descendants[:dN],
			}
			if ownerSummary != nil {
				env["owner_type"] = ownerSummary
			}
			if hr.IsMethod {
				env["overrides"] = overrides[:oN]
				env["implementations"] = impls[:iN]
			}
			return aN + dN + oN + iN, env
		},
	}, nil
}

func (h *Handler) handleTracePath(v *graph.ReadView, rawArgs json.RawMessage) (ToolPayload, error) {
	var args struct {
		FromSymbol    string `json:"from_symbol"`
		ToSymbol      string `json:"to_symbol"`
		FromFile      string `json:"from_file"`
		ToFile        string `json:"to_file"`
		MaxDepth      int    `json:"max_depth"`
		MaxPaths      int    `json:"max_paths"`
		IncludeLikely *bool  `json:"include_likely"`
		EdgeScope     string `json:"edge_scope"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return ToolPayload{}, err
	}
	if strings.TrimSpace(args.FromSymbol) == "" || strings.TrimSpace(args.ToSymbol) == "" {
		return ToolPayload{}, fmt.Errorf("%w: from_symbol and to_symbol are required", ErrInvalidArgs)
	}

	depth := args.MaxDepth
	if depth <= 0 {
		depth = defaultTracePathDepth
	}
	if depth > maxTracePathDepth {
		depth = maxTracePathDepth
	}
	maxPaths := clampLimit(args.MaxPaths, defaultTracePathLimit, maxTracePathLimit)
	includeLikely := true
	if args.IncludeLikely != nil {
		includeLikely = *args.IncludeLikely
	}
	scope := graph.PathScopeCalls
	switch strings.ToLower(strings.TrimSpace(args.EdgeScope)) {
	case "", "calls":
		scope = graph.PathScopeCalls
	case "all":
		scope = graph.PathScopeAll
	default:
		return ToolPayload{}, fmt.Errorf("%w: invalid edge_scope %q (must be calls or all)", ErrInvalidArgs, args.EdgeScope)
	}

	preferKinds := []graph.NodeKind{graph.KindFunction}
	if scope == graph.PathScopeAll {
		preferKinds = nil
	}
	srcNode, srcCands, err := h.resolveTargetNodeWithKinds(v, args.FromSymbol, args.FromFile, preferKinds)
	if err != nil {
		return ToolPayload{}, err
	}
	if len(srcCands) > 1 {
		return h.buildAmbiguousPayload(args.FromSymbol, srcCands), nil
	}
	if srcNode.UID.IsZero() {
		return ToolPayload{
			Summary: fmt.Sprintf("Source symbol %q not found", args.FromSymbol),
			BuildEnvelope: func(_ int) (int, any) {
				return 0, map[string]any{"found": false, "missing": "from_symbol", "from_symbol": args.FromSymbol, "to_symbol": args.ToSymbol}
			},
		}, nil
	}

	tgtNode, tgtCands, err := h.resolveTargetNodeWithKinds(v, args.ToSymbol, args.ToFile, preferKinds)
	if err != nil {
		return ToolPayload{}, err
	}
	if len(tgtCands) > 1 {
		return h.buildAmbiguousPayload(args.ToSymbol, tgtCands), nil
	}
	if tgtNode.UID.IsZero() {
		return ToolPayload{
			Summary: fmt.Sprintf("Target symbol %q not found", args.ToSymbol),
			BuildEnvelope: func(_ int) (int, any) {
				return 0, map[string]any{"found": false, "missing": "to_symbol", "from_symbol": args.FromSymbol, "to_symbol": args.ToSymbol}
			},
		}, nil
	}

	pr := v.FindPath(srcNode.UID, tgtNode.UID, graph.PathOptions{
		MaxDepth:    depth,
		MaxPaths:    maxPaths,
		CertainOnly: !includeLikely,
		Scope:       scope,
	})

	paths := make([]TracedPathSummary, 0, len(pr.Paths))
	tiers := make([]graph.ResolutionTier, 0, len(pr.Paths))
	for _, p := range pr.Paths {
		hops := make([]PathHopSummary, len(p.Hops))
		for i, hop := range p.Hops {
			hops[i] = PathHopSummary{
				From:            h.toSymbolSummary(hop.FromNode),
				To:              h.toSymbolSummary(hop.ToNode),
				EdgeKind:        hop.Edge.Kind.String(),
				Tier:            hop.Edge.Tier.String(),
				Confidence:      hop.Edge.Confidence(),
				ConfidenceLabel: hop.Edge.ConfidenceLabel(),
				Reason:          hop.Edge.Label,
				Sites:           slices.Clone(hop.Edge.Sites),
			}
		}
		paths = append(paths, TracedPathSummary{
			Length:          p.Length,
			EffectiveTier:   p.EffectiveTier.String(),
			Confidence:      p.EffectiveTier.Confidence(),
			ConfidenceLabel: p.EffectiveTier.Label(),
			Certain:         p.Certain,
			Hops:            hops,
		})
		tiers = append(tiers, p.EffectiveTier)
	}

	srcSummary := h.toSymbolSummary(srcNode)
	tgtSummary := h.toSymbolSummary(tgtNode)
	summary := fmt.Sprintf("Found %d path(s) from %s to %s within depth %d", len(paths), srcNode.QName, tgtNode.QName, depth)

	return ToolPayload{
		Summary:      summary,
		Total:        len(paths),
		MaxItems:     len(paths),
		PreTruncated: pr.Truncated,
		ItemTiers:    tiers,
		BuildEnvelope: func(n int) (int, any) {
			n = min(n, len(paths))
			return n, map[string]any{
				"found":     true,
				"reachable": len(paths) > 0,
				"source":    srcSummary,
				"target":    tgtSummary,
				"max_depth": depth,
				"paths":     paths[:n],
			}
		},
	}, nil
}

func (h *Handler) handleFindReferences(v *graph.ReadView, rawArgs json.RawMessage) (ToolPayload, error) {
	var args struct {
		Symbol        string `json:"symbol"`
		File          string `json:"file"`
		KindFilter    string `json:"kind_filter"`
		IncludeLikely *bool  `json:"include_likely"`
		Limit         int    `json:"limit"`
	}
	if err := decodeToolArgs(rawArgs, &args); err != nil {
		return ToolPayload{}, err
	}
	if strings.TrimSpace(args.Symbol) == "" {
		return ToolPayload{}, fmt.Errorf("%w: symbol is required", ErrInvalidArgs)
	}
	filter := strings.ToLower(strings.TrimSpace(args.KindFilter))
	switch filter {
	case "", "all", "calls", "references", "types", "fields", "hierarchy":
		if filter == "" {
			filter = "all"
		}
	default:
		return ToolPayload{}, fmt.Errorf("%w: invalid kind_filter %q", ErrInvalidArgs, args.KindFilter)
	}
	includeLikely := true
	if args.IncludeLikely != nil {
		includeLikely = *args.IncludeLikely
	}
	limit := clampLimit(args.Limit, defaultToolLimit, maxToolLimit)

	target, candidates, err := h.resolveTargetNodeWithKinds(v, args.Symbol, args.File, nil)
	if err != nil {
		return ToolPayload{}, err
	}
	if len(candidates) > 1 {
		return h.buildAmbiguousPayload(args.Symbol, candidates), nil
	}
	if target.UID.IsZero() {
		return ToolPayload{
			Summary: fmt.Sprintf("Symbol %q not found", args.Symbol),
			BuildEnvelope: func(_ int) (int, any) {
				return 0, map[string]any{"found": false, "symbol": args.Symbol}
			},
		}, nil
	}

	incoming := v.GetIncomingEdges(target.UID)
	type matchedEdge struct {
		summary CallEdgeSummary
		tier    graph.ResolutionTier
		kind    graph.EdgeKind
		line    uint32
		qname   string
	}
	var all []matchedEdge
	byKindCount := make(map[string]int)

	filterSites := func(sites []graph.CallSiteRef, wantFn func(string) bool) []graph.CallSiteRef {
		var out []graph.CallSiteRef
		for _, s := range sites {
			if wantFn(s.Label) {
				out = append(out, s)
			}
		}
		return out
	}

	for _, e := range incoming {
		if e.Kind == graph.EdgeContains || e.Kind == graph.EdgeImports {
			continue
		}
		if !includeLikely && !e.Tier.IsCertain() {
			continue
		}
		sites := slices.Clone(e.Sites)
		switch filter {
		case "calls":
			if !e.Kind.IsCall() {
				continue
			}
		case "references":
			if e.Kind != graph.EdgeReferences {
				continue
			}
		case "types":
			if e.Kind != graph.EdgeReferences {
				continue
			}
			sites = filterSites(sites, func(lbl string) bool { return lbl == "type_use" })
			if len(sites) == 0 {
				continue
			}
		case "fields":
			if e.Kind != graph.EdgeReferences {
				continue
			}
			sites = filterSites(sites, func(lbl string) bool {
				return lbl == "field_read" || lbl == "field_write" || lbl == "composite_field"
			})
			if len(sites) == 0 {
				continue
			}
		case "hierarchy":
			if e.Kind != graph.EdgeInherits && e.Kind != graph.EdgeImplements && e.Kind != graph.EdgeDecoratedBy {
				continue
			}
		}

		srcNode, ok := v.GetNode(e.Source)
		if !ok {
			continue
		}
		var firstLine uint32
		if len(sites) > 0 {
			firstLine = sites[0].Line
		}
		byKindCount[e.Kind.String()]++
		all = append(all, matchedEdge{
			summary: CallEdgeSummary{
				Symbol:          h.toSymbolSummary(srcNode),
				EdgeKind:        e.Kind.String(),
				Tier:            e.Tier.String(),
				Confidence:      e.Confidence(),
				ConfidenceLabel: e.ConfidenceLabel(),
				Reason:          e.Label,
				Sites:           sites,
			},
			tier:  e.Tier,
			kind:  e.Kind,
			line:  firstLine,
			qname: srcNode.QName,
		})
	}

	slices.SortFunc(all, func(a, b matchedEdge) int {
		if c := cmp.Compare(a.tier, b.tier); c != 0 {
			return c
		}
		if c := cmp.Compare(a.kind, b.kind); c != 0 {
			return c
		}
		if c := cmp.Compare(a.line, b.line); c != 0 {
			return c
		}
		return cmp.Compare(a.qname, b.qname)
	})

	total := len(all)
	cappedCount := min(total, limit)
	preTruncated := total > limit
	items := make([]CallEdgeSummary, cappedCount)
	tiers := make([]graph.ResolutionTier, cappedCount)
	for i := 0; i < cappedCount; i++ {
		items[i] = all[i].summary
		tiers[i] = all[i].tier
	}

	targetSummary := h.toSymbolSummary(target)
	// find_references always surfaces the same canonical unresolved hint set as
	// get_callers/get_impact for the resolved target, regardless of kind_filter,
	// so the three entries never disagree on the hint count or sample set.
	hints := h.collectUnresolvedHints(v, target)
	summary := fmt.Sprintf("%d reference(s) to %s (filter=%s)", total, target.QName, filter)
	if hints.Count > 0 {
		summary = fmt.Sprintf("%s (%d unresolved call site(s) might match)", summary, hints.Count)
	}

	renderEnvelope := func(itemN, hintCap int) (int, any, []graph.ResolutionTier) {
		itemN = min(max(itemN, 0), len(items))
		env := map[string]any{
			"found":       true,
			"target":      targetSummary,
			"kind_filter": filter,
			"by_kind":     byKindCount,
			"references":  items[:itemN],
		}
		if hints.Count > 0 {
			renderedHints := hints
			if hintCap >= 0 && hintCap < len(renderedHints.Samples) {
				renderedHints.Samples = slices.Clone(hints.Samples[:hintCap])
			}
			env["unresolved_hints"] = renderedHints
		}
		return itemN, env, tiers[:itemN]
	}

	return ToolPayload{
		Summary:         summary,
		Total:           total,
		MaxItems:        len(items),
		PreTruncated:    preTruncated,
		ItemTiers:       tiers,
		HintSampleCount: len(hints.Samples),
		BuildEnvelope: func(n int) (int, any) {
			r, d, _ := renderEnvelope(n, len(hints.Samples))
			return r, d
		},
		BuildBudgetEnvelope: renderEnvelope,
	}, nil
}

func (h *Handler) resolveTargetNode(v *graph.ReadView, symbolRef, fileHint string) (graph.Node, []SymbolSummary, error) {
	return h.resolveTargetNodeWithKinds(v, symbolRef, fileHint, []graph.NodeKind{graph.KindFunction})
}

func (h *Handler) resolveTargetNodeWithKinds(v *graph.ReadView, symbolRef, fileHint string, preferKinds []graph.NodeKind) (graph.Node, []SymbolSummary, error) {
	ref := strings.TrimSpace(symbolRef)
	relHint := h.formatter.StripRepoPath(fileHint)

	// 1. Try 32-char UID hex lookup directly.
	if len(ref) == 32 {
		if uid, err := graph.ParseUID(ref); err == nil {
			if n, ok := v.GetNode(uid); ok {
				return n, nil, nil
			}
		}
	}

	// 2. Exact qualified name lookup.
	var matches []graph.Node
	if qNodes := v.GetByQName(ref); len(qNodes) > 0 {
		matches = filterNonFileNodes(qNodes, relHint)
	}

	// 3. Exact short name lookup.
	if len(matches) == 0 {
		if nNodes := v.GetByName(ref); len(nNodes) > 0 {
			matches = filterNonFileNodes(nNodes, relHint)
		}
	}

	if len(matches) == 0 {
		return graph.Node{}, nil, nil
	}
	if len(matches) == 1 {
		return matches[0], nil, nil
	}

	// Narrow using preferred kinds when overloaded/shadowed across symbol kinds.
	if len(preferKinds) > 0 {
		var preferred []graph.Node
		for _, m := range matches {
			if slices.Contains(preferKinds, m.Kind) {
				preferred = append(preferred, m)
			}
		}
		if len(preferred) == 1 {
			return preferred[0], nil, nil
		}
	}

	cands := make([]SymbolSummary, len(matches))
	for i, m := range matches {
		cands[i] = h.toSymbolSummary(m)
	}
	return graph.Node{}, cands, nil
}

func (h *Handler) buildAmbiguousPayload(symbol string, candidates []SymbolSummary) ToolPayload {
	return ToolPayload{
		Summary:      fmt.Sprintf("Ambiguous symbol %q matched %d candidates; specify qualified_name or file", symbol, len(candidates)),
		Total:        len(candidates),
		MaxItems:     len(candidates),
		PreTruncated: false,
		BuildEnvelope: func(n int) (int, any) {
			n = min(n, len(candidates))
			return n, map[string]any{
				"found":      false,
				"ambiguous":  true,
				"symbol":     symbol,
				"candidates": candidates[:n],
			}
		},
	}
}

func (h *Handler) toSymbolSummary(n graph.Node) SymbolSummary {
	return SymbolSummary{
		UID:        n.UID.String(),
		Kind:       n.Kind.String(),
		Name:       n.Name,
		QName:      n.QName,
		File:       h.formatter.StripRepoPath(n.File),
		StartLine:  n.StartLine,
		EndLine:    n.EndLine,
		Language:   n.Language,
		Type:       n.Type,
		Receiver:   n.Receiver,
		ReturnType: n.ReturnType,
		Exported:   n.Exported,
		Complexity: n.Complexity,
		Docstring:  n.Docstring,
		Bases:      slices.Clone(n.Bases),
		Decorators: slices.Clone(n.Decorators),
	}
}

func filterNonFileNodes(nodes []graph.Node, fileHint string) []graph.Node {
	var out []graph.Node
	for _, n := range nodes {
		if n.Kind == graph.KindFile || n.Kind == graph.KindModule || n.Kind == graph.KindExternal {
			continue
		}
		if fileHint != "" && n.File != fileHint {
			continue
		}
		out = append(out, n)
	}
	slices.SortFunc(out, func(a, b graph.Node) int {
		if c := cmp.Compare(a.File, b.File); c != 0 {
			return c
		}
		if c := cmp.Compare(a.StartLine, b.StartLine); c != 0 {
			return c
		}
		return cmp.Compare(a.QName, b.QName)
	})
	return out
}

func decodeToolArgs(raw json.RawMessage, dst any) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		trimmed = "{}"
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidArgs, err)
	}
	return nil
}

func clampLimit(v, defVal, maxVal int) int {
	if v <= 0 {
		return defVal
	}
	if v > maxVal {
		return maxVal
	}
	return v
}
