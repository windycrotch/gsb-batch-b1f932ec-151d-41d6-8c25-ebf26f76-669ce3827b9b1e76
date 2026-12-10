package reconnect

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// BootstrapMode describes which connection path an attempt used.
type BootstrapMode int

const (
	// BootstrapUnknown is the zero value before the first attempt.
	BootstrapUnknown BootstrapMode = iota
	// BootstrapCached resumed from a valid persisted reconnection checkpoint.
	BootstrapCached
	// BootstrapFull loaded the full message source because the cache was
	// missing, corrupt, unreadable, or disabled.
	BootstrapFull
)

func (m BootstrapMode) String() string {
	switch m {
	case BootstrapCached:
		return "cached"
	case BootstrapFull:
		return "full"
	default:
		return "unknown"
	}
}

// SessionConfig configures one simulated login session.
type SessionConfig struct {
	// ID is the stable login/session identifier.
	ID string
	// Network is the simulated network (shared fault/resource accounting).
	Network *SimNetwork
	// Source is the simulated message source.
	Source *MessageSource
	// Cache is the reconnection checkpoint store.
	Cache Cache
	// Progress is the processing-position tracker; a fresh one is created when nil.
	Progress *ProgressTracker
	// Sink receives delivered messages; a CollectingSink is created when nil.
	Sink Sink
	// Recorder receives successful trigger->connected latencies.
	Recorder *LatencyRecorder

	// MaxDialRetries is the number of extra transient dial attempts inside one
	// reconnect (default 2 => up to 3 dials). Permanent errors are never retried.
	MaxDialRetries int
	// RetryBaseDelay / RetryMaxDelay bound the exponential backoff between
	// transient dial retries.
	RetryBaseDelay time.Duration
	RetryMaxDelay  time.Duration
	// ProcessDelay is simulated per-message handling time.
	ProcessDelay time.Duration
	// LoopGraceTimeout is how long cleanup waits for tracked loops to exit.
	LoopGraceTimeout time.Duration
	// PeriodicInterval, when >0, starts a periodic force-reconnect loop
	// (analogue of periodicReconnect).
	PeriodicInterval time.Duration
	// AutoRecoverDrop starts a link watcher that moves an unexpected drop to
	// StateTransientDisconnect and triggers a serialized reconnect.
	AutoRecoverDrop bool
	// StateHistoryCap bounds the retained state-transition log (0 => default).
	// The long stress/soak runs use a small cap so diagnostics cannot retain
	// memory across hundreds of thousands of reconnects.
	StateHistoryCap int
}

func (c *SessionConfig) withDefaults() {
	if c.MaxDialRetries <= 0 {
		c.MaxDialRetries = 2
	}
	if c.RetryBaseDelay <= 0 {
		c.RetryBaseDelay = 5 * time.Millisecond
	}
	if c.RetryMaxDelay <= 0 {
		c.RetryMaxDelay = 100 * time.Millisecond
	}
	if c.LoopGraceTimeout <= 0 {
		c.LoopGraceTimeout = 2 * time.Second
	}
}

// Session is one login session's reconnect lifecycle. All public entry points
// are safe for concurrent use; the Gate guarantees a single effective attempt.
type Session struct {
	cfg SessionConfig

	hub  *stateHub
	gate Gate

	bgCtx    context.Context
	bgCancel context.CancelFunc

	genMu sync.Mutex
	gen   *Generation

	currentConn atomic.Pointer[SimConn]

	progress *ProgressTracker
	sink     Sink
	recorder *LatencyRecorder

	syncCursor    atomic.Int64
	bootstrapMode atomic.Int32
	fallbackCount atomic.Int64
	cacheSaveErrs atomic.Int64
	leakCount     atomic.Int64
	reconnects    atomic.Uint64
	lastLatencyNS atomic.Int64
	permanent     atomic.Bool

	driversWG sync.WaitGroup
	closeOnce sync.Once
}

// NewSession creates a session from cfg, filling in default collaborators.
func NewSession(cfg SessionConfig) *Session {
	cfg.withDefaults()
	if cfg.Cache == nil {
		cfg.Cache = NewMemoryCache()
	}
	progress := cfg.Progress
	if progress == nil {
		progress = NewProgressTracker()
	}
	sink := cfg.Sink
	if sink == nil {
		sink = NewCollectingSink(0)
	}
	recorder := cfg.Recorder
	if recorder == nil {
		recorder = NewLatencyRecorder()
	}
	bgCtx, bgCancel := context.WithCancel(context.Background())
	return &Session{
		cfg:      cfg,
		hub:      newStateHubCap(StateIdle, cfg.StateHistoryCap),
		bgCtx:    bgCtx,
		bgCancel: bgCancel,
		progress: progress,
		sink:     sink,
		recorder: recorder,
	}
}

// ID returns the session id.
func (s *Session) ID() string { return s.cfg.ID }

// State returns the current lifecycle state.
func (s *Session) State() State { return s.hub.Get() }

// StateHistory returns the recorded state transitions.
func (s *Session) StateHistory() []StateEvent { return s.hub.History() }

// WaitForState waits until the session reaches want or ctx expires.
func (s *Session) WaitForState(ctx context.Context, want State) (State, error) {
	return s.hub.WaitFor(ctx, want)
}

// WaitForTransition waits until the state history contains a transition to want.
func (s *Session) WaitForTransition(ctx context.Context, want State) error {
	return s.hub.WaitForTransition(ctx, want)
}

// Progress exposes the progress tracker.
func (s *Session) Progress() *ProgressTracker { return s.progress }

// Sink exposes the delivery sink.
func (s *Session) Sink() Sink { return s.sink }

// Recorder exposes the latency recorder.
func (s *Session) Recorder() *LatencyRecorder { return s.recorder }

// GateActive reports whether an attempt is currently in flight.
func (s *Session) GateActive() bool { return s.gate.Active() }

// ReconnectCount returns the number of successful/started reconnect triggers.
func (s *Session) ReconnectCount() uint64 { return s.reconnects.Load() }

// LastLatency returns the most recent successful trigger->connected duration.
func (s *Session) LastLatency() time.Duration {
	return time.Duration(s.lastLatencyNS.Load())
}

// BootstrapMode returns the mode used by the most recent attempt.
func (s *Session) BootstrapMode() BootstrapMode {
	return BootstrapMode(s.bootstrapMode.Load())
}

// CacheFallbackCount returns how many attempts discarded a missing/corrupt
// cache and used the full path.
func (s *Session) CacheFallbackCount() int64 { return s.fallbackCount.Load() }

// LeakCount returns how many generation cleanups failed to stop all tracked
// loops within the grace timeout (must be zero in healthy runs).
func (s *Session) LeakCount() int64 { return s.leakCount.Load() }

// Permanent reports whether the session is latched in permanent failure.
func (s *Session) Permanent() bool { return s.permanent.Load() }

// Resources returns the current network connection count and the number of
// generation background loops still alive.
func (s *Session) Resources() (activeConns int64, loopsAlive int64) {
	activeConns = s.cfg.Network.ActiveConns()
	s.genMu.Lock()
	g := s.gen
	s.genMu.Unlock()
	if g != nil {
		loopsAlive = g.LoopsAlive()
	}
	return
}

// ResetPermanent clears the terminal credential-failure latch after a
// re-login/credential update. The next Connect/Reconnect may run again.
func (s *Session) ResetPermanent() {
	s.permanent.Store(false)
	s.hub.Set(StateIdle)
}

// SimulateRemoteDrop closes the active connection as if the network/server
// dropped the socket unexpectedly. The link watcher (when enabled) observes
// it and drives the transient-disconnect -> reconnect flow.
func (s *Session) SimulateRemoteDrop() {
	if conn := s.currentConn.Load(); conn != nil {
		conn.Close()
	}
}

// Connect performs the initial connection (not counted as a reconnect sample).
func (s *Session) Connect(ctx context.Context) error {
	return s.trigger(ctx, false)
}

// Reconnect triggers one serialized reconnect. Concurrent callers while an
// attempt is active receive ErrBusy immediately.
func (s *Session) Reconnect(ctx context.Context) error {
	return s.trigger(ctx, true)
}

func (s *Session) trigger(ctx context.Context, recordLatency bool) error {
	if s.permanent.Load() {
		return ErrPermanentFailure
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !s.gate.TryEnter() {
		return ErrBusy
	}
	defer s.gate.Leave()

	s.reconnects.Add(1)
	start := time.Now()
	err := s.runAttempt(ctx)
	if err != nil {
		var pe *PermanentError
		if errors.As(err, &pe) {
			// State already moved to permanent_failure inside runAttempt.
		} else if errors.Is(err, context.Canceled) || errors.Is(err, ErrCanceled) {
			s.hub.Set(StateIdle)
		} else {
			s.hub.Set(StateTransientDisconnect)
		}
		return err
	}
	if recordLatency {
		d := time.Since(start)
		s.lastLatencyNS.Store(int64(d))
		s.recorder.Record(d)
	}
	return nil
}

// spawnReconnect runs a reconnect in a tracked driver goroutine (used by the
// drop watcher and periodic loop so they never join the generation they own).
func (s *Session) spawnReconnect() {
	s.driversWG.Add(1)
	go func() {
		defer s.driversWG.Done()
		_ = s.Reconnect(s.bgCtx)
	}()
}

func (s *Session) runAttempt(callCtx context.Context) error {
	s.hub.Set(StateConnecting)

	genID := s.reconnects.Load()
	gen := NewGeneration(callCtx, genID)

	// Tear down the previous generation and its connection before installing
	// the new one. This is the deterministic "disconnect" step: cancellation
	// reaches every old loop, the old socket is closed, and cleanup waits for
	// tracked loops up to the grace timeout.
	s.genMu.Lock()
	oldGen := s.gen
	s.gen = gen
	s.genMu.Unlock()
	if oldGen != nil {
		oldGen.Cancel()
	}
	if oldConn := s.currentConn.Swap(nil); oldConn != nil {
		oldConn.Close()
	}
	if oldGen != nil {
		if !oldGen.Close(s.cfg.LoopGraceTimeout) {
			s.leakCount.Add(1)
		}
	}

	// 1) Resolve bootstrap path from the reconnection cache.
	cp, mode := s.loadCheckpoint(callCtx)
	s.bootstrapMode.Store(int32(mode))
	if mode == BootstrapCached && cp != nil {
		s.syncCursor.Store(cp.SyncCursor)
	}

	// 2) Dial with bounded transient retry; permanent errors abort immediately.
	conn, err := s.dialWithRetry(gen.Context())
	if err != nil {
		s.failGeneration(gen, conn)
		return s.classifyDialError(err)
	}
	s.currentConn.Store(conn)

	// 3) Pull the sync/history batch from the simulated message source.
	cursor := s.syncCursor.Load()
	batch, err := s.cfg.Source.FetchSince(gen.Context(), cursor)
	if err != nil {
		conn.Close()
		s.currentConn.Swap(nil)
		s.failGeneration(gen, nil)
		return s.classifySourceError(err)
	}

	// 4) Process the batch with dedupe + monotonic progress, committing each
	//    message only after the downstream sink accepts it.
	for _, msg := range batch.Messages {
		if err := gen.Context().Err(); err != nil {
			conn.Close()
			s.currentConn.Swap(nil)
			s.failGeneration(gen, nil)
			return fmt.Errorf("%w: %v", ErrCanceled, err)
		}
		if s.cfg.ProcessDelay > 0 {
			timer := time.NewTimer(s.cfg.ProcessDelay)
			select {
			case <-timer.C:
			case <-gen.Context().Done():
				timer.Stop()
				conn.Close()
				s.currentConn.Swap(nil)
				s.failGeneration(gen, nil)
				return fmt.Errorf("%w: %v", ErrCanceled, gen.Context().Err())
			}
		}
		if s.progress.IsSeen(msg.ID) {
			s.progress.AddSuppressed()
			continue
		}
		if err := s.sink.Deliver(gen.Context(), msg); err != nil {
			conn.Close()
			s.currentConn.Swap(nil)
			s.failGeneration(gen, nil)
			return err
		}
		s.progress.CommitDelivered(msg)
	}

	// 5) Unified lifecycle commit point: advance the sync cursor monotonically
	//    and persist the checkpoint together with the progress snapshot.
	newCursor := cursor
	if batch.EndCursor > newCursor {
		newCursor = batch.EndCursor
	}
	if head := s.cfg.Source.HeadCursor(); head > newCursor {
		newCursor = head
	}
	s.syncCursor.Store(newCursor)
	checkpoint := &Checkpoint{
		SessionID:  s.cfg.ID,
		SyncCursor: newCursor,
		Committed:  s.progress.HighWaterSnapshot(),
		SavedAt:    time.Now().UTC(),
	}
	if raw, err := EncodeCheckpoint(checkpoint); err != nil {
		s.cacheSaveErrs.Add(1)
	} else if err := s.cfg.Cache.Save(gen.Context(), raw); err != nil {
		// A cache write failure must not block connectivity: the processed
		// progress dedupe makes the next reconnect safe, and a missing cache
		// simply selects the full path.
		s.cacheSaveErrs.Add(1)
	}

	// 6) Install long-lived background loops bound to this generation.
	if s.cfg.AutoRecoverDrop {
		activeConn := conn
		gen.Go(func(ctx context.Context) { s.watchLink(ctx, activeConn, gen) })
	}
	if s.cfg.PeriodicInterval > 0 {
		interval := s.cfg.PeriodicInterval
		gen.Go(func(ctx context.Context) { s.periodicLoop(ctx, interval) })
	}

	s.hub.Set(StateConnected)
	return nil
}

// failGeneration releases the resources of a failed attempt and moves the
// generation to closed. The caller has already closed the conn when applicable.
func (s *Session) failGeneration(gen *Generation, _ *SimConn) {
	if !gen.Close(s.cfg.LoopGraceTimeout) {
		s.leakCount.Add(1)
	}
	// Ensure the session's current-gen pointer does not keep a dead generation.
	s.genMu.Lock()
	if s.gen == gen {
		s.gen = nil
	}
	s.genMu.Unlock()
}

func (s *Session) classifyDialError(err error) error {
	var pe *PermanentError
	if errors.As(err, &pe) {
		s.permanent.Store(true)
		s.hub.Set(StatePermanentFailure)
		return pe
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, ErrCanceled) {
		return fmt.Errorf("%w: %v", ErrCanceled, err)
	}
	s.hub.Set(StateTransientDisconnect)
	return err
}

func (s *Session) classifySourceError(err error) error {
	var pe *PermanentError
	if errors.As(err, &pe) {
		s.permanent.Store(true)
		s.hub.Set(StatePermanentFailure)
		return pe
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("%w: %v", ErrCanceled, err)
	}
	s.hub.Set(StateTransientDisconnect)
	return err
}

func (s *Session) loadCheckpoint(ctx context.Context) (*Checkpoint, BootstrapMode) {
	raw, err := s.cfg.Cache.Load(ctx)
	if err != nil {
		s.fallbackCount.Add(1)
		if errors.Is(err, ErrCacheMissing) {
			return nil, BootstrapFull
		}
		// Corruption or store I/O error: discard and use the full path.
		_ = s.cfg.Cache.Delete(ctx)
		return nil, BootstrapFull
	}
	cp, decErr := DecodeCheckpoint(raw)
	if decErr != nil || cp.SessionID != s.cfg.ID {
		s.fallbackCount.Add(1)
		_ = s.cfg.Cache.Delete(ctx)
		return nil, BootstrapFull
	}
	return cp, BootstrapCached
}

// dialWithRetry performs bounded retries for transient dial failures.
// PermanentError and context cancellation abort immediately.
func (s *Session) dialWithRetry(ctx context.Context) (*SimConn, error) {
	var lastErr error
	maxAttempts := s.cfg.MaxDialRetries + 1
	backoff := s.cfg.RetryBaseDelay
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		conn, err := s.cfg.Network.Dial(ctx)
		if err == nil {
			return conn, nil
		}
		lastErr = err
		var pe *PermanentError
		if errors.As(err, &pe) {
			return nil, err
		}
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		if attempt == maxAttempts {
			break
		}
		timer := time.NewTimer(backoff)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
		timer.Stop()
		backoff *= 2
		if backoff > s.cfg.RetryMaxDelay {
			backoff = s.cfg.RetryMaxDelay
		}
	}
	return nil, lastErr
}

// watchLink is the tracked drop-detection loop for one connected generation.
func (s *Session) watchLink(ctx context.Context, conn *SimConn, gen *Generation) {
	select {
	case <-conn.Done():
		if ctx.Err() != nil || gen.Closed() {
			return
		}
		s.hub.Set(StateTransientDisconnect)
		s.spawnReconnect()
	case <-ctx.Done():
	}
}

// periodicLoop models the forced-refresh timer (periodicReconnect). Each tick
// spawns a serialized reconnect driver and returns to waiting; generation
// cancellation stops the loop promptly.
func (s *Session) periodicLoop(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.spawnReconnect()
		case <-ctx.Done():
			return
		}
	}
}

// Close permanently shuts the session down: cancels the background context and
// current generation, closes the connection, and waits for spawned drivers and
// tracked loops. It is idempotent.
func (s *Session) Close() {
	s.closeOnce.Do(func() {
		s.bgCancel()
		s.genMu.Lock()
		gen := s.gen
		s.gen = nil
		s.genMu.Unlock()
		if conn := s.currentConn.Swap(nil); conn != nil {
			conn.Close()
		}
		if gen != nil {
			if !gen.Close(s.cfg.LoopGraceTimeout) {
				s.leakCount.Add(1)
			}
		}
		s.driversWG.Wait()
	})
}
