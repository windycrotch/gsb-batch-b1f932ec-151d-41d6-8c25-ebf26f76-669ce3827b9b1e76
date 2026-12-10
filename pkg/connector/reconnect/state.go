// Package reconnect implements the serialized connection-lifecycle engine used
// by the Meta/Facebook-Messenger bridge connector and the locally reproducible
// simulation harness that verifies its invariants.
//
// The engine models the four observable lifecycle states required by the bridge
// contract:
//
//	connecting -> connected -> transient_disconnect -> connecting -> ...
//	connecting/... -> permanent_failure (terminal until credentials change)
//
// Every session owns a single Gate so that concurrent reconnect triggers are
// coalesced: exactly one attempt is active at a time and every loser returns
// immediately with ErrBusy instead of queueing. Each attempt runs inside a
// Generation whose context cancellation and WaitGroup-tracked goroutines give
// deterministic cleanup: cancelled or failed attempts release their network
// connections and background loops before the next attempt starts.
//
// The package is intentionally dependency-free (standard library only) so the
// stress and recovery probes run without any external services or credentials.
package reconnect

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// State is the observable connection lifecycle state of one login session.
type State string

const (
	// StateIdle is the initial/clean state before the first connection and
	// the state a fully cancelled attempt settles into.
	StateIdle State = "idle"
	// StateConnecting means a connection attempt is in progress.
	StateConnecting State = "connecting"
	// StateConnected means the session is usable and the initial sync batch has
	// been processed and committed.
	StateConnected State = "connected"
	// StateTransientDisconnect means the live link dropped but the credentials
	// are still valid; an automatic/explicit reconnect is underway or due.
	StateTransientDisconnect State = "transient_disconnect"
	// StatePermanentFailure is terminal: credentials were rejected (or the
	// server demanded a checkpoint/consent). No automatic retry may happen
	// until the credential is explicitly reset.
	StatePermanentFailure State = "permanent_failure"
)

// ErrBusy is returned by a reconnect trigger when another attempt for the same
// session is already active. Callers must treat it as "the in-flight attempt
// covers my request", not as a failure.
var ErrBusy = errors.New("reconnect: another reconnect attempt is already active")

// ErrPermanentFailure is returned when a session is in the terminal permanent
// failure state and a new attempt is requested without a credential reset.
var ErrPermanentFailure = errors.New("reconnect: permanent credential failure; reset credentials before reconnecting")

// ErrCanceled wraps context.Canceled for attempts aborted by their caller.
var ErrCanceled = errors.New("reconnect: attempt canceled")

// PermanentError marks a network/source failure that must move the session to
// StatePermanentFailure and must never be retried inside the attempt.
type PermanentError struct {
	Reason string
	Err    error
}

func (e *PermanentError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("reconnect: permanent failure (%s): %v", e.Reason, e.Err)
	}
	return "reconnect: permanent failure: " + e.Reason
}

func (e *PermanentError) Unwrap() error { return e.Err }

// AsPermanent reports whether err is a *PermanentError.
func AsPermanent(err error) (*PermanentError, bool) {
	var pe *PermanentError
	if errors.As(err, &pe) {
		return pe, true
	}
	return nil, false
}

// ValidTransition documents the allowed state edges. The engine itself enforces
// monotonic terminal handling rather than rejecting every edge (cancellation
// can return a connecting attempt to idle), but this table is used by tests
// and the state hub to describe the contract.
func ValidTransition(from, to State) bool {
	if from == to {
		return true
	}
	switch from {
	case StateIdle:
		return to == StateConnecting
	case StateConnecting:
		return to == StateConnected ||
			to == StateTransientDisconnect ||
			to == StatePermanentFailure ||
			to == StateIdle
	case StateConnected:
		return to == StateTransientDisconnect ||
			to == StateConnecting || // explicit reconnect / force refresh
			to == StatePermanentFailure ||
			to == StateIdle
	case StateTransientDisconnect:
		return to == StateConnecting ||
			to == StateConnected ||
			to == StatePermanentFailure ||
			to == StateIdle
	case StatePermanentFailure:
		// Only an explicit credential reset may leave the terminal state.
		return to == StateIdle || to == StateConnecting
	default:
		return false
	}
}

// maxStateHistory bounds the retained transition log. The engine only needs
// recent history for diagnostics and the transition waiters; an unbounded log
// would itself be a memory leak during a 30-minute reconnect soak.
const maxStateHistory = 512

// stateHub is a broadcast-capable state holder. WaitForState lets tests wait
// deterministically instead of sleeping.
type stateHub struct {
	mu         sync.Mutex
	current    State
	changed    chan struct{}
	history    []StateEvent
	historyCap int
	seq        uint64
}

// StateEvent is one recorded state transition with a monotonic sequence number.
type StateEvent struct {
	Seq  int
	From State
	To   State
	At   time.Time
}

func newStateHub(initial State) *stateHub {
	return newStateHubCap(initial, maxStateHistory)
}

func newStateHubCap(initial State, cap int) *stateHub {
	if cap <= 0 {
		cap = maxStateHistory
	}
	h := &stateHub{current: initial, changed: make(chan struct{}), historyCap: cap}
	h.seq = 1
	h.history = []StateEvent{{Seq: 0, From: "", To: initial, At: time.Now()}}
	return h
}

// Set changes the state and wakes every waiter. Unknown edges are still
// recorded; the Session layer is responsible for choosing valid edges.
func (h *stateHub) Set(to State) {
	h.mu.Lock()
	from := h.current
	h.seq++
	ev := StateEvent{Seq: int(h.seq), From: from, To: to, At: time.Now()}
	h.history = append(h.history, ev)
	if len(h.history) > h.historyCap {
		h.history = h.history[len(h.history)-h.historyCap:]
	}
	h.current = to
	close(h.changed)
	h.changed = make(chan struct{})
	h.mu.Unlock()
}

func (h *stateHub) Get() State {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.current
}

// History returns a copy of the transition history.
func (h *stateHub) History() []StateEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]StateEvent, len(h.history))
	copy(out, h.history)
	return out
}

// WaitFor blocks until the hub reaches want or ctx is done. It returns the
// current state when the target is reached.
func (h *stateHub) WaitFor(ctx context.Context, want State) (State, error) {
	for {
		h.mu.Lock()
		cur := h.current
		ch := h.changed
		h.mu.Unlock()
		if cur == want {
			return cur, nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return h.Get(), ctx.Err()
		}
	}
}

// WaitForTransition waits until a transition INTO want has been recorded in
// the history (it does not require the state to currently equal want, which
// matters when the state moves on quickly, e.g. transient_disconnect followed
// immediately by connecting).
func (h *stateHub) WaitForTransition(ctx context.Context, want State) error {
	for {
		h.mu.Lock()
		found := false
		for _, ev := range h.history {
			if ev.To == want {
				found = true
				break
			}
		}
		ch := h.changed
		h.mu.Unlock()
		if found {
			return nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
