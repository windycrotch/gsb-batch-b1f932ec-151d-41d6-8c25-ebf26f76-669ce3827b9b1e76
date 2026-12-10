package permits

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/sandesh-engineering/gatekeeper.git/internal/shared/apperror"
)

var (
	errPermitNotActive    = errors.New("permit is not active")
	errLeaseExpired       = errors.New("lease already expired")
	errMaxLifetimeReached = errors.New("max permit lifetime reached")
)

/*
extendLease is the renewal rule, shared by every repository so they can't drift apart.
Repositories call it while holding their lock / inside their transaction, so the check and
the write are one step.

  - only an active permit whose lease hasn't run out can be renewed: once expires_at passes,
    the slot may already be handed to someone else
  - the new expiry is now + ttl, but never past created_at + maxLifetime
  - if that cap leaves no room to extend, renewal is refused (the holder must release and re-acquire)

Renewing again (e.g. a client retry) just extends from now again; it never takes capacity.
*/
func extendLease(p Permit, now time.Time, ttl, maxLifetime time.Duration) (Permit, error) {
	if p.Status != PermitStatusActive {
		cause := fmt.Errorf("%w: status %s", errPermitNotActive, p.Status)
		return Permit{}, apperror.New(http.StatusConflict, apperror.CodePermitNotActive, "Permit is no longer active", cause, true)
	}

	if !now.Before(p.ExpiresAt) {
		cause := fmt.Errorf("%w at %s", errLeaseExpired, p.ExpiresAt.Format(time.RFC3339))
		return Permit{}, apperror.New(http.StatusConflict, apperror.CodePermitExpired, "Permit lease has expired, acquire a new permit", cause, true)
	}

	deadline := p.CreatedAt.Add(maxLifetime)
	next := now.Add(ttl)
	if next.After(deadline) {
		next = deadline
	}
	if !next.After(p.ExpiresAt) {
		cause := fmt.Errorf("%w: deadline %s", errMaxLifetimeReached, deadline.Format(time.RFC3339))
		return Permit{}, apperror.New(http.StatusConflict, apperror.CodeMaxLifetimeReached, "Permit reached its maximum lifetime, release it and acquire a new one", cause, true)
	}

	p.ExpiresAt = next
	p.RenewalCount++
	p.LastRenewedAt = &now

	return p, nil
}

func errPermitNotFound() error {
	return apperror.New(http.StatusNotFound, apperror.CodeNotFound, "Permit not found", nil, true)
}

func errCapacityExceeded(resource string, check limitCheck, usage int) error {
	cause := fmt.Errorf("%s limit reached for %s: usage %d, limit %d", check.scope, resource, usage, check.limit)

	return apperror.New(http.StatusTooManyRequests, apperror.CodeCapacityExceeded, "No capacity available, retry later", cause, true)
}
