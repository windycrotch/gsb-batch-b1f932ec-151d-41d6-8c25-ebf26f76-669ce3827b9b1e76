package main

// 网关会话接管的真实 websocket 端到端验收。
//
// 与 gate/session 包内的纯状态机压测互补：本文件启动真实的 WSServer
// （真实 HTTP 升级、gorilla/websocket 读写泵、protoactor WS actor、
// 真实 pb 编解码与登录校验），通过替换登录角色解析接缝与 sessionHub，
// 在不依赖 dbms/mongo/远端服务的情况下验证：
//   - 同一账号新连接登录后，旧连接在短时间内收到踢人帧并被关闭；
//   - 旧连接的迟到清理不会误踢新会话（世代围栏）；
//   - 200 并发账号 × 3 轮持续接管的服务端“接管提交→旧连接关闭”
//     P95<=300ms、P99<=800ms，且每轮稳定；
//   - 关停流程覆盖在线/离线全部角色、拒绝新会话并在 15s 内结束。
//
// 运行（需要能编译整个 gate 测试包的依赖环境）：
//
//	go test ./gate -run 'TestSessionAcceptanceWS' -count=1 -timeout 300s -v
//
// 在本仓库的最小 go.mod 下，gate 包的历史依赖按 GOPATH/vendor 布局
// 构建；仓库根目录的 run-acceptance.sh 会准备该环境并执行全部验收。

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gohappy/gate/session"
	"gohappy/pb"

	"github.com/AsynkronIT/protoactor-go/actor"
	"github.com/gorilla/websocket"
)

// ---------- 测试用后端 actor：替代 dbms 的 SetLogin/RoleLogin ----------

type e2eBackend struct{}

func (e *e2eBackend) Receive(ctx actor.Context) {
	switch msg := ctx.Message().(type) {
	case *pb.SetLogin:
		// WS start 用它拿到“中心角色服务”PID（这里就是本桩）。
		ctx.Respond(&pb.SetLogined{RolePid: ctx.Self()})
	case *pb.RoleLogin:
		// 鉴权恒成功，按手机号派生稳定 userid，使同账号多连接落到同一会话。
		ctx.Respond(&pb.RoleLogined{Error: pb.OK, Userid: "u-" + msg.GetPhone()})
	default:
		// 其余消息（LoginSuccess / sessionBind / sessionSuperseded /
		// OfflineStop / 各登录类型等）在本 E2E 中无真实 RoleActor，统一排空。
	}
}

// ---------- 测试用 WS 客户端 ----------

type e2eFrame struct {
	code uint32
}

type e2eClient struct {
	conn    *websocket.Conn
	phone   string
	loginCh chan *pb.SLogin
	frames  chan e2eFrame

	codesMu sync.Mutex
	codes   []uint32

	closeCh   chan struct{}
	closeOnce sync.Once
}

func (c *e2eClient) readLoop() {
	for {
		mt, data, err := c.conn.ReadMessage()
		if err != nil {
			c.closeOnce.Do(func() { close(c.closeCh) })
			return
		}
		if mt != websocket.BinaryMessage || len(data) < 5 {
			continue
		}
		code := decodeUint32(data[:4])
		body := data[5:] // 服务端帧：4B code + 1B sid + proto body
		c.codesMu.Lock()
		c.codes = append(c.codes, code)
		c.codesMu.Unlock()
		if code == 1510 { // pb.SLogin
			sl := new(pb.SLogin)
			if err := sl.Unmarshal(body); err == nil {
				select {
				case c.loginCh <- sl:
				default:
				}
			}
		}
		select {
		case c.frames <- e2eFrame{code: code}:
		default:
		}
	}
}

func (c *e2eClient) sawCode(code uint32) bool {
	c.codesMu.Lock()
	defer c.codesMu.Unlock()
	for _, x := range c.codes {
		if x == code {
			return true
		}
	}
	return false
}

func (c *e2eClient) close() {
	_ = c.conn.Close()
}

// dialE2ELogin 建立 WS 连接并发送 CLogin（密码长度满足 LoginCheck 的 32 位要求）。
func dialE2ELogin(t *testing.T, addr, phone string) (*e2eClient, error) {
	t.Helper()
	u := url.URL{Scheme: "ws", Host: addr, Path: "/"}
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	conn, _, err := dialer.Dial(u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", addr, err)
	}
	c := &e2eClient{
		conn:    conn,
		phone:   phone,
		loginCh: make(chan *pb.SLogin, 1),
		frames:  make(chan e2eFrame, 512),
		closeCh: make(chan struct{}),
	}
	go c.readLoop()

	login := &pb.CLogin{Phone: phone, Password: strings.Repeat("a", 32)}
	body, err := login.Marshal()
	if err != nil {
		c.close()
		return nil, err
	}
	frame := make([]byte, 0, 4+len(body))
	frame = append(frame, encodeUint32(1009)...) // CLogin code
	frame = append(frame, body...)
	if err := conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
		c.close()
		return nil, fmt.Errorf("write CLogin: %w", err)
	}
	return c, nil
}

func waitE2ELogin(t *testing.T, c *e2eClient, timeout time.Duration) (*pb.SLogin, error) {
	t.Helper()
	select {
	case sl := <-c.loginCh:
		if sl.Error != pb.OK {
			return sl, fmt.Errorf("login error code=%v userid=%s", sl.Error, sl.Userid)
		}
		return sl, nil
	case <-time.After(timeout):
		return nil, errors.New("timeout waiting SLogin")
	case <-c.closeCh:
		return nil, errors.New("connection closed before login response")
	}
}

// ---------- E2E 环境装配 ----------

type e2eEnv struct {
	srv     *WSServer
	addr    string
	hub     *session.Manager
	sink    *e2eLogoutSink
	backend *actor.PID
}

type e2eLogoutSink struct {
	mu     sync.Mutex
	events []session.LogoutEvent
}

func (s *e2eLogoutSink) on(ev session.LogoutEvent) {
	s.mu.Lock()
	s.events = append(s.events, ev)
	s.mu.Unlock()
}

func (s *e2eLogoutSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.events)
}

func setupE2E(t *testing.T, ttl time.Duration) *e2eEnv {
	t.Helper()

	backend := actor.Spawn(actor.FromProducer(func() actor.Actor { return &e2eBackend{} }))
	oldNodePid := nodePid
	nodePid = backend
	t.Cleanup(func() {
		nodePid = oldNodePid
		backend.Stop()
	})

	sink := &e2eLogoutSink{}
	hub := session.NewManager(session.Options{
		OfflineTTL: ttl,
		OnLogout:   sink.on,
	})
	oldHub := sessionHub
	sessionHub = hub
	oldResolve := resolveRoleForLogin
	// 角色解析接缝固定返回桩后端 PID（真实 RoleActor 流程不在本 E2E 范围）。
	resolveRoleForLogin = func(ws *WSConn, userid string, ctx actor.Context) *actor.PID {
		return backend
	}
	t.Cleanup(func() {
		sessionHub = oldHub
		resolveRoleForLogin = oldResolve
	})

	srv := &WSServer{
		Addr:            "127.0.0.1:0",
		MaxConnNum:      200000,
		PendingWriteNum: 256,
		MaxMsgLen:       8192,
	}
	srv.Start()
	addr := srv.ln.Addr().String()
	t.Cleanup(srv.Close)

	return &e2eEnv{srv: srv, addr: addr, hub: hub, sink: sink, backend: backend}
}

func e2ePhone(i int) string { return fmt.Sprintf("139%08d", i%100000000) }

// ---------- 用例 1：同账号接管，旧连接收到踢人帧并关闭，新连接不受影响 ----------

func TestSessionAcceptanceWS_TakeoverAndFencing(t *testing.T) {
	env := setupE2E(t, time.Hour)
	phone := "13900000001"
	userid := "u-" + phone

	a, err := dialE2ELogin(t, env.addr, phone)
	if err != nil {
		t.Fatal(err)
	}
	defer a.close()
	if _, err := waitE2ELogin(t, a, 5*time.Second); err != nil {
		t.Fatalf("A login: %v", err)
	}
	if got, ok := env.hub.Get(userid); !ok || got.Generation != 1 || got.Phase != session.PhaseOnline {
		t.Fatalf("after A login hub=%+v ok=%v", got, ok)
	}

	b, err := dialE2ELogin(t, env.addr, phone)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	if sl, err := waitE2ELogin(t, b, 5*time.Second); err != nil {
		t.Fatalf("B login: %v", err)
	} else if sl.Userid != userid {
		t.Fatalf("userid = %s want %s", sl.Userid, userid)
	}

	// 旧连接 A 必须在可观察的短时间内关闭。
	select {
	case <-a.closeCh:
	case <-time.After(2 * time.Second):
		t.Fatal("old connection A was not closed after takeover")
	}
	// 关闭前应收到 LOGOUT_TYPE4 的踢人帧（code=1513 SLoginOut）。
	if !a.sawCode(1513) {
		t.Error("old connection A did not receive SLoginOut kick frame")
	}

	// 新连接 B 不得被旧连接关闭过程误踢。
	select {
	case <-b.closeCh:
		t.Fatal("new connection B was incorrectly closed by old-session teardown")
	case <-time.After(300 * time.Millisecond):
	}
	if got, ok := env.hub.Get(userid); !ok || got.Generation != 2 || got.ConnID == 0 ||
		got.Phase != session.PhaseOnline {
		t.Fatalf("hub after takeover wrong: %+v ok=%v", got, ok)
	}
	if err := env.hub.ConsistencyError(time.Now()); err != nil {
		t.Fatal(err)
	}

	// B 仍然可以正常收发（服务端不会主动关闭）；再做一次交错接管 C，
	// 验证 B 的迟到清理同样被围栏。
	c, err := dialE2ELogin(t, env.addr, phone)
	if err != nil {
		t.Fatal(err)
	}
	defer c.close()
	if _, err := waitE2ELogin(t, c, 5*time.Second); err != nil {
		t.Fatalf("C login: %v", err)
	}
	select {
	case <-b.closeCh:
	case <-time.After(2 * time.Second):
		t.Fatal("B not closed when C took over")
	}
	select {
	case <-c.closeCh:
		t.Fatal("C was kicked by stale teardown")
	case <-time.After(300 * time.Millisecond):
	}
	if got, _ := env.hub.Get(userid); got.Generation != 3 {
		t.Fatalf("final generation=%d want 3", got.Generation)
	}
}

// ---------- 用例 2：200 并发 × 3 轮真实 WS 接管的 P95/P99 压测 ----------

func TestSessionAcceptanceWSStress200ThreeRounds(t *testing.T) {
	if testing.Short() {
		t.Skip("skip real-websocket stress in -short mode")
	}
	env := setupE2E(t, time.Hour)

	const (
		nAccounts = 200
		rounds    = 3
		cycles    = 6 // 每轮每账号的接管次数
	)

	// 200 个初始并发连接（每账号一个）。
	current := make([]*e2eClient, nAccounts)
	var initWg sync.WaitGroup
	var initErr atomic.Int32
	for i := 0; i < nAccounts; i++ {
		initWg.Add(1)
		go func(i int) {
			defer initWg.Done()
			c, err := dialE2ELogin(t, env.addr, e2ePhone(i))
			if err != nil {
				initErr.Add(1)
				return
			}
			if _, err := waitE2ELogin(t, c, 10*time.Second); err != nil {
				initErr.Add(1)
				c.close()
				return
			}
			current[i] = c
		}(i)
	}
	initWg.Wait()
	if initErr.Load() != 0 {
		t.Fatalf("%d initial logins failed", initErr.Load())
	}
	t.Cleanup(func() {
		for _, c := range current {
			if c != nil {
				c.close()
			}
		}
	})

	var clientLatencies []time.Duration
	var sampMu sync.Mutex
	var closeFailures atomic.Int32

	for r := 0; r < rounds; r++ {
		env.hub.Metrics().Reset()
		roundStart := time.Now()
		var rw sync.WaitGroup
		for i := 0; i < nAccounts; i++ {
			rw.Add(1)
			go func(i int) {
				defer rw.Done()
				phone := e2ePhone(i)
				for cyc := 0; cyc < cycles; cyc++ {
					nc, err := dialE2ELogin(t, env.addr, phone)
					if err != nil {
						closeFailures.Add(1)
						t.Errorf("round %d acc %d cycle %d dial: %v", r, i, cyc, err)
						return
					}
					if _, err := waitE2ELogin(t, nc, 10*time.Second); err != nil {
						closeFailures.Add(1)
						t.Errorf("round %d acc %d cycle %d login: %v", r, i, cyc, err)
						nc.close()
						return
					}
					t0 := time.Now()
					old := current[i]
					select {
					case <-old.closeCh:
						d := time.Since(t0)
						sampMu.Lock()
						clientLatencies = append(clientLatencies, d)
						sampMu.Unlock()
					case <-time.After(3 * time.Second):
						closeFailures.Add(1)
						t.Errorf("round %d acc %d cycle %d old connection not closed within 3s", r, i, cyc)
					}
					current[i] = nc
				}
			}(i)
		}
		rw.Wait()

		st := env.hub.Metrics().Stats()
		t.Logf("WS stress round=%d elapsed=%s serverSamples=%d p50=%s p95=%s(limit300ms) p99=%s(limit800ms) max=%s",
			r+1, time.Since(roundStart), st.Count, st.P50, st.P95, st.P99, st.Max)
		if want := nAccounts * cycles; st.Count != want {
			t.Errorf("round %d server latency samples=%d want %d", r+1, st.Count, want)
		}
		if st.P95 > session.StressP95Limit {
			t.Errorf("round %d server P95=%s exceeds %s", r+1, st.P95, session.StressP95Limit)
		}
		if st.P99 > session.StressP99Limit {
			t.Errorf("round %d server P99=%s exceeds %s", r+1, st.P99, session.StressP99Limit)
		}
	}

	if closeFailures.Load() != 0 {
		t.Fatalf("%d takeover/close failures", closeFailures.Load())
	}
	if err := env.hub.ConsistencyError(time.Now()); err != nil {
		t.Fatal(err)
	}
	if online, offline := env.hub.Counts(); online != nAccounts || offline != 0 {
		t.Fatalf("final hub counts online=%d offline=%d want %d/0", online, offline, nAccounts)
	}

	// 客户端观测口径的分位数（外部视角，应同样远低于阈值）。
	sorted := append([]time.Duration(nil), clientLatencies...)
	sortDurations(sorted)
	t.Logf("client-observed takeover->close: n=%d p95=%s p99=%s max=%s",
		len(sorted), session.Percentile(sorted, 0.95), session.Percentile(sorted, 0.99),
		sorted[len(sorted)-1])
}

func sortDurations(d []time.Duration) {
	for i := 1; i < len(d); i++ {
		for j := i; j > 0 && d[j] < d[j-1]; j-- {
			d[j], d[j-1] = d[j-1], d[j]
		}
	}
}

// ---------- 用例 3：关停流程覆盖全部角色、唯一下线通知、15s 内结束 ----------

func TestSessionAcceptanceWS_ShutdownFlow(t *testing.T) {
	env := setupE2E(t, time.Hour)
	const n = 50
	clients := make([]*e2eClient, n)
	for i := 0; i < n; i++ {
		c, err := dialE2ELogin(t, env.addr, fmt.Sprintf("138%08d", i+1))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := waitE2ELogin(t, c, 5*time.Second); err != nil {
			t.Fatal(err)
		}
		clients[i] = c
	}
	if online, _ := env.hub.Counts(); online != n {
		t.Fatalf("online=%d want %d", online, n)
	}

	shutdownStart := time.Now()

	// 主流程第一步：关闭监听并断开全部 WS 连接，等待清理完成。
	env.srv.Close()
	for i, c := range clients {
		select {
		case <-c.closeCh:
		case <-time.After(3 * time.Second):
			t.Fatalf("client %d not closed by server shutdown", i)
		}
	}
	// 连接清理已把全部账号迁移到离线缓存。
	if online, offline := env.hub.Counts(); online != 0 || offline != n {
		t.Fatalf("after ws close counts online=%d offline=%d want 0/%d", online, offline, n)
	}

	// 主流程第二步：GateActor 有界关停（真实生产代码 handlerStop）。
	ga := &GateActor{Name: "e2e-gate", stopCh: make(chan struct{})}
	ga.handlerStop(nil) // dbms/room/role PIDs 为 nil，相关分支自动跳过
	shutdownElapsed := time.Since(shutdownStart)
	t.Logf("shutdown flow elapsed=%s (budget 15s), logout events=%d", shutdownElapsed, env.sink.count())
	if shutdownElapsed > 15*time.Second {
		t.Fatalf("shutdown took %s > 15s", shutdownElapsed)
	}
	if env.sink.count() != n {
		t.Fatalf("shutdown formal logout events=%d want %d (exactly once per cached role)",
			env.sink.count(), n)
	}
	// 关停后拒绝新会话。
	if _, _, err := env.hub.Attach("late", &e2eDummyCloser{}, 1, nil); !errors.Is(err, session.ErrShuttingDown) {
		t.Fatalf("Attach after shutdown err=%v want ErrShuttingDown", err)
	}
}

type e2eDummyCloser struct{}

func (e2eDummyCloser) Close() {}
