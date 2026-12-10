package graph

import (
	"slices"
	"strings"
)

// MaxUnresolvedHintSamples is the canonical number of unresolved call-site
// samples embedded in every query response. The total match count is always
// reported separately so the sample cap never hides the real fan-out.
const MaxUnresolvedHintSamples = 5

// HintSample is one deterministic unresolved/ambiguous call site that may
// denote the queried target symbol. It is the graph-layer canonical form shared
// by get_callers, get_impact, and find_references.
type HintSample struct {
	File       string         `json:"file"`
	Line       uint32         `json:"line"`
	Column     uint16         `json:"column,omitempty"`
	CalleeExpr string         `json:"callee_expr"`
	LookupKey  string         `json:"lookup_key,omitempty"`
	Status     CallStatus     `json:"status"`
	Tier       ResolutionTier `json:"tier"`
	Reason     string         `json:"reason,omitempty"`
}

// UnresolvedHintSet is the single canonical hint answer for a target symbol.
// All MCP query entries must derive their unresolved_hints payload from one
// of these so counts and sample sets cannot diverge.
type UnresolvedHintSet struct {
	// Count is the total number of active, non-external call sites that may
	// point at the target (not merely the number of returned samples).
	Count int `json:"count"`
	// Samples are the first MaxUnresolvedHintSamples matches in canonical
	// source order (file, line, column, lookup key, caller UID).
	Samples []HintSample `json:"samples,omitempty"`
	// ByStatus breaks Count down by CallStatus for diagnostics.
	ByStatus map[CallStatus]int `json:"-"`
}

// UnresolvedHintsFor returns the canonical hint set for target. It must be
// called while holding g.mu for reading (e.g. inside Graph.View / ReadView).
// maxSamples <= 0 defaults to MaxUnresolvedHintSamples.
func (g *Graph) UnresolvedHintsFor(target Node, maxSamples int) UnresolvedHintSet {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.unresolvedHintsForLocked(target, maxSamples)
}

// UnresolvedHintsFor is the ReadView mirror; the caller already holds the
// graph read lock via Graph.View.
func (v *ReadView) UnresolvedHintsFor(target Node, maxSamples int) UnresolvedHintSet {
	return v.g.unresolvedHintsForLocked(target, maxSamples)
}

func (g *Graph) unresolvedHintsForLocked(target Node, maxSamples int) UnresolvedHintSet {
	if maxSamples <= 0 {
		maxSamples = MaxUnresolvedHintSamples
	}
	set := UnresolvedHintSet{ByStatus: make(map[CallStatus]int)}
	if !g.init || target.UID.IsZero() || target.Name == "" || len(g.callSites) == 0 {
		return set
	}

	// GetCallSitesLocked returns a sorted clone of every active site, giving
	// all three query entries the identical deterministic sample ordering.
	sites := g.getCallSitesLocked()
	for _, cs := range sites {
		if !g.callSiteMayTargetLocked(cs, target) {
			continue
		}
		set.Count++
		set.ByStatus[cs.Status]++
		if len(set.Samples) < maxSamples {
			set.Samples = append(set.Samples, HintSample{
				File:       cs.File,
				Line:       cs.Line,
				Column:     cs.Column,
				CalleeExpr: cs.CalleeExpr,
				LookupKey:  cs.LookupKey,
				Status:     cs.Status,
				Tier:       cs.Tier,
				Reason:     cs.Reason,
			})
		}
	}
	return set
}

// CallSiteMayTarget reports whether cs is a plausible unresolved hint for
// target. It takes the graph read lock and is intended for tests/tooling;
// query paths use the locked variant inside ReadView.
func (g *Graph) CallSiteMayTarget(cs CallSite, target Node) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.callSiteMayTargetLocked(cs, target)
}

// callSiteMayTargetLocked implements the single matching predicate used by
// every query entry. A site counts only when it could genuinely denote target:
//   - external/builtin/third-party classified sites are never hints;
//   - ambiguous sites whose resolver candidate list contains target are exact;
//   - lexical matches require the callee leaf name to equal target.Name;
//   - a site carrying a fully-qualified identity that resolves to a DIFFERENT
//     known symbol is rejected (same leaf name, different qualified target).
//
// Bare calls and calls through unknown/dynamic receivers remain plausible
// (they are precisely the unresolved sites the hint exists to surface).
func (g *Graph) callSiteMayTargetLocked(cs CallSite, target Node) bool {
	if cs.Caller.IsZero() || target.UID.IsZero() || target.Name == "" {
		return false
	}
	if cs.Status == CallStatusExternal {
		return false
	}
	if slices.Contains(cs.Candidates, target.UID) {
		return true
	}
	if !calleeLeafNameMatches(cs, target.Name) {
		return false
	}
	if g.qualifiedSiteDeniesTargetLocked(cs, target) {
		return false
	}
	return true
}

// calleeLeafNameMatches checks the final identifier segment of the lookup key
// and raw callee expression against the target short name.
func calleeLeafNameMatches(cs CallSite, targetName string) bool {
	if targetName == "" {
		return false
	}
	if cs.CalleeExpr == targetName {
		return true
	}
	if leaf := lastIdentifierSegment(cs.LookupKey); leaf == targetName {
		return true
	}
	if leaf := lastIdentifierSegment(cs.CalleeExpr); leaf == targetName {
		return true
	}
	return false
}

// lastIdentifierSegment returns the final '::' or '.' separated identifier
// segment of a qualified expression, trimming any trailing call punctuation.
func lastIdentifierSegment(expr string) string {
	s := strings.TrimSpace(expr)
	if s == "" {
		return ""
	}
	// Strip common call/operator suffixes that may survive in raw expressions.
	s = strings.TrimRight(s, "()[]{} \t")
	if idx := strings.LastIndex(s, "::"); idx >= 0 {
		s = s[idx+2:]
	} else if idx := strings.LastIndexByte(s, '.'); idx >= 0 {
		s = s[idx+1:]
	}
	// Generic/type-argument remnants such as "Foo[T]" are not a leaf identifier.
	if idx := strings.IndexAny(s, "<([ "); idx >= 0 {
		s = s[:idx]
	}
	return strings.TrimSpace(s)
}

// qualifiedSiteDeniesTargetLocked reports whether the site's explicit
// qualified identity resolves to one or more known graph nodes none of which is
// target. Unknown qualifiers (dynamic receivers, unindexed modules) do not
// deny the match because resolution failed in the first place.
func (g *Graph) qualifiedSiteDeniesTargetLocked(cs CallSite, target Node) bool {
	probes := qualifiedProbeKeys(cs)
	for _, key := range probes {
		list, ok := g.byQName[key]
		if !ok || list.len() == 0 {
			continue
		}
		ids := list.appendTo(nil)
		denies := true
		for _, id := range ids {
			if int(id) >= len(g.nodes) {
				continue
			}
			if g.nodes[id].UID == target.UID {
				denies = false
				break
			}
		}
		if denies {
			return true
		}
	}
	return false
}

// qualifiedProbeKeys returns canonical QName-style keys worth probing in
// g.byQName from the site's lookup key and raw callee expression. Each probe
// has at least two identifier segments (a bare name carries no qualifier).
func qualifiedProbeKeys(cs CallSite) []string {
	var probes []string
	add := func(key string) {
		key = strings.TrimSpace(key)
		if key == "" {
			return
		}
		if !strings.ContainsAny(key, ".:") {
			return
		}
		for _, existing := range probes {
			if existing == key {
				return
			}
		}
		probes = append(probes, key)
	}

	// The resolver-built lookup key already uses the canonical "::" shape
	// (qualifier may itself contain '.' for dotted module names).
	if strings.Contains(cs.LookupKey, "::") {
		add(cs.LookupKey)
	} else if strings.Contains(cs.LookupKey, ".") {
		add(strings.ReplaceAll(cs.LookupKey, ".", "::"))
	}

	// Raw callee expressions use '.' separators (and occasionally '::').
	if strings.Contains(cs.CalleeExpr, "::") {
		add(cs.CalleeExpr)
	} else if strings.Contains(cs.CalleeExpr, ".") {
		add(strings.ReplaceAll(cs.CalleeExpr, ".", "::"))
	}
	return probes
}
