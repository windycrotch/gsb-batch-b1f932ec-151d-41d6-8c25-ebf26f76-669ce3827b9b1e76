package reconnect

import "math/rand/v2"

// newRandSource builds a locked-rand-compatible source backed by math/rand/v2.
func newRandSource(seed uint64) randInt64N {
	return rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
}

// randInt64N is the subset of *rand.Rand used by lockedRand.
type randInt64N interface {
	Int64N(n int64) int64
}
