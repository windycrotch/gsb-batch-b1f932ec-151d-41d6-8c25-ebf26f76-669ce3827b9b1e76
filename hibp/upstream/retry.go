package upstream

import (
	"context"
	"math"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// RetryPolicy bounds and shapes upstream retries.
type RetryPolicy struct {
	// MaxAttempts is the total number of HTTP attempts for one logical call
	// (the initial attempt counts). Default 4 (initial + 3 retries).
	MaxAttempts int
	// BaseDelay is the delay before the first retry.
	BaseDelay time.Duration
	// MaxDelay caps the exponential backoff and any Retry-After wait.
	MaxDelay time.Duration
	// Multiplier grows the backoff after each retry (e.g. 2 doubles it).
	Multiplier float64
	// Jitter adds deterministic-by-default? No: when true, a small random
	// factor is applied to spread retries. Tests and the acceptance runner
	// disable jitter for reproducible timing.
	Jitter bool
	// MaxElapsed is the hard ceiling on total backoff waiting for one logical
	// call. 0 disables the budget. The default (3s) matches the requirement
	// that a rate-limited query either succeeds quickly or fails explicitly
	// instead of waiting forever.
	MaxElapsed time.Duration
}

// DefaultRetryPolicy returns the production retry settings: up to 4 attempts
// with exponential backoff (200ms -> 400ms -> 800ms, capped at 1s), jitter
// and a 3s total wait budget.
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{
		MaxAttempts: 4,
		BaseDelay:   200 * time.Millisecond,
		MaxDelay:    time.Second,
		Multiplier:  2,
		Jitter:      true,
		MaxElapsed:  3 * time.Second,
	}
}

func (p RetryPolicy) withDefaults() RetryPolicy {
	d := DefaultRetryPolicy()
	if p.MaxAttempts <= 0 {
		p.MaxAttempts = d.MaxAttempts
	}
	if p.BaseDelay <= 0 {
		p.BaseDelay = d.BaseDelay
	}
	if p.MaxDelay <= 0 {
		p.MaxDelay = d.MaxDelay
	}
	if p.Multiplier <= 0 {
		p.Multiplier = d.Multiplier
	}
	if p.MaxElapsed < 0 {
		p.MaxElapsed = d.MaxElapsed
	}
	// Jitter is opt-in configuration; keep the caller's value (default false
	// on the zero value, but New() fills the production default explicitly).
	return p
}

// backoff returns the delay before retry number retry (1-based). The sequence
// is BaseDelay * Multiplier^(retry-1), capped at MaxDelay, with optional
// jitter in [0.5, 1.0] of the computed delay.
func (p RetryPolicy) backoff(retry int) time.Duration {
	if retry < 1 {
		retry = 1
	}
	exp := math.Pow(p.Multiplier, float64(retry-1))
	d := time.Duration(float64(p.BaseDelay) * exp)
	if d > p.MaxDelay || d < 0 {
		d = p.MaxDelay
	}
	if p.Jitter {
		// Avoid the global rand lock contention is irrelevant here; the
		// package-level source is safe for concurrent use.
		factor := 0.5 + rand.Float64()*0.5
		d = time.Duration(float64(d) * factor)
	}
	if d <= 0 {
		d = p.BaseDelay
	}
	return d
}

// parseRetryAfter parses an HTTP Retry-After header value which is either
// delay-seconds (e.g. "2") or an HTTP-date. A zero duration means "no usable
// hint".
func parseRetryAfter(header string, now time.Time) time.Duration {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0
	}
	if secs, err := strconv.Atoi(header); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(header); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}

// waitDelay combines exponential backoff with the server's Retry-After hint
// and clamps the result to the remaining retry time budget.
func (p RetryPolicy) waitDelay(retry int, retryAfter time.Duration, deadline time.Time) time.Duration {
	d := p.backoff(retry)
	if retryAfter > d {
		d = retryAfter
	}
	if !deadline.IsZero() {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return 0
		}
		if d > remaining {
			d = remaining
		}
	}
	return d
}

// sleepContext waits for d or until ctx is done. It returns false if the
// context was canceled before the wait elapsed.
func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
