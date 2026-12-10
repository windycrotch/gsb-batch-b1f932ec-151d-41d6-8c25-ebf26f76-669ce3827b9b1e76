package middleware

import (
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"

	"github.com/gin-gonic/gin"
)

func Recovery(log *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Error("Panic recovered",
					"request_id", c.GetString(RequestIdKey),
					"panic", fmt.Sprint(recovered),
					"stack", string(debug.Stack()),
				)

				c.AbortWithStatusJSON(
					http.StatusInternalServerError,
					gin.H{
						"error": gin.H{
							"code":    "INTERNAL_SERVER_ERROR",
							"message": "Internal server error",
						},
					},
				)
			}
		}()

		c.Next()
	}
}
