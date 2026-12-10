package connector

import (
	"context"
	"time"

	"go.mau.fi/mautrix-meta/pkg/connector/reconnect"
)

// fbLoopGrace bounds how long disconnect waits for generation-bound background
// loops (the parsed-table handler and the periodic force-refresh loop) to exit
// after cancellation. The old code fired cancel handles and never waited, so a
// loop could outlive the reconnect that replaced it.
const fbLoopGrace = 5 * time.Second

// newFBGeneration installs a fresh connection generation for the current
// attempt and fully cleans up the previous one. The generation context is the
// single cancellation root shared by the connect/retry chain, the table-handling
// loop and the periodic reconnect loop; this replaces the previous
// atomic.Pointer cancel-handle swaps that could race when reconnects overlapped.
func (m *MetaClient) newFBGeneration(parent context.Context) *reconnect.Generation {
	gen := reconnect.NewGeneration(parent, m.fbGenSeq.Add(1))
	m.fbGenMu.Lock()
	old := m.fbGen
	m.fbGen = gen
	m.fbGenMu.Unlock()
	if old != nil {
		old.Cancel()
		if !old.Close(fbLoopGrace) {
			m.UserLogin.Log.Warn().Msg("Previous reconnect generation had background loops still running after the grace period")
		}
	}
	return gen
}

// currentFBGeneration returns the active generation (may be nil).
func (m *MetaClient) currentFBGeneration() *reconnect.Generation {
	m.fbGenMu.Lock()
	defer m.fbGenMu.Unlock()
	return m.fbGen
}

// closeFBGeneration cancels the active generation and waits for its tracked
// loops to stop. It is idempotent-ish: after the first call the pointer is
// cleared, so later calls are no-ops.
func (m *MetaClient) closeFBGeneration() {
	m.fbGenMu.Lock()
	gen := m.fbGen
	m.fbGen = nil
	m.fbGenMu.Unlock()
	if gen == nil {
		return
	}
	gen.Cancel()
	if !gen.Close(fbLoopGrace) {
		m.UserLogin.Log.Warn().Msg("Reconnect generation background loops did not stop within the grace period")
	}
}

// goFBLoop starts fn as a generation-tracked background loop. If no generation
// exists (defensive), it falls back to an untracked goroutine.
func (m *MetaClient) goFBLoop(fn func(ctx context.Context)) {
	if gen := m.currentFBGeneration(); gen != nil {
		gen.Go(fn)
		return
	}
	go fn(context.Background())
}
