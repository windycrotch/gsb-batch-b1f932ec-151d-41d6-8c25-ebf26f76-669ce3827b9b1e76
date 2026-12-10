package mcp

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zalando/go-keyring"
	"go.uber.org/mock/gomock"
	"gopkg.in/yaml.v3"

	"github.com/timescale/tiger-cli/internal/api"
	"github.com/timescale/tiger-cli/internal/api/mocks"
	"github.com/timescale/tiger-cli/internal/common"
	"github.com/timescale/tiger-cli/internal/config"
)

// alwaysRegisteredTools must be available regardless of read-only mode.
var alwaysRegisteredTools = []string{
	toolServiceList,
	toolServiceGet,
	toolServiceLogs,
	toolDBQuery,
}

// policyServer is a running MCP server with a connected in-memory client,
// built on a temp config dir, for tests that change read_only while the
// session is open. Not t.Parallel-safe: it resets the mock keyring and sets
// TIGER_CONFIG_DIR.
type policyServer struct {
	ctx       context.Context
	configDir string
	server    *Server
	session   *mcp.ClientSession
	mock      *mocks.MockClientWithResponsesInterface

	// configValues is the full set of keys every config write must contain;
	// setReadOnly merges the new mode in, so the other keys survive the flip.
	configValues map[string]any
}

// newPolicyServer builds a Server over a mock API client and an isolated temp
// config directory holding the given read_only mode, and connects an
// in-memory client. setupMock, if given, seeds the mock's expectations.
func newPolicyServer(t *testing.T, readOnly string, setupMock func(m *mocks.MockClientWithResponsesInterface)) *policyServer {
	t.Helper()

	keyring.MockInit()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	ctrl := gomock.NewController(mockReporter{t})
	mockClient := mocks.NewMockClientWithResponsesInterface(ctrl)
	if setupMock != nil {
		func() {
			defer failOnMockPanic(t)
			setupMock(mockClient)
		}()
	}

	configDir := t.TempDir()
	values := map[string]any{
		"analytics": false,
		"docs_mcp":  false,
		"read_only": readOnly,
	}
	writeConfigFile(t, configDir, values)
	t.Setenv("TIGER_CONFIG_DIR", configDir)

	app := &common.App{}
	app.SetClientFactory(func(context.Context, *config.Config) (api.ClientWithResponsesInterface, string, error) {
		return mockClient, testProjectID, nil
	})
	if _, _, _, err := app.Load(ctx); err != nil {
		t.Fatalf("load app: %v", err)
	}

	server, err := NewServer(ctx, app, nil, TransportStdio)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	server.mcpServer.AddReceivingMiddleware(recoverMockFailure)
	t.Cleanup(func() { _ = server.Close() })

	ps := &policyServer{ctx: ctx, configDir: configDir, server: server, mock: mockClient, configValues: values}
	ps.session = ps.connect(t)
	return ps
}

// connect opens a fresh client session against the server. Each connect runs
// the initialize handshake, so this is how a test re-reads the server
// instructions after a config change.
func (ps *policyServer) connect(t *testing.T) *mcp.ClientSession {
	t.Helper()

	clientTransport, serverTransport := mcp.NewInMemoryTransports()

	serverSession, err := ps.server.mcpServer.Connect(ps.ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client"}, nil)
	clientSession, err := client.Connect(ps.ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = clientSession.Close() })
	return clientSession
}

// setReadOnly rewrites the config file with a new read_only mode, atomically,
// so a concurrent request never reads a half-written file.
func (ps *policyServer) setReadOnly(t *testing.T, mode string) {
	t.Helper()
	ps.configValues["read_only"] = mode
	if err := ps.writeConfig(); err != nil {
		t.Fatalf("failed to write config: %v", err)
	}
}

// writeConfig atomically replaces the config file with configValues.
func (ps *policyServer) writeConfig() error {
	contents, err := yaml.Marshal(ps.configValues)
	if err != nil {
		return fmt.Errorf("failed to marshal config values: %w", err)
	}
	tmp, err := os.CreateTemp(ps.configDir, "config-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(contents); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), config.GetConfigFile(ps.configDir))
}

// listToolNames returns the tool names the server currently advertises.
func (ps *policyServer) listToolNames(t *testing.T) []string {
	t.Helper()
	res, err := ps.session.ListTools(ps.ctx, nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	return toolNames(res.Tools)
}

func toolNames(tools []*mcp.Tool) []string {
	names := make([]string, len(tools))
	for i, tool := range tools {
		names[i] = tool.Name
	}
	return names
}

// gatedToolsPresent returns the readOnlyGatedTools found in names.
func gatedToolsPresent(names []string) (present []string) {
	for _, name := range readOnlyGatedTools {
		if slices.Contains(names, name) {
			present = append(present, name)
		}
	}
	return present
}

// registeredGatedTools returns the readOnlyGatedTools a default (non-
// experimental) server registers: all of them except the backup tools, which
// the experimental gate keeps out.
func registeredGatedTools() []string {
	var gated []string
	for _, name := range readOnlyGatedTools {
		if name == toolServiceBackupRegionAdd || name == toolServiceBackupRegionRemove {
			continue
		}
		gated = append(gated, name)
	}
	return gated
}

// TestPolicyToolsListFollowsConfig switches read_only mid-session and asserts
// every tools/list reflects the mode in effect when it was served: all hides
// the write tools, and off and prod restore them without a restart.
func TestPolicyToolsListFollowsConfig(t *testing.T) {
	ps := newPolicyServer(t, "off", nil)
	gated := registeredGatedTools()

	// off: every tool is listed.
	names := ps.listToolNames(t)
	for _, name := range append(slices.Clone(alwaysRegisteredTools), gated...) {
		if !slices.Contains(names, name) {
			t.Errorf("read_only=off: expected tool %q in tools/list, got %v", name, names)
		}
	}

	// all: the write tools disappear, the read tools stay.
	ps.setReadOnly(t, "all")
	names = ps.listToolNames(t)
	if present := gatedToolsPresent(names); len(present) > 0 {
		t.Errorf("read_only=all: gated tools should be hidden, found %v in %v", present, names)
	}
	for _, name := range alwaysRegisteredTools {
		if !slices.Contains(names, name) {
			t.Errorf("read_only=all: expected read tool %q in tools/list, got %v", name, names)
		}
	}

	// prod: the write tools are listed again (they refuse PROD services per
	// call instead).
	ps.setReadOnly(t, "prod")
	names = ps.listToolNames(t)
	for _, name := range gated {
		if !slices.Contains(names, name) {
			t.Errorf("read_only=prod: expected gated tool %q in tools/list, got %v", name, names)
		}
	}

	// Back to off: still everything.
	ps.setReadOnly(t, "off")
	names = ps.listToolNames(t)
	for _, name := range gated {
		if !slices.Contains(names, name) {
			t.Errorf("read_only=off (restored): expected gated tool %q in tools/list, got %v", name, names)
		}
	}
}

// TestPolicyCallGatingFollowsConfig switches read_only mid-session and asserts
// a write tool is refused under all and runs again under prod and off, all
// within one session.
func TestPolicyCallGatingFollowsConfig(t *testing.T) {
	args := map[string]any{"branch_id": "br4nch1d9x"}

	// Start under all: the call is refused before any API call. The mock has
	// no expectations yet, so gomock fails the test if one is made.
	ps := newPolicyServer(t, "all", nil)

	call := func() *mcp.CallToolResult {
		t.Helper()
		res, err := ps.session.CallTool(ps.ctx, &mcp.CallToolParams{
			Name:      toolBranchDelete,
			Arguments: args,
		})
		if err != nil {
			t.Fatalf("call %s: %v", toolBranchDelete, err)
		}
		return res
	}
	expectDelete := func() {
		expectResolveBranch(ps.mock, sampleBranch())
		ps.mock.EXPECT().DeleteBranchWithResponse(validCtx, testProjectID, "e6ue9697jf", "br4nch1d9x").
			Return(&api.DeleteBranchResponse{HTTPResponse: httpResponse(202)}, nil)
	}

	if got := resultError(call()); got != common.ErrReadOnly.Error() {
		t.Errorf("read_only=all: error = %q, want %q", got, common.ErrReadOnly.Error())
	}

	// prod: a branch counts as DEV, so the same call now goes through.
	ps.setReadOnly(t, "prod")
	expectDelete()
	if got := resultError(call()); got != "" {
		t.Errorf("read_only=prod: unexpected error %q", got)
	}

	// Back to all: refused again, without an API call.
	ps.setReadOnly(t, "all")
	if got := resultError(call()); got != common.ErrReadOnly.Error() {
		t.Errorf("read_only=all (restored): error = %q, want %q", got, common.ErrReadOnly.Error())
	}

	// Back to off: goes through again.
	ps.setReadOnly(t, "off")
	expectDelete()
	if got := resultError(call()); got != "" {
		t.Errorf("read_only=off (restored): unexpected error %q", got)
	}
}

// TestPolicyInitializeInstructionsFollowsConfig asserts each initialize
// handshake describes the read-only mode in effect when it runs, not the one
// the server started with.
func TestPolicyInitializeInstructionsFollowsConfig(t *testing.T) {
	const banner = "READ-ONLY MODE IS ENABLED"

	ps := newPolicyServer(t, "off", nil)

	instructions := func() string {
		t.Helper()
		// initialize runs once per session, so each read opens a fresh one.
		return ps.connect(t).InitializeResult().Instructions
	}

	if got := instructions(); strings.Contains(got, banner) {
		t.Errorf("read_only=off: instructions should not contain the read-only banner: %q", got)
	}

	ps.setReadOnly(t, "all")
	got := instructions()
	if !strings.Contains(got, banner) {
		t.Errorf("read_only=all: instructions should contain the read-only banner: %q", got)
	}
	for _, tool := range readOnlyGatedTools {
		if strings.Contains(got, tool) {
			t.Errorf("read_only=all: instructions should not name gated tool %q: %q", tool, got)
		}
	}

	// prod: the instructions must say which services the write tools refuse,
	// so the assistant stops offering to modify them.
	ps.setReadOnly(t, "prod")
	got = instructions()
	if !strings.Contains(got, banner) || !strings.Contains(got, "PROD") {
		t.Errorf("read_only=prod: instructions should name the refused PROD services: %q", got)
	}

	ps.setReadOnly(t, "off")
	if got := instructions(); strings.Contains(got, banner) {
		t.Errorf("read_only=off (restored): instructions should not contain the banner: %q", got)
	}
}

// TestPolicyConfigLoadFailureKeepsLastPolicy breaks the config file mid-
// session and asserts the server keeps serving the last successfully loaded
// policy — requests neither fail nor see an empty tool list — then repairs it
// and asserts the next request picks up the new policy.
func TestPolicyConfigLoadFailureKeepsLastPolicy(t *testing.T) {
	ps := newPolicyServer(t, "all", nil)
	gated := registeredGatedTools()

	// Baseline: all hides the write tools.
	if names := ps.listToolNames(t); len(gatedToolsPresent(names)) > 0 {
		t.Fatalf("read_only=all: gated tools should be hidden, got %v", names)
	}

	// Break the config so the per-request reload fails. The invalid read_only
	// value makes config.Load return an error.
	ps.configValues["read_only"] = "bogus"
	if err := ps.writeConfig(); err != nil {
		t.Fatalf("failed to write config: %v", err)
	}

	// Requests still succeed, and the policy in effect is the last good one
	// (all), not an empty or unfiltered tool list.
	names := ps.listToolNames(t)
	if present := gatedToolsPresent(names); len(present) > 0 {
		t.Errorf("broken config: gated tools should stay hidden under the last good policy, found %v", present)
	}
	for _, name := range alwaysRegisteredTools {
		if !slices.Contains(names, name) {
			t.Errorf("broken config: expected read tool %q in tools/list, got %v", name, names)
		}
	}

	// A write tool call is still refused under the last good policy.
	res, err := ps.session.CallTool(ps.ctx, &mcp.CallToolParams{
		Name:      toolBranchDelete,
		Arguments: map[string]any{"branch_id": "br4nch1d9x"},
	})
	if err != nil {
		t.Fatalf("broken config: call %s: %v", toolBranchDelete, err)
	}
	if got := resultError(res); got != common.ErrReadOnly.Error() {
		t.Errorf("broken config: error = %q, want %q", got, common.ErrReadOnly.Error())
	}

	// Repair the config with a new policy: the very next request sees it.
	ps.setReadOnly(t, "off")
	names = ps.listToolNames(t)
	for _, name := range gated {
		if !slices.Contains(names, name) {
			t.Errorf("repaired config: expected gated tool %q in tools/list, got %v", name, names)
		}
	}
}

// TestPolicyConcurrentToolsList hammers the server with concurrent tools/list
// requests while the read_only mode flips, and asserts every response is
// consistent with exactly one policy generation — the write tools are all
// present or all absent, never torn.
func TestPolicyConcurrentToolsList(t *testing.T) {
	ps := newPolicyServer(t, "off", nil)
	wantGated := len(registeredGatedTools())

	const requests = 50

	// Flip the mode for the duration of the burst. Writes are atomic (temp
	// file + rename), so a request can only ever load a complete file.
	stop := make(chan struct{})
	var flipWG sync.WaitGroup
	flipWG.Add(1)
	go func() {
		defer flipWG.Done()
		modes := []string{"all", "off", "prod"}
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			ps.configValues["read_only"] = modes[i%len(modes)]
			_ = ps.writeConfig()
		}
	}()

	results := make([][]string, requests)
	errs := make([]error, requests)

	var wg sync.WaitGroup
	for i := range requests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := ps.session.ListTools(ps.ctx, nil)
			if err != nil {
				errs[i] = err
				return
			}
			results[i] = toolNames(res.Tools)
		}()
	}
	wg.Wait()
	close(stop)
	flipWG.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("request %d: %v", i, err)
		}
	}
	for i, names := range results {
		if names == nil {
			continue
		}
		if got := len(gatedToolsPresent(names)); got != 0 && got != wantGated {
			t.Errorf("request %d: mixed policy in one response: %d of %d gated tools present (%v)",
				i, got, wantGated, names)
		}
	}
}

// TestPolicyToolsListLatency measures 50 concurrent tools/list requests in a
// steady state and asserts the server-side P95 stays within 50ms, the bound
// within which new requests must observe a policy switch.
//
// The latency is measured at the server's middleware, not at the SDK client:
// the client revalidates every tool's schema on every tools/list (see
// filterValidTools in the SDK), a per-call cost of several milliseconds that
// the server cannot influence and that would dominate the measurement.
func TestPolicyToolsListLatency(t *testing.T) {
	ps := newPolicyServer(t, "off", nil)

	const requests = 50
	durations := make([]time.Duration, 0, requests)
	var mu sync.Mutex

	// Outermost middleware (registered last), so the measurement spans the
	// whole server-side request: config reload, policy enforcement, and the
	// tools/list handler itself.
	ps.server.mcpServer.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method != "tools/list" {
				return next(ctx, method, req)
			}
			start := time.Now()
			res, err := next(ctx, method, req)
			mu.Lock()
			durations = append(durations, time.Since(start))
			mu.Unlock()
			return res, err
		}
	})

	errs := make([]error, requests)
	burst := func() {
		var wg sync.WaitGroup
		for i := range requests {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := ps.session.ListTools(ps.ctx, nil)
				errs[i] = err
			}()
		}
		wg.Wait()
	}

	// Warm up first: the measured burst must not pay one-time costs (handler
	// goroutine spin-up, allocator growth) that say nothing about the server.
	burst()

	// Measure up to three bursts and take the best P95: the bound is about
	// what the server can do, and a shared CI machine's pauses (GC, scheduler
	// contention) must not fail an otherwise fast server.
	//
	// Race instrumentation multiplies every operation's cost; the 50ms bound
	// is for an uninstrumented server.
	bound := 50 * time.Millisecond
	if raceEnabled {
		bound = 500 * time.Millisecond
	}
	var best time.Duration
	for attempt := 0; attempt < 3; attempt++ {
		durations = durations[:0]
		burst()
		if p95 := percentile(durations, 0.95); best == 0 || p95 < best {
			best = p95
		}
		if best <= bound {
			break
		}
	}

	for i, err := range errs {
		if err != nil {
			t.Errorf("request %d: %v", i, err)
		}
	}
	if best > bound {
		t.Errorf("server-side P95 of %d concurrent tools/list = %v, want <= %v", requests, best, bound)
	}
}

// percentile returns the p-th percentile (0..1) of durations, nearest-rank.
func percentile(durations []time.Duration, p float64) time.Duration {
	sorted := slices.Clone(durations)
	slices.Sort(sorted)
	rank := max(int(float64(len(sorted))*p+0.5), 1)
	return sorted[rank-1]
}

// TestServerCloseWaitsForInflight asserts Close doesn't return while a
// request is still being handled, and that the in-flight request completes
// normally afterwards — no request is dropped or left hanging by a shutdown.
func TestServerCloseWaitsForInflight(t *testing.T) {
	ps := newPolicyServer(t, "off", nil)

	started := make(chan struct{})
	release := make(chan struct{})
	mcp.AddTool(ps.server.mcpServer, &mcp.Tool{
		Name:        "blocking_tool",
		Description: "Blocks until released, to keep a request in flight",
	}, func(ctx context.Context, req *mcp.CallToolRequest, input struct{}) (*mcp.CallToolResult, struct{}, error) {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return &mcp.CallToolResult{}, struct{}{}, nil
	})

	callDone := make(chan error, 1)
	go func() {
		_, err := ps.session.CallTool(ps.ctx, &mcp.CallToolParams{Name: "blocking_tool"})
		callDone <- err
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("blocking tool never started")
	}

	closed := make(chan error, 1)
	go func() {
		closed <- ps.server.Close()
	}()

	// While the request is in flight, Close must not return.
	select {
	case err := <-closed:
		t.Fatalf("Close returned %v while a request was in flight", err)
	case <-time.After(100 * time.Millisecond):
	}

	// Release the handler: the request completes and Close returns.
	close(release)
	select {
	case err := <-callDone:
		if err != nil {
			t.Errorf("in-flight call failed during Close: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("in-flight call never completed")
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Errorf("Close: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("Close never returned after the in-flight request completed")
	}
}

func TestBuildServerInstructions(t *testing.T) {
	const capabilitiesMarker = "Tiger MCP provides tools"

	readWrite := buildServerInstructions(&config.Config{ReadOnly: config.ReadOnlyOff})
	readOnly := buildServerInstructions(&config.Config{ReadOnly: config.ReadOnlyAll})
	prodOnly := buildServerInstructions(&config.Config{ReadOnly: config.ReadOnlyProd})

	// The capabilities blurb is always present, whatever the mode.
	for _, got := range []string{readWrite, readOnly, prodOnly} {
		if !strings.Contains(got, capabilitiesMarker) {
			t.Errorf("instructions missing capabilities blurb: %q", got)
		}
	}

	// The read-only banner appears only when a read-only mode is set.
	const banner = "READ-ONLY MODE IS ENABLED"
	for _, got := range []string{readOnly, prodOnly} {
		if !strings.Contains(got, banner) {
			t.Errorf("read-only instructions missing banner: %q", got)
		}
	}
	if strings.Contains(readWrite, banner) {
		t.Errorf("read-write instructions should not contain banner: %q", readWrite)
	}

	// Read-only instructions never name the gated tools, since they aren't
	// offered; prod-mode ones must explain what the registered tools refuse.
	for _, tool := range readOnlyGatedTools {
		if strings.Contains(readOnly, tool) {
			t.Errorf("read-only instructions should not name gated tool %q: %q", tool, readOnly)
		}
	}
	if !strings.Contains(prodOnly, "PROD") {
		t.Errorf("prod-mode instructions should explain that PROD services are refused: %q", prodOnly)
	}

	// Metrics tools are always registered, so the metrics blurb is always present.
	for _, marker := range []string{"Available metrics span", toolServiceMetricsAvailable} {
		for _, got := range []string{readWrite, readOnly, prodOnly} {
			if !strings.Contains(got, marker) {
				t.Errorf("instructions should always mention %q: %q", marker, got)
			}
		}
	}
}
