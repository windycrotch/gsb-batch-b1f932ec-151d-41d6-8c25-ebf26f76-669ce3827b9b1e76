// Package httpx holds the request/response plumbing shared by every module's handlers.
package httpx

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/sandesh-engineering/gatekeeper.git/internal/shared/apperror"
)

const (
	CodeValidationFailed = "VALIDATION_FAILED"
	CodeInternal         = "INTERNAL_SERVER_ERROR"
)

/* Same {"error": {...}} shape as the recovery middleware, so every error response looks alike */
type ErrorResponse struct {
	Error ErrorBody `json:"error"`
}

type ErrorBody struct {
	Code    string            `json:"code" example:"NOT_FOUND"` // Stable, machine-readable: branch on this, not on message
	Message string            `json:"message" example:"Resource not found"`
	Details map[string]string `json:"details,omitempty"` // Only for VALIDATION_FAILED: field name => failed rule
}

func NewErrorResponse(code, message string, details map[string]string) ErrorResponse {
	return ErrorResponse{Error: ErrorBody{Code: code, Message: message, Details: details}}
}

/*
RespondError turns any service error into the response:
  - client went away (context.Canceled): nothing is written
  - AppError: its own status, code and safe message (logged as a warning)
  - anything else: 500 with a generic message (the real cause only goes to the logs)

op names the operation for the log line, e.g. "Get policy".
Modules map their own sentinel errors to an AppError before calling this.
*/
func RespondError(ctx *gin.Context, log *slog.Logger, op string, err error) {
	if errors.Is(err, context.Canceled) {
		log.Info(op+" cancelled by client", "error", err)
		return
	}

	var appErr *apperror.AppError
	if errors.As(err, &appErr) {
		log.Warn(op+" rejected", "error", err)
		ctx.JSON(appErr.Status, NewErrorResponse(appErr.Code, appErr.Message, nil))
		return
	}

	log.Error(op+" failed", "error", err)
	ctx.JSON(http.StatusInternalServerError, NewErrorResponse(CodeInternal, "Internal server error", nil))
}
