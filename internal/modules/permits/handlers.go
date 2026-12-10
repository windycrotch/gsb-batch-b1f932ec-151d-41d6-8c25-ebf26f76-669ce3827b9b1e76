// Package permits
package permits

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/sandesh-engineering/gatekeeper.git/internal/shared/apperror"
	"github.com/sandesh-engineering/gatekeeper.git/internal/shared/httpx"
)

type PermitHandler struct {
	permitService PermitService
	logger        *slog.Logger
}

func NewPermitHandler(s PermitService, l *slog.Logger) *PermitHandler {
	return &PermitHandler{
		permitService: s,
		logger:        l,
	}
}

/* Permit metadata for log lines, so a permit can be traced across acquire, renew and release */
func permitAttrs(p *Permit) []any {
	return []any{
		"permit_id", p.ID,
		"resource", p.Resource,
		"product_id", p.ProductID,
		"tenant_id", p.TenantID,
		"status", p.Status,
		"expires_at", p.ExpiresAt,
		"renewal_count", p.RenewalCount,
	}
}

// listPermits godoc
//
//	@Summary		List permits
//	@Description	Returns one page of permits matching the optional filters. Pass next_cursor back as cursor for the next page; an empty next_cursor means the last page.
//	@Description	limit is the page size (default 100, max 1000). With Redis storage it is approximate, pages are unordered, and a filtered page can be short or empty while more pages remain.
//	@Tags			Permits
//	@Produce		json
//	@Param			resource	query		string	false	"Only permits for this resource"
//	@Param			product_id	query		string	false	"Only permits of this product"	Format(uuid)
//	@Param			tenant_id	query		string	false	"Only permits of this tenant"	Format(uuid)
//	@Param			status		query		string	false	"Only permits in this status"	Enums(active, released, expired)
//	@Param			cursor		query		string	false	"next_cursor from the previous page; omit for the first page"
//	@Param			limit		query		int		false	"Page size (1-1000, default 100)"
//	@Success		200			{object}	PermitPage
//	@Failure		400			{object}	httpx.ErrorResponse	"VALIDATION_FAILED: a filter has an invalid value (see details)"
//	@Failure		500			{object}	httpx.ErrorResponse	"INTERNAL_SERVER_ERROR"
//	@Header			all			{string}	X-Request-ID		"Server-generated ID of this request, for support and logs"
//	@Router			/permits [get]
func (h *PermitHandler) listPermits(ctx *gin.Context) {
	log := httpx.RequestLogger(ctx, h.logger)

	var query ListPermitsQuery
	if !httpx.Bind(ctx, log, ctx.ShouldBindQuery, &query) {
		return
	}

	page, err := h.permitService.List(ctx.Request.Context(), query.toFilter())
	if err != nil {
		httpx.RespondError(ctx, log, "List permits", err)
		return
	}

	ctx.JSON(http.StatusOK, page)
}

// getPermit godoc
//
//	@Summary		Get a permit
//	@Description	Returns the permit's current state: status, expires_at and renewal info.
//	@Tags			Permits
//	@Produce		json
//	@Param			id	path		string				true	"Permit ID returned by acquire"	Format(uuid)
//	@Success		200	{object}	Permit
//	@Failure		400	{object}	httpx.ErrorResponse	"VALIDATION_FAILED: the ID is not a valid UUID"
//	@Failure		404	{object}	httpx.ErrorResponse	"NOT_FOUND: no permit with this ID"
//	@Failure		500	{object}	httpx.ErrorResponse	"INTERNAL_SERVER_ERROR"
//	@Header			all	{string}	X-Request-ID		"Server-generated ID of this request, for support and logs"
//	@Router			/permits/{id} [get]
func (h *PermitHandler) getPermit(ctx *gin.Context) {
	log := httpx.RequestLogger(ctx, h.logger)

	var param PermitIdParam
	if !httpx.Bind(ctx, log, ctx.ShouldBindUri, &param) {
		return
	}
	log = log.With("permit_id", param.PermitId)

	permit, err := h.permitService.Get(ctx.Request.Context(), param.PermitId)
	if err != nil {
		httpx.RespondError(ctx, log, "Get permit", err)
		return
	}

	ctx.JSON(http.StatusOK, permit)
}

// acquirePermit godoc
//
//	@Summary		Acquire a permit
//	@Description	Asks for admission to run one operation on a shared resource. A permit is granted only if the global, product and tenant limits all have room.
//	@Description	Send a new idempotency_key per operation and reuse it on retries: a retry returns the original permit instead of taking another slot.
//	@Description	With wait_timeout_ms > 0 (and waiting enabled for the resource) the request waits up to that long, capped by the resource policy, for a slot to free up.
//	@Description	Release the permit when the operation finishes; otherwise it expires at expires_at.
//	@Description	Granted: decision ALLOW with the permit. Denied (404/429): decision REJECT with a reason code and retryable.
//	@Tags			Permits
//	@Accept			json
//	@Produce		json
//	@Param			request	body		AcquireRequest	true	"Who is asking, for which resource, and how long they are willing to wait"
//	@Success		201		{object}	AcquireResponse	"ALLOW: permit granted, or the original permit on a retry with the same idempotency_key"
//	@Failure		400		{object}	httpx.ErrorResponse	"VALIDATION_FAILED: the body is missing fields or has invalid values (see details)"
//	@Failure		404		{object}	AcquireRejectedResponse	"REJECT, NOT_FOUND: unknown resource (retryable false)"
//	@Failure		429		{object}	AcquireRejectedResponse	"REJECT (retryable true). CAPACITY_EXCEEDED: a limit is full and the request did not wait (or the waiting line is full). WAIT_TIMEOUT: no slot freed up within the wait"
//	@Failure		500		{object}	httpx.ErrorResponse	"INTERNAL_SERVER_ERROR"
//	@Header			all		{string}	X-Request-ID	"Server-generated ID of this request, for support and logs"
//	@Router			/permits/acquire [post]
func (h *PermitHandler) acquirePermit(ctx *gin.Context) {
	log := httpx.RequestLogger(ctx, h.logger)

	var req AcquireRequest
	if !httpx.Bind(ctx, log, ctx.ShouldBindJSON, &req) {
		return
	}
	log = log.With(
		"resource", req.Resource,
		"product_id", req.ProductId,
		"tenant_id", req.TenantId,
		"idempotency_key", req.IdempotencyKey,
		"wait_timeout_ms", req.WaitTimeoutMs,
	)

	permit, err := h.permitService.Acquire(ctx.Request.Context(), req)
	if err != nil {
		/* An admission decision (unknown resource, no capacity): answer REJECT with the reason */
		var appErr *apperror.AppError
		if errors.As(err, &appErr) {
			retryable := isRetryable(appErr.Code)
			log.Warn("Acquire permit rejected", "error", err, "reason", appErr.Code, "retryable", retryable)

			ctx.JSON(appErr.Status, AcquireRejectedResponse{
				Decision:  DecisionReject,
				Retryable: retryable,
				Error:     httpx.ErrorBody{Code: appErr.Code, Message: appErr.Message},
			})
			return
		}

		/* Not a decision (client left, Redis down, ...): the usual error handling */
		httpx.RespondError(ctx, log, "Acquire permit", err)
		return
	}

	log.Info("Permit acquired", permitAttrs(permit)...)

	ctx.JSON(http.StatusCreated, AcquireResponse{Decision: DecisionAllow, Permit: *permit})
}

// releasePermit godoc
//
//	@Summary		Release a permit
//	@Description	Gives the permit's slot back so another operation can use it. Call it when the operation finishes, including when it fails (e.g. in a finally/defer).
//	@Description	Idempotent: releasing an already released permit succeeds again without freeing a second slot, so retries are safe.
//	@Tags			Permits
//	@Produce		json
//	@Param			id	path		string			true	"Permit ID returned by acquire"	Format(uuid)
//	@Success		200	{object}	Permit			"The permit, now with status released (also on a repeated release)"
//	@Failure		400	{object}	httpx.ErrorResponse	"VALIDATION_FAILED: the ID is not a valid UUID"
//	@Failure		404	{object}	httpx.ErrorResponse	"NOT_FOUND: no permit with this ID"
//	@Failure		500	{object}	httpx.ErrorResponse	"INTERNAL_SERVER_ERROR"
//	@Header			all	{string}	X-Request-ID	"Server-generated ID of this request, for support and logs"
//	@Router			/permits/{id}/release [post]
func (h *PermitHandler) releasePermit(ctx *gin.Context) {
	log := httpx.RequestLogger(ctx, h.logger)

	var param PermitIdParam
	if !httpx.Bind(ctx, log, ctx.ShouldBindUri, &param) {
		return
	}
	log = log.With("permit_id", param.PermitId)

	permit, err := h.permitService.Release(ctx.Request.Context(), param.PermitId)
	if err != nil {
		httpx.RespondError(ctx, log, "Release permit", err)
		return
	}

	log.Info("Permit released", permitAttrs(permit)...)

	ctx.JSON(http.StatusOK, permit)
}

// renewPermit godoc
//
//	@Summary		Renew a permit
//	@Description	Extends the permit's lease for a long-running operation: the new expires_at is now + the resource's permit_ttl,
//	@Description	but never later than created_at + max_permit_ttl. Renew before expires_at; an expired lease can't be renewed.
//	@Description	Safe to retry: a repeated renewal only extends from now again and never takes another slot.
//	@Tags			Permits
//	@Produce		json
//	@Param			id	path		string				true	"Permit ID returned by acquire"	Format(uuid)
//	@Success		200	{object}	Permit				"The permit with its new expires_at, renewal_count and last_renewed_at"
//	@Failure		400	{object}	httpx.ErrorResponse	"VALIDATION_FAILED: the ID is not a valid UUID"
//	@Failure		404	{object}	httpx.ErrorResponse	"NOT_FOUND: no permit with this ID, or its resource no longer exists"
//	@Failure		409	{object}	httpx.ErrorResponse	"RENEWAL_NOT_ALLOWED: the resource's policy disables renewal. PERMIT_NOT_ACTIVE: already released or expired. PERMIT_EXPIRED: the lease ran out. MAX_LIFETIME_REACHED: already at created_at + max_permit_ttl. CONFLICT: the permit changed during the renewal, retry"
//	@Failure		500	{object}	httpx.ErrorResponse	"INTERNAL_SERVER_ERROR"
//	@Header			all	{string}	X-Request-ID		"Server-generated ID of this request, for support and logs"
//	@Router			/permits/{id}/renew [post]
func (h *PermitHandler) renewPermit(ctx *gin.Context) {
	log := httpx.RequestLogger(ctx, h.logger)

	var param PermitIdParam
	if !httpx.Bind(ctx, log, ctx.ShouldBindUri, &param) {
		return
	}
	log = log.With("permit_id", param.PermitId)

	permit, err := h.permitService.Renew(ctx.Request.Context(), param.PermitId)
	if err != nil {
		httpx.RespondError(ctx, log, "Renew permit", err)
		return
	}

	log.Info("Permit renewed", append(permitAttrs(permit), "last_renewed_at", permit.LastRenewedAt)...)

	ctx.JSON(http.StatusOK, permit)
}
