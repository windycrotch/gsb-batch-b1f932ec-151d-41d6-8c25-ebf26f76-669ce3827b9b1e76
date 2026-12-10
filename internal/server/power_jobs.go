package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/openchami/magellan/internal/powerjob"
	"github.com/openchami/magellan/pkg/bmc"
	"github.com/openchami/magellan/pkg/service"
	"github.com/stmcginnis/gofish/schemas"
)

// powerActionRequest is the body for POST /v1/power and POST /v1/power/jobs.
// It keeps the original magellan field names (bmc/system/operation/
// resetType/wait/timeoutSeconds) and adds idempotency support.
type powerActionRequest struct {
	BMC    string `json:"bmc"`
	System string `json:"system"`
	// Exactly one of Operation (vendor-neutral, with fallback/escalation) or
	// ResetType (raw Redfish token) must be set.
	Operation string `json:"operation,omitempty"`
	ResetType string `json:"resetType,omitempty"`
	// Wait confirms the operation reached its target power state (operations
	// only; not valid with a raw ResetType). In the job model the confirmation
	// runs inside the job and its outcome becomes the job's terminal state.
	Wait           bool `json:"wait,omitempty"`
	TimeoutSeconds int  `json:"timeoutSeconds,omitempty"`
	// IdempotencyKey deduplicates submissions scoped to (bmc, system). It can
	// also be supplied via the Idempotency-Key / X-Idempotency-Key header.
	IdempotencyKey string `json:"idempotencyKey,omitempty"`
	// IdempotencyKeySnake accepts the common snake_case body spelling too.
	IdempotencyKeySnake string `json:"idempotency_key,omitempty"`
}

// requestIdempotencyKey resolves the idempotency key from body then headers.
func requestIdempotencyKey(r *http.Request, req powerActionRequest) string {
	for _, k := range []string{req.IdempotencyKey, req.IdempotencyKeySnake} {
		if strings.TrimSpace(k) != "" {
			return strings.TrimSpace(k)
		}
	}
	for _, h := range []string{"Idempotency-Key", "X-Idempotency-Key"} {
		if v := strings.TrimSpace(r.Header.Get(h)); v != "" {
			return v
		}
	}
	return ""
}

// parsePowerActionRequest decodes and validates a power action request using
// the same status codes/messages as the legacy endpoint. On failure it writes
// the error response and returns ok=false.
func parsePowerActionRequest(w http.ResponseWriter, r *http.Request) (powerActionRequest, bool) {
	var req powerActionRequest
	if !decodeJSON(w, r, &req) {
		return req, false
	}
	if req.BMC == "" || req.System == "" {
		writeError(w, http.StatusBadRequest, "fields 'bmc' and 'system' are required")
		return req, false
	}
	if (req.Operation == "") == (req.ResetType == "") {
		writeError(w, http.StatusBadRequest, "exactly one of 'operation' or 'resetType' is required")
		return req, false
	}
	if req.ResetType != "" && req.Wait {
		writeError(w, http.StatusBadRequest, "'wait' is only supported with 'operation', not raw 'resetType'")
		return req, false
	}
	if req.Operation != "" && !bmc.KnownOperation(bmc.Operation(req.Operation)) {
		writeError(w, http.StatusBadRequest, "unknown operation; known: "+operationsList())
		return req, false
	}
	if req.TimeoutSeconds < 0 {
		writeError(w, http.StatusBadRequest, "timeoutSeconds must be non-negative")
		return req, false
	}
	return req, true
}

// buildJobRequest maps an HTTP request into the engine's Request shape. The
// insecure flag is resolved from server config plus the per-request override,
// matching the read endpoints.
func buildJobRequest(req powerActionRequest, idemKey string, insecure bool) (powerjob.Request, error) {
	jr := powerjob.Request{
		Target: powerjob.Target{
			BMC:      strings.TrimSpace(req.BMC),
			System:   strings.TrimSpace(req.System),
			Insecure: insecure,
		},
		IdempotencyKey: idemKey,
		Wait:           req.Wait,
	}
	if req.TimeoutSeconds > 0 {
		jr.Timeout = time.Duration(req.TimeoutSeconds) * time.Second
	}
	if req.ResetType != "" {
		jr.Kind = powerjob.KindReset
		jr.ResetType = req.ResetType
		return jr, nil
	}
	op := bmc.Operation(req.Operation)
	if !bmc.KnownOperation(op) {
		return jr, fmt.Errorf("unknown operation; known: %s", operationsList())
	}
	jr.Kind = powerjob.KindOperation
	jr.Operation = string(op)
	return jr, nil
}

// handleCreatePowerJob is the canonical asynchronous job API:
// POST /v1/power/jobs (and POST /v1/jobs). It accepts the job and returns
// the stable job representation immediately (202 for a new job, 200 for an
// idempotent replay). Execution is serialized per target by the manager.
func (s *Server) handleCreatePowerJob(w http.ResponseWriter, r *http.Request) {
	req, ok := parsePowerActionRequest(w, r)
	if !ok {
		return
	}
	idemKey := requestIdempotencyKey(r, req)
	jr, err := buildJobRequest(req, idemKey, s.svc.Insecure || isInsecureRequest(r))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	view, replayed, err := s.Jobs.Submit(r.Context(), jr)
	if err != nil {
		writeJobSubmitError(w, err)
		return
	}
	status := http.StatusAccepted
	if replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, view)
}

// handleGetPowerJob returns a job snapshot by stable identifier:
// GET /v1/power/jobs/{id} and GET /v1/jobs/{id}. Unknown ids are 404;
// evicted (expired) records are 410 with an explicit job_expired code.
func (s *Server) handleGetPowerJob(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "job id is required")
		return
	}
	view, err := s.Jobs.Get(id)
	if err != nil {
		switch {
		case errors.Is(err, powerjob.ErrJobNotFound):
			writeJSON(w, http.StatusNotFound, jobErrorBody(powerjob.CodeJobNotFound,
				"no power job exists with id "+strconv.Quote(id), id))
		case errors.Is(err, powerjob.ErrJobExpired):
			writeJSON(w, http.StatusGone, expiredJobBody(id))
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// handleListPowerJobs returns resident job snapshots (newest first). The
// retention cap means this list never exceeds MaxCompleted terminal records
// plus currently active jobs.
func (s *Server) handleListPowerJobs(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	jobs := s.Jobs.List(limit)
	stats := s.Jobs.Stats()
	writeJSON(w, http.StatusOK, map[string]any{
		"jobs":  jobs,
		"count": len(jobs),
		"stats": stats,
	})
}

// handlePowerAction is the original POST /v1/power entry point. It is now
// backed by the same serial, trackable job manager as /v1/power/jobs, but
// preserves the historical synchronous response contract: the request waits
// for the job's definitive outcome and answers with the legacy payload/status
// codes, while the response additionally carries the stable job id.
//
// This means concurrent calls for one target are still serialized inside the
// manager (later jobs queue); clients that want the async job workflow use
// POST /v1/power/jobs and poll GET /v1/power/jobs/{id}.
func (s *Server) handlePowerAction(w http.ResponseWriter, r *http.Request) {
	req, ok := parsePowerActionRequest(w, r)
	if !ok {
		return
	}
	idemKey := requestIdempotencyKey(r, req)
	jr, err := buildJobRequest(req, idemKey, s.svc.Insecure || isInsecureRequest(r))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	view, _, err := s.Jobs.Submit(r.Context(), jr)
	if err != nil {
		writeJobSubmitError(w, err)
		return
	}

	// Wait for the job's terminal state. The job itself runs under the
	// manager's root context, so an HTTP client disconnect does not cancel a
	// BMC operation that has already been accepted and tracked.
	view, _ = s.Jobs.Wait(r.Context(), view.ID)
	s.writeLegacyPowerOutcome(w, req, view)
}

// writeLegacyPowerOutcome reproduces the pre-job POST /v1/power response
// shapes from the job snapshot.
func (s *Server) writeLegacyPowerOutcome(w http.ResponseWriter, req powerActionRequest, v powerjob.JobView) {
	if !v.Terminal() {
		// The request's wait budget expired while the job is still queued or
		// running; hand back the trackable reference with 202.
		writeJSON(w, http.StatusAccepted, legacyJobReference(req, v))
		return
	}

	switch v.Status {
	case powerjob.StatusFailed:
		if v.ErrorCode == powerjob.CodeUnsupported {
			writeError(w, http.StatusUnprocessableEntity, v.Error)
			return
		}
		writeError(w, http.StatusBadGateway, v.Error)
		return

	case powerjob.StatusUnconfirmed:
		writeJSON(w, http.StatusAccepted, legacyUnconfirmedBody(req, v))
		return

	case powerjob.StatusSucceeded:
		if req.Operation != "" && req.Wait && v.Result != nil {
			st := v.Result.TransitionStatus
			if st == "" {
				st = string(bmc.StatusConfirmed)
			}
			status := http.StatusOK
			if st != string(bmc.StatusConfirmed) {
				status = http.StatusAccepted
			}
			writeJSON(w, status, map[string]any{
				"operation":   req.Operation,
				"status":      st,
				"finalState":  v.Result.FinalState,
				"escalated":   v.Result.Escalated,
				"escalatedTo": v.Result.EscalatedTo,
				"jobId":       v.ID,
				"id":          v.ID,
				"job_id":      v.ID,
			})
			return
		}
		writeJSON(w, http.StatusAccepted, legacyIssuedBody(req, v))
	}
}

// legacyIssuedBody is the historical 202 body for a fire-and-forget action,
// extended with the job identifier.
func legacyIssuedBody(req powerActionRequest, v powerjob.JobView) map[string]any {
	body := map[string]any{
		"issued": true,
		"jobId":  v.ID,
		"id":     v.ID,
		"job_id": v.ID,
		"status": string(v.Status),
	}
	if req.ResetType != "" {
		body["resetType"] = req.ResetType
	} else {
		body["operation"] = req.Operation
	}
	return body
}

// legacyJobReference is returned when the legacy request stops waiting before
// the job finishes.
func legacyJobReference(req powerActionRequest, v powerjob.JobView) map[string]any {
	body := legacyIssuedBody(req, v)
	body["status"] = string(v.Status)
	body["job"] = v
	return body
}

// legacyUnconfirmedBody preserves the historical "issued but not confirmed"
// 202 payload (including the transition vocabulary) and adds the job id.
func legacyUnconfirmedBody(req powerActionRequest, v powerjob.JobView) map[string]any {
	body := legacyIssuedBody(req, v)
	if v.Result != nil && v.Result.TransitionStatus != "" {
		body["status"] = v.Result.TransitionStatus
		body["finalState"] = v.Result.FinalState
		body["escalated"] = v.Result.Escalated
		body["escalatedTo"] = v.Result.EscalatedTo
	} else {
		body["status"] = string(powerjob.StatusUnconfirmed)
		body["reason"] = v.Reason
	}
	body["unconfirmed"] = true
	return body
}

// jobErrorBody builds the JSON error body for job lookup failures.
func jobErrorBody(code, msg, id string) map[string]any {
	return map[string]any{
		"error":  msg,
		"code":   code,
		"jobId":  id,
		"id":     id,
		"job_id": id,
	}
}

// expiredJobBody is the explicit "record expired" response for evicted ids.
// It is deliberately not a 5xx and carries status="expired" so callers can
// distinguish retention expiry from a missing identifier.
func expiredJobBody(id string) map[string]any {
	return map[string]any{
		"error":   "power job record has expired and been evicted from the retention cache",
		"code":    powerjob.CodeJobExpired,
		"jobId":   id,
		"id":      id,
		"job_id":  id,
		"status":  "expired",
		"state":   "expired",
		"expired": true,
	}
}

// writeJobSubmitError maps engine submission errors to HTTP status codes.
func writeJobSubmitError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, powerjob.ErrShuttingDown):
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": "service is shutting down; no new power jobs are accepted",
			"code":  powerjob.CodeShuttingDown,
		})
	case errors.Is(err, powerjob.ErrInvalidRequest):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, powerjob.ErrJobExpired):
		writeJSON(w, http.StatusGone, expiredJobBody(""))
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

// servicePowerExecutor adapts pkg/service.Service to the powerjob.Executor
// interface. It is the only place the job engine touches the BMC stack.
type servicePowerExecutor struct {
	svc *service.Service
}

// Execute runs one power job against the BMC through the shared service core.
func (e *servicePowerExecutor) Execute(ctx context.Context, req powerjob.Request) (*powerjob.Result, error) {
	switch req.Kind {
	case powerjob.KindReset:
		info, err := e.svc.Reset(ctx, req.BMC, req.System, schemas.ResetType(req.ResetType), req.Insecure)
		if err != nil {
			return nil, classifyPowerError(err)
		}
		return &powerjob.Result{Dispatched: true, TaskMonitor: taskMonitorURI(info)}, nil

	case powerjob.KindOperation:
		op := bmc.Operation(req.Operation)
		if req.Wait {
			opts := bmc.DefaultTransitionOptions()
			if req.Timeout > 0 {
				opts.Timeout = req.Timeout
			}
			tr, err := e.svc.PowerTransition(ctx, req.BMC, req.System, op, opts, req.Insecure)
			if err != nil {
				return nil, classifyPowerError(err)
			}
			return &powerjob.Result{
				Dispatched:       true,
				TransitionStatus: string(tr.Status),
				Confirmed:        tr.Confirmed(),
				FinalState:       string(tr.FinalState),
				Escalated:        tr.Escalated,
				EscalatedTo:      string(tr.EscalatedTo),
				TaskMonitor:      taskMonitorURI(tr.Task),
			}, nil
		}
		info, err := e.svc.ResetOperation(ctx, req.BMC, req.System, op, req.Insecure)
		if err != nil {
			return nil, classifyPowerError(err)
		}
		return &powerjob.Result{Dispatched: true, TaskMonitor: taskMonitorURI(info)}, nil

	default:
		return nil, &powerjob.ExecutionError{
			Err:      fmt.Errorf("unknown job kind %q", req.Kind),
			Code:     powerjob.CodeValidation,
			Terminal: powerjob.StatusFailed,
			Reason:   "invalid_request",
		}
	}
}

// taskMonitorURI extracts the task-monitor URI from a gofish handle.
func taskMonitorURI(info *schemas.TaskMonitorInfo) string {
	if info == nil {
		return ""
	}
	return info.TaskMonitor
}

// classifyPowerError maps the BMC error taxonomy onto job terminal outcomes.
//
//   - bmc.ErrUnsupportedOperation is a definitive target mismatch: the job is
//     failed with code unsupported_operation and the manager never retries it.
//   - Deadline/timeout/cancellation/transport-timeout errors are ambiguous
//     (the request may have reached the BMC), so the job ends unconfirmed.
//   - Everything else (authentication, 4xx/5xx, DNS/connection refused) is a
//     definitive failure.
func classifyPowerError(err error) error {
	var unsupported *bmc.ErrUnsupportedOperation
	if errors.As(err, &unsupported) {
		return &powerjob.ExecutionError{
			Err:      err,
			Code:     powerjob.CodeUnsupported,
			Terminal: powerjob.StatusFailed,
			Reason:   powerjob.ReasonUnsupportedOperation,
		}
	}
	if isAmbiguousDispatchError(err) {
		return &powerjob.ExecutionError{
			Err:      err,
			Code:     powerjob.CodeTimeout,
			Terminal: powerjob.StatusUnconfirmed,
			Reason:   powerjob.ReasonTimeout,
		}
	}
	return &powerjob.ExecutionError{
		Err:      err,
		Code:     powerjob.CodeBMCError,
		Terminal: powerjob.StatusFailed,
		Reason:   powerjob.ReasonExecutionError,
	}
}

// isAmbiguousDispatchError reports errors that may mean the BMC received and
// acted on the request but the response was not observed in time.
func isAmbiguousDispatchError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, frag := range []string{
		"context deadline exceeded",
		"deadline exceeded",
		"client.timeout exceeded",
		"i/o timeout",
		"timeout while",
		"timed out",
		"context canceled",
		"connection reset by peer",
		"eof",
	} {
		if strings.Contains(msg, frag) {
			return true
		}
	}
	return false
}
