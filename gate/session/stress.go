package session

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// 验收阈值（来自任务要求）：单网关 200 并发连接持续登录/重连时，
// 登录接管完成到旧连接关闭的 P95 <= 300ms、P99 <= 800ms。
const (
	DefaultStressAccounts = 200
	DefaultStressCycles   = 25
	DefaultStressRounds   = 3
	StressP95Limit        = 300 * time.Millisecond
	StressP99Limit        = 800 * time.Millisecond
)

// StressConfig 描述一轮/多轮登录接管压测。
type StressConfig struct {
	Accounts int           // 并发账号（连接）数
	Cycles   int           // 每账号每轮的接管/重连循环数
	Rounds   int           // 连续轮次（结果须稳定）
	TTL      time.Duration // 离线缓存 TTL
	// ReconnectEvery 每 N 个接管循环插入一次“断线→离线缓存→重新登录”，
	// <=0 表示不插入。
	ReconnectEvery int
}

// DefaultStressConfig 返回任务规定的压测配置：200 账号、3 轮。
func DefaultStressConfig() StressConfig {
	return StressConfig{
		Accounts:       DefaultStressAccounts,
		Cycles:         DefaultStressCycles,
		Rounds:         DefaultStressRounds,
		TTL:            DefaultOfflineTTL,
		ReconnectEvery: 5,
	}
}

// stressConn 是压测用的连接句柄：记录 Close 次数，模拟真实连接关闭。
type stressConn struct {
	id         uint64
	closeCount atomic.Int64
}

func (c *stressConn) Close() { c.closeCount.Add(1) }

func (c *stressConn) closes() int64 { return c.closeCount.Load() }

// RoundReport 是单轮压测结果。
type RoundReport struct {
	Round       int
	Accounts    int
	Cycles      int
	Samples     int
	Evictions   int64
	ClosedConns int64
	Elapsed     time.Duration
	Stats       Stats
	Online      int
	Offline     int
	Violations  []string
}

// Pass 判断该轮是否满足 P95/P99 阈值且无一致性错误。
func (r *RoundReport) Pass() bool {
	return len(r.Violations) == 0 &&
		r.Stats.P95 <= StressP95Limit && r.Stats.P99 <= StressP99Limit
}

// StressReport 是多轮压测汇总。
type StressReport struct {
	Config StressConfig
	Rounds []RoundReport
}

// AllPass 表示所有轮次均达标。
func (r *StressReport) AllPass() bool {
	if len(r.Rounds) != r.Config.Rounds {
		return false
	}
	for i := range r.Rounds {
		if !r.Rounds[i].Pass() {
			return false
		}
	}
	return true
}

// String 输出可直接用于验收报告的多行文本。
func (r *StressReport) String() string {
	out := ""
	for _, rd := range r.Rounds {
		out += fmt.Sprintf(
			"round=%d accounts=%d cycles=%d samples=%d evictions=%d closed=%d elapsed=%s "+
				"p50=%s p95=%s (limit %s) p99=%s (limit %s) max=%s online=%d offline=%d pass=%v\n",
			rd.Round, rd.Accounts, rd.Cycles, rd.Samples, rd.Evictions, rd.ClosedConns,
			rd.Elapsed, rd.Stats.P50, rd.Stats.P95, StressP95Limit, rd.Stats.P99,
			StressP99Limit, rd.Stats.Max, rd.Online, rd.Offline, rd.Pass())
	}
	return out
}

// RunStress 执行与生产相同的 Manager 状态机压测：
// 每个账号一个 goroutine，先建立首连接，然后循环“新连接登录接管→
// 关闭旧连接→记录接管提交到关闭完成的延迟”，并周期性插入断线重连
// （Detach 进入离线缓存，再 Attach 提升回在线）。
//
// 该函数不依赖真实网络；真实 websocket 端到端路径由 gate 包的
// TestSessionAcceptanceWSStress 覆盖。
func RunStress(cfg StressConfig) *StressReport {
	if cfg.Accounts <= 0 {
		cfg.Accounts = DefaultStressAccounts
	}
	if cfg.Cycles <= 0 {
		cfg.Cycles = DefaultStressCycles
	}
	if cfg.Rounds <= 0 {
		cfg.Rounds = DefaultStressRounds
	}
	if cfg.TTL <= 0 {
		cfg.TTL = DefaultOfflineTTL
	}
	if cfg.ReconnectEvery < 0 {
		cfg.ReconnectEvery = 0
	}

	rep := &StressReport{Config: cfg}
	var connSeq atomic.Uint64

	for round := 1; round <= cfg.Rounds; round++ {
		m := NewManager(Options{OfflineTTL: cfg.TTL})
		rr := RoundReport{Round: round, Accounts: cfg.Accounts, Cycles: cfg.Cycles}
		var sampleMu sync.Mutex
		latencies := make([]time.Duration, 0, cfg.Accounts*cfg.Cycles)
		var evictions, closed int64

		roundStart := time.Now()
		var wg sync.WaitGroup
		for acc := 0; acc < cfg.Accounts; acc++ {
			wg.Add(1)
			go func(acc int) {
				defer wg.Done()
				account := fmt.Sprintf("stress-user-%04d", acc)
				role := "role-" + account

				newConn := func() *stressConn {
					return &stressConn{id: connSeq.Add(1)}
				}

				cur := newConn()
				gen, _, err := m.Attach(account, cur, cur.id, role)
				if err != nil {
					rr.Violations = append(rr.Violations, fmt.Sprintf("initial attach %s: %v", account, err))
					return
				}
				curGen := gen
				curID := cur.id

				for cyc := 0; cyc < cfg.Cycles; cyc++ {
					// 周期性模拟网络抖动：当前连接断开 -> 离线缓存 -> 重连登录。
					if cfg.ReconnectEvery > 0 && cyc%cfg.ReconnectEvery == cfg.ReconnectEvery-1 {
						if m.Detach(account, curGen, curID) {
							nc := newConn()
							g, ev, aerr := m.Attach(account, nc, nc.id, role)
							if aerr != nil {
								rr.Violations = append(rr.Violations, fmt.Sprintf("reconnect attach %s: %v", account, aerr))
								return
							}
							if ev != nil {
								// 离线提升不应产生旧在线驱逐；若产生说明状态机错误。
								rr.Violations = append(rr.Violations, fmt.Sprintf("offline promote produced eviction %s", account))
							}
							cur, curGen, curID = nc, g, nc.id
							continue
						}
					}

					nc := newConn()
					g, ev, aerr := m.Attach(account, nc, nc.id, role)
					if aerr != nil {
						rr.Violations = append(rr.Violations, fmt.Sprintf("takeover attach %s cycle %d: %v", account, cyc, aerr))
						return
					}
					if ev == nil {
						rr.Violations = append(rr.Violations, fmt.Sprintf("missing eviction %s cycle %d", account, cyc))
						cur, curGen, curID = nc, g, nc.id
						continue
					}
					atomic.AddInt64(&evictions, 1)
					old := ev.OldConn.(*stressConn)
					// 计时起点是 Attach 提交时刻；立即执行旧连接关闭，
					// 与网关驱逐路径“拿到 Eviction 后尽快 Close”一致。
					d := time.Since(ev.CommittedAt)
					old.Close()
					atomic.AddInt64(&closed, old.closes())
					m.ObserveTakeoverClose(d)

					sampleMu.Lock()
					latencies = append(latencies, d)
					sampleMu.Unlock()

					cur, curGen, curID = nc, g, nc.id
				}
			}(acc)
		}
		wg.Wait()
		rr.Elapsed = time.Since(roundStart)
		rr.Evictions = atomic.LoadInt64(&evictions)
		rr.ClosedConns = atomic.LoadInt64(&closed)
		rr.Samples = len(latencies)
		rr.Stats = m.Metrics().Stats()
		rr.Online, rr.Offline = m.Counts()

		if err := m.ConsistencyError(time.Now()); err != nil {
			rr.Violations = append(rr.Violations, "consistency: "+err.Error())
		}
		if rr.Online != cfg.Accounts {
			rr.Violations = append(rr.Violations, fmt.Sprintf("online=%d want %d", rr.Online, cfg.Accounts))
		}
		if rr.Offline != 0 {
			rr.Violations = append(rr.Violations, fmt.Sprintf("offline=%d want 0 after stress", rr.Offline))
		}
		if rr.Stats.P95 > StressP95Limit {
			rr.Violations = append(rr.Violations, fmt.Sprintf("P95=%s exceeds %s", rr.Stats.P95, StressP95Limit))
		}
		if rr.Stats.P99 > StressP99Limit {
			rr.Violations = append(rr.Violations, fmt.Sprintf("P99=%s exceeds %s", rr.Stats.P99, StressP99Limit))
		}
		rep.Rounds = append(rep.Rounds, rr)
	}
	return rep
}
