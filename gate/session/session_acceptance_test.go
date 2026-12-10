package session_test

import (
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gohappy/gate/session"
)

// ---------- 测试用假连接 ----------

type testConn struct {
	id     uint64
	mu     sync.Mutex
	closed bool
	closes int
	frames int64
}

func newTestConn(id uint64) *testConn { return &testConn{id: id} }

func (c *testConn) Close() {
	c.mu.Lock()
	c.closed = true
	c.closes++
	c.mu.Unlock()
}

func (c *testConn) IsClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// Deliver 模拟向连接写业务消息；连接关闭后必须失败（停止转发）。
func (c *testConn) Deliver() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	c.frames++
	return true
}

func (c *testConn) FrameCount() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.frames
}

// fakeClock 可注入的确定性时钟。
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Unix(1700000000, 0)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// logoutSink 记录正式下线通知次数与账号。
type logoutSink struct {
	mu     sync.Mutex
	events []session.LogoutEvent
}

func (s *logoutSink) on(ev session.LogoutEvent) {
	s.mu.Lock()
	s.events = append(s.events, ev)
	s.mu.Unlock()
}

func (s *logoutSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.events)
}

func (s *logoutSink) accounts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.events))
	for i, e := range s.events {
		out[i] = e.Account
	}
	return out
}

// ---------- 1. 接管：旧连接被关闭且停止转发，新会话正常 ----------

func TestAcceptance_TakeoverClosesOldAndStopsForwarding(t *testing.T) {
	m := session.NewManager(session.Options{OfflineTTL: time.Minute})
	const account = "acc-1"

	old := newTestConn(1)
	gen1, ev1, err := m.Attach(account, old, 101, "role-1")
	if err != nil || gen1 != 1 || ev1 != nil {
		t.Fatalf("first attach: gen=%d ev=%v err=%v", gen1, ev1, err)
	}
	// 旧连接在接管前可以收业务消息。
	if !old.Deliver() {
		t.Fatal("old conn should receive business frames before takeover")
	}

	neu := newTestConn(2)
	gen2, ev2, err := m.Attach(account, neu, 102, "role-1")
	if err != nil {
		t.Fatalf("second attach: %v", err)
	}
	if gen2 != 2 {
		t.Fatalf("gen = %d, want 2", gen2)
	}
	if ev2 == nil || ev2.OldGen != 1 || ev2.OldConn != old {
		t.Fatalf("unexpected eviction: %+v", ev2)
	}

	// 网关执行驱逐：关闭旧连接（计时起点为接管提交时刻）。
	closeDone := time.Now()
	ev2.OldConn.Close()
	_ = time.Since(ev2.CommittedAt) // 生产路径以此喂直方图
	if !old.IsClosed() || old.closes != 1 {
		t.Fatalf("old conn not closed exactly once: closed=%v closes=%d", old.IsClosed(), old.closes)
	}
	if neu.IsClosed() {
		t.Fatal("new conn must remain open")
	}

	// 接管后继续向旧句柄转发业务消息必须被拒绝。
	for i := 0; i < 100; i++ {
		if old.Deliver() {
			t.Fatalf("business message %d was forwarded to evicted old connection", i)
		}
	}
	if got := old.FrameCount(); got != 1 {
		t.Fatalf("old conn frames after takeover = %d, want only the pre-takeover one", got)
	}
	if !neu.Deliver() || neu.FrameCount() != 1 {
		t.Fatal("new conn should receive business frames normally")
	}

	got, ok := m.Get(account)
	if !ok || got.Generation != 2 || got.Phase != session.PhaseOnline || got.ConnID != 102 {
		t.Fatalf("registry state wrong: %+v ok=%v", got, ok)
	}
	if err := m.ConsistencyError(time.Now()); err != nil {
		t.Fatal(err)
	}
	_ = closeDone
}

// ---------- 2. 旧连接迟到的关闭/断开绝不能误踢新会话 ----------

func TestAcceptance_StaleCloseCannotKillNewSession(t *testing.T) {
	m := session.NewManager(session.Options{OfflineTTL: time.Minute})
	const account = "acc-2"

	a := newTestConn(1)
	gA, _, _ := m.Attach(account, a, 1, "r")
	b := newTestConn(2)
	gB, evB, _ := m.Attach(account, b, 2, "r")
	evB.OldConn.Close() // 关闭 A

	// A 的读循环清理迟到：携带 A 的旧世代与 ConnID 的 Detach 必须被围栏。
	if m.Detach(account, gA, 1) {
		t.Fatal("stale Detach for superseded connection must return false")
	}
	// 即使旧连接对象的 Close 被重复调用（WSConn 已用 Once 防护），
	// 也不影响注册表中的 B。
	a.Close()
	a.Close()
	if got, _ := m.Get(account); got.Generation != gB || got.ConnID != 2 || got.Phase != session.PhaseOnline {
		t.Fatalf("new session damaged by old teardown: %+v", got)
	}
	if b.IsClosed() {
		t.Fatal("new connection was closed by stale old-connection cleanup")
	}

	// 再来一次交错：C 登录接管 B；随后 B 的迟到 Detach 同样被忽略。
	c := newTestConn(3)
	gC, evC, _ := m.Attach(account, c, 3, "r")
	evC.OldConn.Close()
	if m.Detach(account, gB, 2) {
		t.Fatal("stale Detach for B must be fenced")
	}
	if got, _ := m.Get(account); got.Generation != gC || got.ConnID != 3 {
		t.Fatalf("latest session wrong after interleaved teardown: %+v", got)
	}
	if c.IsClosed() {
		t.Fatal("current connection must stay open")
	}

	// 当前连接正常断开才会进入离线缓存。
	if !m.Detach(account, gC, 3) {
		t.Fatal("current Detach should succeed")
	}
	if got, _ := m.Get(account); got.Phase != session.PhaseOffline {
		t.Fatalf("phase = %v, want offline", got.Phase)
	}
	// 重复 Detach 幂等且不再迁移。
	if m.Detach(account, gC, 3) {
		t.Fatal("duplicate Detach must return false")
	}
}

// ---------- 3. 离线缓存到期：唯一一次正式下线通知 ----------

func TestAcceptance_OfflineExpiryEmitsLogoutOnce(t *testing.T) {
	clock := newFakeClock()
	sink := &logoutSink{}
	m := session.NewManager(session.Options{
		OfflineTTL: time.Minute,
		Now:        clock.Now,
		OnLogout:   sink.on,
	})
	const account = "acc-3"
	c := newTestConn(1)
	g, _, _ := m.Attach(account, c, 1, "role-3")
	if !m.Detach(account, g, 1) {
		t.Fatal("detach failed")
	}

	clock.Add(30 * time.Second)
	if evs := m.ExpireDue(); len(evs) != 0 {
		t.Fatalf("expiry early produced %d events", len(evs))
	}
	clock.Add(31 * time.Second) // 超过 60s TTL

	evs := m.ExpireDue()
	if len(evs) != 1 {
		t.Fatalf("ExpireDue = %d events, want 1", len(evs))
	}
	if evs[0].Account != account || evs[0].Reason != session.SignalCacheExpired || evs[0].Role != "role-3" {
		t.Fatalf("unexpected logout event: %+v", evs[0])
	}
	if sink.count() != 1 {
		t.Fatalf("OnLogout callback count = %d, want 1", sink.count())
	}

	// 重复到期扫描、重复关停都不得再次通知/结算。
	if evs := m.ExpireDue(); len(evs) != 0 {
		t.Fatalf("second ExpireDue produced %d events", len(evs))
	}
	actions := m.Shutdown()
	if len(actions) != 0 {
		t.Fatalf("shutdown after expiry returned %d actions", len(actions))
	}
	if sink.count() != 1 {
		t.Fatalf("logout count after duplicate triggers = %d, want exactly 1", sink.count())
	}
}

// ---------- 4. 到期与接管竞争：同一缓存片段至多一次正式下线 ----------

func TestAcceptance_ExpiryVersusTakeoverMutuallyExclusive(t *testing.T) {
	// 顺序 A：到期先赢 -> 恰好一次 Logout；之后迟到的接管开新片段，
	// 旧片段不得再产生通知。
	clock := newFakeClock()
	sink := &logoutSink{}
	m := session.NewManager(session.Options{OfflineTTL: time.Minute, Now: clock.Now, OnLogout: sink.on})
	c1 := newTestConn(1)
	g1, _, _ := m.Attach("acc-4a", c1, 1, "r")
	m.Detach("acc-4a", g1, 1)
	clock.Add(time.Minute + time.Second)
	if evs := m.ExpireDue(); len(evs) != 1 {
		t.Fatalf("want 1 expiry event, got %d", len(evs))
	}
	c2 := newTestConn(2)
	if _, _, err := m.Attach("acc-4a", c2, 2, "r"); err != nil {
		t.Fatalf("late takeover after expiry: %v", err)
	}
	if sink.count() != 1 {
		t.Fatalf("old episode logout repeated: sink=%d", sink.count())
	}

	// 顺序 B：接管先赢（在 TTL 内重连）-> 到期扫描不得再通知该片段；
	// 之后再次断线并到期，才产生新片段的一次通知。
	clock2 := newFakeClock()
	sink2 := &logoutSink{}
	m2 := session.NewManager(session.Options{OfflineTTL: time.Minute, Now: clock2.Now, OnLogout: sink2.on})
	d1 := newTestConn(1)
	gd1, _, _ := m2.Attach("acc-4b", d1, 1, "r")
	m2.Detach("acc-4b", gd1, 1)
	clock2.Add(10 * time.Second)
	d2 := newTestConn(2)
	gd2, ev, err := m2.Attach("acc-4b", d2, 2, "r")
	if err != nil || ev != nil {
		t.Fatalf("promote from offline: err=%v ev=%v", err, ev)
	}
	clock2.Add(2 * time.Minute) // 旧 deadline 已过，但已被接管清除
	if evs := m2.ExpireDue(); len(evs) != 0 {
		t.Fatalf("expired old cache episode after takeover produced %d events", len(evs))
	}
	if sink2.count() != 0 {
		t.Fatalf("takeover path must not emit formal logout for resumed episode, got %d", sink2.count())
	}
	if !m2.Detach("acc-4b", gd2, 2) {
		t.Fatal("current detach should succeed")
	}
	clock2.Add(time.Minute + time.Second)
	if evs := m2.ExpireDue(); len(evs) != 1 {
		t.Fatalf("new episode expiry = %d events, want 1", len(evs))
	}
	if sink2.count() != 1 {
		t.Fatalf("new episode logout count = %d, want 1", sink2.count())
	}
}

// ---------- 5. 高并发到期/接管竞争：不重复、不双表 ----------

func TestAcceptance_RaceExpiryTakeover(t *testing.T) {
	rng := rand.New(rand.NewSource(20261211))
	for iter := 0; iter < 60; iter++ {
		sink := &logoutSink{}
		m := session.NewManager(session.Options{OfflineTTL: 12 * time.Millisecond, OnLogout: sink.on})
		const account = "race"
		c1 := newTestConn(1)
		g1, _, _ := m.Attach(account, c1, 1, "r")
		m.Detach(account, g1, 1)

		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		// 收割者持续扫描到期，与接管竞争。
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					m.ExpireDue()
					return
				default:
					m.ExpireDue()
					time.Sleep(time.Millisecond)
				}
			}
		}()
		// 新登录在 0~30ms 后到达（可能落在 TTL 前后）。
		go func(d time.Duration) {
			defer wg.Done()
			time.Sleep(d)
			c2 := newTestConn(2)
			_, _, _ = m.Attach(account, c2, 2, "r")
		}(time.Duration(rng.Intn(30)) * time.Millisecond)

		time.Sleep(35 * time.Millisecond)
		close(stop)
		wg.Wait()

		if sink.count() > 1 {
			t.Fatalf("iter %d: duplicate formal logout count=%d", iter, sink.count())
		}
		if err := m.ConsistencyError(time.Now()); err != nil {
			t.Fatalf("iter %d: %v", iter, err)
		}
		// 收尾关停：竞争片段至多已产生一次通知；最终态为在线则不再补通知。
		m.Shutdown()
		if sink.count() > 1 {
			t.Fatalf("iter %d after shutdown: logout count=%d", iter, sink.count())
		}
	}
}

// ---------- 6. 网关关停：在线+离线角色都收到信号，拒绝新连接，幂等 ----------

func TestAcceptance_ShutdownCoversOnlineAndOffline(t *testing.T) {
	sink := &logoutSink{}
	m := session.NewManager(session.Options{OfflineTTL: time.Hour, OnLogout: sink.on})

	const onlineN, offlineN = 100, 100
	onlineConns := make([]*testConn, 0, onlineN)
	offlineRoles := make(map[string]any, offlineN)

	for i := 0; i < onlineN; i++ {
		acc := fmt.Sprintf("online-%03d", i)
		c := newTestConn(uint64(i + 1))
		if _, _, err := m.Attach(acc, c, uint64(i+1), "role-"+acc); err != nil {
			t.Fatal(err)
		}
		onlineConns = append(onlineConns, c)
	}
	for i := 0; i < offlineN; i++ {
		acc := fmt.Sprintf("offline-%03d", i)
		c := newTestConn(uint64(1000 + i))
		g, _, err := m.Attach(acc, c, uint64(1000+i), "role-"+acc)
		if err != nil {
			t.Fatal(err)
		}
		if !m.Detach(acc, g, uint64(1000+i)) {
			t.Fatal("detach offline setup failed")
		}
		offlineRoles[acc] = "role-" + acc
	}

	if on, off := m.Counts(); on != onlineN || off != offlineN {
		t.Fatalf("counts online=%d offline=%d want %d/%d", on, off, onlineN, offlineN)
	}

	shutdownStart := time.Now()
	actions := m.Shutdown()
	shutdownElapsed := time.Since(shutdownStart)
	if shutdownElapsed > time.Second {
		t.Fatalf("manager Shutdown state transition took %s (gate end-to-end budget is 15s)", shutdownElapsed)
	}
	if len(actions) != onlineN+offlineN {
		t.Fatalf("shutdown actions = %d, want %d", len(actions), onlineN+offlineN)
	}

	// 模拟网关执行动作：关闭所有在线连接；离线角色触发唯一正式下线。
	onlineClosed := 0
	offlineLogout := 0
	for _, a := range actions {
		if a.Phase == session.PhaseOnline {
			if a.Conn == nil {
				t.Fatalf("online action %s missing conn", a.Account)
			}
			a.Conn.Close()
			onlineClosed++
		} else {
			if a.Logout == nil || a.Role != offlineRoles[a.Account] {
				t.Fatalf("offline action %s missing logout/role: %+v", a.Account, a)
			}
			offlineLogout++
		}
	}
	if onlineClosed != onlineN {
		t.Fatalf("online actions closed=%d want %d", onlineClosed, onlineN)
	}
	for _, c := range onlineConns {
		if !c.IsClosed() {
			t.Fatal("an online connection was not closed during shutdown")
		}
	}
	if offlineLogout != offlineN || sink.count() != offlineN {
		t.Fatalf("offline logout actions=%d sink=%d want %d", offlineLogout, sink.count(), offlineN)
	}

	// 关停后不再接受新登录。
	c := newTestConn(9999)
	if _, _, err := m.Attach("late", c, 9999, "r"); !errors.Is(err, session.ErrShuttingDown) {
		t.Fatalf("Attach after shutdown err=%v, want ErrShuttingDown", err)
	}
	if c.IsClosed() {
		t.Fatal("rejected connection handle should be closed by caller, not manager")
	}

	// 重复关停幂等，不重复通知。
	if again := m.Shutdown(); again != nil {
		t.Fatalf("second Shutdown returned %d actions, want nil", len(again))
	}
	if sink.count() != offlineN {
		t.Fatalf("logout count after repeated shutdown = %d want %d", sink.count(), offlineN)
	}
}

// ---------- 7. 交错登录/重连混沌：三表一致、无残留 ----------

func TestAcceptance_InterleavedConsistencyChaos(t *testing.T) {
	const accounts = 60
	m := session.NewManager(session.Options{OfflineTTL: 8 * time.Millisecond})
	var reaperStop atomic.Bool
	var reaperWg sync.WaitGroup
	reaperWg.Add(1)
	go func() {
		defer reaperWg.Done()
		for !reaperStop.Load() {
			m.ExpireDue()
			time.Sleep(time.Millisecond)
		}
		m.ExpireDue()
	}()

	var wg sync.WaitGroup
	var connSeq atomic.Uint64
	for acc := 0; acc < accounts; acc++ {
		wg.Add(1)
		go func(acc int) {
			defer wg.Done()
			account := fmt.Sprintf("chaos-%03d", acc)
			var curGen uint64
			var curID uint64
			// 初始登录
			c := newTestConn(connSeq.Add(1))
			g, _, err := m.Attach(account, c, c.id, "role")
			if err != nil {
				return
			}
			curGen, curID = g, c.id

			for step := 0; step < 120; step++ {
				switch step % 7 {
				case 0, 1, 2, 3: // 新登录接管
					nc := newTestConn(connSeq.Add(1))
					g, ev, err := m.Attach(account, nc, nc.id, "role")
					if err != nil {
						return // 关停才会出错；本测试不关停
					}
					if ev != nil {
						ev.OldConn.Close()
					}
					curGen, curID = g, nc.id
				case 4: // 当前连接断线
					m.Detach(account, curGen, curID)
					curGen, curID = 0, 0
				case 5: // 用旧令牌做一次迟到断开（必须被忽略）
					m.Detach(account, curGen+1, curID+1)
				case 6: // 若处于离线则重连
					if e, ok := m.Get(account); ok && e.Phase == session.PhaseOffline {
						nc := newTestConn(connSeq.Add(1))
						g, _, err := m.Attach(account, nc, nc.id, "role")
						if err == nil {
							curGen, curID = g, nc.id
						}
					} else if curGen == 0 {
						nc := newTestConn(connSeq.Add(1))
						g, _, err := m.Attach(account, nc, nc.id, "role")
						if err == nil {
							curGen, curID = g, nc.id
						}
					}
				}
				if step%17 == 0 {
					if err := m.ConsistencyError(time.Now()); err != nil {
						t.Errorf("chaos consistency at acc=%d step=%d: %v", acc, step, err)
						return
					}
				}
			}
		}(acc)
	}
	wg.Wait()
	reaperStop.Store(true)
	reaperWg.Wait()

	// 最终收割所有到期缓存，再校验结构不变量与“无同账号双表”。
	m.ExpireDue()
	if err := m.ConsistencyError(time.Now()); err != nil {
		t.Fatal(err)
	}
	snaps := m.Snapshot()
	seen := map[string]session.Phase{}
	for _, e := range snaps {
		if prev, ok := seen[e.Account]; ok {
			t.Fatalf("account %s appears in two states: %v and %v", e.Account, prev, e.Phase)
		}
		seen[e.Account] = e.Phase
	}
	// 关停收尾：所有条目都应产生动作且不 panic。
	actions := m.Shutdown()
	if len(actions) != len(snaps) {
		t.Fatalf("shutdown actions %d != snapshot %d", len(actions), len(snaps))
	}
}

// ---------- 8. 性能验收：200 并发 × 3 轮，P95/P99 达标且稳定 ----------

func TestAcceptance_Stress200ThreeRounds(t *testing.T) {
	cfg := session.DefaultStressConfig()
	rep := session.RunStress(cfg)
	t.Logf("\n%s", rep.String())

	if len(rep.Rounds) != 3 {
		t.Fatalf("rounds = %d, want 3", len(rep.Rounds))
	}
	for _, rd := range rep.Rounds {
		// 每个接管样本都对应一次驱逐；周期性断线重连循环不产生驱逐样本。
		if rd.Samples == 0 || rd.Samples != int(rd.Evictions) {
			t.Fatalf("round %d samples=%d evictions=%d mismatch", rd.Round, rd.Samples, rd.Evictions)
		}
		if rd.Stats.P95 > session.StressP95Limit {
			t.Errorf("round %d P95=%s exceeds limit %s", rd.Round, rd.Stats.P95, session.StressP95Limit)
		}
		if rd.Stats.P99 > session.StressP99Limit {
			t.Errorf("round %d P99=%s exceeds limit %s", rd.Round, rd.Stats.P99, session.StressP99Limit)
		}
		for _, v := range rd.Violations {
			t.Errorf("round %d violation: %s", rd.Round, v)
		}
	}
	// 稳定性：第 3 轮 P99 不得相对第 1 轮显著劣化（绝对值阈值已由上面保证）。
	first := rep.Rounds[0].Stats.P99
	last := rep.Rounds[2].Stats.P99
	if first > 0 && last > first*10 {
		t.Errorf("P99 degraded across rounds: round1=%s round3=%s", first, last)
	}
	if !rep.AllPass() {
		t.Fatal("stress report not all-pass")
	}
}

// ---------- 9. 小配置快速冒烟（-short 时仍覆盖主路径） ----------

func TestAcceptance_StressSmallSmoke(t *testing.T) {
	if testing.Short() {
		cfg := session.StressConfig{Accounts: 16, Cycles: 5, Rounds: 1, TTL: time.Minute, ReconnectEvery: 2}
		rep := session.RunStress(cfg)
		t.Logf("\n%s", rep.String())
		if !rep.AllPass() {
			t.Fatalf("small stress failed: %s", rep.String())
		}
	}
}
