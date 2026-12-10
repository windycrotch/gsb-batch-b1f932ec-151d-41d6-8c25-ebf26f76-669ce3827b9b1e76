package policy

import (
	"github.com/gin-gonic/gin"
)

func PolicyRoutes(router gin.IRouter, policyHandler *PolicyHandler) {
	r := router.Group("/policies")

	r.GET("", policyHandler.listPolicies)
	r.GET("/:id", policyHandler.getPolicy)
	r.POST("", policyHandler.createPolicy)
	r.PUT("/:id", policyHandler.updatePolicy)
	r.DELETE("/:id", policyHandler.deletePolicy)
}
