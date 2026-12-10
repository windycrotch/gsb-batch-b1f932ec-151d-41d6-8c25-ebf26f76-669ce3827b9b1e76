package pool

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/user/pggate/internal/logging"
)

type PoolManager struct {
	RWPool        *Pool
	ROPool        []*Pool
	nextRO        int
	mu            sync.Mutex
	done          chan struct{}
	maxReplicaLag int64
}

// roReplicaAcquireBudget bounds the time spent sweeping replica pools before
// falling back to the primary. Local mock/refused failures are immediate; the
// budget only prevents a black-holed replica from eating the failover SLA.
const roReplicaAcquireBudget = 250 * time.Millisecond

type PoolManagerConfig struct {
	PrimaryAddr     string
	ReplicaAddrs    []string
	PrimarySize     int
	ReplicaSize     int
	IdleTimeout     time.Duration
	CleanupInterval time.Duration
	TLSConfig       *tls.Config
	MaxReplicaLag   int64 // seconds; 0 disables lag detection
}

func NewPoolManager(cfg PoolManagerConfig) *PoolManager {
	pm := &PoolManager{
		maxReplicaLag: cfg.MaxReplicaLag,
		RWPool: NewPool(PoolConfig{
			Address:         cfg.PrimaryAddr,
			Role:            "primary",
			MaxSize:         cfg.PrimarySize,
			IdleTimeout:     cfg.IdleTimeout,
			CleanupInterval: cfg.CleanupInterval,
			TLSConfig:       cfg.TLSConfig,
		}),
		done: make(chan struct{}),
	}

	for _, addr := range cfg.ReplicaAddrs {
		pm.ROPool = append(pm.ROPool, NewPool(PoolConfig{
			Address:         addr,
			Role:            "replica",
			MaxSize:         cfg.ReplicaSize,
			IdleTimeout:     cfg.IdleTimeout,
			CleanupInterval: cfg.CleanupInterval,
			TLSConfig:       cfg.TLSConfig,
		}))
	}

	go pm.healthCheckLoop()

	return pm
}

func (pm *PoolManager) GetRW(ctx context.Context) (net.Conn, error) {
	return pm.RWPool.Get(ctx)
}

func (pm *PoolManager) PutRW(conn net.Conn) {
	pm.RWPool.Put(conn)
}

// DiscardRW closes a broken/dirty primary connection with pool accounting.
func (pm *PoolManager) DiscardRW(conn net.Conn) {
	pm.RWPool.Discard(conn)
}

// GetReplicaRO tries healthy replica pools with fast, non-blocking
// acquisition in round-robin order. It never touches the primary pool.
// ok is false when no replica exists or every replica fails fast; the caller
// then performs primary fallback itself (for a proxy session this reuses
// the session's already-authenticated primary connection, avoiding a nested
// primary checkout that could deadlock under a connection-pool storm).
func (pm *PoolManager) GetReplicaRO(ctx context.Context) (net.Conn, *Pool, bool, error) {
	pm.mu.Lock()
	if len(pm.ROPool) == 0 {
		pm.mu.Unlock()
		return nil, nil, false, nil
	}

	start := pm.nextRO
	pm.nextRO = (start + 1) % len(pm.ROPool)
	pools := make([]*Pool, len(pm.ROPool))
	copy(pools, pm.ROPool)
	pm.mu.Unlock()

	replicaCtx, cancel := context.WithTimeout(ctx, roReplicaAcquireBudget)
	defer cancel()

	for off := 0; off < len(pools); off++ {
		pool := pools[(start+off)%len(pools)]
		if !pool.Healthy() {
			continue
		}
		conn, err := pool.GetFast(replicaCtx)
		if err != nil {
			// GetFast already records dial failures on the pool circuit; log
			// and try the next replica without retry amplification.
			logging.L().Warn("replica acquire failed, trying next", "address", pool.Address(), "error", err)
			continue
		}
		return conn, pool, true, nil
	}
	return nil, nil, false, nil
}

// GetRO acquires a read-only connection. Healthy replicas are tried in
// round-robin order with a fast, non-blocking acquisition per replica; the
// manager mutex is never held during network I/O so concurrent sessions do
// not serialize on pool acquisition. When every replica is unhealthy or
// fails fast, the request falls back to the primary immediately. The returned
// *Pool is the pool that owns the connection (which may be RWPool for a
// fallback), so PutRO/DiscardRO must be called with it.
func (pm *PoolManager) GetRO(ctx context.Context) (net.Conn, *Pool, error) {
	if conn, pool, ok, err := pm.GetReplicaRO(ctx); err == nil && ok {
		return conn, pool, nil
	}

	// All replicas unavailable — fallback to primary.
	logging.L().Warn("all replicas unhealthy, falling back to primary")
	conn, err := pm.RWPool.Get(ctx)
	if err != nil {
		return nil, pm.RWPool, fmt.Errorf("read fallback to primary failed: %w", err)
	}
	return conn, pm.RWPool, nil
}

func (pm *PoolManager) PutRO(conn net.Conn, pool *Pool) {
	if pool == nil {
		pool = pm.RWPool
	}
	pool.Put(conn)
}

// ROPoolActive returns the total checked-out connection count across all
// replica pools.
func (pm *PoolManager) ROPoolActive() int64 {
	pm.mu.Lock()
	pools := make([]*Pool, len(pm.ROPool))
	copy(pools, pm.ROPool)
	pm.mu.Unlock()
	var total int64
	for _, p := range pools {
		total += p.ActiveCount()
	}
	return total
}

// DiscardRO closes a broken/dirty read-only connection (possibly a primary
// fallback connection) with the owning pool's accounting.
func (pm *PoolManager) DiscardRO(conn net.Conn, pool *Pool) {
	if pool == nil {
		pool = pm.RWPool
	}
	pool.Discard(conn)
}

func (pm *PoolManager) Close() {
	close(pm.done)
	pm.RWPool.Close()
	for _, p := range pm.ROPool {
		p.Close()
	}
}

func (pm *PoolManager) healthCheckLoop() {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-pm.done:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			pm.RWPool.CheckHealth(ctx)
			for _, p := range pm.ROPool {
				if !p.CheckHealth(ctx) {
					continue
				}
				// If lag detection is enabled, check replica lag
				if pm.maxReplicaLag > 0 {
					pm.checkReplicaLag(p)
				}
			}
			cancel()
		}
	}
}

func (pm *PoolManager) checkReplicaLag(p *Pool) {
	conn, err := net.DialTimeout("tcp", p.Address(), 3*time.Second)
	if err != nil {
		return // already handled by CheckHealth
	}
	defer conn.Close()

	// We need an authenticated connection to query lag.
	// Use a pooled connection instead if available.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	poolConn, err := p.Get(ctx)
	if err != nil {
		return
	}
	defer p.Put(poolConn)

	lagSeconds, err := QueryReplicaLagBytes(poolConn, 3*time.Second)
	if err != nil {
		logging.L().Debug("replica lag check failed", "address", p.Address(), "error", err)
		return
	}

	if lagSeconds < 0 {
		// Cannot determine lag (not a replica or WAL not received yet)
		return
	}

	if lagSeconds > pm.maxReplicaLag {
		logging.L().Warn("replica lag too high, marking unhealthy",
			"address", p.Address(), "lag_seconds", lagSeconds, "max", pm.maxReplicaLag)
		p.SetHealthy(false)
	} else if !p.Healthy() {
		// Lag recovered
		logging.L().Info("replica lag recovered", "address", p.Address(), "lag_seconds", lagSeconds)
		p.SetHealthy(true)
	}
}

func (pm *PoolManager) ReloadReplicas(addrs []string, replicaSize int, idleTimeout, cleanupInterval time.Duration, tlsCfg *tls.Config) {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	existing := make(map[string]*Pool)
	for _, p := range pm.ROPool {
		existing[p.Address()] = p
	}

	newPools := make([]*Pool, 0, len(addrs))
	for _, addr := range addrs {
		if p, ok := existing[addr]; ok {
			newPools = append(newPools, p)
			delete(existing, addr)
		} else {
			newPools = append(newPools, NewPool(PoolConfig{
				Address:         addr,
				Role:            "replica",
				MaxSize:         replicaSize,
				IdleTimeout:     idleTimeout,
				CleanupInterval: cleanupInterval,
				TLSConfig:       tlsCfg,
			}))
		}
	}

	// Close removed pools
	for _, p := range existing {
		p.Close()
	}

	pm.ROPool = newPools
	pm.nextRO = 0

	logging.L().Info("replicas reloaded", "count", len(newPools))
}

// HealthStatus returns a summary of pool health for use in health check endpoints.
func (pm *PoolManager) HealthStatus() map[string]bool {
	status := make(map[string]bool)
	status[fmt.Sprintf("primary:%s", pm.RWPool.Address())] = pm.RWPool.Healthy()
	pm.mu.Lock()
	defer pm.mu.Unlock()
	for _, p := range pm.ROPool {
		status[fmt.Sprintf("replica:%s", p.Address())] = p.Healthy()
	}
	return status
}
