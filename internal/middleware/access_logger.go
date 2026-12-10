package middleware

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

func AccessLogger(log *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()

		/* This is synchronous */
		c.Next()

		duration := time.Since(start)
		status := c.Writer.Status()

		requestLogger := log.With(
			"request_id", c.GetString(RequestIdKey),
			"method", c.Request.Method,
			"path", c.FullPath(),
			"status", status,
			"duration", duration,
			"client_ip", c.ClientIP(),
		)

		switch {
		case status >= http.StatusInternalServerError:
			requestLogger.Error("HTTP request completed")

		case status >= http.StatusBadRequest:
			requestLogger.Warn("HTTP request completed")

		default:
			requestLogger.Info("HTTP request completed")
		}
	}
}
