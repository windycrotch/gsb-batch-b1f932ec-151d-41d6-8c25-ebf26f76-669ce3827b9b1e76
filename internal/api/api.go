package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"Post_Analyzer_Webserver/config"
	"Post_Analyzer_Webserver/internal/errors"
	"Post_Analyzer_Webserver/internal/export"
	"Post_Analyzer_Webserver/internal/logger"
	"Post_Analyzer_Webserver/internal/localapi"
	"Post_Analyzer_Webserver/internal/messaging/rabbitmq"
	"Post_Analyzer_Webserver/internal/middleware"
	"Post_Analyzer_Webserver/internal/ml/triton"
	"Post_Analyzer_Webserver/internal/models"
	"Post_Analyzer_Webserver/internal/objectstore"
	"Post_Analyzer_Webserver/internal/rpcclient"
)

// API handles REST API endpoints. It talks to the post-analysis and auth
// RPC services (postsvc, authsvc) via the rpcclient package rather than
// embedding business logic in-process.
//
// Two capabilities — idempotent bulk imports and the reanalysis job
// lifecycle — have no Kitex IDL method, so they go through internal
// (postsvc's loopback HTTP API) instead. It may be nil in tests that only
// exercise the other routes.
type API struct {
	postService rpcclient.PostClient
	authService rpcclient.AuthClient
	internal    *localapi.Client // optional: nil disables bulk-import/reanalysis job routes
	rabbitmq    *rabbitmq.Client // legacy: retained for the old queue path
	objects     *objectstore.Store // optional: nil disables export persistence/listing
	triton      *triton.Client     // optional: nil disables ClassifySentiment
	cfg         *config.Config     // for GET /api/v1/admin/status feature-flag reporting
	startTime   time.Time
}

// NewAPI creates a new API handler. rmq/objects/tritonClient may be nil
// when the corresponding broker/store/model isn't enabled; the affected
// endpoints then return 503 instead of failing gateway startup.
func NewAPI(postService rpcclient.PostClient, authService rpcclient.AuthClient, internalClient *localapi.Client, rmq *rabbitmq.Client, objects *objectstore.Store, tritonClient *triton.Client, cfg *config.Config) *API {
	return &API{
		postService: postService,
		authService: authService,
		internal:    internalClient,
		rabbitmq:    rmq,
		triton:      tritonClient,
		objects:     objects,
		cfg:         cfg,
		startTime:   time.Now(),
	}
}

// Login handles POST /api/v1/auth/login, exchanging credentials for a JWT
// issued by authsvc.
func (a *API) Login(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		a.respondError(w, r, errors.NewValidationError("invalid request body"))
		return
	}

	token, subj, err := a.authService.Login(ctx, req.Username, req.Password)
	if err != nil {
		// authsvc distinguishes "wrong credentials" (401, safe to show
		// verbatim) from "authsvc unreachable" (503, generic message) —
		// respondError's *errors.AppError type switch preserves that
		// instead of flattening every login failure into one message.
		a.respondError(w, r, err)
		return
	}

	a.respondJSON(w, http.StatusOK, map[string]interface{}{
		"data": map[string]interface{}{
			"token":    token,
			"username": subj.Username,
			"role":     subj.Role,
		},
		"meta": &models.ResponseMeta{
			RequestID: getRequestID(ctx),
			Timestamp: time.Now(),
		},
	})
}

// ListPosts handles GET /api/v1/posts
func (a *API) ListPosts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Parse filters
	filter := &models.PostFilter{}
	if userIDStr := r.URL.Query().Get("userId"); userIDStr != "" {
		userID, err := strconv.Atoi(userIDStr)
		if err == nil {
			filter.UserID = &userID
		}
	}
	filter.Search = r.URL.Query().Get("search")
	filter.SortBy = r.URL.Query().Get("sortBy")
	filter.SortOrder = r.URL.Query().Get("sortOrder")

	// Parse pagination
	pagination := a.parsePagination(r)

	// Get posts
	posts, paginationMeta, err := a.postService.GetAll(ctx, filter, pagination)
	if err != nil {
		a.respondError(w, r, err)
		return
	}

	// Build response
	response := &models.PaginatedResponse{
		Data:       posts,
		Pagination: *paginationMeta,
		Meta: &models.ResponseMeta{
			RequestID: getRequestID(ctx),
			Timestamp: time.Now(),
		},
	}

	a.respondJSON(w, http.StatusOK, response)
}

// GetPost handles GET /api/v1/posts/{id}
func (a *API) GetPost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Extract ID from URL path
	id, err := a.extractID(r)
	if err != nil {
		a.respondError(w, r, errors.NewValidationError("invalid post ID"))
		return
	}

	// Get post
	post, err := a.postService.GetByID(ctx, id)
	if err != nil {
		a.respondError(w, r, err)
		return
	}

	a.respondJSON(w, http.StatusOK, map[string]interface{}{
		"data": post,
		"meta": &models.ResponseMeta{
			RequestID: getRequestID(ctx),
			Timestamp: time.Now(),
		},
	})
}

// CreatePost handles POST /api/v1/posts
func (a *API) CreatePost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Parse request body
	var req models.CreatePostRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		a.respondError(w, r, errors.NewValidationError("invalid request body"))
		return
	}

	// Create post
	post, err := a.postService.Create(ctx, &req)
	if err != nil {
		a.respondError(w, r, err)
		return
	}

	logger.InfoContext(ctx, "post created via API", "id", post.ID)

	a.respondJSON(w, http.StatusCreated, map[string]interface{}{
		"data": post,
		"meta": &models.ResponseMeta{
			RequestID: getRequestID(ctx),
			Timestamp: time.Now(),
		},
	})
}

// UpdatePost handles PUT /api/v1/posts/{id}
func (a *API) UpdatePost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Extract ID
	id, err := a.extractID(r)
	if err != nil {
		a.respondError(w, r, errors.NewValidationError("invalid post ID"))
		return
	}

	// Parse request body
	var req models.UpdatePostRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		a.respondError(w, r, errors.NewValidationError("invalid request body"))
		return
	}

	// Update post
	post, err := a.postService.Update(ctx, id, &req)
	if err != nil {
		a.respondError(w, r, err)
		return
	}

	logger.InfoContext(ctx, "post updated via API", "id", post.ID)

	a.respondJSON(w, http.StatusOK, map[string]interface{}{
		"data": post,
		"meta": &models.ResponseMeta{
			RequestID: getRequestID(ctx),
			Timestamp: time.Now(),
		},
	})
}

// DeletePost handles DELETE /api/v1/posts/{id}
func (a *API) DeletePost(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Extract ID
	id, err := a.extractID(r)
	if err != nil {
		a.respondError(w, r, errors.NewValidationError("invalid post ID"))
		return
	}

	// Delete post
	if err := a.postService.Delete(ctx, id); err != nil {
		a.respondError(w, r, err)
		return
	}

	logger.InfoContext(ctx, "post deleted via API", "id", id)

	a.respondJSON(w, http.StatusOK, map[string]interface{}{
		"message": "Post deleted successfully",
		"meta": &models.ResponseMeta{
			RequestID: getRequestID(ctx),
			Timestamp: time.Now(),
		},
	})
}

// BulkCreatePosts handles POST /api/v1/posts/bulk.
//
// The batch is idempotent: the Idempotency-Key header (or body
// "requestId") identifies the submission. Repeating the same key returns
// the original outcome without creating duplicate posts, including under
// concurrent calls. Every submitted entry is accounted for exactly once
// in data.items, and created+failed equals the submitted count.
func (a *API) BulkCreatePosts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Parse request body
	var req models.BulkCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		a.respondError(w, r, errors.NewValidationError("invalid request body"))
		return
	}

	// Validate request
	if len(req.Posts) == 0 {
		a.respondError(w, r, errors.NewValidationError("posts array cannot be empty"))
		return
	}
	if len(req.Posts) > 1000 {
		a.respondError(w, r, errors.NewValidationError("maximum 1000 posts per bulk request"))
		return
	}

	// Idempotency-Key header takes precedence over the body field.
	idempotencyKey := r.Header.Get("Idempotency-Key")
	if idempotencyKey == "" {
		idempotencyKey = req.RequestID
	}

	if a.internal == nil {
		// Defensive: without postsvc's internal API the idempotent,
		// per-item-accounting path is unavailable. The RPC fallback
		// cannot guarantee dedup, so fail loudly rather than silently
		// violate the contract.
		a.respondError(w, r, errors.ErrServiceUnavailable)
		return
	}

	response, statusCode, err := a.internal.BulkImport(ctx, idempotencyKey, req.Posts)
	if err != nil {
		a.respondError(w, r, err)
		return
	}

	logger.InfoContext(ctx, "bulk create completed via API",
		"request_id", response.RequestID,
		"submitted", response.Submitted,
		"created", response.Created,
		"failed", response.Failed,
		"replayed", response.Replayed,
	)

	a.respondJSON(w, statusCode, map[string]interface{}{
		"data": response,
		"meta": &models.ResponseMeta{
			RequestID: getRequestID(ctx),
			Timestamp: time.Now(),
		},
	})
}

// ExportPosts handles GET /api/v1/posts/export
func (a *API) ExportPosts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Parse format
	format := models.ExportFormat(r.URL.Query().Get("format"))
	if format == "" {
		format = models.ExportFormatJSON
	}

	// Validate format
	if format != models.ExportFormatJSON && format != models.ExportFormatCSV {
		a.respondError(w, r, errors.NewValidationError("invalid export format (json or csv)"))
		return
	}

	// Parse filter
	filter := &models.PostFilter{}
	if userIDStr := r.URL.Query().Get("userId"); userIDStr != "" {
		userID, err := strconv.Atoi(userIDStr)
		if err == nil {
			filter.UserID = &userID
		}
	}
	filter.Search = r.URL.Query().Get("search")

	filename := "posts_export_" + time.Now().Format("20060102_150405")
	contentType := "application/json"
	ext := ".json"
	if format == models.ExportFormatCSV {
		contentType = "text/csv"
		ext = ".csv"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", "attachment; filename="+filename+ext)

	// Export posts (fetched via RPC, formatted here in the gateway)
	posts, _, err := a.postService.GetAll(ctx, filter, nil)
	if err != nil {
		logger.ErrorContext(ctx, "export failed", "error", err)
		a.respondError(w, r, err)
		return
	}

	var buf bytes.Buffer
	if err := export.Write(&buf, format, posts); err != nil {
		logger.ErrorContext(ctx, "export failed", "error", err)
		a.respondError(w, r, err)
		return
	}

	if a.objects != nil {
		key := "exports/" + filename + ext
		if err := a.objects.Put(ctx, key, bytes.NewReader(buf.Bytes()), int64(buf.Len()), contentType); err != nil {
			logger.WarnContext(ctx, "failed to persist export to object store", "key", key, "error", err)
		} else {
			logger.InfoContext(ctx, "export persisted to object store", "key", key, "size", buf.Len())
		}
	}

	if _, err := w.Write(buf.Bytes()); err != nil {
		logger.ErrorContext(ctx, "failed to write export response", "error", err)
	}

	logger.InfoContext(ctx, "posts exported", "format", format)
}

// ReanalyzePosts handles POST /api/v1/posts/reanalyze.
//
// It submits a durable, queryable reanalysis job to postsvc instead of
// firing an unobservable queue message. The Idempotency-Key header (or
// body "requestId") makes the submission exactly-once: repeated and
// concurrent submissions with the same key resolve to one job, with the
// second call returning 200 + replayed=true rather than stacking a
// duplicate. The returned jobId is then pollable at
// GET /api/v1/posts/reanalyze/jobs/{jobId}.
func (a *API) ReanalyzePosts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	if a.internal == nil {
		a.respondError(w, r, errors.ErrServiceUnavailable)
		return
	}

	// Body is optional — an empty body is a valid submission; the key may
	// arrive entirely via the Idempotency-Key header.
	var req struct {
		RequestID string `json:"requestId"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			a.respondError(w, r, errors.NewValidationError("invalid request body"))
			return
		}
	}
	idempotencyKey := r.Header.Get("Idempotency-Key")
	if idempotencyKey == "" {
		idempotencyKey = req.RequestID
	}

	requestedBy := "anonymous"
	if subj, ok := middleware.SubjectFromContext(ctx); ok {
		requestedBy = subj.Username
	}

	job, replayed, err := a.internal.SubmitReanalysis(ctx, idempotencyKey, requestedBy)
	if err != nil {
		logger.ErrorContext(ctx, "failed to submit reanalysis job", "error", err)
		a.respondError(w, r, err)
		return
	}

	status := http.StatusAccepted
	if replayed {
		status = http.StatusOK
	}
	logger.InfoContext(ctx, "reanalysis job submitted",
		"job_id", job.JobID, "request_id", job.RequestID,
		"status", job.Status, "replayed", replayed)

	a.respondJSON(w, status, map[string]interface{}{
		"data":     job,
		"replayed": replayed,
		"meta": &models.ResponseMeta{
			RequestID: getRequestID(ctx),
			Timestamp: time.Now(),
		},
	})
}

// GetReanalysisJob handles GET /api/v1/posts/reanalyze/jobs/{jobId}:
// returns the job's current state and, once succeeded, its result. The
// status field only ever moves queued -> running -> succeeded/failed.
func (a *API) GetReanalysisJob(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if a.internal == nil {
		a.respondError(w, r, errors.ErrServiceUnavailable)
		return
	}

	jobID := r.PathValue("jobId")
	if jobID == "" {
		a.respondError(w, r, errors.NewValidationError("job id is required"))
		return
	}

	job, err := a.internal.GetReanalysis(ctx, jobID)
	if err != nil {
		a.respondError(w, r, err)
		return
	}

	a.respondJSON(w, http.StatusOK, map[string]interface{}{
		"data": job,
		"meta": &models.ResponseMeta{
			RequestID: getRequestID(ctx),
			Timestamp: time.Now(),
		},
	})
}

// ListReanalysisJobs handles GET /api/v1/posts/reanalyze/jobs: a small
// operations view of recent jobs, newest first.
func (a *API) ListReanalysisJobs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if a.internal == nil {
		a.respondError(w, r, errors.ErrServiceUnavailable)
		return
	}

	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	list, err := a.internal.ListReanalysis(ctx, limit)
	if err != nil {
		a.respondError(w, r, err)
		return
	}

	a.respondJSON(w, http.StatusOK, map[string]interface{}{
		"data": list,
		"meta": &models.ResponseMeta{
			RequestID: getRequestID(ctx),
			Timestamp: time.Now(),
		},
	})
}

// ListExports handles GET /api/v1/exports: lists previously generated
// exports persisted to the MinIO object store.
func (a *API) ListExports(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	if a.objects == nil {
		a.respondError(w, r, errors.ErrServiceUnavailable)
		return
	}

	objs, err := a.objects.List(ctx, "exports/")
	if err != nil {
		a.respondError(w, r, errors.NewInternalError(err))
		return
	}

	a.respondJSON(w, http.StatusOK, map[string]interface{}{
		"data": objs,
		"meta": &models.ResponseMeta{
			RequestID: getRequestID(ctx),
			Timestamp: time.Now(),
		},
	})
}

// GetExport handles GET /api/v1/exports/{key}: streams a previously
// generated export back from the MinIO object store.
func (a *API) GetExport(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	if a.objects == nil {
		a.respondError(w, r, errors.ErrServiceUnavailable)
		return
	}

	key := strings.TrimPrefix(r.URL.Path, "/api/v1/exports/")
	if key == "" {
		a.respondError(w, r, errors.NewValidationError("export key is required"))
		return
	}

	obj, err := a.objects.Get(ctx, "exports/"+key)
	if err != nil {
		a.respondError(w, r, errors.NewNotFound("Export"))
		return
	}
	defer func() { _ = obj.Close() }()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment; filename="+key)
	if _, err := io.Copy(w, obj); err != nil {
		logger.ErrorContext(ctx, "failed to stream export", "key", key, "error", err)
	}
}

// AdminStatus handles GET /api/v1/admin/status: feature-flag / integration
// visibility for operators. Gated to the "admin" ABAC resource (only the
// admin role matches any policy for it — see internal/abac.DefaultPolicies),
// so this is enforced by the same policy engine as everything else, not a
// special-cased check in this handler.
func (a *API) AdminStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	subject, _ := middleware.SubjectFromContext(ctx)

	integrations := map[string]bool{
		"redis":    a.cfg.Redis.Enabled,
		"kafka":    a.cfg.Messaging.KafkaEnabled,
		"rabbitmq": a.cfg.Messaging.RabbitMQEnabled,
		"rocketmq": a.cfg.Messaging.RocketMQEnabled,
		"minio":    a.cfg.ObjectStore.Enabled,
		"triton":   a.cfg.ML.Enabled,
		"rpc_mux":  a.cfg.RPC.MuxTransport,
	}

	a.respondJSON(w, http.StatusOK, map[string]interface{}{
		"data": map[string]interface{}{
			"environment":  a.cfg.Server.Environment,
			"uptime":       time.Since(a.startTime).String(),
			"integrations": integrations,
			"rpc": map[string]string{
				"postsvc": a.cfg.RPC.PostServiceAddr,
				"authsvc": a.cfg.RPC.AuthServiceAddr,
			},
			"requestedBy": subject.Username,
		},
		"meta": &models.ResponseMeta{
			RequestID: getRequestID(ctx),
			Timestamp: time.Now(),
		},
	})
}

// ClassifySentiment handles POST /api/v1/ml/sentiment: on-demand sentiment
// classification of arbitrary text via the Triton-served post_sentiment
// model. This is the same enrichment postsvc runs automatically on post
// creation (when Triton + Kafka are both enabled), exposed directly here
// so it can be tried without creating a post first.
func (a *API) ClassifySentiment(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	if a.triton == nil {
		a.respondError(w, r, errors.ErrServiceUnavailable)
		return
	}

	var req struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Text) == "" {
		a.respondError(w, r, errors.NewValidationError("text is required"))
		return
	}

	result, err := a.triton.ClassifySentiment(ctx, req.Text)
	if err != nil {
		logger.ErrorContext(ctx, "triton classification failed", "error", err)
		a.respondError(w, r, errors.NewInternalError(err))
		return
	}

	a.respondJSON(w, http.StatusOK, map[string]interface{}{
		"data": map[string]interface{}{
			"label":         result.Label,
			"probabilities": result.Probabilities,
		},
		"meta": &models.ResponseMeta{
			RequestID: getRequestID(ctx),
			Timestamp: time.Now(),
		},
	})
}

// AnalyzePosts handles GET /api/v1/posts/analytics
func (a *API) AnalyzePosts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	start := time.Now()

	// Perform analysis
	result, err := a.postService.AnalyzeCharacterFrequency(ctx)
	if err != nil {
		a.respondError(w, r, err)
		return
	}

	logger.InfoContext(ctx, "analysis completed via API",
		"total_posts", result.TotalPosts,
		"duration_ms", time.Since(start).Milliseconds(),
	)

	a.respondJSON(w, http.StatusOK, map[string]interface{}{
		"data": result,
		"meta": &models.ResponseMeta{
			RequestID: getRequestID(ctx),
			Timestamp: time.Now(),
			Duration:  time.Since(start),
		},
	})
}

// Helper methods

func (a *API) parsePagination(r *http.Request) *models.PaginationParams {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}

	pageSize, _ := strconv.Atoi(r.URL.Query().Get("pageSize"))
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20 // default
	}

	return &models.PaginationParams{
		Page:     page,
		PageSize: pageSize,
		Offset:   (page - 1) * pageSize,
	}
}

func (a *API) extractID(r *http.Request) (int, error) {
	// Extract ID from path: /api/v1/posts/{id}
	path := r.URL.Path
	parts := strings.Split(path, "/")

	// Find the "posts" segment
	for i, part := range parts {
		if part == "posts" && i+1 < len(parts) {
			// The next part should be the ID
			idStr := parts[i+1]
			// Remove any query parameters
			if idx := strings.Index(idStr, "?"); idx != -1 {
				idStr = idStr[:idx]
			}
			// Skip if it's a special endpoint
			if idStr == "bulk" || idStr == "export" || idStr == "analytics" {
				continue
			}
			return strconv.Atoi(idStr)
		}
	}

	return 0, errors.NewValidationError("invalid post ID")
}

func (a *API) respondJSON(w http.ResponseWriter, statusCode int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)

	if err := json.NewEncoder(w).Encode(data); err != nil {
		logger.Error("failed to encode JSON response", "error", err)
	}
}

func (a *API) respondError(w http.ResponseWriter, r *http.Request, err error) {
	appErr, ok := err.(*errors.AppError)
	if !ok {
		appErr = errors.NewInternalError(err)
	}

	logger.ErrorContext(r.Context(), "API error",
		"code", appErr.Code,
		"message", appErr.Message,
		"status", appErr.StatusCode,
	)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(appErr.StatusCode)

	response := map[string]interface{}{
		"error": map[string]interface{}{
			"code":    appErr.Code,
			"message": appErr.Message,
		},
		"meta": &models.ResponseMeta{
			RequestID: getRequestID(r.Context()),
			Timestamp: time.Now(),
		},
	}

	if len(appErr.Fields) > 0 {
		response["error"].(map[string]interface{})["fields"] = appErr.Fields
	}

	_ = json.NewEncoder(w).Encode(response)
}

func getRequestID(ctx interface{}) string {
	if reqID, ok := ctx.(interface{ Value(interface{}) interface{} }); ok {
		if val := reqID.Value(logger.RequestIDKey); val != nil {
			if id, ok := val.(string); ok {
				return id
			}
		}
	}
	return ""
}
