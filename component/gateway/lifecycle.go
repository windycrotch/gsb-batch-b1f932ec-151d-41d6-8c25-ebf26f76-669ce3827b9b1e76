package gateway

import (
	"sync"
	"time"

	"github.com/joyparty/gokit"
	"github.com/joyparty/nodehub/logger"
)

// defaultSessionCleanupDelay 是会话断开后保留状态路由的默认宽限时间。
//
// 宽限期内同账号重连会接管（迁移）既有路由；超过宽限且确认没有更新的
// 会话世代后，才回收该账号的状态路由。旧会话遗留的延迟任务即使到期，
// 也会因为世代（incarnation）不匹配而不会清除新会话的路由。
const defaultSessionCleanupDelay = 5 * time.Minute

// accountLifecycle 维护单个账号在本网关上的唯一有效会话世代。
//
// 同一账号的所有注册/断开/跨网关接管操作都串行经过同一把锁，
// 因此在 200ms 内连续多次重连（重连风暴）结束后，
// 该账号在本网关至多保留一条存活会话，且路由表与当前世代一致。
type accountLifecycle struct {
	mu sync.Mutex

	// gen 会话世代，每次为账号登记新会话时递增
	gen uint64

	// current 当前有效会话；会话断开或被跨网关接管后置 nil
	current Session

	// registeredAt 当前会话完成登记的时间，用于判别延迟到达的
	// 跨网关 UserConnected 事件是否已经过期
	registeredAt time.Time

	// cleanup 当前挂起的延迟路由清理任务
	cleanup *time.Timer
}

// sessionLifecycle 按账号管理会话世代与延迟清理任务
type sessionLifecycle struct {
	accounts *gokit.MapOf[string, *accountLifecycle]
}

func newSessionLifecycle() *sessionLifecycle {
	return &sessionLifecycle{
		accounts: gokit.NewMapOf[string, *accountLifecycle](),
	}
}

func (l *sessionLifecycle) account(userID string) *accountLifecycle {
	if a, ok := l.accounts.Load(userID); ok {
		return a
	}

	a := &accountLifecycle{}
	actual, _ := l.accounts.LoadOrStore(userID, a)
	return actual
}

// closeAll 停止全部延迟清理任务并解除会话引用，用于网关关停
func (l *sessionLifecycle) closeAll() {
	l.accounts.Range(func(_ string, a *accountLifecycle) bool {
		a.mu.Lock()
		if a.cleanup != nil {
			a.cleanup.Stop()
			a.cleanup = nil
		}
		a.current = nil
		a.mu.Unlock()
		return true
	})
}

// cancelCleanupLocked 取消该账号挂起的延迟清理任务。
// 调用者必须持有 a.mu。
func (a *accountLifecycle) cancelCleanupLocked(jobs *gokit.MapOf[string, *time.Timer], userID string) {
	if a.cleanup != nil {
		a.cleanup.Stop()
		a.cleanup = nil
	}

	// cleanJobs 仅作为任务的兼容镜像，正常情况下与 a.cleanup 是同一个 timer
	if t, ok := jobs.Load(userID); ok {
		t.Stop()
		jobs.CompareAndDelete(userID, t)
	}
}

// registerSession 把 sess 登记为账号 userID 的唯一当前会话。
//
// 同一账号的并发注册在此串行化：后到的注册会顶替并关闭前一个会话，
// 并取消前一世代遗留的延迟清理。返回被顶替的旧会话（可能为 nil），
// 由调用方在锁外执行 Close，避免持锁调用外部连接逻辑。
func (p *Proxy) registerSession(sess Session) (prev Session, gen uint64) {
	userID := sess.ID()
	lc := p.lifecycle.account(userID)

	lc.mu.Lock()
	defer lc.mu.Unlock()

	lc.cancelCleanupLocked(p.cleanJobs, userID)

	prev = lc.current
	lc.current = sess
	lc.gen++
	gen = lc.gen
	lc.registeredAt = time.Now()

	// 同步会话索引：SessionHub 供广播、网关管理接口和请求路由使用
	if prev != nil {
		p.sessions.Delete(prev)
	}
	p.sessions.Store(sess)

	return prev, gen
}

// kickAccount 处理账号已在其它网关完成初始化的事件：
// 关闭本网关上该账号的旧会话，同步从会话索引摘除（使广播立即不再
// 投递到旧连接），取消旧的延迟清理，并回收本网关该账号的路由。
//
// eventAt 是对端发布 UserConnected 事件的时间。消息总线可能延迟或
// 重放事件，若本网关当前会话的登记时间晚于事件时间，说明这是属于
// 更早连接世代的过期事件，不能用它关闭更新的本地会话。
func (p *Proxy) kickAccount(userID string, eventAt time.Time) {
	lc := p.lifecycle.account(userID)

	lc.mu.Lock()
	if lc.current != nil && !lc.registeredAt.IsZero() && !eventAt.IsZero() && lc.registeredAt.After(eventAt) {
		logger.Debug("ignore stale UserConnected event for newer local session",
			"user", userID, "eventAt", eventAt, "registeredAt", lc.registeredAt, "gateway", p.nodeID)
		lc.mu.Unlock()
		return
	}

	sess := lc.current
	lc.cancelCleanupLocked(p.cleanJobs, userID)
	lc.current = nil
	lc.registeredAt = time.Time{}
	// 递增世代，使任何已经在执行中的旧清理回调失效
	lc.gen++

	if sess != nil {
		p.sessions.Delete(sess)
	} else if hubSess, ok := p.sessions.Load(userID); ok {
		// 防御性兜底：正常情况下生命周期与会话索引保持一致
		sess = hubSess
		p.sessions.Delete(hubSess)
	}
	lc.mu.Unlock()

	// 旧网关不再为该账号保留状态路由
	p.stateTable.CleanSession(userID)

	if sess != nil {
		logger.Warn("close session superseded by connection to another gateway",
			"user", userID, "session", sess, "gateway", p.nodeID)
		_ = sess.Close()
	}
}

// releaseSession 在会话断开时调用。
//
// 只有仍是当前世代的会话断开时，才安排一次世代校验的延迟路由清理；
// 被新会话顶替或被跨网关接管的旧会话，其断开流程不再产生清理任务，
// 从根本上避免旧会话的延迟清理清除新会话已建立的路由。
func (p *Proxy) releaseSession(sess Session) {
	userID := sess.ID()

	// 网关关停中：路由表和任务已由 Stop 统一回收，不再安排新任务
	if p.stopped.Load() {
		return
	}

	lc := p.lifecycle.account(userID)

	lc.mu.Lock()
	defer lc.mu.Unlock()

	// 双重检查：可能在入口检查之后、拿到锁之前网关开始关停
	if p.stopped.Load() {
		return
	}

	if lc.current != sess {
		// 该会话已被同账号的更新会话顶替，或已被跨网关接管
		return
	}

	lc.current = nil
	gen := lc.gen

	if lc.cleanup != nil {
		lc.cleanup.Stop()
		lc.cleanup = nil
	}

	delay := p.opts.SessionCleanupDelay
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		lc.mu.Lock()
		defer lc.mu.Unlock()

		if lc.cleanup == timer {
			lc.cleanup = nil
		}
		p.cleanJobs.CompareAndDelete(userID, timer)

		// 仅当该清理属于最新世代且账号当前没有存活会话时才回收路由。
		// 若期间发生过重连（世代递增或 current 已指向新会话），
		// 新会话的路由必须保留。
		if lc.gen == gen && lc.current == nil {
			p.stateTable.CleanSession(userID)
		}
	})

	lc.cleanup = timer
	p.cleanJobs.Store(userID, timer)
}
