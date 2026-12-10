package health

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

/* Dependency name => ping. Ready only when every ping succeeds */
type Checks map[string]func(ctx context.Context) error

/* Each ping gets this long, so a hung dependency can't hang the probe */
const checkTimeout = 2 * time.Second

func HealthRoutes(router gin.IRouter, checks Checks) {
	r := router.Group("/health")

	/* Liveness: the process is up. No dependency checks, or a Redis blip would restart every instance */
	r.GET("/live", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"status": "alive",
		})
	})

	/*
		Readiness: can this instance serve traffic? 503 when Postgres or Redis is unreachable,
		so the load balancer stops sending requests here (fail closed) until they're back.
	*/
	r.GET("/ready", func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), checkTimeout)
		defer cancel()

		status := http.StatusOK
		results := make(map[string]string, len(checks))

		for name, ping := range checks {
			if err := ping(ctx); err != nil {
				status = http.StatusServiceUnavailable
				results[name] = "down"
				continue
			}
			results[name] = "up"
		}

		state := "ready"
		if status != http.StatusOK {
			state = "not_ready"
		}

		c.JSON(status, gin.H{
			"status": state,
			"checks": results,
		})
	})
}
