package policy

import (
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/sandesh-engineering/gatekeeper.git/internal/shared/httpx"
)

type PolicyHandler struct {
	policyService PolicyService
	logger        *slog.Logger
}

func NewPolicyHandler(s PolicyService, l *slog.Logger) *PolicyHandler {
	return &PolicyHandler{
		policyService: s,
		logger:        l,
	}
}

// listPolicies godoc
//
//	@Summary		List policies
//	@Description	Returns every admission policy, sorted by name. An empty list when there are none.
//	@Tags			Policies
//	@Produce		json
//	@Success		200	{array}		Policy
//	@Failure		500	{object}	httpx.ErrorResponse	"INTERNAL_SERVER_ERROR"
//	@Header			all	{string}	X-Request-ID		"Server-generated ID of this request, for support and logs"
//	@Router			/policies [get]
func (h *PolicyHandler) listPolicies(ctx *gin.Context) {
	log := httpx.RequestLogger(ctx, h.logger)

	policies, err := h.policyService.ListPolicies(ctx.Request.Context())
	if err != nil {
		httpx.RespondError(ctx, log, "List policies", err)
		return
	}

	ctx.JSON(http.StatusOK, policies)
}

// getPolicy godoc
//
//	@Summary		Get a policy
//	@Description	Returns the admission policy with the given ID.
//	@Tags			Policies
//	@Produce		json
//	@Param			id	path		string				true	"Policy ID"	Format(uuid)
//	@Success		200	{object}	Policy
//	@Failure		400	{object}	httpx.ErrorResponse	"VALIDATION_FAILED: the ID is not a valid UUID"
//	@Failure		404	{object}	httpx.ErrorResponse	"NOT_FOUND: no policy with this ID"
//	@Failure		500	{object}	httpx.ErrorResponse	"INTERNAL_SERVER_ERROR"
//	@Header			all	{string}	X-Request-ID		"Server-generated ID of this request, for support and logs"
//	@Router			/policies/{id} [get]
func (h *PolicyHandler) getPolicy(ctx *gin.Context) {
	log := httpx.RequestLogger(ctx, h.logger)

	var param PolicyIdParam
	if !httpx.Bind(ctx, log, ctx.ShouldBindUri, &param) {
		return
	}

	policy, err := h.policyService.GetPolicy(ctx.Request.Context(), param.ID)
	if err != nil {
		httpx.RespondError(ctx, log, "Get policy", err)
		return
	}

	ctx.JSON(http.StatusOK, policy)
}

// createPolicy godoc
//
//	@Summary		Create a policy
//	@Description	Creates the admission policy for a resource. The name is the resource it applies to and must be unique.
//	@Description	Product and tenant limits cannot exceed the global limit, max_permit_ttl must be at least permit_ttl,
//	@Description	and max_wait_duration and max_waiters are required when waiting_enabled is true.
//	@Tags			Policies
//	@Accept			json
//	@Produce		json
//	@Param			request	body		CreatePolicyRequest	true	"The policy to create"
//	@Success		201		{object}	Policy
//	@Failure		400		{object}	httpx.ErrorResponse	"VALIDATION_FAILED: the body is missing fields or has invalid values (see details). BAD_REQUEST: the limits contradict each other"
//	@Failure		409		{object}	httpx.ErrorResponse	"CONFLICT: a policy with this name already exists"
//	@Failure		500		{object}	httpx.ErrorResponse	"INTERNAL_SERVER_ERROR"
//	@Header			all		{string}	X-Request-ID		"Server-generated ID of this request, for support and logs"
//	@Router			/policies [post]
func (h *PolicyHandler) createPolicy(ctx *gin.Context) {
	log := httpx.RequestLogger(ctx, h.logger)

	var req CreatePolicyRequest
	if !httpx.Bind(ctx, log, ctx.ShouldBindJSON, &req) {
		return
	}

	policy, err := h.policyService.CreatePolicy(ctx.Request.Context(), req.toModel())
	if err != nil {
		httpx.RespondError(ctx, log, "Create policy", err)
		return
	}

	ctx.JSON(http.StatusCreated, policy)
}

// updatePolicy godoc
//
//	@Summary		Replace a policy
//	@Description	Replaces every field of the policy; fields left out are set to their zero value. Same rules as create.
//	@Tags			Policies
//	@Accept			json
//	@Produce		json
//	@Param			id		path		string				true	"Policy ID"	Format(uuid)
//	@Param			request	body		UpdatePolicyRequest	true	"The full policy"
//	@Success		200		{object}	Policy
//	@Failure		400		{object}	httpx.ErrorResponse	"VALIDATION_FAILED: invalid ID or body (see details). BAD_REQUEST: the limits contradict each other"
//	@Failure		404		{object}	httpx.ErrorResponse	"NOT_FOUND: no policy with this ID"
//	@Failure		409		{object}	httpx.ErrorResponse	"CONFLICT: another policy already has this name"
//	@Failure		500		{object}	httpx.ErrorResponse	"INTERNAL_SERVER_ERROR"
//	@Header			all		{string}	X-Request-ID		"Server-generated ID of this request, for support and logs"
//	@Router			/policies/{id} [put]
func (h *PolicyHandler) updatePolicy(ctx *gin.Context) {
	log := httpx.RequestLogger(ctx, h.logger)

	var param PolicyIdParam
	if !httpx.Bind(ctx, log, ctx.ShouldBindUri, &param) {
		return
	}

	var req UpdatePolicyRequest
	if !httpx.Bind(ctx, log, ctx.ShouldBindJSON, &req) {
		return
	}

	policy, err := h.policyService.UpdatePolicy(ctx.Request.Context(), param.ID, req.toModel())
	if err != nil {
		httpx.RespondError(ctx, log, "Update policy", err)
		return
	}

	ctx.JSON(http.StatusOK, policy)
}

// deletePolicy godoc
//
//	@Summary		Delete a policy
//	@Description	Deletes the policy with the given ID.
//	@Tags			Policies
//	@Produce		json
//	@Param			id	path	string	true	"Policy ID"	Format(uuid)
//	@Success		204	"Policy deleted"
//	@Failure		400	{object}	httpx.ErrorResponse	"VALIDATION_FAILED: the ID is not a valid UUID"
//	@Failure		404	{object}	httpx.ErrorResponse	"NOT_FOUND: no policy with this ID"
//	@Failure		500	{object}	httpx.ErrorResponse	"INTERNAL_SERVER_ERROR"
//	@Header			all	{string}	X-Request-ID		"Server-generated ID of this request, for support and logs"
//	@Router			/policies/{id} [delete]
func (h *PolicyHandler) deletePolicy(ctx *gin.Context) {
	log := httpx.RequestLogger(ctx, h.logger)

	var param PolicyIdParam
	if !httpx.Bind(ctx, log, ctx.ShouldBindUri, &param) {
		return
	}

	if err := h.policyService.DeletePolicy(ctx.Request.Context(), param.ID); err != nil {
		httpx.RespondError(ctx, log, "Delete policy", err)
		return
	}

	ctx.Status(http.StatusNoContent)
}
