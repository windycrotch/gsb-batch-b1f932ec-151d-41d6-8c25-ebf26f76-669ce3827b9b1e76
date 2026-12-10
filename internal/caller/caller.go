// Package caller carries the identity of an API caller across layers without
// taking a dependency on the HTTP framework. Handlers resolve the identity
// (authenticated subject or client address) and attach it to the request
// context; services use it to scope idempotency windows.
package caller

import "context"

type callerKey struct{}

// Anonymous is the caller identity used when neither an authenticated subject
// nor a client address is available.
const Anonymous = "anonymous"

// WithValue returns a context carrying the caller identity. Empty values are
// normalized to Anonymous so idempotency keys stay well-formed.
func WithValue(ctx context.Context, value string) context.Context {
	if value == "" {
		value = Anonymous
	}
	return context.WithValue(normalize(ctx), callerKey{}, value)
}

// FromContext returns the caller identity stored in ctx, or Anonymous when the
// context carries none.
func FromContext(ctx context.Context) string {
	if ctx != nil {
		if value, ok := ctx.Value(callerKey{}).(string); ok && value != "" {
			return value
		}
	}
	return Anonymous
}

func normalize(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}
