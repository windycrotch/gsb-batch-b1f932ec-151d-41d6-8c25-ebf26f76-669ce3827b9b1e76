package meta

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/claytono/go-unifi-mcp/internal/lifecycle"
	"github.com/claytono/go-unifi-mcp/internal/resolve"
	"github.com/claytono/go-unifi-mcp/internal/tools/generated"
	"github.com/filipowm/go-unifi/unifi"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// DefaultSubcallTimeout bounds any single sub-call inside a batch. A
// sub-call that has not completed within this window returns a timeout
// error item instead of holding the whole batch open.
const DefaultSubcallTimeout = 2 * time.Second

// defaultBatchConcurrency caps the sub-calls a single batch runs at once so
// one oversized batch cannot exhaust the process. Calls beyond the cap queue
// inside the batch and preserve their result order.
const defaultBatchConcurrency = 16

// Error type tags carried by failed batch items and execute errors so clients
// can distinguish failure causes programmatically.
const (
	// ErrorTypeTimeout: the sub-call did not finish within the per-item limit.
	ErrorTypeTimeout = "timeout"
	// ErrorTypeCanceled: the client canceled the request (or the session ended).
	ErrorTypeCanceled = "canceled"
	// ErrorTypeNotExecuted: the sub-call was accepted into the batch but never
	// started, e.g. because the process began shutting down.
	ErrorTypeNotExecuted = "not_executed"
	// ErrorTypeShutdown: a whole request was rejected while the server was
	// already shutting down.
	ErrorTypeShutdown = "server_shutting_down"
	// ErrorTypeHandler: the underlying tool handler returned an error.
	ErrorTypeHandler = "handler_error"
	// ErrorTypePanic: the underlying tool handler panicked.
	ErrorTypePanic = "panic"
	// ErrorTypeInvalid: the request payload itself was malformed.
	ErrorTypeInvalid = "invalid_request"
)

// batchOptions configures a BatchHandler, mainly so tests can compress the
// otherwise real 2s timeout. Production callers use the defaults.
type batchOptions struct {
	subcallTimeout time.Duration
	concurrency    int
}

// BatchOption customizes a BatchHandler.
type BatchOption func(*batchOptions)

// WithSubcallTimeout overrides the per-sub-call timeout (tests only).
func WithSubcallTimeout(d time.Duration) BatchOption {
	return func(o *batchOptions) { o.subcallTimeout = d }
}

// WithConcurrency overrides the in-batch concurrency cap (tests only).
func WithConcurrency(n int) BatchOption {
	return func(o *batchOptions) { o.concurrency = n }
}

func callHandlerWithRecovery(ctx context.Context, req mcp.CallToolRequest, handler server.ToolHandlerFunc) (result *mcp.CallToolResult, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%s: panic recovered in %s tool handler: %v", ErrorTypePanic, req.Params.Name, recovered)
		}
	}()

	return handler(ctx, req)
}

// classifyContextError maps a context failure to its error-type tag. Parent
// cancellation (client disconnect / session end) takes precedence over the
// per-item timeout so canceled batches never masquerade as timeouts.
func classifyContextError(parent, itemCtx context.Context) (errorType, message string) {
	switch {
	case parent.Err() != nil:
		return ErrorTypeCanceled, "request canceled: sub-call stopped before completion"
	case itemCtx.Err() == context.DeadlineExceeded:
		return ErrorTypeTimeout, "sub-call timed out before completion"
	default:
		return ErrorTypeCanceled, "sub-call canceled before completion"
	}
}

// BatchHandler returns a handler that executes multiple tools concurrently as
// one bounded, order-preserving unit.
//
// Guarantees:
//   - Every input call gets exactly one result slot, returned in request
//     order; one failing call never removes or reorders another.
//   - Each sub-call is bounded by subcallTimeout (default 2s); an overdue
//     call returns a timeout error item while the rest of the batch proceeds.
//   - Client/session cancellation unblocks the whole batch promptly and
//     returns the items that had already completed; pending items are marked
//     canceled.
//   - During process shutdown, new batches are rejected and queued sub-calls
//     that never started return explicit not-executed errors.
func BatchHandler(client unifi.Client, registry map[string]generated.HandlerFunc, resolver *resolve.Resolver, lc *lifecycle.Lifecycle, opts ...BatchOption) server.ToolHandlerFunc {
	cfg := batchOptions{
		subcallTimeout: DefaultSubcallTimeout,
		concurrency:    defaultBatchConcurrency,
	}
	for _, opt := range opts {
		opt(&cfg)
	}

	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if lc != nil {
			end, err := lc.Begin()
			if err != nil {
				return mcp.NewToolResultError(ErrorTypeShutdown + ": " + err.Error()), nil
			}
			defer end()
		}

		args := req.GetArguments()
		calls, ok := args["calls"].([]any)
		if !ok || len(calls) == 0 {
			return mcp.NewToolResultError(ErrorTypeInvalid + ": calls array is required and must not be empty"), nil
		}

		// The batch converges when either the client goes away OR the process
		// begins shutting down. Both cancel every in-flight sub-call context.
		batchCtx, cancelBatch := context.WithCancel(ctx)
		defer cancelBatch()
		if lc != nil {
			go func() {
				select {
				case <-lc.ShutdownChan():
					cancelBatch()
				case <-batchCtx.Done():
				}
			}()
		}

		results := make([]map[string]any, len(calls))
		// Semaphore bounding in-batch concurrency. Buffered so acquisition is
		// selectable against cancellation/shutdown instead of blocking forever.
		slots := make(chan struct{}, cfg.concurrency)
		// started counts workers actually launched; the WaitGroup lets us drain
		// precisely those while canceled/skipped items fill their slots inline.
		var workers sync.WaitGroup

		for i, call := range calls {
			select {
			case slots <- struct{}{}:
			case <-batchCtx.Done():
				// Batch ended before this item could start. Distinguish a
				// shutdown-driven stop from a client cancellation.
				errorType := ErrorTypeCanceled
				message := "request canceled: sub-call not executed"
				if lc != nil && lc.IsShuttingDown() {
					errorType = ErrorTypeNotExecuted
					message = lifecycle.ErrServerShuttingDown.Error()
				}
				results[i] = notExecutedResult(i, call, errorType, message)
				continue
			}

			if lc != nil && lc.IsShuttingDown() {
				// Accepted into the batch but the process is now draining: do
				// not start it, return an explicit not-executed error.
				<-slots
				results[i] = notExecutedResult(i, call, ErrorTypeNotExecuted, lifecycle.ErrServerShuttingDown.Error())
				continue
			}

			workers.Add(1)
			go func(idx int, c any) {
				defer workers.Done()
				defer func() { <-slots }()
				results[idx] = runBatchItem(batchCtx, cfg.subcallTimeout, client, registry, resolver, idx, c)
			}(i, call)
		}

		// Every launched worker is bounded by its per-item timeout (and, on
		// cancellation, by the inherited parent context), so this converges.
		workers.Wait()

		// Defensive: no slot should ever be unfilled, but guarantee every item
		// carries an explicit status rather than a silent null.
		for i := range results {
			if results[i] == nil {
				results[i] = map[string]any{
					"index":     i,
					"error":     ErrorTypeCanceled + ": request canceled: sub-call did not complete",
					"errorType": ErrorTypeCanceled,
					"isError":   true,
				}
			}
		}

		data, err := json.MarshalIndent(results, "", "  ")
		if err != nil {
			return mcp.NewToolResultError(ErrorTypeHandler + ": failed to marshal results: " + err.Error()), nil
		}
		return mcp.NewToolResultText(string(data)), nil
	}
}

// notExecutedResult builds the result for a call that never ran.
func notExecutedResult(index int, call any, errorType, message string) map[string]any {
	result := map[string]any{
		"index":     index,
		"error":     errorType + ": " + message,
		"errorType": errorType,
		"isError":   true,
	}
	if callMap, ok := call.(map[string]any); ok {
		if toolName, ok := callMap["tool"].(string); ok {
			result["tool"] = toolName
		}
	}
	return result
}

// runBatchItem executes a single batch sub-call with a hard per-item timeout.
// It never blocks beyond the timeout even if the underlying handler ignores
// its context: in that case the handler goroutine outlives the batch, but the
// batch itself still converges on time and reports a timeout item.
func runBatchItem(
	parent context.Context,
	timeout time.Duration,
	client unifi.Client,
	registry map[string]generated.HandlerFunc,
	resolver *resolve.Resolver,
	index int,
	call any,
) map[string]any {
	result := map[string]any{"index": index}

	callMap, ok := call.(map[string]any)
	if !ok {
		return markItemError(result, ErrorTypeInvalid, "invalid call format: expected object with 'tool' and 'arguments'")
	}

	toolName, ok := callMap["tool"].(string)
	if !ok || toolName == "" {
		return markItemError(result, ErrorTypeInvalid, "tool name is required")
	}
	result["tool"] = toolName

	toolArgs, _ := callMap["arguments"].(map[string]any)
	if toolArgs == nil {
		toolArgs = make(map[string]any)
	}

	handlerFactory, ok := registry[toolName]
	if !ok {
		return markItemError(result, ErrorTypeInvalid, "unknown tool: "+toolName)
	}

	itemCtx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	innerReq := mcp.CallToolRequest{}
	innerReq.Params.Name = toolName
	innerReq.Params.Arguments = toolArgs

	handler := handlerFactory(client)
	if !strings.HasPrefix(toolName, "delete_") {
		handler = resolve.WrapHandler(handler, resolver)
	}

	type handlerOutcome struct {
		toolResult *mcp.CallToolResult
		err        error
	}
	outcomeCh := make(chan handlerOutcome, 1)
	go func() {
		tr, err := callHandlerWithRecovery(itemCtx, innerReq, handler)
		outcomeCh <- handlerOutcome{toolResult: tr, err: err}
	}()

	select {
	case outcome := <-outcomeCh:
		if outcome.err != nil {
			errorType := ErrorTypeHandler
			if strings.HasPrefix(outcome.err.Error(), ErrorTypePanic+":") {
				errorType = ErrorTypePanic
			}
			return markItemError(result, errorType, outcome.err.Error())
		}

		if outcome.toolResult != nil && len(outcome.toolResult.Content) > 0 {
			if textContent, ok := outcome.toolResult.Content[0].(mcp.TextContent); ok {
				// Try to parse as JSON for cleaner output
				var parsed any
				if err := json.Unmarshal([]byte(textContent.Text), &parsed); err == nil {
					result["result"] = parsed
				} else {
					result["result"] = textContent.Text
				}
			}
			result["isError"] = outcome.toolResult.IsError
			if outcome.toolResult.IsError {
				// A tool-level error result is still a failed item.
				result["errorType"] = ErrorTypeHandler
				if _, hasError := result["error"]; !hasError {
					result["error"] = ErrorTypeHandler + ": tool returned an error result"
				}
			}
		}
		return result

	case <-itemCtx.Done():
		errorType, message := classifyContextError(parent, itemCtx)
		return markItemError(result, errorType, message)
	}
}

// markItemError stamps a result item with a typed, distinguishable error.
func markItemError(result map[string]any, errorType, message string) map[string]any {
	result["error"] = errorType + ": " + message
	result["errorType"] = errorType
	result["isError"] = true
	return result
}
