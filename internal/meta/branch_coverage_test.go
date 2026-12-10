package meta

import (
	"context"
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

// TestClassifyContextError covers all three classification arms.
func TestClassifyContextError(t *testing.T) {
	// Parent canceled -> canceled takes precedence.
	parent, cancelParent := context.WithCancel(context.Background())
	item, cancelItem := context.WithCancel(parent)
	cancelParent()
	cancelItem()
	et, _ := classifyContextError(parent, item)
	assert.Equal(t, ErrorTypeCanceled, et)

	// Item deadline only -> timeout.
	p2 := context.Background()
	i2, c2 := context.WithTimeout(p2, time.Millisecond)
	defer c2()
	time.Sleep(5 * time.Millisecond)
	et, _ = classifyContextError(p2, i2)
	assert.Equal(t, ErrorTypeTimeout, et)

	// Item canceled (not deadline), parent intact -> generic canceled.
	p3 := context.Background()
	i3, c3 := context.WithCancel(p3)
	c3()
	et, _ = classifyContextError(p3, i3)
	assert.Equal(t, ErrorTypeCanceled, et)
}

// TestBatch_QueuedItemBailsOnCancellation covers the select branch where an
// item is still waiting for a concurrency slot when the batch is canceled.
func TestBatch_QueuedItemBailsOnCancellation(t *testing.T) {
	holderStarted := make(chan struct{})
	releaseHolder := make(chan struct{})
	var queuedRan atomic.Bool
	registry := map[string]generated.HandlerFunc{
		"holder": func(_ unifi.Client) server.ToolHandlerFunc {
			return func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				close(holderStarted)
				<-releaseHolder
				return mcp.NewToolResultText(`{"v":"holder"}`), nil
			}
		},
		"queued": func(_ unifi.Client) server.ToolHandlerFunc {
			return func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				queuedRan.Store(true)
				return mcp.NewToolResultText(`{"v":"queued"}`), nil
			}
		},
	}
	handler := BatchHandler(nil, registry, nil, nil,
		WithSubcallTimeout(5*time.Second), WithConcurrency(1))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var result *mcp.CallToolResult
	go func() {
		result, _ = handler(ctx, batchRequest(call("holder"), call("queued")))
		close(done)
	}()

	<-holderStarted // holder occupies the only slot; queued is waiting
	cancel()
	close(releaseHolder)

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("batch did not converge after cancellation")
	}
	assert.False(t, queuedRan.Load(), "queued item must not start once the batch is canceled")
	results := parseBatchResults(t, result)
	require.Len(t, results, 2)
	// The queued (never-started) item is explicitly canceled, not silently lost.
	assert.Equal(t, ErrorTypeCanceled, results[1]["errorType"])
	assert.Equal(t, true, results[1]["isError"])
}

// TestBatch_LifecycleShutdownCancelsInFlight covers the shutdown goroutine in
// BatchHandler that cancels the batch context on BeginShutdown.
func TestBatch_LifecycleShutdownCancelsInFlight(t *testing.T) {
	lc := lifecycle.New()
	stopped := make(chan struct{})
	registry := map[string]generated.HandlerFunc{
		"blocking_tool": func(_ unifi.Client) server.ToolHandlerFunc {
			return func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				<-ctx.Done()
				close(stopped)
				return nil, ctx.Err()
			}
		},
	}
	handler := BatchHandler(nil, registry, nil, lc, WithSubcallTimeout(5*time.Second))

	done := make(chan struct{})
	var result *mcp.CallToolResult
	go func() {
		result, _ = handler(context.Background(), batchRequest(call("blocking_tool")))
		close(done)
	}()

	require.Eventually(t, func() bool { return lc.Active() > 0 }, time.Second, 5*time.Millisecond)
	lc.BeginShutdown()

	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight sub-call was not canceled by shutdown")
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("batch did not return after shutdown")
	}
	results := parseBatchResults(t, result)
	assert.Equal(t, ErrorTypeCanceled, results[0]["errorType"])
}

// TestExecute_ShutdownCancelsUnderlyingCall covers the shutdown-watcher
// goroutine and canceled-error classification in ExecuteHandler.
func TestExecute_ShutdownCancelsUnderlyingCall(t *testing.T) {
	lc := lifecycle.New()
	stopped := make(chan struct{})
	registry := blockingToolRegistry(func(ctx context.Context) (*mcp.CallToolResult, error) {
		<-ctx.Done()
		close(stopped)
		return nil, ctx.Err()
	})
	handler := ExecuteHandler(nil, registry, nil, lc)

	done := make(chan struct{})
	var result *mcp.CallToolResult
	go func() {
		req := mcp.CallToolRequest{}
		req.Params.Arguments = map[string]any{"tool": "test_tool"}
		result, _ = handler(context.Background(), req)
		close(done)
	}()

	require.Eventually(t, func() bool { return lc.Active() > 0 }, time.Second, 5*time.Millisecond)
	lc.BeginShutdown()

	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("underlying execute call was not canceled by shutdown")
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("execute did not return after shutdown")
	}
	require.True(t, result.IsError)
	assert.Contains(t, result.Content[0].(mcp.TextContent).Text, ErrorTypeCanceled)
}

// TestExecute_PanicIsClassified covers the panic branch of ExecuteHandler.
func TestExecute_PanicIsClassified(t *testing.T) {
	registry := map[string]generated.HandlerFunc{
		"panic_tool": func(_ unifi.Client) server.ToolHandlerFunc {
			return func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				panic("boom")
			}
		},
	}
	handler := ExecuteHandler(nil, registry, nil, nil)
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"tool": "panic_tool"}
	result, err := handler(context.Background(), req)
	require.NoError(t, err)
	require.True(t, result.IsError)
	assert.Contains(t, result.Content[0].(mcp.TextContent).Text, ErrorTypePanic)
}

// TestExecute_TimeoutIsClassified covers the deadline-exceeded error branch.
func TestExecute_TimeoutIsClassified(t *testing.T) {
	registry := blockingToolRegistry(func(ctx context.Context) (*mcp.CallToolResult, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	handler := ExecuteHandler(nil, registry, nil, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"tool": "test_tool"}
	result, err := handler(ctx, req)
	require.NoError(t, err)
	require.True(t, result.IsError)
	assert.Contains(t, result.Content[0].(mcp.TextContent).Text, ErrorTypeTimeout)
}

// TestExecute_ContextCanceledWithErrorResult covers the post-handler branch
// where a handler returns an error result after the context was canceled.
func TestExecute_ContextCanceledWithErrorResult(t *testing.T) {
	registry := blockingToolRegistry(func(ctx context.Context) (*mcp.CallToolResult, error) {
		<-ctx.Done()
		// Return a tool-level error result (not a Go error) after cancellation.
		return mcp.NewToolResultError("late failure"), nil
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
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("execute did not return after cancellation")
	}
	require.True(t, result.IsError)
	assert.Contains(t, result.Content[0].(mcp.TextContent).Text, ErrorTypeCanceled)
}

// TestExecute_InvalidAndUnknownToolTags confirms execute also carries typed
// invalid-request errors without needing a lifecycle.
func TestExecute_InvalidAndUnknownToolTags(t *testing.T) {
	handler := ExecuteHandler(nil, map[string]generated.HandlerFunc{}, nil, nil)

	// Missing tool name.
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{}
	result, err := handler(context.Background(), req)
	require.NoError(t, err)
	require.True(t, result.IsError)
	assert.Contains(t, result.Content[0].(mcp.TextContent).Text, ErrorTypeInvalid)

	// Unknown tool.
	req2 := mcp.CallToolRequest{}
	req2.Params.Arguments = map[string]any{"tool": "ghost"}
	result2, err := handler(context.Background(), req2)
	require.NoError(t, err)
	require.True(t, result2.IsError)
	assert.Contains(t, result2.Content[0].(mcp.TextContent).Text, ErrorTypeInvalid)
}
