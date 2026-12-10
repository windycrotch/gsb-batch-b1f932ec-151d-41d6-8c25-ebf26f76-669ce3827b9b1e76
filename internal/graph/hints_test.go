package graph

import (
	"testing"
)

func TestUnresolvedHintsForTargetMatching(t *testing.T) {
	g := New()

	target := Node{Kind: KindFunction, Name: "Helper", QName: "demo::Helper", File: "demo/core.go", StartLine: 10}
	uTarget, err := g.AddNode(target)
	if err != nil {
		t.Fatalf("add target: %v", err)
	}
	target.UID = uTarget

	other := Node{Kind: KindFunction, Name: "Helper", QName: "other::Helper", File: "other/x.go", StartLine: 3}
	uOther, err := g.AddNode(other)
	if err != nil {
		t.Fatalf("add other: %v", err)
	}
	other.UID = uOther

	caller := Node{Kind: KindFunction, Name: "Caller", QName: "demo::Caller", File: "demo/caller.go", StartLine: 1}
	uCaller, err := g.AddNode(caller)
	if err != nil {
		t.Fatalf("add caller: %v", err)
	}

	mustAdd := func(cs CallSite) {
		t.Helper()
		if err := g.AddCallSite(cs); err != nil {
			t.Fatalf("AddCallSite(%+v): %v", cs, err)
		}
	}
	base := func(file string, line uint32, expr, key string, status CallStatus) CallSite {
		return CallSite{
			Caller: uCaller, File: file, Line: line, Column: 4,
			CalleeExpr: expr, LookupKey: key, Status: status, Tier: TierUnresolved,
		}
	}

	// Three true exact-QName sites + one candidate-bearing ambiguous + one
	// unknown-qualifier dynamic site => 5 hints (sample cap is also 5).
	mustAdd(base("demo/a.go", 10, "Helper", "demo::Helper", CallStatusUnresolved))
	mustAdd(base("demo/b.go", 11, "Helper", "demo::Helper", CallStatusUnresolved))
	mustAdd(base("demo/c.go", 12, "Helper", "demo::Helper", CallStatusUnresolved))
	amb := base("demo/amb.go", 20, "Helper", "demo::Helper", CallStatusAmbiguous)
	amb.Candidates = []UID{uTarget, uOther}
	amb.Tier = TierTypeNarrowed
	mustAdd(amb)
	mustAdd(base("demo/dyn.go", 30, "dyn.Helper", "dyn::Helper", CallStatusUnresolved))

	// Exclusions.
	mustAdd(base("demo/ext1.go", 1, "Helper", "builtins::Helper", CallStatusExternal))
	mustAdd(base("demo/ext2.go", 2, "fmt.Helper", "fmt::Helper", CallStatusExternal))
	mustAdd(base("demo/name.go", 3, "Other", "demo::Other", CallStatusUnresolved))
	wrongQual := base("demo/wrong.go", 4, "other.Helper", "other::Helper", CallStatusUnresolved)
	mustAdd(wrongQual)

	set := g.UnresolvedHintsFor(target, MaxUnresolvedHintSamples)
	if set.Count != 5 {
		t.Fatalf("hint count=%d want 5; byStatus=%v", set.Count, set.ByStatus)
	}
	if len(set.Samples) != 5 {
		t.Fatalf("samples=%d want 5", len(set.Samples))
	}

	// The wrong-qualifier decoy must be rejected via graph-aware identity.
	if g.CallSiteMayTarget(wrongQual, target) {
		t.Fatal("wrong-qualifier site resolving to other::Helper must not target demo::Helper")
	}
	// The ambiguous candidate site must match via candidate UID even if the
	// name logic were changed.
	if !g.CallSiteMayTarget(amb, target) {
		t.Fatal("ambiguous site listing target UID must match")
	}
	// External sites never match regardless of leaf name.
	ext := base("demo/ext1.go", 1, "Helper", "builtins::Helper", CallStatusExternal)
	if g.CallSiteMayTarget(ext, target) {
		t.Fatal("external builtin site must be excluded")
	}

	// Deterministic canonical ordering: sortCallSites orders by file path
	// first; "demo/a.go" sorts before "demo/amb.go" because '.' < 'm'.
	if got := set.Samples[0].File; got != "demo/a.go" {
		t.Fatalf("first sample file=%q want demo/a.go (canonical sort)", got)
	}
	if set.Samples[0].Line != 10 {
		t.Fatalf("first sample line=%d want 10", set.Samples[0].Line)
	}

	// A second call returns the identical set (determinism/concurrency basis).
	set2 := g.UnresolvedHintsFor(target, MaxUnresolvedHintSamples)
	if set2.Count != set.Count || len(set2.Samples) != len(set.Samples) {
		t.Fatalf("non-deterministic hint set: %+v vs %+v", set2, set)
	}
	for i := range set.Samples {
		if set2.Samples[i] != set.Samples[i] {
			t.Fatalf("sample %d differs across calls: %+v vs %+v", i, set2.Samples[i], set.Samples[i])
		}
	}

	// Querying the OTHER same-named symbol counts the wrong-qual site (its
	// qualified identity resolves to other::Helper), the ambiguous site
	// (candidate list includes other), and the unknown-qualifier dynamic site
	// (plausible for any same-leaf symbol); the demo-qualified sites are
	// rejected because their qualified identity resolves to the demo target.
	setOther := g.UnresolvedHintsFor(other, MaxUnresolvedHintSamples)
	if setOther.Count != 3 {
		t.Fatalf("other target hint count=%d want 3 (wrong-qual + ambiguous candidate + dynamic)", setOther.Count)
	}
}

func TestLastIdentifierSegment(t *testing.T) {
	cases := map[string]string{
		"Helper":              "Helper",
		"demo::Helper":        "Helper",
		"api.handler::helper": "helper",
		"dyn.Helper":          "Helper",
		"fmt.Sprintf":         "Sprintf",
		"obj.Method[T]":       "Method",
		"print()":             "print",
	}
	for in, want := range cases {
		if got := lastIdentifierSegment(in); got != want {
			t.Errorf("lastIdentifierSegment(%q)=%q want %q", in, got, want)
		}
	}
}
