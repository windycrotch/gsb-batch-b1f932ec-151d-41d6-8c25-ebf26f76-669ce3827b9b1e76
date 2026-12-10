package meta

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/claytono/go-unifi-mcp/internal/lifecycle"
	"github.com/claytono/go-unifi-mcp/internal/tools/generated"
	"github.com/filipowm/go-unifi/unifi"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fastTestTimeout keeps the per-item timeout short in tests that need a real
// timeout to fire, while staying comfortably above scheduling jitter.
const fastTestTimeout = 100 * time.Millisecond

func blockingToolRegistry(behave func(ctx context.Context) (*mcp.CallToolResult, error)) map[string]generated.HandlerFunc {
	return map[string]generated.HandlerFunc{
		"test_tool": func(_ unifi.Client) server.ToolHandlerFunc {
			return func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return behave(ctx)
			}
		},
	}
}

func parseBatchResults(t *testing.T, result *mcp.CallToolResult) []map[string]any {
	t.Helper()
	require.NotNil(t, result)
	require.NotEmpty(t, result.Content)
	content, ok := result.Content[0].(mcp.TextContent)
	require.True(t, ok)
	var results []map[string]any
	require.NoError(t, json.Unmarshal([]byte(content.Text), &results))
	return results
}

func batchRequest(calls ...map[string]any) mcp.CallToolRequest {
	items := make([]any, len(calls))
	for i, c := range calls {
		items[i] = c
	}
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"calls": items}
	return req
}

func call(tool string) map[string]any {
	return map[string]any{"tool": tool, "arguments": map[string]any{}}
}

// --- Per-item timeout -----------------------------------------------------

func TestBatch_BlockingSubcallTimesOutAndOthersSucceed(t *testing.T) {
	var blockedStarted atomic.Int32
	registry := map[string]generated.HandlerFunc{
		"test_tool": func(_ unifi.Client) server.ToolHandlerFunc {
			return func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText(`{"result":"ok"}`), nil
			}
		},
		"blocking_tool": func(_ unifi.Client) server.ToolHandlerFunc {
			return func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				blockedStarted.Add(1)
				<-ctx.Done() // honor the timeout, like a well-behaved HTTP call
				return nil, ctx.Err()
			}
		},
	}

	handler := BatchHandler(nil, registry, nil, nil, WithSubcallTimeout(fastTestTimeout))

	const total = 20
	calls := make([]map[string]any, total)
	for i := range calls {
		if i == 7 {
			calls[i] = call("blocking_tool")
		} else {
			calls[i] = call("test_tool")
		}
	}

	start := time.Now()
	result, err := handler(context.Background(), batchRequest(calls...))
	elapsed := time.Since(start)

	require.NoError(t, err)
	require.False(t, result.IsError)
	results := parseBatchResults(t, result)
	require.Len(t, results, total)

	// Order is preserved exactly.
	for i, r := range results {
		assert.EqualValues(t, i, r["index"])
	}

	// The blocking item is a typed timeout error; everything else succeeds.
	blocked := results[7]
	assert.Equal(t, ErrorTypeTimeout, blocked["errorType"])
	assert.Equal(t, true, blocked["isError"])
	assert.Contains(t, blocked["error"], ErrorTypeTimeout)
	assert.Equal(t, int32(1), blockedStarted.Load())

	for i, r := range results {
		if i == 7 {
			continue
		}
		assert.Contains(t, r, "result", "item %d should have succeeded", i)
		assert.NotContains(t, r, "error", "item %d must not be mislabeled as error", i)
		assert.Equal(t, false, r["isError"])
	}

	// The batch converges close to the per-item timeout, never waiting for the
	// blocked handler's natural (infinite) completion.
	assert.Less(t, elapsed, 2*time.Second, "batch must converge on the timeout, not hang")
}

// TestBatch_TimeoutBudgetAtProductionDefaults mirrors the acceptance
// benchmark: 20 calls with 1 blocker using the real 2s per-item timeout must
// finish near 2s (P95 budget is 3s). This is the slowest test in the suite.
func TestBatch_TimeoutBudgetAtProductionDefaults(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-timeout test in short mode")
	}
	registry := map[string]generated.HandlerFunc{
		"test_tool": func(_ unifi.Client) server.ToolHandlerFunc {
			return func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText(`{"result":"ok"}`), nil
			}
		},
		"blocking_tool": func(_ unifi.Client) server.ToolHandlerFunc {
			return func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}
		},
	}

	handler := BatchHandler(nil, registry, nil, nil) // production defaults

	const total = 20
	calls := make([]map[string]any, total)
	for i := range calls {
		if i == 13 {
			calls[i] = call("blocking_tool")
		} else {
			calls[i] = call("test_tool")
		}
	}

	start := time.Now()
	result, err := handler(context.Background(), batchRequest(calls...))
	elapsed := time.Since(start)
	require.NoError(t, err)

	results := parseBatchResults(t, result)
	require.Len(t, results, total)
	assert.Equal(t, ErrorTypeTimeout, results[13]["errorType"])

	// P95 budget: the whole batch must be done within 3s even with a blocker.
	assert.LessOrEqual(t, elapsed, 3*time.Second,
		"20-call batch with one blocker exceeded the 3s P95 budget (took %s)", elapsed)
}

// A handler that ignores its context still cannot hold the batch past the
// per-item timeout. The goroutine outlives the batch; the batch converges.
func TestBatch_HandlerIgnoringContextStillConverges(t *testing.T) {
	release := make(chan struct{})
	var finished atomic.Int32
	registry := map[string]generated.HandlerFunc{
		"stuck_tool": func(_ unifi.Client) server.ToolHandlerFunc {
			return func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				<-release // deliberately ignores ctx
				finished.Add(1)
				return mcp.NewToolResultText(`{"result":"late"}`), nil
			}
		},
	}
	handler := BatchHandler(nil, registry, nil, nil, WithSubcallTimeout(fastTestTimeout))

	start := time.Now()
	result, err := handler(context.Background(), batchRequest(call("stuck_tool")))
	elapsed := time.Since(start)
	require.NoError(t, err)

	results := parseBatchResults(t, result)
	require.Len(t, results, 1)
	assert.Equal(t, ErrorTypeTimeout, results[0]["errorType"])
	assert.Less(t, elapsed, time.Second)
	assert.Equal(t, int32(0), finished.Load())

	// Release the stranded goroutine so it does not outlive the test binary.
	close(release)
	require.Eventually(t, func() bool { return finished.Load() == 1 }, time.Second, 10*time.Millisecond)
}

// --- Cancellation ----------------------------------------------------------

func TestBatch_ParentCancellationReturnsCanceledItems(t *testing.T) {
	releaseFast := make(chan struct{})
	var fastCompleted atomic.Int32
	registry := map[string]generated.HandlerFunc{
		// A handful of calls complete immediately once the gate opens.
		"fast_tool": func(_ unifi.Client) server.ToolHandlerFunc {
			return func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				<-releaseFast
				fastCompleted.Add(1)
				return mcp.NewToolResultText(`{"result":"ok"}`), nil
			}
		},
		// The rest block until canceled.
		"slow_tool": func(_ unifi.Client) server.ToolHandlerFunc {
			return func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}
		},
	}
	// Force serialization so queued items provably never start.
	handler := BatchHandler(nil, registry, nil, nil,
		WithSubcallTimeout(5*time.Second), WithConcurrency(1))

	const total = 6
	calls := []map[string]any{
		call("slow_tool"), call("slow_tool"), call("slow_tool"),
		call("fast_tool"), call("fast_tool"), call("slow_tool"),
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var result *mcp.CallToolResult
	go func() {
		result, _ = handler(ctx, batchRequest(calls...))
		close(done)
	}()

	// Let the first slow call start, then cancel before anything finishes.
	time.Sleep(50 * time.Millisecond)
	cancel()
	close(releaseFast)

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("batch did not return promptly after cancellation")
	}

	results := parseBatchResults(t, result)
	require.Len(t, results, total)
	for i, r := range results {
		// No item may silently vanish or report success after cancellation;
		// items that finished before cancel carry their result, the rest are
		// explicitly marked canceled.
		if _, hasResult := r["result"]; hasResult {
			assert.NotContains(t, r, "error", "completed item %d must not be error-tagged", i)
		} else {
			assert.Equal(t, ErrorTypeCanceled, r["errorType"], "item %d", i)
			assert.Equal(t, true, r["isError"])
		}
	}
}

func TestBatch_CanceledVsTimeoutAreDistinguishable(t *testing.T) {
	registry := map[string]generated.HandlerFunc{
		"blocking_tool": func(_ unifi.Client) server.ToolHandlerFunc {
			return func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}
		},
	}
	handler := BatchHandler(nil, registry, nil, nil,
		WithSubcallTimeout(5*time.Second)) // longer than the cancel delay

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(40 * time.Millisecond)
		cancel()
	}()

	result, err := handler(ctx, batchRequest(call("blocking_tool")))
	require.NoError(t, err)
	results := parseBatchResults(t, result)
	require.Len(t, results, 1)
	assert.Equal(t, ErrorTypeCanceled, results[0]["errorType"])
	assert.NotEqual(t, ErrorTypeTimeout, results[0]["errorType"])
}

// --- Shutdown gating -------------------------------------------------------

func TestBatch_RejectedEntirelyAfterShutdown(t *testing.T) {
	lc := lifecycle.New()
	lc.BeginShutdown()

	registry := blockingToolRegistry(func(_ context.Context) (*mcp.CallToolResult, error) {
		t.Fatal("handler must never run once shutdown has begun")
		return nil, nil
	})
	handler := BatchHandler(nil, registry, nil, lc)

	result, err := handler(context.Background(), batchRequest(call("test_tool")))
	require.NoError(t, err)
	require.True(t, result.IsError)
	content := result.Content[0].(mcp.TextContent).Text
	assert.Contains(t, content, ErrorTypeShutdown)
	assert.Contains(t, content, "not executed")
}

func TestBatch_SubcallsNotStartedDuringShutdownReturnNotExecuted(t *testing.T) {
	lc := lifecycle.New()

	var started atomic.Int32
	registry := map[string]generated.HandlerFunc{
		"gated_tool": func(_ unifi.Client) server.ToolHandlerFunc {
			return func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				started.Add(1)
				<-ctx.Done()
				return nil, ctx.Err()
			}
		},
	}
	// Concurrency 1: the first call holds the only slot; the rest queue and
	// must be turned away as not-executed once shutdown flips.
	handler := BatchHandler(nil, registry, nil, lc,
		WithSubcallTimeout(5*time.Second), WithConcurrency(1))

	const total = 4
	calls := make([]map[string]any, total)
	for i := range calls {
		calls[i] = call("gated_tool")
	}

	batchDone := make(chan struct{})
	var result *mcp.CallToolResult
	go func() {
		result, _ = handler(context.Background(), batchRequest(calls...))
		close(batchDone)
	}()

	require.Eventually(t, func() bool { return started.Load() == 1 }, time.Second, 5*time.Millisecond)
	lc.BeginShutdown()

	select {
	case <-batchDone:
	case <-time.After(3 * time.Second):
		t.Fatal("batch did not converge after shutdown")
	}

	results := parseBatchResults(t, result)
	require.Len(t, results, total)

	// Only the first call started; it was canceled by the shutdown. Every
	// queued sibling never ran and carries an explicit not-executed error.
	assert.Equal(t, int32(1), started.Load())
	assert.Equal(t, ErrorTypeCanceled, results[0]["errorType"],
		"the single in-flight item must be reported as canceled, not silently lost")
	assert.Equal(t, true, results[0]["isError"])
	for i := 1; i < total; i++ {
		assert.Equal(t, ErrorTypeNotExecuted, results[i]["errorType"], "item %d", i)
		assert.Equal(t, true, results[i]["isError"])
		assert.Contains(t, results[i]["error"], "not executed")
	}
}

func TestExecute_RejectedAfterShutdown(t *testing.T) {
	lc := lifecycle.New()
	lc.BeginShutdown()

	registry := blockingToolRegistry(func(_ context.Context) (*mcp.CallToolResult, error) {
		t.Fatal("handler must never run once shutdown has begun")
		return nil, nil
	})
	handler := ExecuteHandler(nil, registry, nil, lc)

	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"tool": "test_tool"}
	result, err := handler(context.Background(), req)
	require.NoError(t, err)
	require.True(t, result.IsError)
	assert.Contains(t, result.Content[0].(mcp.TextContent).Text, ErrorTypeShutdown)
}

// --- Execute cancellation --------------------------------------------------

func TestExecute_CancellationStopsUnderlyingCall(t *testing.T) {
	stopped := make(chan struct{})
	var returnedAfterCancel atomic.Bool
	registry := blockingToolRegistry(func(ctx context.Context) (*mcp.CallToolResult, error) {
		<-ctx.Done()
		close(stopped)
		returnedAfterCancel.Store(true)
		return nil, ctx.Err()
	})
	handler := ExecuteHandler(nil, registry, nil, nil)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var result *mcp.CallToolResult
	go func() {
		req := mcp.CallToolRequest{}
		req.Params.Arguments = map[string]any{"tool": "test_tool"}
		result, _ = handler(ctx, req)
		close(done)
	}()

	cancel()

	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("underlying call kept running after execute cancellation")
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("execute did not return after cancellation")
	}
	require.True(t, result.IsError)
	assert.Contains(t, result.Content[0].(mcp.TextContent).Text, ErrorTypeCanceled)
	assert.True(t, returnedAfterCancel.Load())
}

func TestExecute_PropagatesHandlerErrorWithTypeTag(t *testing.T) {
	registry := blockingToolRegistry(func(_ context.Context) (*mcp.CallToolResult, error) {
		return nil, errors.New("boom")
	})
	handler := ExecuteHandler(nil, registry, nil, nil)

	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"tool": "test_tool"}
	result, err := handler(context.Background(), req)
	require.NoError(t, err)
	require.True(t, result.IsError)
	assert.Contains(t, result.Content[0].(mcp.TextContent).Text, ErrorTypeHandler)
}

// --- Isolation across concurrent batches -----------------------------------

func TestBatch_ConcurrentBatchesDoNotCrossTalk(t *testing.T) {
	registry := map[string]generated.HandlerFunc{
		"alpha": func(_ unifi.Client) server.ToolHandlerFunc {
			return func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText(`{"v":"alpha"}`), nil
			}
		},
		"beta": func(_ unifi.Client) server.ToolHandlerFunc {
			return func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText(`{"v":"beta"}`), nil
			}
		},
	}
	handler := BatchHandler(nil, registry, nil, nil, WithSubcallTimeout(fastTestTimeout))

	const batches = 8
	var wg sync.WaitGroup
	errs := make(chan error, batches)
	for b := range batches {
		wg.Add(1)
		go func(b int) {
			defer wg.Done()
			tool := "alpha"
			if b%2 == 1 {
				tool = "beta"
			}
			calls := []map[string]any{call(tool), call(tool), call(tool)}
			result, err := handler(context.Background(), batchRequest(calls...))
			if err != nil {
				errs <- err
				return
			}
			results := parseBatchResults(t, result)
			if len(results) != 3 {
				errs <- errors.New("wrong length")
				return
			}
			for _, r := range results {
				if r["tool"] != tool {
					errs <- errors.New("cross-batch contamination: tool mismatch")
					return
				}
				res, ok := r["result"].(map[string]any)
				if !ok || res["v"] != tool {
					errs <- errors.New("cross-batch contamination: result mismatch")
					return
				}
			}
		}(b)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		assert.NoError(t, err)
	}
}

// --- Error item shape ------------------------------------------------------

func TestBatch_ErrorItemsCarryDistinguishableTags(t *testing.T) {
	registry := map[string]generated.HandlerFunc{
		"ok_tool": func(_ unifi.Client) server.ToolHandlerFunc {
			return func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText(`{"ok":true}`), nil
			}
		},
		"fail_tool": func(_ unifi.Client) server.ToolHandlerFunc {
			return func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return nil, errors.New("kaboom")
			}
		},
		"panic_tool": func(_ unifi.Client) server.ToolHandlerFunc {
			return func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				panic("nope")
			}
		},
	}
	handler := BatchHandler(nil, registry, nil, nil, WithSubcallTimeout(fastTestTimeout))

	rawCalls := []any{
		call("ok_tool"),
		call("fail_tool"),
		call("panic_tool"),
		call("missing_tool"),
		"not-an-object",
	}
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"calls": rawCalls}
	result, err := handler(context.Background(), req)
	require.NoError(t, err)
	results := parseBatchResults(t, result)
	require.Len(t, results, 5)

	// Success item is never error-tagged.
	assert.NotContains(t, results[0], "error")
	assert.Equal(t, false, results[0]["isError"])

	assert.Equal(t, ErrorTypeHandler, results[1]["errorType"])
	assert.Equal(t, true, results[1]["isError"])
	assert.Contains(t, results[1]["error"], "kaboom")

	assert.Equal(t, ErrorTypePanic, results[2]["errorType"])
	assert.Equal(t, true, results[2]["isError"])
	assert.Contains(t, results[2]["error"], "panic")

	assert.Equal(t, ErrorTypeInvalid, results[3]["errorType"])
	assert.Contains(t, results[3]["error"], "unknown tool")

	assert.Equal(t, ErrorTypeInvalid, results[4]["errorType"])
	assert.Contains(t, results[4]["error"], "invalid call format")
}

func TestBatch_ToolLevelErrorResultIsTagged(t *testing.T) {
	registry := map[string]generated.HandlerFunc{
		"error_result_tool": func(_ unifi.Client) server.ToolHandlerFunc {
			return func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultError("controller rejected the change"), nil
			}
		},
	}
	handler := BatchHandler(nil, registry, nil, nil)

	result, err := handler(context.Background(), batchRequest(call("error_result_tool")))
	require.NoError(t, err)
	results := parseBatchResults(t, result)
	require.Len(t, results, 1)
	assert.Equal(t, ErrorTypeHandler, results[0]["errorType"])
	assert.Equal(t, true, results[0]["isError"])
}
