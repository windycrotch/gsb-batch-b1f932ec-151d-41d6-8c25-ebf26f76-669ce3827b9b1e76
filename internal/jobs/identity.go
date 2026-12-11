package jobs

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/google/uuid"
)

// DeriveJobID returns the deterministic job id for an idempotency key.
// Submitting the same request id twice therefore resolves to one job id
// even across process restarts, while distinct keys get distinct ids.
// The "rj-" prefix makes reanalysis jobs recognizable in logs and APIs.
func DeriveJobID(requestID string) string {
	sum := sha256.Sum256([]byte("reanalysis:" + requestID))
	return "rj-" + hex.EncodeToString(sum[:16])
}

// NewRequestID mints a fresh idempotency key for callers that did not
// supply one.
func NewRequestID() string {
	return uuid.NewString()
}
