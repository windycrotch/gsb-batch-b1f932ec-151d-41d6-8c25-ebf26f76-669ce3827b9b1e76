package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/attisvalentin/supacraft/internal/middleware"
	"github.com/attisvalentin/supacraft/internal/pipeline"
	"github.com/attisvalentin/supacraft/internal/tenant"
)

// HandleFunction handles requests to pipeline function routes under /fn/*.
func HandleFunction(pool *tenant.PoolManager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cfg := middleware.TenantFromContext(r.Context())

		matchedFuncID, matchedFunc, pathParams := pipeline.MatchFunction(cfg.Functions, r.Method, r.URL.EscapedPath())
		if matchedFunc == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}

		claims, ok := authorize(w, r, cfg, pool, matchedFunc.Route.AuthRequired, matchedFunc.Route.Roles)
		if !ok {
			return
		}

		// Get DB pool
		dbPool, err := pool.GetPool(r.Context(), cfg)
		if err != nil {
			writeErrorJSON(w, r, http.StatusInternalServerError, fmt.Sprintf("database connection failed: %v", err))
			return
		}

		// Build initial pipeline context
		loc := tenant.LoadTimezone(cfg.APISettings.Timezone)
		pCtx := pipeline.NewPipelineContext()
		pipeline.InitializeBuiltins(pCtx, loc)

		// Auth context
		if claims != nil {
			pCtx.Set("auth", map[string]any{
				"user_id": claims.UserID,
				"email":   claims.Email,
				"role":    claims.Role,
			})
		}

		if len(pathParams) > 0 {
			params := make(map[string]any, len(pathParams))
			for k, v := range pathParams {
				params[k] = v
			}
			pCtx.Set("params", params)
		}

		// Request body (for POST/PUT/PATCH)
		var body map[string]any
		if r.Body != nil && r.Method != http.MethodGet && r.Method != http.MethodHead {
			dec := json.NewDecoder(r.Body)
			err := dec.Decode(&body)
			if err == nil {
				// The body must be exactly one JSON object.
				if extra := dec.Decode(&struct{}{}); !errors.Is(extra, io.EOF) {
					err = extra
					if err == nil {
						err = errors.New("trailing data after JSON body")
					}
				}
			}
			var tooLarge *http.MaxBytesError
			switch {
			case err == nil:
				pCtx.Set("request", body)
			case errors.As(err, &tooLarge):
				writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
				return
			case !errors.Is(err, io.EOF):
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
				return
			}
		}

		// Query params — merge url_params defaults with actual request values
		queryParams := make(map[string]any)
		if len(matchedFunc.Route.URLParams) > 0 {
			// Start with defaults from function config
			for k, def := range matchedFunc.Route.URLParams {
				queryParams[k] = def
			}
			// Override with actual request values (only for declared keys)
			for k := range matchedFunc.Route.URLParams {
				if v := r.URL.Query().Get(k); v != "" {
					queryParams[k] = v
				}
			}
		} else {
			// Backward compat: inject all URL query params for functions without url_params
			queryParams = allQueryParams(r)
		}
		if input := matchedFunc.Route.Input; len(input) > 0 {
			fromQuery := r.Method == http.MethodGet
			data := body
			if fromQuery {
				data = allQueryParams(r)
				for k, def := range matchedFunc.Route.URLParams {
					if v, sent := data[k]; (!sent || v == "") && def != "" {
						data[k] = def
					}
				}
			}
			clean, fieldErrs := pipeline.ValidateInput(input, data, fromQuery)
			if fieldErrs != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid input", "fields": fieldErrs})
				return
			}
			if fromQuery {
				queryParams = clean
			} else {
				pCtx.Set("request", clean)
			}
		}
		if len(queryParams) > 0 {
			pCtx.Set("query", queryParams)
		}

		// Env variables from api_settings
		if len(cfg.APISettings.Env) > 0 {
			pCtx.Set("env", map[string]string(cfg.APISettings.Env))
		}

		// Build step deps
		deps := &pipeline.StepDeps{
			DBPool:            dbPool,
			Schema:            &cfg.Schema,
			Config:            cfg,
			Claims:            claims,
			BypassSchemaFlags: matchedFunc.BypassSchemaFlags,
			ResponseWriter:    w,
			MaxDepth:          pipeline.MaxCallDepth,
			CurrentDepth:      0,
			Functions:         cfg.Functions,
			FunctionID:        matchedFuncID,
			FunctionName:      matchedFunc.Name,
			Timezone:          loc,
		}

		// Every request is one recoverable execution unit: all its writes
		// share a transaction that commits only when the whole function
		// succeeds, and rolls back (with an explicit warning) otherwise.
		execCtx, cancel := context.WithTimeout(
			pipeline.WithUnit(r.Context(), dbPool), pipeline.DefaultTimeout)
		defer cancel()

		err = pipeline.Execute(execCtx, matchedFunc.Steps, pCtx, deps)
		if errors.Is(err, pipeline.ErrResponseSent) {
			// The response step already committed the unit before writing.
			return
		}
		// Close the unit: commit on success, rollback on failure, turning
		// a failed rollback into an explicit "data may be partial" error.
		err = pipeline.UnitFrom(execCtx).Finalize(execCtx, err)
		// Classified failures (partial effects, timeouts, rollback
		// failures) take precedence over the bare fail-step response so
		// the caller always learns the true state of its request.
		if code, body, ok := classifyPipelineError(r, err); ok {
			writeJSON(w, code, body)
			return
		}
		var varFail *pipeline.FailError
		if errors.As(err, &varFail) {
			out := map[string]any{}
			for k, v := range varFail.Data {
				out[k] = v
			}
			out["error"] = varFail.Message
			writeJSON(w, varFail.Status, out)
			return
		}
		if err != nil {
			writeErrorJSON(w, r, http.StatusInternalServerError, fmt.Sprintf("pipeline execution failed: %v", err))
			return
		}

		// No response step was executed
		w.WriteHeader(http.StatusNoContent)
	}
}

// classifyPipelineError maps the pipeline's typed failure classes onto
// stable HTTP responses. The second return is false for ordinary
// internal errors, which keep the generic 500 path.
func classifyPipelineError(r *http.Request, err error) (int, map[string]any, bool) {
	var rb *pipeline.RollbackError
	if errors.As(err, &rb) {
		// The request may have left partial writes: say so explicitly and
		// log the full detail; never present this as a clean failure.
		logError(r, http.StatusInternalServerError, fmt.Sprintf("pipeline cleanup failure: %v", err))
		if rb.Phase == "commit" {
			return http.StatusInternalServerError, map[string]any{
				"error":          "request could not be committed; some database writes may be partially applied",
				"code":           pipeline.CodeCommitFailed,
				"partial_writes": true,
			}, true
		}
		return http.StatusInternalServerError, map[string]any{
			"error":          "request failed and the rollback also failed; some database writes may be partially applied",
			"code":           pipeline.CodeRollbackFailed,
			"partial_writes": true,
		}, true
	}
	var pe *pipeline.PartialEffectsError
	if errors.As(err, &pe) {
		logError(r, http.StatusInternalServerError, fmt.Sprintf("pipeline partial effects: %v", err))
		// Preserve the underlying failure's status when it is a fail step.
		status := http.StatusInternalServerError
		var fail *pipeline.FailError
		if errors.As(err, &fail) {
			status = fail.Status
		}
		body := map[string]any{
			"error":                "request failed; database writes were rolled back, but some external effects already completed",
			"code":                 pipeline.CodePartialEffects,
			"partial_effects":      pe.Effects,
			"database_rolled_back": true,
		}
		if fail != nil {
			body["error"] = fail.Message
			for k, v := range fail.Data {
				body[k] = v
			}
		}
		return status, body, true
	}
	var to *pipeline.StepTimeoutError
	if errors.As(err, &to) {
		logError(r, http.StatusGatewayTimeout, err.Error())
		return http.StatusGatewayTimeout, map[string]any{
			"error": to.Error(),
			"code":  pipeline.CodeStepTimeout,
		}, true
	}
	var canceled *pipeline.CanceledError
	if errors.As(err, &canceled) {
		// Client went away; the unit has been rolled back. The response
		// is best-effort since nobody may be reading it.
		logError(r, 499, err.Error())
		return 499, map[string]any{
			"error": "request canceled; any database writes were rolled back",
			"code":  pipeline.CodeRequestCanceled,
		}, true
	}
	return 0, nil, false
}

// allQueryParams returns the query string as a map; repeated keys become arrays.
func allQueryParams(r *http.Request) map[string]any {
	out := make(map[string]any)
	for key, values := range r.URL.Query() {
		if len(values) == 1 {
			out[key] = values[0]
		} else {
			anyValues := make([]any, len(values))
			for i, v := range values {
				anyValues[i] = v
			}
			out[key] = anyValues
		}
	}
	return out
}
