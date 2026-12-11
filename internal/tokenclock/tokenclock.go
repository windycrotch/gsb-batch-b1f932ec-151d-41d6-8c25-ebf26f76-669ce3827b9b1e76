// Package tokenclock holds the time-window predicates shared by every token
// verification path.
//
// JWT and PASETO are verified by different libraries with different claim
// representations, but a token's acceptance window must not depend on which
// family it belongs to. The bounds below are therefore implemented once and
// used by both paths:
//
//   - exp is exclusive: a token whose exp equals now is already expired, as
//     RFC 7519 section 4.1.4 requires the current time to be strictly before
//     exp.
//   - nbf is inclusive: a token whose nbf equals now is already valid, as
//     RFC 7519 section 4.1.5 requires the current time to be at or after nbf.
//   - A tolerance is applied to both ends: exp is allowed to lie tolerance in
//     the past, and nbf is allowed to lie tolerance in the future.
//
// A negative tolerance would narrow the window rather than widen it, so callers
// reject one before reaching these predicates.
package tokenclock

import "time"

// Expired reports whether now has reached exp, allowing tolerance of skew.
//
// The bound is inclusive of exp itself: a token whose exp equals now is expired.
func Expired(now, exp time.Time, skew time.Duration) bool {
	return !now.Before(exp.Add(skew))
}

// NotYetValid reports whether nbf still lies ahead of now, allowing tolerance of
// skew.
//
// The bound is exclusive of nbf itself: a token whose nbf equals now is valid.
func NotYetValid(now, nbf time.Time, skew time.Duration) bool {
	return now.Add(skew).Before(nbf)
}

// IssuedInFuture reports whether iat lies ahead of now, allowing tolerance of
// skew.
//
// It has the same shape as NotYetValid: a token issued farther in the future
// than the tolerance is rejected, while one issued inside the tolerance is not.
// Only the JWT path applies this rule; PASETO has no iat rule.
func IssuedInFuture(now, iat time.Time, skew time.Duration) bool {
	return now.Add(skew).Before(iat)
}
