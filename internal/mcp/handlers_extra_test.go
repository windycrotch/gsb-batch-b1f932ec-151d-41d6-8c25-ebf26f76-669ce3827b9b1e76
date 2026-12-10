package mcp_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/roshankumar0036singh/gographctx/internal/graph"
	"github.com/roshankumar0036singh/gographctx/internal/mcp"
)

func TestNewMCPToolsDeadCodeDepsAndSymbolSource(t *testing.T) {
	repoDir := t.TempDir()
	srcPath := filepath.Join(repoDir, "pkg", "core.go")
	if err := os.MkdirAll(filepath.Dir(srcPath), 0o755); err != nil {
		t.Fatalf("MkdirAll failed: %v", err)
	}
	fileContent := strings.Join([]string{
		"package pkg",
		"",
		"import \"fmt\"",
		"",
		"// Save persists an item.",
		"func Save(id string) {",
		"\tfmt.Println(id)",
		"}",
		"",
		"func deadHelper() {}",
		"",
	}, "\n")
	if err := os.WriteFile(srcPath, []byte(fileContent), 0o600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	g := graph.New()
	fCore := graph.Node{Kind: graph.KindFile, Name: "core.go", File: "pkg/core.go", StartLine: 1}
	fCaller := graph.Node{Kind: graph.KindFile, Name: "caller.go", File: "pkg/caller.go", StartLine: 1}
	fnSave := graph.Node{Kind: graph.KindFunction, Name: "Save", QName: "pkg::Save", File: "pkg/core.go", StartLine: 6, EndLine: 8, Exported: true}
	fnDead := graph.Node{Kind: graph.KindFunction, Name: "deadHelper", QName: "pkg::deadHelper", File: "pkg/core.go", StartLine: 10, EndLine: 10}
	for _, n := range []graph.Node{fCore, fCaller, fnSave, fnDead} {
		if _, err := g.AddNode(n); err != nil {
			t.Fatalf("AddNode failed: %v", err)
		}
	}
	_ = g.AddEdge(graph.Edge{
		Source: graph.ComputeNodeUID(fCaller),
		Target: graph.ComputeNodeUID(fCore),
		Kind:   graph.EdgeImports,
		Tier:   graph.TierStructural,
		Label:  "pkg/core",
	})

	h := mcp.NewHandler(g, mcp.FormatterConfig{
		RepoRoot:       repoDir,
		RepoName:       "sample",
		FixedTimestamp: "2026-12-06T00:00:00Z",
	})

	callTool := func(name, rawArgs string) mcp.FormattedResponse {
		t.Helper()
		b, err := h.HandleCall(context.Background(), name, json.RawMessage(rawArgs))
		if err != nil {
			t.Fatalf("%s failed: %v", name, err)
		}
		var out mcp.FormattedResponse
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatalf("Unmarshal(%s) failed: %v", name, err)
		}
		return out
	}

	// 1. find_dead_code
	dc := callTool("find_dead_code", `{}`)
	if dc.Returned != 1 || !strings.Contains(dc.Summary, "1") {
		t.Fatalf("find_dead_code unexpected: %+v", dc)
	}

	// 2. get_dependencies
	deps := callTool("get_dependencies", `{"target":"pkg/core.go","direction":"importers"}`)
	if deps.Returned != 1 {
		t.Fatalf("get_dependencies unexpected: %+v", deps)
	}

	// 3. get_symbol_source with context_lines=1
	srcResp := callTool("get_symbol_source", `{"symbol":"pkg::Save","context_lines":1}`)
	if srcResp.Returned != 5 { // lines 5..9 inclusive
		t.Fatalf("get_symbol_source expected 5 lines with context_lines=1, got %+v", srcResp)
	}
	dataMap, _ := srcResp.Data.(map[string]any)
	srcText, _ := dataMap["source"].(string)
	if !strings.Contains(srcText, "func Save(id string)") || !strings.Contains(srcText, "// Save persists an item.") {
		t.Fatalf("unexpected source slice: %q", srcText)
	}
}
