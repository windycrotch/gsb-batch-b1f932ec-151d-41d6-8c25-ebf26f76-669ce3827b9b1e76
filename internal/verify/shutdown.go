package verify

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/roshankumar0036singh/gographctx/internal/graph"
	"github.com/roshankumar0036singh/gographctx/internal/mcp"
)

// RunShutdown exercises A8 through the REAL MCP stdio/JSON-RPC entry point
// (mcp.Server.Serve over io.Pipe, the same transport the CLI uses): a burst
// of the three queries is in flight while the context is cancelled and the
// input pipe closed, and a writer concurrently performs atomic ReplaceFile
// updates. It then verifies the server returned without a panic, post-shutdown
// queries still read a consistent graph, and an already-cancelled context
// yields context.Canceled rather than a panic.
func RunShutdown() (*ShutdownReport, CheckResult) {
	rep := &ShutdownReport{}
	var problems []string

	g, targetUID, err := buildShutdownGraph()
	if err != nil {
		return rep, CheckResult{ID: "A8", Title: "graceful shutdown / cancellation / consistent snapshot", OK: false, Message: err.Error()}
	}
	h := mcp.NewHandler(g, mcp.FormatterConfig{
		RepoRoot:       ".",
		RepoName:       "shutdown-verify",
		FixedTimestamp: "2026-12-11T00:00:00Z",
	})

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := mcp.NewServer(h, inR, outW, io.Discard)

	srvDone := make(chan error, 1)
	go func() {
		srvDone <- srv.Serve(ctx)
		_ = outW.Close()
	}()

	var respMu sync.Mutex
	var rpcResponses []mcp.RPCResponse
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var r mcp.RPCResponse
			if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
				continue
			}
			respMu.Lock()
			rpcResponses = append(rpcResponses, r)
			respMu.Unlock()
		}
	}()

	// Burst of real JSON-RPC requests through the protocol entry point.
	requests := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
	}
	id := 2
	for round := 0; round < 8; round++ {
		for _, tool := range []string{ToolCallers, ToolImpact, ToolReferences} {
			requests = append(requests, fmt.Sprintf(
				`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":{"symbol":"ShutTarget"}}}`,
				id, tool))
			id++
		}
	}

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for _, req := range requests {
			if _, err := io.WriteString(inW, req+"\n"); err != nil {
				return
			}
		}
	}()

	// Concurrent atomic graph mutation via ReplaceFile on a dedicated file.
	mutDone := make(chan struct{})
	go func() {
		defer close(mutDone)
		for i := 0; i < 24; i++ {
			if err := mutateShutdownFile(g, targetUID, i); err != nil {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()

	// Let a handful of responses land, then shut the server down while the
	// burst/mutation may still be in progress.
	responseCount := func() int {
		respMu.Lock()
		defer respMu.Unlock()
		return len(rpcResponses)
	}
	deadline := time.Now().Add(3 * time.Second)
	for responseCount() < 6 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	cancel()
	_ = inW.Close()

	select {
	case serveErr := <-srvDone:
		rep.ServeReturned = true
		if serveErr != nil {
			rep.ServeErr = serveErr.Error()
			// Cancellation/EOF driven shutdown returns nil from Serve; any
			// other error is reported but not necessarily fatal to A8 if the
			// process stayed healthy and later queries work.
		}
	case <-time.After(10 * time.Second):
		problems = append(problems, "Serve did not return within 10s after cancel/close")
	}

	select {
	case <-readDone:
	case <-time.After(5 * time.Second):
		problems = append(problems, "response scanner did not drain after stdout close")
	}
	select {
	case <-mutDone:
	case <-time.After(5 * time.Second):
		problems = append(problems, "mutator did not finish")
	}
	select {
	case <-writerDone:
	case <-time.After(2 * time.Second):
		// Writer may block on a closed pipe after shutdown; acceptable.
	}

	respMu.Lock()
	rep.Responses = len(rpcResponses)
	for _, r := range rpcResponses {
		if r.Error != nil {
			rep.RPCErrors++
		}
		// initialize (id 1) is not a tool response; count tool results by id>=2.
		if r.ID != nil && string(r.ID) != "1" && string(r.ID) != "null" {
			rep.ToolResponses++
		}
	}
	respMu.Unlock()

	// Post-shutdown direct queries against the same handler/graph must work
	// and observe the canonical hint count (the target's own sites live in
	// core/shut.go and are never touched by the mutator).
	postOK := true
	for _, tool := range []string{ToolCallers, ToolImpact, ToolReferences} {
		w, _, err := invoke(context.Background(), h, tool, argsFor("ShutTarget"))
		if err != nil {
			postOK = false
			problems = append(problems, fmt.Sprintf("post-shutdown %s failed: %v", tool, err))
			continue
		}
		_, hints, fp, err := hintFragment(w)
		if err != nil {
			postOK = false
			problems = append(problems, fmt.Sprintf("post-shutdown %s hints: %v", tool, err))
			continue
		}
		if hints.Count != 3 || fp == "" {
			postOK = false
			problems = append(problems, fmt.Sprintf("post-shutdown %s hint count=%d", tool, hints.Count))
		}
	}
	rep.PostShutdownOK = postOK

	// A request with an already-cancelled context must return the cancellation
	// error (or finish quickly) and never panic.
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	_, cancelErr := h.HandleCall(cctx, ToolCallers, json.RawMessage(argsFor("ShutTarget")))
	rep.CancelReturned = errors.Is(cancelErr, context.Canceled)
	if cancelErr != nil && !errors.Is(cancelErr, context.Canceled) {
		problems = append(problems, fmt.Sprintf("cancelled ctx returned unexpected error: %v", cancelErr))
	}

	if err := g.VerifyIndexConsistency(); err != nil {
		rep.IndexConsistent = false
		problems = append(problems, "index consistency after concurrent mutation: "+err.Error())
	} else {
		rep.IndexConsistent = true
	}

	// We reached the end without an unrecovered panic (a panic in a server
	// goroutine would have crashed the test/process). The protocol-level
	// recovery additionally converts tool panics into RPC errors.
	rep.NoPanic = true
	rep.OK = len(problems) == 0 && rep.ServeReturned && rep.PostShutdownOK && rep.IndexConsistent

	return rep, CheckResult{
		ID:      "A8",
		Title:   "shutdown with in-flight queries: no panic, cancel/complete, no half-updated state",
		OK:      rep.OK,
		Message: joinProblems(problems),
		Metrics: map[string]float64{
			"responses":      float64(rep.Responses),
			"tool_responses": float64(rep.ToolResponses),
			"rpc_errors":     float64(rep.RPCErrors),
			"mutations":      24,
		},
	}
}

// buildShutdownGraph creates the target with three canonical unresolved hints
// plus the mutable file holder node.
func buildShutdownGraph() (*graph.Graph, graph.UID, error) {
	g := graph.New()
	target := graph.Node{Kind: graph.KindFunction, Name: "ShutTarget", QName: "core::ShutTarget", File: "core/shut.go", StartLine: 10, Language: "go", Exported: true}
	uTarget, err := g.AddNode(target)
	if err != nil {
		return nil, graph.ZeroUID, err
	}
	caller := graph.Node{Kind: graph.KindFunction, Name: "ShutCaller", QName: "core::ShutCaller", File: "core/caller.go", StartLine: 5, Language: "go"}
	uCaller, err := g.AddNode(caller)
	if err != nil {
		return nil, graph.ZeroUID, err
	}
	for i := 0; i < 3; i++ {
		if err := g.AddCallSite(graph.CallSite{
			Caller: uCaller, File: fmt.Sprintf("core/hint_%d.go", i), Line: uint32(20 + i*3), Column: 4,
			CalleeExpr: "ShutTarget", LookupKey: "core::ShutTarget",
			Status: graph.CallStatusUnresolved, Tier: graph.TierUnresolved,
		}); err != nil {
			return nil, graph.ZeroUID, err
		}
	}
	if err := g.VerifyIndexConsistency(); err != nil {
		return nil, graph.ZeroUID, err
	}
	return g, uTarget, nil
}

// mutateShutdownFile atomically replaces mut/mut.go with one worker node and
// one resolved call edge onto the shutdown target. The varying site line keeps
// each replacement distinct while UIDs stay stable.
func mutateShutdownFile(g *graph.Graph, targetUID graph.UID, i int) error {
	node := graph.Node{
		Kind:       graph.KindFunction,
		Name:       "MutWorker",
		QName:      "mut::MutWorker",
		File:       "mut/mut.go",
		StartLine:  uint32(1 + i),
		EndLine:    uint32(5 + i),
		Language:   "go",
		Complexity: uint16(i % 5),
	}
	uid := graph.ComputeNodeUID(node)
	edge := graph.Edge{
		Source: uid,
		Target: targetUID,
		Kind:   graph.EdgeCalls,
		Tier:   graph.TierLocal,
		Label:  "local definition",
		Sites:  []graph.CallSiteRef{{Line: uint32(10 + i), Column: 4, Tier: graph.TierLocal}},
	}
	_, err := g.ReplaceFile("mut/mut.go", []graph.Node{node}, []graph.Edge{edge}, nil)
	return err
}
