// Package session 提供网关门厅“同一账号只保留一个有效会话”的确定性状态机。
//
// 设计目标（对应验收要求）：
//
//   - 同一账号的新连接完成登录（Attach）后，旧连接立即获得一个带世代号
//     （Generation）的驱逐动作，调用方据此在极短时间内关闭旧连接并停止
//     向其转发业务消息；
//   - 所有状态迁移都在同一把互斥锁内原子完成，旧连接迟到的断开/关闭事件
//     必须携带它自己的世代号，Detach 时与当前世代不匹配即被忽略，
//     因此“旧连接关闭过程中”不可能误踢新会话（fencing）；
//   - 玩家断线后进入离线缓存（PhaseOffline + 单调时钟 Deadline），
//     缓存到期（ExpireDue）、被新登录接管（Attach 提升）、网关关停
//     （Shutdown）三条路径互斥，每个离线片段的正式下线通知（Logout）
//     至多产生一次，重复触发不会重复结算；
//   - Shutdown 后拒绝新的 Attach（返回 ErrShuttingDown），并一次性返回
//     在线与离线全部角色的关停动作；
//   - 内置接管→旧连接关闭延迟直方图，用于 P95/P99 验收。
//
// 本包只依赖标准库，不依赖 protoactor / websocket / 数据库，可在任意
// Go 环境中通过 `go test ./...` 反复运行压测与关停验收。
package session

import (
	"errors"
	"strconv"
	"sync"
	"time"
)

// Phase 表示账号在会话表中的阶段。
type Phase int

const (
	// PhaseOnline 表示当前存在一个有效连接（Conn 非空）。
	PhaseOnline Phase = 1
	// PhaseOffline 表示连接已断开，角色进程在离线缓存中等待 TTL 或重新登录。
	PhaseOffline Phase = 2
)

// Signal 标识一次终态/驱逐动作的原因，便于日志与验收统计。
type Signal int

const (
	// SignalTakeover 新登录接管，旧的在线连接需要被关闭。
	SignalTakeover Signal = 1
	// SignalDisconnect 当前连接断开，账号转入离线缓存。
	SignalDisconnect Signal = 2
	// SignalCacheExpired 离线缓存到期，需要正式下线通知并停止缓存角色。
	SignalCacheExpired Signal = 3
	// SignalShutdownOnline 网关关停：在线角色需要收到下线信号并关闭连接。
	SignalShutdownOnline Signal = 4
	// SignalShutdownOffline 网关关停：离线缓存角色需要收到下线信号与一次正式下线通知。
	SignalShutdownOffline Signal = 5
)

// ErrShuttingDown 表示 Manager 已进入关停状态，拒绝新的登录接管。
var ErrShuttingDown = errors.New("session manager is shutting down")

// Closer 是活动连接需要实现的最小关闭接口；gate 层的 *WSConn 天然满足。
// 实现必须是并发安全且可重复调用的（gate 层已用 sync.Once 保证）。
type Closer interface {
	Close()
}

// Entry 是一个账号在会话表中的当前状态快照（只读视图）。
type Entry struct {
	Account     string
	Generation  uint64
	Phase       Phase
	ConnID      uint64
	Role        any
	Deadline    time.Time
	LogoutSent  bool
	ConnectedAt time.Time
	UpdatedAt   time.Time
}

// Eviction 是 Attach 时发现的“上一个在线连接”的驱逐指令。
// 调用方必须尽快执行 Close（或向旧连接的 actor 发送有序关闭消息），
// 并可用 CommittedAt 作为“登录接管完成”的计时起点。
type Eviction struct {
	Account     string
	OldGen      uint64
	OldConnID   uint64
	OldConn     Closer
	CommittedAt time.Time
}

// LogoutEvent 表示某个离线缓存片段唯一一次正式下线通知。
// 下游（dbms 角色服务 / 房间服务 / 结算）对同一账号同一缓存片段
// 只会收到一次；重复的到期、断开、关停触发都不会再产生事件。
type LogoutEvent struct {
	Account string
	Gen     uint64
	Role    any
	Reason  Signal
	At      time.Time
}

// ShutdownAction 是 Shutdown 返回的每个账号的关停动作。
type ShutdownAction struct {
	Account string
	Phase   Phase
	Gen     uint64
	ConnID  uint64
	Conn    Closer
	Role    any
	// Logout 非空表示该离线缓存角色需要发送唯一一次正式下线通知。
	Logout *LogoutEvent
}

// Options 配置 Manager。零值可用（TTL 取 DefaultOfflineTTL，时钟取 time.Now）。
type Options struct {
	// OfflineTTL 离线缓存时长。<=0 时使用 DefaultOfflineTTL。
	OfflineTTL time.Duration
	// Now 可注入时钟（测试用）；生产留空使用 time.Now。
	Now func() time.Time
	// OnLogout 在锁外、每个离线片段恰好调用一次正式下线回调。
	// 回调内可以做下游通知/结算；Manager 保证不会对同一缓存片段重复调用。
	OnLogout func(LogoutEvent)
	// Metrics 可选的延迟直方图；为空时 Manager 内部会创建一个。
	Metrics *Histogram
}

// DefaultOfflineTTL 与历史行为一致：30s 钟摆 × 10 次 ≈ 5 分钟。
const DefaultOfflineTTL = 5 * time.Minute

// Manager 是所有账号会话状态的唯一权威表。
// 零值不可用，请使用 NewManager。
type Manager struct {
	mu       sync.Mutex
	now      func() time.Time
	ttl      time.Duration
	onLogout func(LogoutEvent)
	metrics  *Histogram

	entries  map[string]*entry
	shutting bool
}

// entry 是内部可变状态。
type entry struct {
	account     string
	gen         uint64
	phase       Phase
	conn        Closer
	connID      uint64
	role        any
	deadline    time.Time
	logoutSent  bool
	connectedAt time.Time
	updatedAt   time.Time
}

// NewManager 创建会话管理器。
func NewManager(opts Options) *Manager {
	ttl := opts.OfflineTTL
	if ttl <= 0 {
		ttl = DefaultOfflineTTL
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	h := opts.Metrics
	if h == nil {
		h = NewHistogram()
	}
	return &Manager{
		now:      now,
		ttl:      ttl,
		onLogout: opts.OnLogout,
		metrics:  h,
		entries:  make(map[string]*entry),
	}
}

// Metrics 返回接管→旧连接关闭延迟直方图。
func (m *Manager) Metrics() *Histogram { return m.metrics }

// Attach 处理“账号 account 的新连接 conn 完成登录接管”。
//
// 它原子地：
//  1. 拒绝关停后的新登录；
//  2. 为该账号分配下一代 Generation（单调递增），把状态置为 Online，
//     绑定新连接；若之前是离线缓存，则取消缓存到期计时（接管优先于到期）；
//  3. 若之前存在在线旧连接，返回 Eviction（带旧世代与旧连接句柄），
//     由调用方关闭；旧连接之后的所有迟到事件都会因世代不匹配被 fences 掉。
//
// role 为网关侧该账号的角色进程句柄（生产为 *actor.PID）；传 nil 表示
// 保留已有角色句柄。
func (m *Manager) Attach(account string, conn Closer, connID uint64, role any) (gen uint64, eviction *Eviction, err error) {
	if account == "" {
		return 0, nil, errors.New("empty account")
	}
	if conn == nil {
		return 0, nil, errors.New("nil conn")
	}

	m.mu.Lock()
	if m.shutting {
		m.mu.Unlock()
		return 0, nil, ErrShuttingDown
	}
	now := m.now()
	e := m.entries[account]
	if e == nil {
		e = &entry{account: account}
		m.entries[account] = e
	}

	oldGen := e.gen
	var oldConn Closer
	var oldConnID uint64
	hadOnline := e.phase == PhaseOnline && e.conn != nil
	if hadOnline {
		oldConn = e.conn
		oldConnID = e.connID
	}

	// 新一代：任何持有 oldGen 的旧连接/旧定时器都从此刻起失效。
	e.gen = oldGen + 1
	e.phase = PhaseOnline
	e.conn = conn
	e.connID = connID
	if role != nil {
		e.role = role
	}
	e.deadline = time.Time{} // 在线期间没有离线到期时间
	e.logoutSent = false
	e.connectedAt = now
	e.updatedAt = now
	gen = e.gen

	if hadOnline {
		eviction = &Eviction{
			Account:     account,
			OldGen:      oldGen,
			OldConnID:   oldConnID,
			OldConn:     oldConn,
			CommittedAt: now,
		}
	}
	m.mu.Unlock()

	return gen, eviction, nil
}

// Detach 由连接的读循环结束/清理路径调用，声明“世代 gen、连接 connID
// 的连接已断开”。
//
// 只有当它仍是当前有效连接（世代与 ConnID 都匹配且处于 Online）时才会
// 把账号转入离线缓存并设置 TTL 到期时间；否则返回 false 且不做任何状态
// 变更——这正是旧连接关闭过程中不能误踢新会话的围栏点。
//
// 返回 detached=true 时，调用方应执行角色离线收尾（离开牌桌、回存数据、
// 登出日志等）。
func (m *Manager) Detach(account string, gen, connID uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	e := m.entries[account]
	if e == nil {
		return false
	}
	if e.phase != PhaseOnline || e.gen != gen || e.connID != connID {
		// 迟到的旧连接事件 / 重复断开：忽略，保护当前新会话。
		return false
	}
	now := m.now()
	e.phase = PhaseOffline
	e.conn = nil
	e.connID = 0
	e.deadline = now.Add(m.ttl)
	e.updatedAt = now
	return true
}

// ExpireDue 收割所有已到 TTL 的离线缓存条目。
//
// 每个到期条目在锁内被原子地标记并从表中删除（同一缓存片段的正式下线
// 事件只会生成一次），随后在锁外调用 OnLogout 并返回事件列表，供网关
// 停止缓存角色、向 dbms/房间发送唯一一次正式 Logout（结算）。
// 重复调用、与 Attach 竞争都不会产生重复事件：Attach 与 ExpireDue 共用
// 同一把锁，先到者决定该缓存片段的终态。
func (m *Manager) ExpireDue() []LogoutEvent {
	var due []LogoutEvent
	m.mu.Lock()
	now := m.now()
	for account, e := range m.entries {
		if e.phase != PhaseOffline || e.logoutSent || e.deadline.IsZero() {
			continue
		}
		if now.Before(e.deadline) {
			continue
		}
		e.logoutSent = true
		ev := LogoutEvent{
			Account: e.account,
			Gen:     e.gen,
			Role:    e.role,
			Reason:  SignalCacheExpired,
			At:      now,
		}
		due = append(due, ev)
		delete(m.entries, account)
	}
	m.mu.Unlock()

	m.dispatchLogout(due)
	return due
}

// Shutdown 执行网关整体关停的状态翻转并返回全部账号的关停动作。
//
//   - 之后所有 Attach 返回 ErrShuttingDown（配合先关闭监听 socket，
//     新连接在 TCP/HTTP 层即被拒绝）；
//   - 在线账号返回关闭连接 + 角色下线信号的动作；
//   - 离线缓存账号返回角色下线信号 + 恰好一次 Logout 事件
//     （关停时也要让缓存角色收到下线信号并完成正式通知/结算）；
//   - 重复调用返回 nil，不会重复下发 Logout。
func (m *Manager) Shutdown() []ShutdownAction {
	m.mu.Lock()
	if m.shutting {
		m.mu.Unlock()
		return nil
	}
	m.shutting = true
	now := m.now()

	actions := make([]ShutdownAction, 0, len(m.entries))
	var logouts []LogoutEvent
	for account, e := range m.entries {
		a := ShutdownAction{
			Account: e.account,
			Phase:   e.phase,
			Gen:     e.gen,
			ConnID:  e.connID,
			Conn:    e.conn,
			Role:    e.role,
		}
		if e.phase == PhaseOffline {
			if !e.logoutSent {
				e.logoutSent = true
				lo := LogoutEvent{
					Account: e.account,
					Gen:     e.gen,
					Role:    e.role,
					Reason:  SignalShutdownOffline,
					At:      now,
				}
				a.Logout = &lo
				logouts = append(logouts, lo)
			}
		}
		actions = append(actions, a)
		delete(m.entries, account)
	}
	m.mu.Unlock()

	m.dispatchLogout(logouts)
	return actions
}

// ShuttingDown 报告是否已进入关停。
func (m *Manager) ShuttingDown() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.shutting
}

func (m *Manager) dispatchLogout(events []LogoutEvent) {
	if m.onLogout == nil {
		return
	}
	for i := range events {
		// 回调在锁外执行；即便回调较慢也不会阻塞状态迁移。
		m.onLogout(events[i])
	}
}

// ObserveTakeoverClose 记录一次“接管提交 → 旧连接实际关闭完成”的耗时。
// 生产路径在旧连接关闭动作完成时调用；压测可直接用 Eviction.CommittedAt 计算。
func (m *Manager) ObserveTakeoverClose(d time.Duration) {
	m.metrics.Observe(d)
}

// Snapshot 返回所有账号的只读视图，用于一致性检查与验收断言。
func (m *Manager) Snapshot() []Entry {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Entry, 0, len(m.entries))
	for _, e := range m.entries {
		out = append(out, Entry{
			Account:     e.account,
			Generation:  e.gen,
			Phase:       e.phase,
			ConnID:      e.connID,
			Role:        e.role,
			Deadline:    e.deadline,
			LogoutSent:  e.logoutSent,
			ConnectedAt: e.connectedAt,
			UpdatedAt:   e.updatedAt,
		})
	}
	return out
}

// Counts 返回在线/离线条目数。
func (m *Manager) Counts() (online, offline int) {
	for _, e := range m.Snapshot() {
		switch e.Phase {
		case PhaseOnline:
			online++
		case PhaseOffline:
			offline++
		}
	}
	return
}

// Get 返回单个账号的快照。
func (m *Manager) Get(account string) (Entry, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[account]
	if !ok {
		return Entry{}, false
	}
	return Entry{
		Account:     e.account,
		Generation:  e.gen,
		Phase:       e.phase,
		ConnID:      e.connID,
		Role:        e.role,
		Deadline:    e.deadline,
		LogoutSent:  e.logoutSent,
		ConnectedAt: e.connectedAt,
		UpdatedAt:   e.updatedAt,
	}, true
}

// ConsistencyError 执行验收要求的三表一致性不变量检查：
// 每个账号至多处于一个阶段；离线条目必须有未来/已到期的单调截止时间；
// 在线条目必须绑定连接。返回 nil 表示一致。
func (m *Manager) ConsistencyError(now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for account, e := range m.entries {
		switch e.phase {
		case PhaseOnline:
			if e.conn == nil || e.connID == 0 {
				return &ConsistencyError{Account: account, Reason: "online entry without conn"}
			}
		case PhaseOffline:
			if e.conn != nil || e.connID != 0 {
				return &ConsistencyError{Account: account, Reason: "offline entry still bound to conn"}
			}
			if e.deadline.IsZero() {
				return &ConsistencyError{Account: account, Reason: "offline entry without deadline"}
			}
		default:
			return &ConsistencyError{Account: account, Reason: "unknown phase " + strconv.Itoa(int(e.phase))}
		}
	}
	return nil
}

// ConsistencyError 描述不变量破坏。
type ConsistencyError struct {
	Account string
	Reason  string
}

func (e *ConsistencyError) Error() string {
	return "session inconsistency for " + e.Account + ": " + e.Reason
}
