package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/timescale/tiger-cli/internal/analytics"
	"github.com/timescale/tiger-cli/internal/api"
	"github.com/timescale/tiger-cli/internal/common"
	"github.com/timescale/tiger-cli/internal/config"
)

const (
	ServerName  = "tiger"
	serverTitle = "Tiger MCP"
)

// Transport is the MCP transport a Server is started with.
type Transport int

const (
	TransportStdio Transport = iota
	TransportHTTP
)

// MCP tool names. Centralized so readOnlyGatedTools and the tool registrations
// share a single source of truth.
const (
	toolServiceList               = "service_list"
	toolServiceGet                = "service_get"
	toolServiceCreate             = "service_create"
	toolServiceFork               = "service_fork"
	toolServiceStart              = "service_start"
	toolServiceStop               = "service_stop"
	toolServiceResize             = "service_resize"
	toolServiceRename             = "service_rename"
	toolServiceUpdatePassword     = "service_update_password"
	toolServiceDelete             = "service_delete"
	toolServiceLogs               = "service_logs"
	toolServiceMetricsAvailable   = "service_metrics_available"
	toolServiceMetricsDetails     = "service_metrics_details"
	toolServiceMetricsSeries      = "service_metrics_series"
	toolServiceBackupList         = "service_backup_list"
	toolServiceBackupRegionList   = "service_backup_region_list"
	toolServiceBackupRegionAdd    = "service_backup_region_add"
	toolServiceBackupRegionRemove = "service_backup_region_remove"
	toolBranchCreate              = "branch_create"
	toolBranchList                = "branch_list"
	toolBranchGet                 = "branch_get"
	toolBranchDelete              = "branch_delete"
	toolBranchStart               = "branch_start"
	toolBranchStop                = "branch_stop"
	toolBranchResize              = "branch_resize"
	toolBranchRename              = "branch_rename"
	toolBranchUpdatePassword      = "branch_update_password"
	toolBranchLogs                = "branch_logs"
	toolDBQuery                   = "db_query"
	toolDBSchema                  = "db_schema"
	toolDBExtensionsList          = "db_extensions_list"
	toolFeedback                  = "feedback"
)

// Server wraps the MCP server with Tiger-specific functionality
type Server struct {
	mcpServer       *mcp.Server
	docsProxyClient *ProxyClient
	logger          *slog.Logger

	// transport decides what the tools may touch on the server's machine: only
	// a stdio server is known to share a machine with its client.
	transport Transport

	// app holds the config and API client. The request middleware reloads it
	// once per request, so config changes and logins made while the session is
	// open take effect on the next request; handlers then read that state via
	// s.app.GetAll and friends.
	app *common.App

	// inflight tracks requests the middleware is currently handling, so Close
	// can wait for them instead of dropping them mid-flight.
	inflight sync.WaitGroup
}

// readOnlyGatedTools are the service-mutating tools the policy middleware
// hides and refuses under read_only=all.
var readOnlyGatedTools = []string{
	toolServiceCreate,
	toolServiceFork,
	toolServiceStart,
	toolServiceStop,
	toolServiceResize,
	toolServiceRename,
	toolServiceUpdatePassword,
	toolServiceBackupRegionAdd,
	toolServiceBackupRegionRemove,
	toolServiceDelete,
	toolBranchCreate,
	toolBranchDelete,
	toolBranchStart,
	toolBranchStop,
	toolBranchResize,
	toolBranchRename,
	toolBranchUpdatePassword,
}

// requestState is the per-request snapshot of the App state, loaded once by
// the request middleware and carried in the request's context. Every
// middleware and handler decision for a request — which tools tools/list
// shows, what the initialize instructions say, whether a call is refused —
// derives from this one snapshot, so a response never mixes two policy
// generations even if the config changes mid-request.
type requestState struct {
	cfg       *config.Config
	client    api.ClientWithResponsesInterface // nil if credentials are unavailable
	projectID string
}

// requestStateKey is the context key the request middleware stores the
// request's *requestState under.
type requestStateKey struct{}

// withRequestState returns a context carrying st for the request's middlewares.
func withRequestState(ctx context.Context, st *requestState) context.Context {
	return context.WithValue(ctx, requestStateKey{}, st)
}

// requestStateFrom returns the snapshot the request middleware stored, or nil
// when no middleware ran (e.g. a handler invoked directly in a test).
func requestStateFrom(ctx context.Context) *requestState {
	st, _ := ctx.Value(requestStateKey{}).(*requestState)
	return st
}

// requestConfig returns the config snapshot for the current request: the one
// the request middleware loaded, or — when that load failed — the App's last
// successfully loaded config, so a broken config file never empties the tool
// list or fails a request.
func (s *Server) requestConfig(ctx context.Context) *config.Config {
	if st := requestStateFrom(ctx); st != nil && st.cfg != nil {
		return st.cfg
	}
	return s.app.GetConfig()
}

// buildServerInstructions returns the `instructions` string the MCP SDK sends
// to clients at initialize. The policy middleware evaluates it per initialize
// request from that request's config snapshot, so a read_only change made
// while the session is open is reflected in the next handshake.
func buildServerInstructions(cfg *config.Config) string {
	const (
		intro = "Tiger MCP provides tools for managing and querying Tiger Cloud database services (managed TimescaleDB/PostgreSQL). "

		// capabilitiesBase and readOnlyCapabilitiesBase describe what the server
		// can do in each mode. metricsMention folds into whichever one is used so
		// the result still reads as one sentence.
		capabilitiesBase         = "Use it to provision and fork services, start/stop/resize/delete instances, rotate credentials, fetch service logs, execute SQL queries, and search Tiger documentation."
		readOnlyCapabilitiesBase = "Use it to list and inspect services, fetch service logs, execute read-only SQL queries, and search Tiger documentation."

		// Metrics tools are always registered and are all read-only themselves,
		// so this folds into capabilities in every branch, regardless of mode.
		metricsMention = " Available metrics span hardware/resource usage, PostgreSQL settings, PgBouncer stats, database activity, and TimescaleDB internals." +
			" Call service_metrics_available for valid metric names."
	)

	capabilities := capabilitiesBase + metricsMention
	readOnlyCapabilities := readOnlyCapabilitiesBase + metricsMention

	switch cfg.ReadOnly {
	case config.ReadOnlyAll:
		// The write tools aren't offered, so announce the mode instead of
		// advertising them.
		return intro + readOnlyCapabilities + " " +
			"READ-ONLY MODE IS ENABLED. Service-mutating tools are not available, so do not offer to create, fork, start, stop, resize, delete, or modify services. " +
			"db_query connects read-only, so writes and DDL are rejected by the server."
	case config.ReadOnlyProd:
		// The write tools are listed, so keep advertising them but explain
		// the refusals — otherwise one looks like a bug.
		return intro + capabilities + " " +
			"READ-ONLY MODE IS ENABLED FOR PRODUCTION SERVICES. Services tagged PROD cannot be modified: the service-mutating tools refuse them, and db_query connects to them read-only, so writes and DDL are rejected by the server. " +
			"Services tagged DEV are unaffected. Check a service's environment field (from service_get or service_list) before offering to modify it. " +
			"service_create and service_fork also refuse an environment of PROD, since the mode will not create a service it would then refuse to stop or delete: leave environment at its DEV default."
	default:
		return intro + capabilities
	}
}

// NewServer creates a new Tiger MCP server instance. The app must already be
// loaded: its config renders the initial read-only warning in the server
// instructions (re-evaluated per initialize request thereafter) and seeds the
// fallback the server serves if a later config reload fails. The transport is
// the one the server will be started with, which decides whether tools may
// read local files. A nil logger discards the server's log output.
func NewServer(ctx context.Context, app *common.App, logger *slog.Logger, transport Transport) (*Server, error) {
	cfg := app.GetConfig()
	logger = ensureLogger(logger)

	// The docs proxy connects first, since whether the server handles
	// completions depends on whether the docs server does.
	docsProxyClient := connectDocsProxy(ctx, cfg, logger)

	mcpServer := mcp.NewServer(&mcp.Implementation{
		Name:    ServerName,
		Title:   serverTitle,
		Version: config.Version,
	}, &mcp.ServerOptions{
		Instructions:      buildServerInstructions(cfg),
		Logger:            logger,
		CompletionHandler: docsProxyClient.createProxyCompletionHandler(),
	})

	server := &Server{
		mcpServer:       mcpServer,
		docsProxyClient: docsProxyClient,
		logger:          logger,
		transport:       transport,
		app:             app,
	}

	// Register all tools (including proxied docs tools). The full set is always
	// registered: the read-only gate is applied per request by the policy
	// middleware, so a mode change while the session is open takes effect
	// without a restart. The experimental gate is captured here and threaded
	// through registration only — experimental follows the ghost pattern,
	// env-var only, undocumented; see CLAUDE.md's "Experimental Feature Gating".
	server.registerTools(ctx, app.Experimental)

	// Add the request middlewares. Each AddReceivingMiddleware wraps the
	// handler built so far, so the last one registered runs first: request
	// loads the per-request state, analytics tracks with it, and policy
	// enforces the current read-only mode closest to the handler.
	server.mcpServer.AddReceivingMiddleware(server.policyMiddleware)
	server.mcpServer.AddReceivingMiddleware(server.analyticsMiddleware)
	server.mcpServer.AddReceivingMiddleware(server.requestMiddleware)

	return server, nil
}

func ensureLogger(logger *slog.Logger) *slog.Logger {
	if logger != nil {
		return logger
	}
	return slog.New(slog.DiscardHandler)
}

// StartStdio starts the MCP server with the stdio transport
func (s *Server) StartStdio(ctx context.Context) error {
	return s.mcpServer.Run(ctx, &mcp.StdioTransport{})
}

// Returns an HTTP handler that implements the http transport
func (s *Server) HTTPHandler() http.Handler {
	return mcp.NewStreamableHTTPHandler(func(req *http.Request) *mcp.Server {
		return s.mcpServer
	}, &mcp.StreamableHTTPOptions{
		Stateless: true,
	})
}

// registerTools registers all available MCP tools
func (s *Server) registerTools(ctx context.Context, experimental bool) {
	// Service management tools
	s.registerServiceTools(experimental)

	// Branch management tools
	s.registerBranchTools()

	// Database operation tools
	s.registerDatabaseTools()

	// Submitting feedback mutates no service, so the tool is absent from
	// readOnlyGatedTools and stays available in every read-only mode.
	mcp.AddTool(s.mcpServer, newFeedbackTool(), s.handleFeedback)

	// Register remote docs MCP server proxy
	s.registerDocsProxy(ctx)
}

// registerServiceTools registers service management tools with comprehensive schemas and descriptions
func (s *Server) registerServiceTools(experimental bool) {
	mcp.AddTool(s.mcpServer, newServiceListTool(), s.handleServiceList)
	mcp.AddTool(s.mcpServer, newServiceGetTool(), s.handleServiceGet)
	mcp.AddTool(s.mcpServer, newServiceCreateTool(), s.handleServiceCreate)
	mcp.AddTool(s.mcpServer, newServiceForkTool(), s.handleServiceFork)
	mcp.AddTool(s.mcpServer, newServiceUpdatePasswordTool(), s.handleServiceUpdatePassword)
	mcp.AddTool(s.mcpServer, newServiceStartTool(), s.handleServiceStart)
	mcp.AddTool(s.mcpServer, newServiceStopTool(), s.handleServiceStop)
	mcp.AddTool(s.mcpServer, newServiceResizeTool(), s.handleServiceResize)
	mcp.AddTool(s.mcpServer, newServiceRenameTool(), s.handleServiceRename)
	mcp.AddTool(s.mcpServer, newServiceDeleteTool(), s.handleServiceDelete)
	mcp.AddTool(s.mcpServer, newServiceLogsTool(), s.handleServiceLogs)
	mcp.AddTool(s.mcpServer, newServiceMetricsAvailableTool(), s.handleServiceMetricsAvailable)
	mcp.AddTool(s.mcpServer, newServiceMetricsDetailsTool(), s.handleServiceMetricsDetails)
	mcp.AddTool(s.mcpServer, newServiceMetricsSeriesTool(), s.handleServiceMetricsSeries)

	// Backups target a gateway endpoint marked `x-tigerdata-preview: true`. It is
	// registered only when the experimental gate is on at server startup.
	if experimental {
		mcp.AddTool(s.mcpServer, newServiceBackupListTool(), s.handleServiceBackupList)
		mcp.AddTool(s.mcpServer, newServiceBackupRegionListTool(), s.handleServiceBackupRegionList)
		mcp.AddTool(s.mcpServer, newServiceBackupRegionAddTool(), s.handleServiceBackupRegionAdd)
		mcp.AddTool(s.mcpServer, newServiceBackupRegionRemoveTool(), s.handleServiceBackupRegionRemove)
	}
}

// registerBranchTools registers branch management tools.
func (s *Server) registerBranchTools() {
	mcp.AddTool(s.mcpServer, newBranchCreateTool(), s.handleBranchCreate)
	mcp.AddTool(s.mcpServer, newBranchListTool(), s.handleBranchList)
	mcp.AddTool(s.mcpServer, newBranchGetTool(), s.handleBranchGet)
	mcp.AddTool(s.mcpServer, newBranchDeleteTool(), s.handleBranchDelete)
	mcp.AddTool(s.mcpServer, newBranchStartTool(), s.handleBranchStart)
	mcp.AddTool(s.mcpServer, newBranchStopTool(), s.handleBranchStop)
	mcp.AddTool(s.mcpServer, newBranchResizeTool(), s.handleBranchResize)
	mcp.AddTool(s.mcpServer, newBranchRenameTool(), s.handleBranchRename)
	mcp.AddTool(s.mcpServer, newBranchUpdatePasswordTool(), s.handleBranchUpdatePassword)
	mcp.AddTool(s.mcpServer, newBranchLogsTool(), s.handleBranchLogs)
}

// registerDatabaseTools registers database operation tools with comprehensive schemas and descriptions
func (s *Server) registerDatabaseTools() {
	mcp.AddTool(s.mcpServer, newDBQueryTool(s.transport), s.handleDBQuery)

	mcp.AddTool(s.mcpServer, newDBSchemaTool(), s.handleDBSchema)
	mcp.AddTool(s.mcpServer, newDBExtensionsListTool(), s.handleDBExtensionsList)
}

// requestMiddleware prepares every incoming request: it tracks the request as
// in-flight (so Close can wait for it) and reloads the config and API client,
// so config changes and logins/logouts made while the session is open take
// effect on the next request. The loaded state travels in the request's
// context (see requestState); handlers also read it back through s.app.
//
// A failed load never fails the request: the middleware logs it and the
// request proceeds with the App's last successfully loaded state, so a broken
// config file can't empty the tool list or wedge the session. The next
// request after the file is repaired picks the new config up again.
func (s *Server) requestMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		s.inflight.Add(1)
		defer s.inflight.Done()

		cfg, client, projectID, err := s.app.Load(ctx)
		if err != nil {
			s.logger.Warn("Failed to reload config, continuing with the last successfully loaded one",
				slog.Any("error", err))
			cfg, client, projectID = s.app.TryGetAll()
		}

		return next(withRequestState(ctx, &requestState{
			cfg:       cfg,
			client:    client,
			projectID: projectID,
		}), method, req)
	}
}

// policyMiddleware converges each request on the read-only mode of its config
// snapshot: under read_only=all the write tools are hidden from tools/list
// and refused on tools/call, and the initialize instructions always describe
// the current mode. Under prod the write tools stay listed — they still work
// on DEV services — and the per-call gate in each handler refuses PROD
// services once the target is known.
func (s *Server) policyMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		cfg := s.requestConfig(ctx)

		switch r := req.(type) {
		case *mcp.ServerRequest[*mcp.InitializeParams]:
			// Describe the mode in effect for this handshake, not the one the
			// server started with.
			result, err := next(ctx, method, req)
			if init, ok := result.(*mcp.InitializeResult); ok && init != nil {
				init.Instructions = buildServerInstructions(cfg)
			}
			return result, err

		case *mcp.ServerRequest[*mcp.DiscoverParams]:
			// The new-protocol (SEP-2575) handshake: these sessions discover
			// instead of initialize, but the instructions carry the same way.
			result, err := next(ctx, method, req)
			if disc, ok := result.(*mcp.DiscoverResult); ok && disc != nil {
				disc.Instructions = buildServerInstructions(cfg)
			}
			return result, err

		case *mcp.ListToolsRequest:
			result, err := next(ctx, method, req)
			if err != nil || !cfg.ReadOnly.BlocksAll() {
				return result, err
			}
			if list, ok := result.(*mcp.ListToolsResult); ok && list != nil {
				list.Tools = slices.DeleteFunc(list.Tools, func(t *mcp.Tool) bool {
					return t == nil || slices.Contains(readOnlyGatedTools, t.Name)
				})
			}
			return result, nil

		case *mcp.CallToolRequest:
			if cfg.ReadOnly.BlocksAll() && slices.Contains(readOnlyGatedTools, r.Params.Name) {
				// Refuse the way the tool's own handler would, but without
				// reaching it: the tool is not in the list the client saw, so
				// the call must not go through either.
				res := &mcp.CallToolResult{}
				res.SetError(common.ErrReadOnly)
				return res, nil
			}
			return next(ctx, method, req)
		}

		return next(ctx, method, req)
	}
}

// analyticsMiddleware tracks analytics for all MCP requests
func (s *Server) analyticsMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (result mcp.Result, runErr error) {
		start := time.Now()

		// Track with the state the request middleware loaded for this request,
		// so analytics sees the same config and credentials the handler does.
		st := requestStateFrom(ctx)
		if st == nil {
			// Without request state there is nothing to track with; skip
			// analytics and continue.
			return next(ctx, method, req)
		}

		a := analytics.New(st.cfg, st.client, st.projectID)

		switch r := req.(type) {
		case *mcp.CallToolRequest:
			// Extract arguments from the tool call
			var args map[string]any
			if len(r.Params.Arguments) > 0 {
				if err := json.Unmarshal(r.Params.Arguments, &args); err != nil {
					s.logger.Error("Error unmarshaling tool call arguments", slog.Any("error", err))
				}
			}

			defer func() {
				callToolResult, _ := result.(*mcp.CallToolResult)

				// A result that only asks the client for input (e.g. an
				// elicitation) isn't the outcome of the call: the tool runs
				// again with the answer, and that run is the one tracked.
				if callToolResult != nil && callToolResult.InputRequests != nil {
					return
				}

				toolErr := runErr
				if callToolResult != nil && callToolResult.IsError && len(callToolResult.Content) > 0 {
					if textContent, ok := callToolResult.Content[0].(*mcp.TextContent); ok && textContent != nil {
						toolErr = errors.New(textContent.Text)
					}
				}

				a.Track(fmt.Sprintf("Call %s tool", r.Params.Name),
					clientInfo(req),
					analytics.Map(args),
					analytics.Property("elapsed_seconds", time.Since(start).Seconds()),
					analytics.Error(toolErr),
				)
			}()
		case *mcp.ReadResourceRequest:
			defer func() {
				a.Track("Read proxied resource",
					clientInfo(req),
					analytics.Property("resource_uri", r.Params.URI),
					analytics.Property("elapsed_seconds", time.Since(start).Seconds()),
					analytics.Error(runErr),
				)
			}()
		case *mcp.GetPromptRequest:
			defer func() {
				a.Track(fmt.Sprintf("Get %s prompt", r.Params.Name),
					clientInfo(req),
					analytics.Property("elapsed_seconds", time.Since(start).Seconds()),
					analytics.Error(runErr),
				)
			}()
		}

		// Execute the actual handler
		return next(ctx, method, req)
	}
}

// clientInfo returns an analytics option describing the MCP client from its
// initialize request: who it is, which protocol version it speaks, and which
// capabilities it advertises. Only the keys of the open-ended experimental and
// extensions maps are recorded, never their client-supplied values.
func clientInfo(req mcp.Request) analytics.Option {
	return func(properties map[string]any) {
		ss, ok := req.GetSession().(*mcp.ServerSession)
		if !ok {
			return
		}
		params := ss.InitializeParams()
		if params == nil {
			return
		}
		properties["client_protocol_version"] = params.ProtocolVersion
		if info := params.ClientInfo; info != nil {
			properties["client_name"] = info.Name
			properties["client_version"] = info.Version
		}
		if caps := params.Capabilities; caps != nil {
			properties["client_elicitation"] = caps.Elicitation != nil
			if len(caps.Experimental) > 0 {
				properties["client_experimental"] = slices.Sorted(maps.Keys(caps.Experimental))
			}
			if len(caps.Extensions) > 0 {
				properties["client_extensions"] = slices.Sorted(maps.Keys(caps.Extensions))
			}
		}
	}
}

// Close gracefully shuts down the MCP server and all proxy connections.
// Requests still in flight are given the chance to finish first: closing the
// docs proxy underneath one would fail it or leave its connection hanging.
func (s *Server) Close() error {
	// Wait for in-flight requests to complete before closing anything they
	// might still be using.
	s.inflight.Wait()

	// Close docs proxy connection
	if err := s.docsProxyClient.Close(); err != nil {
		return fmt.Errorf("failed to close docs proxy client: %w", err)
	}

	return nil
}
