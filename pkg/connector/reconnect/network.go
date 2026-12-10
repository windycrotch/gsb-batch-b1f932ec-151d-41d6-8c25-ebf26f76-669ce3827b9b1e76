package reconnect

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// Sentinel network errors mirror the httpclient/messagix error taxonomy that
// the real connector classifies into retryable vs permanent failures.
var (
	// ErrTransientNetwork models a jitter-induced dial/socket failure.
	ErrTransientNetwork = errors.New("sim: transient network failure")
	// ErrBadCredentials models an invalidated token / unauthorized close that
	// must land in the permanent failure state without retry.
	ErrBadCredentials = &PermanentError{Reason: "bad credentials", Err: errors.New("sim: token invalidated / unauthorized")}
	// ErrCheckpoint models a permanent challenge/checkpoint requirement.
	ErrCheckpoint = &PermanentError{Reason: "checkpoint required", Err: errors.New("sim: checkpoint required")}
)

// DialPlan controls fault injection for individual dial attempts.
type DialPlan struct {
	// Delay is the simulated handshake latency added to every dial.
	Delay time.Duration
	// Jitter adds uniform random [0,Jitter) delay.
	Jitter time.Duration
	// FailAttempts lists exact global dial-attempt numbers that fail with
	// ErrTransientNetwork (the attempt-level retry loop retries them).
	FailAttempts []int
	// PermanentOnAttempt is the exact global dial-attempt number that returns
	// ErrBadCredentials (terminal). 0 disables.
	PermanentOnAttempt int
	// BlockDial, if non-nil, is waited on (or cancelled by ctx) inside Dial
	// after signalling DialStarted. Used by cancellation tests.
	BlockDial <-chan struct{}
	// OnDialStart, if non-nil, is called when a dial enters the blocking
	// phase (tests use it to synchronize).
	OnDialStart func(attempt int)
}

// SimConn is a simulated network connection (the analogue of a messagix
// socket + HTTP session). It tracks close state and reports to its network.
type SimConn struct {
	id        uint64
	net       *SimNetwork
	closed    atomic.Bool
	done      chan struct{}
	createdAt time.Time
}

// ID returns the connection id.
func (c *SimConn) ID() uint64 { return c.id }

// Done returns a channel that is closed once the connection is closed.
func (c *SimConn) Done() <-chan struct{} { return c.done }

// Close releases the connection exactly once and decrements the network's
// active connection counter.
func (c *SimConn) Close() {
	if c.closed.CompareAndSwap(false, true) {
		close(c.done)
		c.net.activeConns.Add(-1)
		c.net.closedConns.Add(1)
	}
}

// Closed reports whether the connection was closed.
func (c *SimConn) Closed() bool { return c.closed.Load() }

// SimNetwork is the local simulated network. It counts opened/closed
// connections so tests can prove cancelled/failed attempts release every
// connection, and it scripts latency/faults per session.
type SimNetwork struct {
	mu sync.Mutex

	plan DialPlan
	rng  *lockedRand

	nextConnID     atomic.Uint64
	activeConns    atomic.Int64
	openedConns    atomic.Int64
	closedConns    atomic.Int64
	dialAttempts   atomic.Int64
	transientFails atomic.Int64
}

// NewSimNetwork creates a network with the given plan.
func NewSimNetwork(plan DialPlan) *SimNetwork {
	return &SimNetwork{plan: plan, rng: newLockedRand(1234)}
}

// SetPlan replaces the dial plan (used to remove a blocking/fault script
// between a cancelled attempt and its recovery).
func (n *SimNetwork) SetPlan(plan DialPlan) {
	n.mu.Lock()
	n.plan = plan
	n.mu.Unlock()
}

// ActiveConns returns the number of currently open connections.
func (n *SimNetwork) ActiveConns() int64 { return n.activeConns.Load() }

// DialCounters returns opened, closed and dial-attempt totals.
func (n *SimNetwork) DialCounters() (opened, closed, attempts, transientFails int64) {
	return n.openedConns.Load(), n.closedConns.Load(), n.dialAttempts.Load(), n.transientFails.Load()
}

// Dial simulates establishing a connection. It honors ctx cancellation, applies
// the configured latency and fault script, and on success registers a SimConn.
func (n *SimNetwork) Dial(ctx context.Context) (*SimConn, error) {
	attempt := n.dialAttempts.Add(1)
	n.mu.Lock()
	plan := n.plan
	n.mu.Unlock()

	if plan.Delay > 0 || plan.Jitter > 0 {
		delay := plan.Delay
		if plan.Jitter > 0 {
			delay += time.Duration(n.rng.Int63n(int64(plan.Jitter)))
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
	}

	if plan.OnDialStart != nil {
		plan.OnDialStart(int(attempt))
	}
	if plan.BlockDial != nil {
		select {
		case <-plan.BlockDial:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	// Fault script is evaluated against the per-network attempt number so a
	// reconnect's internal retries and later reconnects share the schedule.
	if plan.PermanentOnAttempt > 0 && int(attempt) == plan.PermanentOnAttempt {
		return nil, ErrBadCredentials
	}
	for _, failAt := range plan.FailAttempts {
		if int(attempt) == failAt {
			n.transientFails.Add(1)
			return nil, ErrTransientNetwork
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	conn := &SimConn{id: n.nextConnID.Add(1), net: n, done: make(chan struct{}), createdAt: time.Now()}
	n.activeConns.Add(1)
	n.openedConns.Add(1)
	return conn, nil
}

// lockedRand is a mutex-protected math/rand source (the stress runner calls
// Dial from many session goroutines).
type lockedRand struct {
	mu sync.Mutex
	r  randInt64N
}

func newLockedRand(seed uint64) *lockedRand {
	// A private math/rand/v2 Rand is not safe for concurrent use; wrap it.
	return &lockedRand{r: newRandSource(seed)}
}

func (r *lockedRand) Int63n(n int64) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.r.Int64N(n)
}
