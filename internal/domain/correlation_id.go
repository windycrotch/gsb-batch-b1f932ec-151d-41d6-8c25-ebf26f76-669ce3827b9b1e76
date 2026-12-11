package domain

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"sync"
	"sync/atomic"
)

// idGenCtxKey is the context key used by WithCorrelationIDGenerator to
// override correlation group ID generation in deterministic scenarios (tests,
// repeatable local samples). It is intentionally unexported.
type idGenCtxKey struct{}

// IDGenerator produces opaque identifier strings. Implementations must be safe
// for concurrent use.
type IDGenerator interface {
	NewID() string
}

// WithCorrelationIDGenerator returns a child context whose correlation group ID
// generator is overridden by gen. When such a context is installed (see
// UseCorrelationIDContext), NewCorrelationGroupID uses it instead of
// crypto/rand, making correlation group assignments fully reproducible across
// repeated runs of the same scenario.
func WithCorrelationIDGenerator(ctx context.Context, gen IDGenerator) context.Context {
	return context.WithValue(ctx, idGenCtxKey{}, gen)
}

// generatorFromContext returns the override generator attached to ctx, or nil
// when none is present.
func generatorFromContext(ctx context.Context) IDGenerator {
	if ctx == nil {
		return nil
	}
	gen, _ := ctx.Value(idGenCtxKey{}).(IDGenerator)
	return gen
}

// idGenMu protects idGenCtx, the process-wide override context consulted by
// NewCorrelationGroupID. The correlator rules call NewCorrelationGroupID() with
// no arguments (their interfaces predate deterministic-ID support), so the
// override is installed process-wide at the start of each reconcile rather than
// threaded through every rule signature.
var (
	idGenMu  sync.RWMutex
	idGenCtx context.Context
)

// UseCorrelationIDContext installs ctx (typically built with
// WithCorrelationIDGenerator) as the process-wide generator context. Pass nil
// to restore random ID generation.
func UseCorrelationIDContext(ctx context.Context) {
	idGenMu.Lock()
	idGenCtx = ctx
	idGenMu.Unlock()
}

// NewCorrelationGroupID returns a 12-character lowercase hex string suitable
// for use as a correlation group identifier. When an override generator has
// been installed via UseCorrelationIDContext it is used instead of random
// bytes, which keeps repeated runs of an identical input scenario identical.
func NewCorrelationGroupID() string {
	idGenMu.RLock()
	ctx := idGenCtx
	idGenMu.RUnlock()
	if gen := generatorFromContext(ctx); gen != nil {
		return gen.NewID()
	}
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		panic("correlation: failed to read random bytes: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// SequentialIDGenerator returns deterministic IDs of the form
// "<prefix>000001", "<prefix>000002", ... so repeated scenario runs produce
// byte-identical group identifiers. Safe for concurrent use.
type SequentialIDGenerator struct {
	prefix string
	n      atomic.Uint64
}

// NewSequentialIDGenerator builds a SequentialIDGenerator with the given
// prefix (e.g. "grp-").
func NewSequentialIDGenerator(prefix string) *SequentialIDGenerator {
	return &SequentialIDGenerator{prefix: prefix}
}

// NewID implements IDGenerator.
func (g *SequentialIDGenerator) NewID() string {
	n := g.n.Add(1)
	const digits = "0123456789abcdef"
	b := make([]byte, 6)
	for i := len(b) - 1; i >= 0; i-- {
		b[i] = digits[n&0xf]
		n >>= 4
	}
	return g.prefix + string(b)
}
