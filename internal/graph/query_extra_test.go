package graph

import "testing"

func TestFindDeadCodeAndGetDependencies(t *testing.T) {
	g := New()

	fA := Node{Kind: KindFile, Name: "a.go", File: "pkg/a.go", StartLine: 1}
	fB := Node{Kind: KindFile, Name: "b.go", File: "pkg/b.go", StartLine: 1}
	fMain := Node{Kind: KindFile, Name: "main.go", File: "cmd/main.go", StartLine: 1}
	extFmt := Node{Kind: KindExternal, Name: "fmt", QName: "ext::fmt"}

	fnMain := Node{Kind: KindFunction, Name: "main", QName: "cmd::main", File: "cmd/main.go", StartLine: 5, EndLine: 10}
	fnLive := Node{Kind: KindFunction, Name: "liveHelper", QName: "pkg::liveHelper", File: "pkg/a.go", StartLine: 5, EndLine: 12}
	fnDead := Node{Kind: KindFunction, Name: "unusedHelper", QName: "pkg::unusedHelper", File: "pkg/a.go", StartLine: 15, EndLine: 20}
	fnDeadExp := Node{Kind: KindFunction, Name: "UnusedPublic", QName: "pkg::UnusedPublic", File: "pkg/a.go", StartLine: 22, EndLine: 26, Exported: true}
	fnTest := Node{Kind: KindFunction, Name: "TestSomething", QName: "pkg::TestSomething", File: "pkg/a.go", StartLine: 30, EndLine: 35}

	ifaceNode := Node{Kind: KindInterface, Name: "Runner", QName: "pkg::Runner", File: "pkg/b.go", StartLine: 3, EndLine: 6, Exported: true}
	ifaceMethod := Node{Kind: KindFunction, Name: "Run", QName: "pkg::Runner::Run", Receiver: "Runner", File: "pkg/b.go", StartLine: 4, EndLine: 5, Exported: true}
	implStruct := Node{Kind: KindStruct, Name: "jobImpl", QName: "pkg::jobImpl", File: "pkg/b.go", StartLine: 8, EndLine: 12}
	implMethod := Node{Kind: KindFunction, Name: "Run", QName: "pkg::jobImpl::Run", Receiver: "jobImpl", File: "pkg/b.go", StartLine: 10, EndLine: 12}

	for _, n := range []Node{fA, fB, fMain, extFmt, fnMain, fnLive, fnDead, fnDeadExp, fnTest, ifaceNode, ifaceMethod, implStruct, implMethod} {
		if _, err := g.AddNode(n); err != nil {
			t.Fatalf("AddNode(%s) failed: %v", n.Name, err)
		}
	}

	uFA := ComputeNodeUID(fA)
	uFB := ComputeNodeUID(fB)
	uFMain := ComputeNodeUID(fMain)
	uExt := ComputeNodeUID(extFmt)
	uMain := ComputeNodeUID(fnMain)
	uLive := ComputeNodeUID(fnLive)
	uIface := ComputeNodeUID(ifaceNode)
	uIfaceMeth := ComputeNodeUID(ifaceMethod)
	uImpl := ComputeNodeUID(implStruct)
	uImplMeth := ComputeNodeUID(implMethod)

	for _, e := range []Edge{
		{Source: uFMain, Target: uFA, Kind: EdgeImports, Tier: TierStructural, Label: "pkg"},
		{Source: uFA, Target: uFB, Kind: EdgeImports, Tier: TierStructural, Label: "pkg/b"},
		{Source: uFB, Target: uFA, Kind: EdgeImports, Tier: TierStructural, Label: "pkg/a"},
		{Source: uFA, Target: uExt, Kind: EdgeImports, Tier: TierStructural, Label: "fmt"},
		{Source: uMain, Target: uLive, Kind: EdgeCalls, Tier: TierQualifiedImport, Sites: []CallSiteRef{{Line: 7}}},
		{Source: uIface, Target: uIfaceMeth, Kind: EdgeContains, Tier: TierStructural},
		{Source: uImpl, Target: uImplMeth, Kind: EdgeContains, Tier: TierStructural},
		{Source: uImpl, Target: uIface, Kind: EdgeImplements, Tier: TierStructural},
	} {
		if err := g.AddEdge(e); err != nil {
			t.Fatalf("AddEdge failed: %v", err)
		}
	}

	// FindDeadCode (exclude exported + entrypoints) should report only unusedHelper.
	dc := g.FindDeadCode(DeadCodeQuery{})
	if dc.Total != 1 || len(dc.Nodes) != 1 || dc.Nodes[0].Name != "unusedHelper" {
		t.Fatalf("expected only unusedHelper, got %+v", dc)
	}

	// IncludeExported should also catch UnusedPublic (and jobImpl only if unused; jobImpl::Run implements Runner::Run).
	dcExp := g.FindDeadCode(DeadCodeQuery{IncludeExported: true})
	foundExp := false
	for _, n := range dcExp.Nodes {
		if n.Name == "UnusedPublic" {
			foundExp = true
		}
		if n.Name == "Run" && n.Receiver == "jobImpl" {
			t.Fatalf("interface implementation method jobImpl::Run should not be flagged dead")
		}
	}
	if !foundExp {
		t.Fatalf("expected UnusedPublic when IncludeExported=true, got %+v", dcExp.Nodes)
	}

	// GetDependencies for pkg/a.go with cycle detection + external filtering
	deps := g.GetDependencies(DependenciesQuery{
		Target:          "pkg/a.go",
		Direction:       "both",
		IncludeExternal: false,
		DetectCycles:    true,
	})
	if len(deps.Imports) != 1 || deps.Imports[0].TargetFile != "pkg/b.go" {
		t.Fatalf("unexpected internal imports for pkg/a.go: %+v", deps.Imports)
	}
	if len(deps.Importers) != 2 {
		t.Fatalf("expected 2 importers for pkg/a.go (cmd/main.go, pkg/b.go), got %+v", deps.Importers)
	}
	if len(deps.Cycles) != 1 || len(deps.Cycles[0].Files) != 3 {
		t.Fatalf("expected 1 cycle [pkg/a.go pkg/b.go pkg/a.go], got %+v", deps.Cycles)
	}
}
