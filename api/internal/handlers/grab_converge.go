package handlers

import (
	"context"
	"time"

	"github.com/torrin-app/torrin/shared/jobs"
	"github.com/torrin-app/torrin/shared/plans"
)

// recentlyFailed returns the user's own failed sibling inside the cooldown
// window, so a rapid re-grab of a release that just failed gets the same 409
// instead of creating another attempt.
func recentlyFailed(sibs []*jobs.Job, userID string, within time.Duration) *jobs.Job {
	cutoff := time.Now().Add(-within)
	for _, j := range sibs {
		if j.UserID == userID && j.Status == jobs.StatusFailed && j.UpdatedAt.After(cutoff) {
			return j
		}
	}
	return nil
}

func usenetConfigured(hasLegacyCreds bool, enabledProviders int) bool {
	return hasLegacyCreds || enabledProviders > 0
}

// usenetEntitledFor applies the same entitlement rule as usenetEntitled but
// avoids provider/credential lookups for plans that include system Usenet:
// every grab on such a plan is entitled regardless of BYOK configuration, so
// the extra database round trips would only add latency to the hot grab path.
func (s *Server) usenetEntitledFor(ctx context.Context, userID string, plan plans.Plan) bool {
	if plan.SystemUsenet {
		return true
	}
	return usenetEntitled(s.hasUsenetProvider(ctx, userID), plan)
}

// grabCanonicalHash resolves the dedup identity used by the grab entry. Uploads
// and direct NZB bodies are keyed by their content hash; indexer grabs carrying
// a stable NZB link are first bound to one canonical content hash so obfuscated
// indexers that re-roll message ids on every fetch cannot split one logical
// release into multiple jobs.
func grabCanonicalHash(ctx context.Context, s *Server, dedupKey, contentHash, nzbURL string) string {
	if nzbURL == "" || s.JobsPG == nil {
		return contentHash
	}
	if canonical, err := s.JobsPG.ResolveNzbURL(ctx, dedupKey, contentHash); err == nil && canonical != "" {
		return canonical
	}
	return contentHash
}
