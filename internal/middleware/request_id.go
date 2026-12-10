package middleware

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"

	"github.com/gin-gonic/gin"
)

const RequestIdKey = "request_id"

func RequestId() gin.HandlerFunc {
	return func(c *gin.Context) {
		var bytes [16]byte

		if _, err := rand.Read(bytes[:]); err != nil {
			c.AbortWithStatus(http.StatusInternalServerError)

			return
		}

		requestID := hex.EncodeToString(bytes[:])

		c.Set(RequestIdKey, requestID)
		c.Header("X-Request-ID", requestID)

		c.Next()
	}
}
