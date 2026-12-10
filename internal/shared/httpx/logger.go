package httpx

import (
	"log/slog"

	"github.com/gin-gonic/gin"
	"github.com/sandesh-engineering/gatekeeper.git/internal/middleware"
)

/* RequestLogger returns base tagged with this request's ID, so every log line can be traced back */
func RequestLogger(ctx *gin.Context, base *slog.Logger) *slog.Logger {
	return base.With("request_id", ctx.GetString(middleware.RequestIdKey))
}
