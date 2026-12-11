// Package internalapi exposes the postsvc-only capabilities that have no
// Kitex IDL method — idempotent bulk imports and the reanalysis job
// lifecycle — over a small loopback HTTP server.
//
// It binds 127.0.0.1 only and carries no authentication: it is a
// process-to-process interface on the same host (the gateway dials it),
// not a public surface. Keeping it plain HTTP avoids regenerating the
// vendored Kitex stubs (the codegen toolchain isn't available offline)
// while still giving the two-process deployment a real network boundary
// that acceptance tests can exercise with genuine HTTP calls.
package internalapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	apperrors "Post_Analyzer_Webserver/internal/errors"
	"Post_Analyzer_Webserver/internal/jobs"
	"Post_Analyzer_Webserver/internal/logger"
	"Post_Analyzer_Webserver/internal/models"
	"Post_Analyzer_Webserver/internal/service"
)

// Server wires the internal endpoints over a post service and job service.
type Server struct {
	posts *service.PostService
	jobs  *jobs.Service
	mux   *http.ServeMux
}

// NewServer builds the internal HTTP handler.
func NewServer(posts *service.PostService, jobSvc *jobs.Service) *Server {
	s := &Server{posts: posts, jobs: jobSvc, mux: http.NewServeMux()}
	s.routes()
	return s
}

func (s *Server) routes() {
	s.mux.HandleFunc("POST /internal/v1/bulk-imports", s.bulkImport)
	s.mux.HandleFunc("POST /internal/v1/reanalysis/jobs", s.submitJob)
	s.mux.HandleFunc("GET /internal/v1/reanalysis/jobs", s.listJobs)
	s.mux.HandleFunc("GET /internal/v1/reanalysis/jobs/{id}", s.getJob)
	s.mux.HandleFunc("GET /internal/v1/health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
}

// Handler exposes the routed mux for http.Server.
func (s *Server) Handler() http.Handler { return s.mux }

// bulkRequest is the wire shape for an idempotent bulk import.
type bulkRequest struct {
	RequestID string                    `json:"requestId"`
	Posts     []models.CreatePostRequest `json:"posts"`
}

func (s *Server) bulkImport(w http.ResponseWriter, r *http.Request) {
	// Idempotency-Key header wins (standard HTTP convention); the body
	// field is an accepted alternative for clients that can't set headers.
	var req bulkRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, apperrors.NewValidationError("invalid request body"))
		return
	}
	if key := r.Header.Get("Idempotency-Key"); key != "" {
		req.RequestID = key
	}
	if len(req.Posts) == 0 {
		writeError(w, apperrors.NewValidationError("posts array cannot be empty"))
		return
	}
	if len(req.Posts) > 1000 {
		writeError(w, apperrors.NewValidationError("maximum 1000 posts per bulk request"))
		return
	}

	resp, err := s.posts.BulkCreate(r.Context(), &models.BulkCreateRequest{
		RequestID: req.RequestID,
		Posts:     req.Posts,
	})
	if err != nil {
		writeError(w, err)
		return
	}

	// A replay never performs writes: answer 200 regardless of the
	// original partial-failure outcome, so clients can distinguish
	// "this call changed nothing" from a first execution.
	var status int
	switch {
	case resp.Replayed:
		status = http.StatusOK
	case resp.Failed > 0:
		status = http.StatusMultiStatus
	default:
		status = http.StatusCreated
	}
	writeJSON(w, status, map[string]interface{}{"data": resp})
}

// submitJobRequest is the wire shape for a reanalysis submission.
type submitJobRequest struct {
	RequestID   string `json:"requestId"`
	RequestedBy string `json:"requestedBy"`
}

func (s *Server) submitJob(w http.ResponseWriter, r *http.Request) {
	var req submitJobRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, apperrors.NewValidationError("invalid request body"))
		return
	}
	if key := r.Header.Get("Idempotency-Key"); key != "" {
		req.RequestID = key
	}

	job, replayed, err := s.jobs.Submit(r.Context(), req.RequestID, req.RequestedBy)
	if err != nil {
		writeError(w, apperrors.NewInternalError(err))
		return
	}
	// 202 Accepted for a freshly queued job; 200 OK signals an idempotent
	// replay of an already-known submission.
	status := http.StatusAccepted
	if replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]interface{}{"data": job, "replayed": replayed})
}

func (s *Server) getJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	job, err := s.jobs.GetStatus(r.Context(), id)
	if err != nil {
		if errors.Is(err, jobs.ErrNotFound) {
			writeError(w, apperrors.NewNotFound("Reanalysis job"))
			return
		}
		writeError(w, apperrors.NewInternalError(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"data": job})
}

func (s *Server) listJobs(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	list, err := s.jobs.ListRecent(r.Context(), limit)
	if err != nil {
		writeError(w, apperrors.NewInternalError(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"data": list})
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		logger.Error("internal api: encode failed", "error", err)
	}
}

func writeError(w http.ResponseWriter, err error) {
	appErr, ok := err.(*apperrors.AppError)
	if !ok {
		appErr = apperrors.NewInternalError(err)
	}
	writeJSON(w, appErr.StatusCode, map[string]interface{}{
		"error": map[string]string{"code": appErr.Code, "message": appErr.Message},
	})
}
