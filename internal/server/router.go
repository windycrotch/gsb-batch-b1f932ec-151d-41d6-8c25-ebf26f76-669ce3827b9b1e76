package server

import (
	"log/slog"

	"github.com/gin-gonic/gin"
	swaggerFiles "github.com/swaggo/files"
	ginSwagger "github.com/swaggo/gin-swagger"

	/* Blank import: registers the generated spec (swag init) so the Swagger UI can serve it */
	_ "github.com/sandesh-engineering/gatekeeper.git/docs"
	"github.com/sandesh-engineering/gatekeeper.git/internal/middleware"
	"github.com/sandesh-engineering/gatekeeper.git/internal/modules/health"
	"github.com/sandesh-engineering/gatekeeper.git/internal/modules/permits"
	"github.com/sandesh-engineering/gatekeeper.git/internal/modules/policy"
	"github.com/sandesh-engineering/gatekeeper.git/internal/shared/bootstrap"
)

func NewAppRouter(log *slog.Logger, env string, handlers *bootstrap.Handlers, checks health.Checks) *gin.Engine {
	if env == "production" {
		gin.SetMode(gin.ReleaseMode)
	} else {
		gin.SetMode(gin.DebugMode)
	}

	/* No gin.Default since it automatically registers Gin's logger and recovery middleware */
	router := gin.New()

	/* Middlewares */
	router.Use(
		middleware.RequestId(),
		middleware.AccessLogger(log),
		middleware.Recovery(log),
	)

	/* Swagger */
	router.GET("/docs/v1/*any", ginSwagger.WrapHandler(swaggerFiles.Handler))

	/* App routes */
	v1 := router.Group("/api/v1")

	/* Health routes (Liveliness and Readiness) */
	health.HealthRoutes(router, checks)

	permits.PermitRoutes(v1, handlers.Permits)
	policy.PolicyRoutes(v1, handlers.Policy)

	return router
}
