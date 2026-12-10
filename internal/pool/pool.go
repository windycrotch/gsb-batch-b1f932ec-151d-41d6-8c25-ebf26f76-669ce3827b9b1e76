package pool

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/user/pggate/internal/logging"
	"github.com/user/pggate/internal/metrics"
)

var bufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 8192)
		return &b
	},
}

func GetBuf() *[]byte  { return bufPool.Get().(*[]byte) }
func PutBuf(b *[]byte) { bufPool.Put(b) }

const (
	// dialTimeout bounds a single TCP dial to a backend. Local mock backends
	// and refused connections fail immediately; the timeout only protects
	// against black-holed addresses.
	dialTimeout = 5 * time.Second

	// dialRetryAttempts / dialRetryBackoff shape Pool.Get's retry behaviour
	// for unreachable backends. The total worst case (~200ms of backoff) is
	// short enough for the failover budget while still smoothing transient
	// connection refusals.
	dialRetryAttempts = 3
	dialRetryBackoff  = 100 * time.Millisecond

	// idleProbeTimeout is the maximum time a checkout probe waits for an
	// unsolicited byte on an idle pooled connection. A clean PostgreSQL
	// connection at ReadyForQuery is silent, so a timeout means "alive".
	idleProbeTimeout = 1 * time.Millisecond

	// poolWaitRecheck bounds how long a saturated Get waits on an idle return
	// before re-checking capacity (needed when a Discard freed a slot).
	poolWaitRecheck = 5 * time.Millisecond

	// keepAlive settings for backend connections so dead peers are detected
	// by the OS even when no query is in flight.
	tcpKeepAliveIdle     = 15 * time.Second
	tcpKeepAliveInterval = 5 * time.Second
)

type PooledConn struct {
	Conn     net.Conn
	lastUsed time.Time
}

type Pool struct {
	address         string
	role            string           // "primary" or "replica"
	connections     chan *PooledConn // idle connections, capacity maxSize
	slots           chan struct{}    // capacity semaphore: one token per live connection
	maxSize         int
	idleTimeout     time.Duration
	cleanupInterval time.Duration
	activeCount     atomic.Int64 // checked-out connections (metrics/accounting)
	tlsConfig       *tls.Config

	mu     sync.Mutex
	closed bool
	done   chan struct{}

	// Circuit breaker
	healthy       atomic.Bool
	failures      atomic.Int64
	lastCheck     atomic.Int64 // unix nano
	failThreshold int64
}

type PoolConfig struct {
	Address         string
	Role            string
	MaxSize         int
	IdleTimeout     time.Duration
	CleanupInterval time.Duration
	TLSConfig       *tls.Config
}

func NewPool(cfg PoolConfig) *Pool {
	p := &Pool{
		address:         cfg.Address,
		role:            cfg.Role,
		maxSize:         cfg.MaxSize,
		idleTimeout:     cfg.IdleTimeout,
		cleanupInterval: cfg.CleanupInterval,
		connections:     make(chan *PooledConn, cfg.MaxSize),
		slots:           make(chan struct{}, cfg.MaxSize),
		done:            make(chan struct{}),
		tlsConfig:       cfg.TLSConfig,
		failThreshold:   3,
	}
	p.healthy.Store(true)

	// Pre-warm half the pool. Each pre-warmed connection owns one slot token.
	for i := 0; i < cfg.MaxSize/2; i++ {
		conn, err := p.createConn(context.Background())
		if err != nil {
			logging.L().Warn("pool pre-warm failed", "address", cfg.Address, "error", err)
			break
		}
		p.slots <- struct{}{}
		p.connections <- &PooledConn{Conn: conn, lastUsed: time.Now()}
	}

	p.updateMetrics()
	go p.cleanupIdleConnections()

	return p
}

func (p *Pool) Address() string { return p.address }
func (p *Pool) Role() string    { return p.role }
func (p *Pool) Healthy() bool   { return p.healthy.Load() }

func (p *Pool) SetHealthy(h bool) {
	was := p.healthy.Swap(h)
	if was != h {
		v := float64(0)
		if h {
			v = 1
			p.failures.Store(0)
		}
		metrics.BackendHealth.WithLabelValues(p.role, p.address).Set(v)
		logging.L().Info("backend health changed", "address", p.address, "healthy", h)
	}
}

func (p *Pool) RecordFailure() {
	count := p.failures.Add(1)
	if count >= p.failThreshold {
		p.SetHealthy(false)
	}
}

func (p *Pool) RecordSuccess() {
	p.failures.Store(0)
	p.SetHealthy(true)
}

// createConn opens a TCP (and optionally TLS) connection to the backend.
// The dial honours ctx and applies TCP keepalive so half-open connections
// are eventually detected.
func (p *Pool) createConn(ctx context.Context) (net.Conn, error) {
	dialer := net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: tcpKeepAliveInterval,
	}
	conn, err := dialer.DialContext(ctx, "tcp", p.address)
	if err != nil {
		return nil, err
	}
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		_ = tcpConn.SetKeepAlive(true)
		// SetKeepAliveConfig is available on modern Go; fall back to the
		// period setter when the platform/runtime does not expose it.
		if err := tcpConn.SetKeepAliveConfig(net.KeepAliveConfig{
			Enable:   true,
			Idle:     tcpKeepAliveIdle,
			Interval: tcpKeepAliveInterval,
			Count:    3,
		}); err != nil {
			_ = tcpConn.SetKeepAlivePeriod(tcpKeepAliveInterval)
		}
	}
	if p.tlsConfig != nil {
		tlsConn := tls.Client(conn, p.tlsConfig)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = tlsConn.Close()
			return nil, fmt.Errorf("TLS handshake failed: %w", err)
		}
		return tlsConn, nil
	}
	return conn, nil
}

// dialWithRetries creates a fresh backend connection with a small bounded
// retry/backoff sequence. The caller must already hold a capacity slot.
func (p *Pool) dialWithRetries(ctx context.Context) (net.Conn, error) {
	var lastErr error
	for attempt := 1; attempt <= dialRetryAttempts; attempt++ {
		conn, err := p.createConn(ctx)
		if err == nil {
			return conn, nil
		}
		lastErr = err
		p.RecordFailure()
		if attempt < dialRetryAttempts {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(dialRetryBackoff):
			}
		}
	}
	return nil, fmt.Errorf("failed to connect to %s after %d attempts: %w", p.address, dialRetryAttempts, lastErr)
}

// probeIdle checks whether an idle pooled connection is reusable without
// corrupting the protocol stream.
//
// A clean idle PostgreSQL connection (after ReadyForQuery) sends no data.
// A read that times out therefore proves the socket is still alive. If the
// read returns a byte, the connection has pending protocol data — either an
// unsolicited message or, more likely, a leftover response from a session
// that ended mid-cycle. Consuming that byte would desynchronise the next
// session, so such a connection is reported as unusable and the caller
// closes and replaces it.
func (p *Pool) probeIdle(conn net.Conn) bool {
	if conn == nil {
		return false
	}
	_ = conn.SetReadDeadline(time.Now().Add(idleProbeTimeout))
	var b [1]byte
	_, err := conn.Read(b[:])
	_ = conn.SetReadDeadline(time.Time{})
	if err == nil {
		return false // pending data → dirty
	}
	if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
		return true // silent → alive
	}
	return false // closed / reset
}

// checkout registers a successfully acquired connection as active.
func (p *Pool) checkout(conn net.Conn) net.Conn {
	p.activeCount.Add(1)
	p.updateMetrics()
	return conn
}

// releaseSlot returns one capacity token after a live connection is closed.
func (p *Pool) releaseSlot() {
	select {
	case <-p.slots:
	default:
		// No token to release (should not happen for a tracked connection).
	}
}

// closeIdleConn closes a popped idle connection and releases its slot.
func (p *Pool) retireIdle(pooled *PooledConn) {
	_ = pooled.Conn.Close()
	p.releaseSlot()
	p.updateMetrics()
}

// takeIdleNonBlocking pops an idle connection and validates it. On a dead/dirty
// connection it retires the connection (close + slot release) and returns
// errIdleRetired so the caller can attempt a replacement.
var errIdleRetired = fmt.Errorf("idle connection retired")

func (p *Pool) takeIdleNonBlocking() (net.Conn, bool, error) {
	select {
	case pooled := <-p.connections:
		if p.probeIdle(pooled.Conn) {
			pooled.lastUsed = time.Now()
			p.RecordSuccess()
			return p.checkout(pooled.Conn), true, nil
		}
		p.retireIdle(pooled)
		return nil, false, errIdleRetired
	default:
		return nil, false, nil
	}
}

// Get returns a usable backend connection, reusing an idle one when possible
// and creating a new one while the pool is under maxSize. The capacity
// semaphore makes the maxSize bound exact under concurrency. When the pool is
// fully checked out it blocks event-driven until a connection is returned
// (Put) or ctx is cancelled; it never fails merely because of a transiently
// busy pool. Unreachable backends fail after a bounded dial retry sequence.
func (p *Pool) Get(ctx context.Context) (net.Conn, error) {
	start := time.Now()
	defer func() {
		metrics.PoolGetDuration.WithLabelValues(p.role).Observe(time.Since(start).Seconds())
	}()

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		// Fast path: reuse an idle connection without waiting.
		conn, ok, err := p.takeIdleNonBlocking()
		if err == nil && ok {
			return conn, nil
		}
		if err != nil && err != errIdleRetired {
			return nil, err
		}

		// Reserve a capacity slot before dialing so concurrent callers can
		// never create more than maxSize live connections.
		select {
		case p.slots <- struct{}{}:
			conn, dialErr := p.dialWithRetries(ctx)
			if dialErr != nil {
				p.releaseSlot()
				return nil, dialErr
			}
			p.RecordSuccess()
			return p.checkout(conn), nil
		default:
			// At capacity with no idle connection available: all connections
			// are checked out. Wait for a session to return one.
		}

		select {
		case pooled := <-p.connections:
			if p.probeIdle(pooled.Conn) {
				pooled.lastUsed = time.Now()
				p.RecordSuccess()
				return p.checkout(pooled.Conn), nil
			}
			p.retireIdle(pooled)
			// Loop to reserve the freed slot and dial a replacement.
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(poolWaitRecheck):
			// A Discard may have closed a checked-out connection and freed a
			// capacity slot without enqueuing an idle connection; re-run the
			// acquisition loop so the slot can be used for a new connection.
		}
	}
}

// GetFast performs a single non-blocking acquisition attempt: reuse a healthy
// idle connection, replace a dead/dirty one with a single dial, or create a
// new connection if a capacity slot is immediately available. It never waits
// for a returned connection and never retries; PoolManager uses it to sweep
// replicas quickly so a dead replica cannot add retry latency to the
// read-fallback path.
func (p *Pool) GetFast(ctx context.Context) (net.Conn, error) {
	start := time.Now()
	defer func() {
		metrics.PoolGetDuration.WithLabelValues(p.role).Observe(time.Since(start).Seconds())
	}()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	conn, ok, err := p.takeIdleNonBlocking()
	if err == nil && ok {
		return conn, nil
	}

	select {
	case p.slots <- struct{}{}:
		c, dialErr := p.createConn(ctx)
		if dialErr != nil {
			p.releaseSlot()
			p.RecordFailure()
			return nil, dialErr
		}
		p.RecordSuccess()
		return p.checkout(c), nil
	default:
		return nil, fmt.Errorf("pool exhausted (max %d)", p.maxSize)
	}
}

// Put returns a clean connection to the idle pool. It is the normal return
// path for a connection that completed a protocol cycle cleanly (ending at
// ReadyForQuery). The connection keeps its capacity slot while idle. If the
// pool is closed or the idle channel is full the connection is closed and its
// slot and active accounting are released.
func (p *Pool) Put(conn net.Conn) {
	if conn == nil {
		return
	}

	p.activeCount.Add(-1)

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = conn.Close()
		p.releaseSlot()
		p.updateMetrics()
		return
	}
	p.mu.Unlock()

	pooled := &PooledConn{Conn: conn, lastUsed: time.Now()}

	select {
	case p.connections <- pooled:
		// Idle connection retains its slot.
	default:
		// Idle channel full: close the excess connection and release its slot.
		_ = conn.Close()
		p.releaseSlot()
	}
	p.updateMetrics()
}

// Discard closes a checked-out connection that is broken or protocol-dirty
// and releases its active accounting and capacity slot WITHOUT returning it
// to the idle pool. Every backend connection that fails mid-cycle or is still
// held when a session ends abnormally must go through Discard so active
// counts and backend sockets never leak and a desynchronised connection is
// never reused by another session.
func (p *Pool) Discard(conn net.Conn) {
	if conn == nil {
		return
	}
	p.activeCount.Add(-1)
	_ = conn.Close()
	p.releaseSlot()
	p.updateMetrics()
}

func (p *Pool) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	close(p.done)
	p.mu.Unlock()

	// Drain all idle connections. Checked-out connections are owned by their
	// sessions and are discarded via Discard/Cleanup during shutdown.
	for {
		select {
		case pooled := <-p.connections:
			_ = pooled.Conn.Close()
			p.releaseSlot()
		default:
			p.updateMetrics()
			return
		}
	}
}

func (p *Pool) cleanupIdleConnections() {
	ticker := time.NewTicker(p.cleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-p.done:
			return
		case <-ticker.C:
			n := len(p.connections)
			for i := 0; i < n; i++ {
				select {
				case pooled := <-p.connections:
					if time.Since(pooled.lastUsed) > p.idleTimeout {
						p.retireIdle(pooled)
					} else {
						p.connections <- pooled
					}
				default:
					goto done
				}
			}
		done:
			p.updateMetrics()
		}
	}
}

func (p *Pool) updateMetrics() {
	idle := float64(len(p.connections))
	active := float64(p.activeCount.Load())
	metrics.PoolIdleConnections.WithLabelValues(p.role, p.address).Set(idle)
	metrics.PoolActiveConnections.WithLabelValues(p.role, p.address).Set(active)
}

func (p *Pool) CheckHealth(ctx context.Context) bool {
	conn, err := p.createConn(ctx)
	if err != nil {
		p.SetHealthy(false)
		return false
	}
	_ = conn.Close()
	return true
}

// IdleCount returns the number of idle connections in the pool.
func (p *Pool) IdleCount() int {
	return len(p.connections)
}

// ActiveCount returns the number of active (checked-out) connections.
func (p *Pool) ActiveCount() int64 {
	return p.activeCount.Load()
}

// LiveCount returns the total number of connections currently held by the
// pool (idle plus checked-out plus reservations).
func (p *Pool) LiveCount() int {
	return len(p.slots)
}

// IsClosed reports whether the pool has been closed.
func (p *Pool) IsClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}
