package meta

import (
	"context"
	"errors"
	"strings"

	"github.com/claytono/go-unifi-mcp/internal/lifecycle"
	"github.com/claytono/go-unifi-mcp/internal/resolve"
	"github.com/claytono/go-unifi-mcp/internal/tools/generated"
	"github.com/filipowm/go-unifi/unifi"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// ExecuteHandler returns a handler that dispatches to any tool by name.
//
// The underlying tool receives the request context, so a client cancellation
// (MCP notifications/cancelled) or session shutdown cancels the in-flight
// UniFi call instead of letting it run to completion. A canceled call returns
// an explicit, distinguishable canceled error rather than a severed
// connection.
func ExecuteHandler(client unifi.Client, registry map[string]generated.HandlerFunc, resolver *resolve.Resolver, lc *lifecycle.Lifecycle) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if lc != nil {
			end, err := lc.Begin()
			if err != nil {
				return mcp.NewToolResultError(ErrorTypeShutdown + ": " + err.Error()), nil
			}
			defer end()
		}

		args := req.GetArguments()
		toolName, ok := args["tool"].(string)
		if !ok || toolName == "" {
			return mcp.NewToolResultError(ErrorTypeInvalid + ": tool name is required"), nil
		}

		toolArgs, _ := args["arguments"].(map[string]any)
		if toolArgs == nil {
			toolArgs = make(map[string]any)
		}

		handlerFactory, ok := registry[toolName]
		if !ok {
			return mcp.NewToolResultError(ErrorTypeInvalid + ": unknown tool: " + toolName), nil
		}

		// Build inner request with the tool arguments
		innerReq := mcp.CallToolRequest{}
		innerReq.Params.Name = toolName
		innerReq.Params.Arguments = toolArgs

		handler := handlerFactory(client)
		if !strings.HasPrefix(toolName, "delete_") {
			handler = resolve.WrapHandler(handler, resolver)
		}

		// A process shutdown cancels the in-flight call even if the MCP client
		// connection itself is still open.
		callCtx, cancelCall := context.WithCancel(ctx)
		defer cancelCall()
		if lc != nil {
			go func() {
				select {
				case <-lc.ShutdownChan():
					cancelCall()
				case <-callCtx.Done():
				}
			}()
		}

		toolResult, err := callHandlerWithRecovery(callCtx, innerReq, handler)
		if err != nil {
			errorType := ErrorTypeHandler
			if strings.HasPrefix(err.Error(), ErrorTypePanic+":") {
				errorType = ErrorTypePanic
			}
			if errors.Is(callCtx.Err(), context.Canceled) {
				errorType = ErrorTypeCanceled
			} else if errors.Is(callCtx.Err(), context.DeadlineExceeded) {
				errorType = ErrorTypeTimeout
			}
			return mcp.NewToolResultError(errorType + ": " + err.Error()), nil
		}

		// The handler itself may have observed cancellation after returning a
		// result (e.g. context-aware HTTP client unwinding). Surface that as a
		// canceled error instead of a misleading success.
		if callCtx.Err() != nil && (toolResult == nil || toolResult.IsError) {
			errorType := ErrorTypeCanceled
			if errors.Is(callCtx.Err(), context.DeadlineExceeded) {
				errorType = ErrorTypeTimeout
			}
			return mcp.NewToolResultError(errorType + ": request " + errorType + " before completion"), nil
		}

		return toolResult, nil
	}
}
