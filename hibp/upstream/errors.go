// Package upstream implements the resilient HTTP layer used by the HIBP
// Steampipe plugin.
//
// It provides three guarantees that the raw go-hibp client did not:
//
//   - Bounded, context-aware retry with exponential backoff for rate limiting
//     (HTTP 429) and transient server errors. Exhaustion returns a typed,
//     recognizable error instead of an empty result or an infinite sleep.
//   - A capacity-bounded LRU result cache plus per-key singleflight
//     coalescing, so concurrent and repeated requests for the same query key
//     hit the upstream at most once.
//   - Every HTTP request and backoff wait is bound to the caller context, so
//     cancellation and query limits stop in-flight work promptly.
package upstream

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Recognizable sentinel errors. Callers should use errors.Is/errors.As rather
// than matching on error strings.
var (
	// ErrRateLimitExhausted is wrapped by *RateLimitError when the upstream
	// keeps returning HTTP 429 until the retry policy is exhausted (or the
	// retry time budget is consumed).
	ErrRateLimitExhausted = errors.New("hibp upstream rate limit retries exhausted")

	// ErrRetriesExhausted is wrapped by *APIError / transport errors when
	// transient failures persist across all configured attempts.
	ErrRetriesExhausted = errors.New("hibp upstream retries exhausted")
)

// APIError describes a non-2xx upstream response that was returned to the
// caller. 429 responses are reported as *RateLimitError instead.
type APIError struct {
	// Method and URL of the failed request.
	Method string
	URL    string
	// StatusCode is the HTTP status code (e.g. 404).
	StatusCode int
	// Status is the raw HTTP status line (e.g. "404 Not Found").
	Status string
	// Body contains the (truncated) response body.
	Body string
	// Attempts is how many HTTP requests were made for the logical call.
	Attempts int
	// Exhausted is true when retries were attempted and all failed.
	Exhausted bool
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("hibp upstream %s %s failed: API responded with %s", e.Method, e.URL, e.Status)
	if e.Body != "" {
		msg += " - " + truncateBody(e.Body)
	}
	if e.Attempts > 1 {
		msg += fmt.Sprintf(" (after %d attempts)", e.Attempts)
	}
	return msg
}

// Unwrap exposes ErrRetriesExhausted when the error is the result of a
// retried, still-failing call.
func (e *APIError) Unwrap() error {
	if e.Exhausted {
		return ErrRetriesExhausted
	}
	return nil
}

// NotFound reports whether the upstream responded with HTTP 404.
func (e *APIError) NotFound() bool { return e.StatusCode == 404 }

// RateLimitError is returned when HTTP 429 responses persist until the retry
// policy gives up. It wraps ErrRateLimitExhausted.
type RateLimitError struct {
	// URL of the rate-limited request.
	URL string
	// Attempts is the total number of HTTP requests made.
	Attempts int
	// LastStatus is the last HTTP status code (normally 429).
	LastStatus int
	// RetryAfter is the last Retry-After header value, if any.
	RetryAfter string
	// Body is the last response body (truncated).
	Body string
	// Reason explains why retrying stopped: "max_attempts" or "time_budget".
	Reason string
	// Waited is the total backoff time spent before giving up.
	Waited time.Duration
}

func (e *RateLimitError) Error() string {
	msg := fmt.Sprintf("hibp upstream rate limited (HTTP %d) for %s: gave up after %d attempt(s)",
		e.LastStatus, e.URL, e.Attempts)
	if e.Reason != "" {
		msg += " (" + e.Reason + ")"
	}
	if e.RetryAfter != "" {
		msg += ", Retry-After=" + e.RetryAfter
	}
	if e.Body != "" {
		msg += " - " + truncateBody(e.Body)
	}
	return msg
}

// Unwrap makes errors.Is(err, ErrRateLimitExhausted) succeed.
func (e *RateLimitError) Unwrap() error { return ErrRateLimitExhausted }

// IsRateLimitError reports whether err is a *RateLimitError (or wraps one).
func IsRateLimitError(err error) bool {
	var rl *RateLimitError
	return errors.As(err, &rl)
}

// IsNotFound reports whether err is an upstream 404 (or wraps an *APIError
// with status 404).
func IsNotFound(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.NotFound()
	}
	return false
}

func truncateBody(body string) string {
	const max = 512
	body = strings.TrimSpace(body)
	if len(body) <= max {
		return body
	}
	return body[:max] + "...(truncated)"
}
