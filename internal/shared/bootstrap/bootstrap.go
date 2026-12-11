package bootstrap

import (
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"

	"github.com/sandesh-engineering/gatekeeper.git/internal/modules/permits"
	"github.com/sandesh-engineering/gatekeeper.git/internal/modules/policy"
)

/* Handlers holds every module's ready-to-use handler for the router to register */
type Handlers struct {
	Permits *permits.PermitHandler
	Policy  *policy.PolicyHandler
	/* Reaper reclaims expired leases; main starts it and stops it during graceful shutdown */
	Reaper *permits.LeaseReaper
}

/* NewHandlers wires each module: repository -> service -> handler */
func NewHandlers(log *slog.Logger, db *gorm.DB, redisClient *redis.Client, reaperInterval ...time.Duration) *Handlers {
	policyRepo := policy.NewPolicyRepository(db)
	policyService := policy.NewPolicyService(policyRepo)

	/* Permits reads each resource's limits through the policy service */
	/* Redis so every Gatekeeper instance shares the same permit accounting */
	permitRepo := permits.NewRedisRepository(redisClient)
	permitService := permits.NewPermitService(permitRepo, policyService)

	interval := permits.DefaultReaperInterval
	if len(reaperInterval) > 0 && reaperInterval[0] > 0 {
		interval = reaperInterval[0]
	}
	reaper := permits.NewLeaseReaper(permitRepo, log, interval)

	return &Handlers{
		Permits: permits.NewPermitHandler(permitService, log),
		Policy:  policy.NewPolicyHandler(policyService, log),
		Reaper:  reaper,
	}
}
