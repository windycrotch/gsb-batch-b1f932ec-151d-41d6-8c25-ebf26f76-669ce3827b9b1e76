// Package verify builds deterministic local sample graphs and runs the
// cross-entry consistency, budget, performance, concurrency, and shutdown
// acceptance checks for the unresolved-hint / token-budget work.
//
// The scale fixture reproduces the exact repository shape from the task
// contract: 2000 symbols, 8000 call edges, and 500 unresolved call sites that
// all plausibly target one designated symbol. It is built through the same
// graph.Node/Edge/CallSite APIs used by the indexing pipeline, so the checks
// exercise the real production query and formatting path (not mocks).
package verify

import (
	"fmt"

	"github.com/roshankumar0036singh/gographctx/internal/graph"
)

// ScaleConfig configures the deterministic scale sample repository.
type ScaleConfig struct {
	Symbols         int // total alive symbol nodes (default 2000)
	Edges           int // total alive call edges (default 8000)
	UnresolvedSites int // active unresolved call sites targeting Target (default 500)
	FanIn           int // direct incoming call edges onto Target with mixed confidence (default 240)
	Files           int // number of source files symbols are spread across (default 40)
}

// DefaultScaleConfig returns the task-mandated 2000/8000/500 shape.
func DefaultScaleConfig() ScaleConfig {
	return ScaleConfig{
		Symbols:         2000,
		Edges:           8000,
		UnresolvedSites: 500,
		FanIn:           240,
		Files:           40,
	}
}

// ScaleFixture is the built deterministic sample graph plus handle metadata.
type ScaleFixture struct {
	Config      ScaleConfig
	Graph       *graph.Graph
	Target      graph.Node
	TargetUID   graph.UID
	NodeUIDs    []graph.UID // parallel to synthetic node index 0..Symbols-1
	HintCount   int         // expected canonical hint count for Target
	SiteCallers []graph.UID // the UnresolvedSites distinct caller UIDs
}

// targetName / targetQName are the stable identity all hints reference.
const (
	TargetName  = "TargetFunc"
	TargetQName = "scale::core::TargetFunc"
)

// fanInTiers is the confidence distribution of the Target fan-in block,
// ordered from strongest (index 0) to weakest. The query layer sorts edges
// stronger-first, so budget trimming must retain the prefix of this cycle.
var fanInTiers = []graph.ResolutionTier{
	graph.TierSelf,            // 1.00 certain
	graph.TierLocal,           // 0.98 certain
	graph.TierQualifiedImport, // 0.95 certain
	graph.TierReceiverType,    // 0.90 certain
	graph.TierModuleUnique,    // 0.88 certain
	graph.TierSamePackage,     // 0.85 certain
	graph.TierTypeNarrowed,    // 0.60 likely
}

// BuildScaleGraph constructs the exact-scale deterministic sample graph.
// Every count is asserted via graph counters and index consistency.
func BuildScaleGraph(cfg ScaleConfig) (*ScaleFixture, error) {
	if cfg.Symbols <= 0 {
		cfg.Symbols = 2000
	}
	if cfg.Edges <= 0 {
		cfg.Edges = 8000
	}
	if cfg.UnresolvedSites <= 0 {
		cfg.UnresolvedSites = 500
	}
	if cfg.FanIn <= 0 || cfg.FanIn >= cfg.Symbols {
		cfg.FanIn = 240
	}
	if cfg.Files <= 0 {
		cfg.Files = 40
	}
	if cfg.Edges < cfg.FanIn {
		return nil, fmt.Errorf("verify: Edges(%d) must be >= FanIn(%d)", cfg.Edges, cfg.FanIn)
	}
	if cfg.UnresolvedSites > cfg.Symbols-1 {
		return nil, fmt.Errorf("verify: UnresolvedSites(%d) must be <= Symbols-1(%d)", cfg.UnresolvedSites, cfg.Symbols-1)
	}

	g := graph.NewWithCapacity(cfg.Symbols, cfg.Edges)
	fx := &ScaleFixture{Config: cfg, Graph: g, HintCount: cfg.UnresolvedSites}

	// 1. Symbols: index 0 is the target; indices 1..N-1 are worker functions
	// spread deterministically across cfg.Files packages/files.
	fx.NodeUIDs = make([]graph.UID, cfg.Symbols)
	target := graph.Node{
		Kind:       graph.KindFunction,
		Name:       TargetName,
		QName:      TargetQName,
		File:       "scale/core/target.go",
		StartLine:  12,
		EndLine:    24,
		Language:   "go",
		Exported:   true,
		Complexity: 3,
	}
	uid, err := g.AddNode(target)
	if err != nil {
		return nil, fmt.Errorf("add target: %w", err)
	}
	fx.Target = target
	fx.Target.UID = uid
	fx.TargetUID = uid
	fx.NodeUIDs[0] = uid

	workersPerFile := (cfg.Symbols - 1 + cfg.Files - 1) / cfg.Files
	for i := 1; i < cfg.Symbols; i++ {
		fileIdx := (i - 1) % cfg.Files
		within := (i - 1) / cfg.Files
		n := graph.Node{
			Kind:       graph.KindFunction,
			Name:       fmt.Sprintf("Worker_%06d", i),
			QName:      fmt.Sprintf("scale::mod%02d::Worker_%06d", fileIdx, i),
			File:       fmt.Sprintf("scale/modules/mod_%02d/worker_%02d.go", fileIdx, within%workersPerFile),
			StartLine:  uint32(20 + within*15),
			EndLine:    uint32(28 + within*15),
			Language:   "go",
			Exported:   true,
			Complexity: uint16(1 + i%9),
		}
		uid, err := g.AddNode(n)
		if err != nil {
			return nil, fmt.Errorf("add worker %d: %w", i, err)
		}
		fx.NodeUIDs[i] = uid
	}

	// 2. Call edges. First place the FanIn block: caller indices 1..FanIn
	// call the target with a deterministic confidence cycle. These are a
	// subset of the edges and give the budget test a mixed-tier fan-in.
	usedKeys := make(map[[3]int]struct{}, cfg.Edges)
	addEdge := func(src, dst int, tier graph.ResolutionTier, line uint32) (bool, error) {
		kind := graph.EdgeCalls
		if tier == graph.TierTypeNarrowed {
			kind = graph.EdgeLikelyCalls
		}
		key := [3]int{src, dst, int(kind)}
		if _, dup := usedKeys[key]; dup {
			return false, nil
		}
		usedKeys[key] = struct{}{}
		e := graph.Edge{
			Source: fx.NodeUIDs[src],
			Target: fx.NodeUIDs[dst],
			Kind:   kind,
			Tier:   tier,
			Label:  tier.String(),
			Sites:  []graph.CallSiteRef{{Line: line, Column: 8, Tier: tier}},
		}
		if err := g.AddEdge(e); err != nil {
			delete(usedKeys, key)
			return false, err
		}
		return true, nil
	}

	for s := 1; s <= cfg.FanIn; s++ {
		tier := fanInTiers[(s-1)%len(fanInTiers)]
		inserted, err := addEdge(s, 0, tier, uint32(40+s))
		if err != nil {
			return nil, fmt.Errorf("add fan-in edge %d: %w", s, err)
		}
		if !inserted {
			return nil, fmt.Errorf("fan-in edge %d duplicated", s)
		}
	}

	// Fill the remaining edges inside a large background component made of
	// worker indices [FanIn+1, Symbols). Keeping these edges away from the
	// target's fan-in set gives the sample repository a realistic shape: a
	// hot target with a few hundred direct callers plus a large unrelated
	// call graph, so all three queried entries stay bounded and fast while
	// the repository still holds exactly 8000 edges / 2000 symbols.
	bgLo := cfg.FanIn + 1
	bgSize := cfg.Symbols - bgLo
	wantRemaining := cfg.Edges - cfg.FanIn
	produced := 0
	for stream := 0; produced < wantRemaining; stream++ {
		s := bgLo + (stream % bgSize)
		slot := stream / bgSize
		t := bgLo + (int(uint32(s)*1000003+uint32(slot)*99991+12345+uint32(stream)*7) % bgSize)
		if t == s {
			t = bgLo + (t-bgLo+1)%bgSize
		}
		tier := fanInTiers[(stream+2)%len(fanInTiers)]
		kind := graph.EdgeCalls
		if tier == graph.TierTypeNarrowed {
			kind = graph.EdgeLikelyCalls
		}
		key := [3]int{s, t, int(kind)}
		if _, dup := usedKeys[key]; dup {
			candidates := 0
			for {
				if _, stillDup := usedKeys[key]; !stillDup || candidates >= bgSize {
					break
				}
				t = bgLo + (t-bgLo+1)%bgSize
				if t == s {
					t = bgLo + (t-bgLo+1)%bgSize
				}
				key = [3]int{s, t, int(kind)}
				candidates++
			}
			if _, stillDup := usedKeys[key]; stillDup {
				continue
			}
		}
		inserted, err := addEdge(s, t, tier, uint32(100+(stream%500)))
		if err != nil {
			return nil, fmt.Errorf("add pool edge stream=%d (s=%d t=%d): %w", stream, s, t, err)
		}
		if inserted {
			produced++
		}
	}

	if got := g.EdgeCount(); got != cfg.Edges {
		return nil, fmt.Errorf("verify: edge count %d != requested %d", got, cfg.Edges)
	}

	// 3. Exactly UnresolvedSites unresolved call sites, each from a distinct
	// caller (worker indices 1..UnresolvedSites), referencing the target by
	// its exact canonical QName. All must be counted as hints by every entry.
	fx.SiteCallers = make([]graph.UID, cfg.UnresolvedSites)
	for i := 0; i < cfg.UnresolvedSites; i++ {
		callerIdx := i + 1
		callerUID := fx.NodeUIDs[callerIdx]
		fx.SiteCallers[i] = callerUID
		site := graph.CallSite{
			Caller:     callerUID,
			File:       fmt.Sprintf("scale/unresolved/callers_%02d.go", i%25),
			Line:       uint32(100 + i*7),
			Column:     8,
			CalleeExpr: TargetName,
			LookupKey:  TargetQName,
			Status:     graph.CallStatusUnresolved,
			Tier:       graph.TierUnresolved,
			Reason:     "synthetic unresolved call to the scale target",
		}
		if err := g.AddCallSite(site); err != nil {
			return nil, fmt.Errorf("add unresolved site %d: %w", i, err)
		}
	}
	if got := g.CallSiteCount(); got != cfg.UnresolvedSites {
		return nil, fmt.Errorf("verify: call site count %d != requested %d", got, cfg.UnresolvedSites)
	}
	if got := g.NodeCount(); got != cfg.Symbols {
		return nil, fmt.Errorf("verify: node count %d != requested %d", got, cfg.Symbols)
	}
	if err := g.VerifyIndexConsistency(); err != nil {
		return nil, fmt.Errorf("verify: index consistency: %w", err)
	}
	return fx, nil
}

// PrecisionFixture is a small graph exercising hint inclusion/exclusion rules.
type PrecisionFixture struct {
	Graph           *graph.Graph
	Target          graph.Node // demo::Helper (the queried symbol)
	Expected        int        // expected hint count for Target
	ExpectedSamples int        // expected number of returned samples (<=5)
}

// BuildPrecisionFixture constructs a graph with true hints plus decoys:
// exact-QName sites, a candidate-bearing ambiguous site, a dynamic-receiver
// unknown-qualifier site (plausible), external/builtin sites, a name-mismatch
// site, and a same-leaf-name site whose qualified identity is a different
// known symbol.
func BuildPrecisionFixture() (*PrecisionFixture, error) {
	g := graph.New()

	target := graph.Node{Kind: graph.KindFunction, Name: "Helper", QName: "demo::Helper", File: "demo/core.go", StartLine: 10, Language: "go", Exported: true}
	other := graph.Node{Kind: graph.KindFunction, Name: "Helper", QName: "other::Helper", File: "other/x.go", StartLine: 3, Language: "go", Exported: true}
	route := graph.Node{Kind: graph.KindFunction, Name: "Handle", QName: "demo::Handle", File: "demo/handle.go", StartLine: 5, Language: "go"}
	extCaller := graph.Node{Kind: graph.KindFunction, Name: "BuiltinUser", QName: "demo::BuiltinUser", File: "demo/builtin.go", StartLine: 1, Language: "go"}

	uTarget, err := g.AddNode(target)
	if err != nil {
		return nil, err
	}
	target.UID = uTarget
	uOther, err := g.AddNode(other)
	if err != nil {
		return nil, err
	}
	other.UID = uOther
	uRoute, err := g.AddNode(route)
	if err != nil {
		return nil, err
	}
	route.UID = uRoute
	uExt, err := g.AddNode(extCaller)
	if err != nil {
		return nil, err
	}
	extCaller.UID = uExt

	addSite := func(cs graph.CallSite) error { return g.AddCallSite(cs) }

	// 1-3. Three exact-QName unresolved sites (distinct files/lines).
	for i := 0; i < 3; i++ {
		if err := addSite(graph.CallSite{
			Caller: uRoute, File: fmt.Sprintf("demo/call_%d.go", i), Line: uint32(10 + i*4), Column: 4,
			CalleeExpr: "Helper", LookupKey: target.QName,
			Status: graph.CallStatusUnresolved, Tier: graph.TierUnresolved, Reason: "exact qname",
		}); err != nil {
			return nil, err
		}
	}
	// 4. Ambiguous site whose resolver candidate list includes the target.
	if err := addSite(graph.CallSite{
		Caller: uRoute, File: "demo/ambiguous.go", Line: 30, Column: 4,
		CalleeExpr: "Helper", LookupKey: "demo::Helper",
		Candidates: []graph.UID{uTarget, uOther},
		Status:     graph.CallStatusAmbiguous, Tier: graph.TierTypeNarrowed, Reason: "multiple candidates",
	}); err != nil {
		return nil, err
	}
	// 5. Dynamic receiver with an unknown qualifier: still plausible.
	if err := addSite(graph.CallSite{
		Caller: uRoute, File: "demo/dynamic.go", Line: 41, Column: 8,
		CalleeExpr: "dyn.Helper", LookupKey: "dyn::Helper",
		Status: graph.CallStatusUnresolved, Tier: graph.TierUnresolved, Reason: "dynamic receiver type unknown",
	}); err != nil {
		return nil, err
	}
	// 6-7. External/builtin calls sharing the leaf name: must be excluded.
	if err := addSite(graph.CallSite{
		Caller: uExt, File: "demo/builtin.go", Line: 10, Column: 4,
		CalleeExpr: "Helper", LookupKey: "builtins::Helper",
		Status: graph.CallStatusExternal, Tier: graph.TierUnresolved, Reason: "external builtin",
	}); err != nil {
		return nil, err
	}
	if err := addSite(graph.CallSite{
		Caller: uExt, File: "demo/builtin.go", Line: 12, Column: 4,
		CalleeExpr: "fmt.Helper", LookupKey: "fmt::Helper",
		Status: graph.CallStatusExternal, Tier: graph.TierUnresolved, Reason: "third-party package",
	}); err != nil {
		return nil, err
	}
	// 8. Different leaf name: excluded.
	if err := addSite(graph.CallSite{
		Caller: uRoute, File: "demo/other_name.go", Line: 5, Column: 4,
		CalleeExpr: "Unrelated", LookupKey: "demo::Unrelated",
		Status: graph.CallStatusUnresolved, Tier: graph.TierUnresolved,
	}); err != nil {
		return nil, err
	}
	// 9. Same leaf but explicit qualified identity resolves to the OTHER node:
	// must be excluded for demo::Helper.
	if err := addSite(graph.CallSite{
		Caller: uRoute, File: "demo/wrong_qual.go", Line: 9, Column: 4,
		CalleeExpr: "other.Helper", LookupKey: "other::Helper",
		Status: graph.CallStatusUnresolved, Tier: graph.TierUnresolved, Reason: "qualifier points elsewhere",
	}); err != nil {
		return nil, err
	}

	if err := g.VerifyIndexConsistency(); err != nil {
		return nil, fmt.Errorf("precision fixture consistency: %w", err)
	}
	return &PrecisionFixture{Graph: g, Target: target, Expected: 5, ExpectedSamples: 5}, nil
}

// BudgetFixture is a graph with one target and 120 direct callers split into
// 60 low-confidence (TierTypeNarrowed) and 60 high-confidence (certain tiers),
// inserted in interleaved order so query sorting (not insertion order) drives
// retention. It has no unresolved sites so budget math isolates item trimming.
type BudgetFixture struct {
	Graph     *graph.Graph
	Target    graph.Node
	TargetUID graph.UID
	Total     int
	HighConf  int
	LowConf   int
}

// BuildBudgetFixture constructs the mixed-confidence large result set.
func BuildBudgetFixture() (*BudgetFixture, error) {
	g := graph.NewWithCapacity(121, 120)
	target := graph.Node{Kind: graph.KindFunction, Name: "Process", QName: "svc::Process", File: "svc/process.go", StartLine: 1, Language: "go"}
	uTarget, err := g.AddNode(target)
	if err != nil {
		return nil, err
	}
	target.UID = uTarget

	highTiers := []graph.ResolutionTier{
		graph.TierSelf, graph.TierLocal, graph.TierQualifiedImport,
		graph.TierReceiverType, graph.TierModuleUnique, graph.TierSamePackage,
	}
	const n = 120
	for i := 0; i < n; i++ {
		// Interleave high/low by index parity regardless of insertion order.
		low := i%2 == 0
		caller := graph.Node{
			Kind:  graph.KindFunction,
			Name:  fmt.Sprintf("Caller_%03d", i),
			QName: fmt.Sprintf("svc::callers::Caller_%03d", i),
			// Many callers share a small number of files (realistic layout),
			// keeping the impact AffectedFiles auxiliary section bounded.
			File:      fmt.Sprintf("svc/callers/group_%02d.go", i%6),
			StartLine: 1 + uint32(i),
			Language:  "go",
		}
		uCaller, err := g.AddNode(caller)
		if err != nil {
			return nil, err
		}
		var tier graph.ResolutionTier
		var kind graph.EdgeKind
		if low {
			tier = graph.TierTypeNarrowed
			kind = graph.EdgeLikelyCalls
		} else {
			tier = highTiers[i%len(highTiers)]
			kind = graph.EdgeCalls
		}
		e := graph.Edge{
			Source: uCaller, Target: uTarget, Kind: kind, Tier: tier,
			Label: tier.String(),
			Sites: []graph.CallSiteRef{{Line: uint32(10 + i), Column: 4, Tier: tier}},
		}
		if err := g.AddEdge(e); err != nil {
			return nil, err
		}
	}
	if err := g.VerifyIndexConsistency(); err != nil {
		return nil, fmt.Errorf("budget fixture consistency: %w", err)
	}
	return &BudgetFixture{Graph: g, Target: target, TargetUID: uTarget, Total: n, HighConf: n / 2, LowConf: n / 2}, nil
}
