package httpx

import (
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/sandesh-engineering/gatekeeper.git/internal/shared/validation"
)

/*
Bind runs one of gin's binders (ctx.ShouldBindUri, ctx.ShouldBindQuery, ctx.ShouldBindJSON, ...)
and, on failure, writes the 400 VALIDATION_FAILED response. Returns false when the handler should stop.
*/
func Bind(ctx *gin.Context, log *slog.Logger, binder func(any) error, obj any) bool {
	if err := binder(obj); err != nil {
		log.Warn("Request validation failed", "error", err)
		ctx.JSON(http.StatusBadRequest, NewErrorResponse(CodeValidationFailed, "Request validation failed", validation.FormatValidationErrors(err)))

		return false
	}

	return true
}
