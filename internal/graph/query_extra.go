package graph

import (
	"cmp"
	"slices"
	"strings"
)

// DeadCodeQuery configures unused-symbol discovery over the graph.
type DeadCodeQuery struct {
	FilePattern        string
	Kinds              []NodeKind
	IncludeExported    bool
	IncludeEntrypoints bool
	IncludeLikely      bool
	Limit              int
}

// DeadCodeResult contains detected potentially unused symbols and truncation counts.
type DeadCodeResult struct {
	Nodes     []Node `json:"nodes"`
	Total     int    `json:"total"`
	Returned  int    `json:"returned"`
	Truncated bool   `json:"truncated"`
}

// FindDeadCode returns symbols with zero incoming usage edges.
func (g *Graph) FindDeadCode(q DeadCodeQuery) DeadCodeResult {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.findDeadCodeLocked(q)
}

// FindDeadCode returns symbols with zero incoming usage edges.
func (v *ReadView) FindDeadCode(q DeadCodeQuery) DeadCodeResult {
	return v.g.findDeadCodeLocked(q)
}

func (g *Graph) findDeadCodeLocked(q DeadCodeQuery) DeadCodeResult {
	if !g.init || g.nodeCount == 0 {
		return DeadCodeResult{}
	}

	var kindMask [numNodeKinds]bool
	if len(q.Kinds) == 0 {
		for _, k := range []NodeKind{KindFunction, KindClass, KindStruct, KindInterface, KindEnum, KindTypeAlias, KindVariable} {
			kindMask[k] = true
		}
	} else {
		for _, k := range q.Kinds {
			if k.IsValid() {
				kindMask[k] = true
			}
		}
	}

	var candidates []uint32
	for i := range g.nodes {
		id := uint32(i)
		n := &g.nodes[id]
		if !n.Kind.IsValid() || !kindMask[n.Kind] {
			continue
		}
		if !q.IncludeExported && n.Exported {
			continue
		}
		if q.FilePattern != "" && !matchPattern(q.FilePattern, n.File, false) {
			continue
		}
		if !q.IncludeEntrypoints && isEntrypointOrTestSymbol(n) {
			continue
		}
		if g.isSymbolUsedLocked(id, q.IncludeLikely, make(map[uint32]struct{})) {
			continue
		}
		candidates = append(candidates, id)
	}

	slices.SortFunc(candidates, func(a, b uint32) int {
		return compareNodesByLocation(g.nodes[a], g.nodes[b])
	})

	total := len(candidates)
	limit := q.Limit
	if limit <= 0 || limit > total {
		limit = total
	}

	nodes := make([]Node, 0, limit)
	for i := 0; i < limit; i++ {
		nodes = append(nodes, g.nodes[candidates[i]].Clone())
	}

	return DeadCodeResult{
		Nodes:     nodes,
		Total:     total,
		Returned:  len(nodes),
		Truncated: limit < total,
	}
}

func (g *Graph) isSymbolUsedLocked(id uint32, includeLikely bool, visited map[uint32]struct{}) bool {
	if _, seen := visited[id]; seen {
		return false
	}
	visited[id] = struct{}{}

	for _, eid := range g.incoming[id] {
		e := &g.edges[eid]
		if !e.alive() {
			continue
		}
		switch e.kind {
		case EdgeCalls, EdgeReferences, EdgeInherits, EdgeImplements:
			return true
		case EdgeLikelyCalls:
			if includeLikely {
				return true
			}
		}
	}

	n := &g.nodes[id]
	// If a type has live methods or fields (incoming usage on any contained member),
	// keep the enclosing type alive as well.
	if n.Kind == KindClass || n.Kind == KindStruct || n.Kind == KindInterface || n.Kind == KindEnum {
		for _, eid := range g.outgoing[id] {
			e := &g.edges[eid]
			if !e.alive() || e.kind != EdgeContains {
				continue
			}
			if g.isSymbolUsedLocked(e.target, includeLikely, visited) {
				return true
			}
		}
	}

	// If a method belongs to an interface or its owner inherits/implements an ancestor type
	// (polymorphic / interface implementation), treat it as potentially live via dispatch.
	if n.Kind == KindFunction && n.Receiver != "" {
		if ownerID, ok := g.findMethodOwnerLocked(id, *n); ok {
			owner := &g.nodes[ownerID]
			if owner.Kind == KindInterface {
				return true
			}
			for _, eid := range g.outgoing[ownerID] {
				e := &g.edges[eid]
				if e.alive() && (e.kind == EdgeInherits || e.kind == EdgeImplements) {
					if g.hasMethodNamedLocked(e.target, n.Name) {
						return true
					}
				}
			}
		}
	}

	return false
}

func isEntrypointOrTestSymbol(n *Node) bool {
	switch n.Name {
	case "main", "init", "__init__", "__main__", "<module>", "default":
		return true
	}
	if len(n.Decorators) > 0 {
		return true
	}
	if strings.HasPrefix(n.Name, "Test") || strings.HasPrefix(n.Name, "Benchmark") ||
		strings.HasPrefix(n.Name, "Example") || strings.HasPrefix(n.Name, "Fuzz") ||
		strings.HasPrefix(n.Name, "test_") {
		return true
	}
	lowerFile := strings.ToLower(n.File)
	if strings.HasSuffix(lowerFile, "_test.go") ||
		strings.Contains(lowerFile, "/test/") ||
		strings.Contains(lowerFile, "/tests/") ||
		strings.HasSuffix(lowerFile, ".test.ts") ||
		strings.HasSuffix(lowerFile, ".spec.ts") ||
		strings.HasSuffix(lowerFile, ".test.js") ||
		strings.HasSuffix(lowerFile, ".spec.js") {
		return true
	}
	return false
}

// DependenciesQuery configures file/package import graph inspection and cycle detection.
type DependenciesQuery struct {
	Target          string
	Direction       string // "both", "imports", "importers"
	IncludeExternal bool
	DetectCycles    bool
	Limit           int
}

// DependencyEdge describes one normalized file/module import relationship.
type DependencyEdge struct {
	SourceFile string `json:"source_file"`
	TargetFile string `json:"target_file,omitempty"`
	TargetName string `json:"target_name"`
	Label      string `json:"label,omitempty"`
	IsExternal bool   `json:"is_external"`
	Line       uint32 `json:"line,omitempty"`
}

// ImportCycle represents an elementary directed cycle of internal file imports.
type ImportCycle struct {
	Files []string `json:"files"`
}

// DependenciesResult captures resolved file/package dependencies and optional cycles.
type DependenciesResult struct {
	Target    string           `json:"target"`
	Matched   int              `json:"matched_files"`
	Imports   []DependencyEdge `json:"imports,omitempty"`
	Importers []DependencyEdge `json:"importers,omitempty"`
	Cycles    []ImportCycle    `json:"cycles,omitempty"`
	Total     int              `json:"total"`
	Returned  int              `json:"returned"`
	Truncated bool             `json:"truncated"`
}

// GetDependencies inspects incoming and outgoing IMPORTS edges and optionally detects cycles.
func (g *Graph) GetDependencies(q DependenciesQuery) DependenciesResult {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.getDependenciesLocked(q)
}

// GetDependencies inspects incoming and outgoing IMPORTS edges and optionally detects cycles.
func (v *ReadView) GetDependencies(q DependenciesQuery) DependenciesResult {
	return v.g.getDependenciesLocked(q)
}

func (g *Graph) getDependenciesLocked(q DependenciesQuery) DependenciesResult {
	res := DependenciesResult{
		Target: strings.TrimSpace(q.Target),
	}
	if !g.init || g.nodeCount == 0 {
		return res
	}

	dir := strings.ToLower(strings.TrimSpace(q.Direction))
	if dir == "" {
		dir = "both"
	}

	targetNorm := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(q.Target), "\\", "/"), "./")
	targetNorm = strings.TrimSuffix(targetNorm, "/")
	allFilesMode := targetNorm == "" || targetNorm == "*" || targetNorm == "."

	fileNodes := make(map[uint32]string)
	matchedFiles := make(map[uint32]bool)
	for i := range g.nodes {
		id := uint32(i)
		n := &g.nodes[id]
		if n.Kind != KindFile || n.File == "" {
			continue
		}
		fileNodes[id] = n.File
		if allFilesMode || n.File == targetNorm || strings.HasPrefix(n.File, targetNorm+"/") {
			matchedFiles[id] = true
		}
	}
	res.Matched = len(matchedFiles)

	var importsOut []DependencyEdge
	var importersOut []DependencyEdge

	for fid := range matchedFiles {
		srcFile := fileNodes[fid]
		if dir == "both" || dir == "imports" {
			for _, eid := range g.outgoing[fid] {
				e := &g.edges[eid]
				if !e.alive() || e.kind != EdgeImports {
					continue
				}
				tgt := &g.nodes[e.target]
				isExt := tgt.Kind == KindExternal
				if isExt && !q.IncludeExternal {
					continue
				}
				mat := g.materializeEdgeLocked(eid)
				var line uint32
				if len(mat.Sites) > 0 {
					line = mat.Sites[0].Line
				}
				tgtName := tgt.Name
				if mat.Label != "" {
					tgtName = mat.Label
				}
				importsOut = append(importsOut, DependencyEdge{
					SourceFile: srcFile,
					TargetFile: tgt.File,
					TargetName: tgtName,
					Label:      mat.Label,
					IsExternal: isExt,
					Line:       line,
				})
			}
		}
		if dir == "both" || dir == "importers" {
			for _, eid := range g.incoming[fid] {
				e := &g.edges[eid]
				if !e.alive() || e.kind != EdgeImports {
					continue
				}
				src := &g.nodes[e.source]
				if src.Kind != KindFile && src.File == "" {
					continue
				}
				mat := g.materializeEdgeLocked(eid)
				var line uint32
				if len(mat.Sites) > 0 {
					line = mat.Sites[0].Line
				}
				importersOut = append(importersOut, DependencyEdge{
					SourceFile: src.File,
					TargetFile: srcFile,
					TargetName: srcFile,
					Label:      mat.Label,
					IsExternal: false,
					Line:       line,
				})
			}
		}
	}

	sortDeps := func(list []DependencyEdge) {
		slices.SortFunc(list, func(a, b DependencyEdge) int {
			if c := cmp.Compare(a.SourceFile, b.SourceFile); c != 0 {
				return c
			}
			if c := cmp.Compare(a.TargetFile, b.TargetFile); c != 0 {
				return c
			}
			if c := cmp.Compare(a.TargetName, b.TargetName); c != 0 {
				return c
			}
			return cmp.Compare(a.Line, b.Line)
		})
	}
	sortDeps(importsOut)
	sortDeps(importersOut)

	if q.DetectCycles {
		res.Cycles = g.detectImportCyclesLocked(fileNodes, matchedFiles, allFilesMode, 50)
	}

	total := len(importsOut) + len(importersOut)
	res.Total = total
	limit := q.Limit
	if limit > 0 && total > limit {
		res.Truncated = true
		rem := limit
		if len(importsOut) > rem {
			importsOut = importsOut[:rem]
			importersOut = nil
		} else {
			rem -= len(importsOut)
			if len(importersOut) > rem {
				importersOut = importersOut[:rem]
			}
		}
	}

	res.Imports = importsOut
	res.Importers = importersOut
	res.Returned = len(importsOut) + len(importersOut)
	return res
}

func (g *Graph) detectImportCyclesLocked(fileNodes map[uint32]string, matchedFiles map[uint32]bool, allFilesMode bool, maxCycles int) []ImportCycle {
	// Build internal file -> file adjacency map.
	adj := make(map[string][]string, len(fileNodes))
	var sortedFiles []string
	for fid, fname := range fileNodes {
		sortedFiles = append(sortedFiles, fname)
		var neighbors []string
		seen := make(map[string]struct{})
		for _, eid := range g.outgoing[fid] {
			e := &g.edges[eid]
			if !e.alive() || e.kind != EdgeImports {
				continue
			}
			tgt := &g.nodes[e.target]
			if tgt.Kind == KindExternal || tgt.File == "" || tgt.File == fname {
				continue
			}
			if _, dup := seen[tgt.File]; !dup {
				seen[tgt.File] = struct{}{}
				neighbors = append(neighbors, tgt.File)
			}
		}
		slices.Sort(neighbors)
		adj[fname] = neighbors
	}
	slices.Sort(sortedFiles)

	var cycles []ImportCycle
	seenCycleKey := make(map[string]struct{})

	state := make(map[string]uint8, len(sortedFiles)) // 0=unvisited, 1=visiting, 2=done
	stack := make([]string, 0, 16)

	var dfs func(u string)
	dfs = func(u string) {
		if len(cycles) >= maxCycles {
			return
		}
		state[u] = 1
		stack = append(stack, u)
		for _, v := range adj[u] {
			if len(cycles) >= maxCycles {
				break
			}
			switch state[v] {
			case 0:
				dfs(v)
			case 1:
				idx := slices.Index(stack, v)
				if idx >= 0 {
					cyc := append([]string(nil), stack[idx:]...)
					// Canonicalize rotation so each cycle is reported once.
					minIdx := 0
					for i := 1; i < len(cyc); i++ {
						if cyc[i] < cyc[minIdx] {
							minIdx = i
						}
					}
					rotated := append([]string(nil), cyc[minIdx:]...)
					rotated = append(rotated, cyc[:minIdx]...)
					key := strings.Join(rotated, "->")
					if _, dup := seenCycleKey[key]; !dup {
						if !allFilesMode {
							touchesMatched := false
							for _, f := range rotated {
								if id, ok := g.lookupFileIDLocked(f); ok && matchedFiles[id] {
									touchesMatched = true
									break
								}
							}
							if !touchesMatched {
								continue
							}
						}
						seenCycleKey[key] = struct{}{}
						rotated = append(rotated, rotated[0])
						cycles = append(cycles, ImportCycle{Files: rotated})
					}
				}
			}
		}
		stack = stack[:len(stack)-1]
		state[u] = 2
	}

	for _, f := range sortedFiles {
		if state[f] == 0 {
			dfs(f)
		}
	}
	return cycles
}

func (g *Graph) hasMethodNamedLocked(ownerID uint32, name string) bool {
	for _, eid := range g.outgoing[ownerID] {
		e := &g.edges[eid]
		if !e.alive() || e.kind != EdgeContains {
			continue
		}
		if g.nodes[e.target].Kind == KindFunction && g.nodes[e.target].Name == name {
			return true
		}
	}
	return false
}

func (g *Graph) lookupFileIDLocked(relPath string) (uint32, bool) {
	if list, ok := g.byFile[relPath]; ok {
		for _, id := range list.appendTo(nil) {
			if g.nodes[id].Kind == KindFile {
				return id, true
			}
		}
	}
	return 0, false
}
