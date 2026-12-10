package permits

import (
	"github.com/gin-gonic/gin"
)

func PermitRoutes(router gin.IRouter, permitHandler *PermitHandler) {
	r := router.Group("/permits")

	r.GET("", permitHandler.listPermits)
	r.GET("/:id", permitHandler.getPermit)

	r.POST("/acquire", permitHandler.acquirePermit)
	r.POST("/:id/release", permitHandler.releasePermit)
	r.POST("/:id/renew", permitHandler.renewPermit)
}
