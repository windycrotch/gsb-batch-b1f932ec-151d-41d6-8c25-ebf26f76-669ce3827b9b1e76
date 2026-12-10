package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"lauth/internal/model"
	"lauth/internal/repository"
	pkgredis "lauth/pkg/redis"

	"github.com/alicebob/miniredis/v2"
)

// testRedisAddr 允许通过 REDIS_TEST_ADDR=host:port 让整套用例跑在真实 Redis 上。
func testRedisAddr() string { return os.Getenv("REDIS_TEST_ADDR") }

func testRedisDB() int {
	if v := os.Getenv("REDIS_TEST_DB"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return 0
}

func splitHostPort(addr string) (string, int, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return "", 0, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return "", 0, err
	}
	return host, port, nil
}

func mustAtoi(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		panic(err)
	}
	return n
}

// fakeUserRepo 仅实现认证刷新链路用到的 UserRepository。
type fakeUserRepo struct {
	users map[string]*model.User
}

var _ repository.UserRepository = (*fakeUserRepo)(nil)

func newFakeUserRepo() *fakeUserRepo {
	return &fakeUserRepo{users: map[string]*model.User{
		"user-1": {
			ID:       "user-1",
			AppID:    "app-1",
			Username: "tester",
			Status:   model.UserStatusEnabled,
		},
	}}
}

func (r *fakeUserRepo) Create(ctx context.Context, user *model.User) error {
	r.users[user.ID] = user
	return nil
}
func (r *fakeUserRepo) GetByID(ctx context.Context, id string) (*model.User, error) {
	if u, ok := r.users[id]; ok {
		cp := *u
		return &cp, nil
	}
	return nil, nil
}
func (r *fakeUserRepo) GetByUsername(ctx context.Context, appID, username string) (*model.User, error) {
	for _, u := range r.users {
		if u.AppID == appID && u.Username == username {
			cp := *u
			return &cp, nil
		}
	}
	return nil, nil
}
func (r *fakeUserRepo) Update(ctx context.Context, user *model.User) error          { return nil }
func (r *fakeUserRepo) Delete(ctx context.Context, id string) error                    { return nil }
func (r *fakeUserRepo) List(ctx context.Context, appID string, offset, limit int) ([]model.User, int64, error) {
	return nil, 0, nil
}
func (r *fakeUserRepo) Count(ctx context.Context) (int64, error) { return int64(len(r.users)), nil }
func (r *fakeUserRepo) UpdateLastLogin(ctx context.Context, userID string, t time.Time) error {
	return nil
}

// testEnv 组装真实 TokenService + authTokenService + miniredis。
type testEnv struct {
	t       *testing.T
	mr      *miniredis.Miniredis
	redis   *pkgredis.Client
	tokens  TokenService
	auth    *authTokenService
	userRepo *fakeUserRepo
	ctx     context.Context
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	ctx := context.Background()

	var mr *miniredis.Miniredis
	var redisClient *pkgredis.Client

	if addr := testRedisAddr(); addr != "" {
		// 可选：对真实 Redis 跑同一套用例（REDIS_TEST_ADDR=host:port）。
		host, port, err := splitHostPort(addr)
		if err != nil {
			t.Fatalf("bad REDIS_TEST_ADDR %q: %v", addr, err)
		}
		redisClient, err = pkgredis.NewClient(&pkgredis.Config{Host: host, Port: port, DB: testRedisDB()})
		if err != nil {
			t.Fatalf("connect real redis: %v", err)
		}
		_ = redisClient.FlushDB(ctx).Err()
	} else {
		var err error
		mr, err = miniredis.Run()
		if err != nil {
			t.Fatalf("start miniredis: %v", err)
		}
		t.Cleanup(mr.Close)
		redisClient, err = pkgredis.NewClient(&pkgredis.Config{Host: "127.0.0.1", Port: mustAtoi(mr.Port())})
		if err != nil {
			t.Fatalf("new redis client: %v", err)
		}
	}
	t.Cleanup(func() { _ = redisClient.Close() })

	userRepo := newFakeUserRepo()
	tokenSvc := NewTokenService(redisClient, "unit-test-secret", time.Hour, 24*time.Hour)
	authSvc := newAuthTokenService(userRepo, tokenSvc, newUserProfileCache(time.Minute))

	return &testEnv{
		t: t, mr: mr, redis: redisClient, tokens: tokenSvc,
		auth: authSvc, userRepo: userRepo, ctx: ctx,
	}
}

func (e *testEnv) concrete() *tokenService {
	return e.tokens.(*tokenService)
}

func (e *testEnv) login(deviceID string) *model.TokenPair {
	e.t.Helper()
	user := e.userRepo.users["user-1"]
	pair, err := e.tokens.GenerateTokenPair(e.ctx, user, "read", deviceID)
	if err != nil {
		e.t.Fatalf("login device=%s: %v", deviceID, err)
	}
	return pair
}

// refreshChain 用当前 refresh token 刷新一次并返回新 pair。
func (e *testEnv) refresh(pair *model.TokenPair) *model.TokenPair {
	e.t.Helper()
	resp, err := e.auth.RefreshToken(e.ctx, pair.RefreshToken)
	if err != nil {
		e.t.Fatalf("refresh failed: %v", err)
	}
	return &model.TokenPair{
		AccessToken:          resp.AccessToken,
		RefreshToken:         resp.RefreshToken,
		AccessTokenExpireIn:  time.Duration(resp.ExpiresIn) * time.Second,
		RefreshTokenExpireIn: 24 * time.Hour,
	}
}

func (e *testEnv) expectAuthError(err error) {
	e.t.Helper()
	if !isAuthSentinel(err) {
		e.t.Fatalf("expected auth sentinel error, got %v", err)
	}
}

func isAuthSentinel(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, ErrInvalidToken) ||
		errors.Is(err, ErrTokenExpired) ||
		errors.Is(err, ErrTokenRevoked)
}

func TestMultiDeviceSessionsAreIsolated(t *testing.T) {
	e := newTestEnv(t)
	ctx := e.ctx

	devA := e.login("device-A")
	devB := e.login("device-B")

	// A 连续刷新 20 次（轮换链始终用最新 RT）。
	curA := devA
	for i := 0; i < 20; i++ {
		curA = e.refresh(curA)
	}

	// B 的初始刷新链从未被 A 的轮换影响：B 的首枚 RT 仍可刷新。
	curB := devB
	bNext := e.refresh(curB)
	if bNext.RefreshToken == devB.RefreshToken {
		t.Fatal("refresh did not rotate refresh token")
	}

	// 两台设备的当前访问令牌都能通过校验。
	if _, err := e.tokens.ValidateToken(ctx, curA.AccessToken, model.AccessToken); err != nil {
		t.Fatalf("device A access token should be valid: %v", err)
	}
	if _, err := e.tokens.ValidateToken(ctx, bNext.AccessToken, model.AccessToken); err != nil {
		t.Fatalf("device B access token should be valid: %v", err)
	}

	// 会话数恰好等于设备数。
	n, err := e.concrete().sessions.CountSessions(ctx)
	if err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if n != 2 {
		t.Fatalf("active sessions = %d, want 2", n)
	}
}

func TestSameDeviceReloginReplacesOldSession(t *testing.T) {
	e := newTestEnv(t)
	ctx := e.ctx

	first := e.login("phone-1")
	second := e.login("phone-1") // 同设备重复登录

	// 旧刷新令牌立即作废。
	if _, err := e.auth.RefreshToken(ctx, first.RefreshToken); err == nil {
		t.Fatal("old refresh token after same-device re-login must be rejected")
	} else if !isAuthSentinel(err) {
		t.Fatalf("old refresh error = %v, want auth sentinel", err)
	}

	// 旧访问令牌也立即失效（旧会话登记的全部 atjti 被吊销）。
	if _, err := e.tokens.ValidateToken(ctx, first.AccessToken, model.AccessToken); err == nil {
		t.Fatal("old access token after same-device re-login must be revoked")
	}

	// 新会话令牌对正常工作。
	cur := e.refresh(second)
	if _, err := e.tokens.ValidateToken(ctx, cur.AccessToken, model.AccessToken); err != nil {
		t.Fatalf("new access token should be valid: %v", err)
	}

	n, _ := e.concrete().sessions.CountSessions(ctx)
	if n != 1 {
		t.Fatalf("active sessions = %d, want 1 (replacement)", n)
	}
}

func TestRefreshRotationInvalidatesOldToken(t *testing.T) {
	e := newTestEnv(t)
	ctx := e.ctx

	initial := e.login("dev-rot")
	rotated := e.refresh(initial)

	// 旧 RT 再刷新必须被拒绝，且不产生新令牌。
	if _, err := e.auth.RefreshToken(ctx, initial.RefreshToken); err == nil {
		t.Fatal("reuse of rotated refresh token must be rejected")
	}

	// 当前 RT 可继续轮换，链路健康。
	again := e.refresh(rotated)
	if again.RefreshToken == rotated.RefreshToken || again.RefreshToken == "" {
		t.Fatal("rotation did not issue a new refresh token")
	}
	if _, err := e.auth.RefreshToken(ctx, again.RefreshToken); err != nil {
		t.Fatalf("current refresh chain should work: %v", err)
	}

	n, _ := e.concrete().sessions.CountSessions(ctx)
	if n != 1 {
		t.Fatalf("sessions = %d, want 1", n)
	}
}

func TestConcurrentSameRefreshExactlyOneWins(t *testing.T) {
	e := newTestEnv(t)
	ctx := e.ctx

	initial := e.login("dev-concurrent")
	const n = 32

	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make(chan error, n)
	successPairs := make(chan *model.TokenPair, n)

	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			<-start
			resp, err := e.auth.RefreshToken(ctx, initial.RefreshToken)
			if err != nil {
				results <- err
				return
			}
			results <- nil
			successPairs <- &model.TokenPair{
				AccessToken:  resp.AccessToken,
				RefreshToken: resp.RefreshToken,
			}
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	close(successPairs)

	successes := 0
	for err := range results {
		if err == nil {
			successes++
		} else if !isAuthSentinel(err) {
			t.Fatalf("unexpected non-auth error under concurrency: %v", err)
		}
	}
	if successes != 1 {
		t.Fatalf("concurrent same-token refresh: %d successes, want exactly 1", successes)
	}

	// 获胜者拿到的新 RT 必须可用；其余任何副本都不应形成第二个会话。
	var winner *model.TokenPair
	for p := range successPairs {
		winner = p
	}
	if winner == nil {
		t.Fatal("no winning pair captured")
	}
	if _, err := e.auth.RefreshToken(ctx, winner.RefreshToken); err != nil {
		t.Fatalf("winning refresh token must remain usable: %v", err)
	}

	sess := SessionKey{AppID: "app-1", UserID: "user-1", DeviceID: "dev-concurrent"}
	exists, err := e.redis.Exists(ctx, sess.SessionKey())
	if err != nil {
		t.Fatalf("exists session: %v", err)
	}
	if !exists {
		t.Fatal("session key missing after concurrent rotation")
	}
	count, _ := e.concrete().sessions.CountSessions(ctx)
	if count != 1 {
		t.Fatalf("sessions = %d, want exactly 1", count)
	}
}

func TestLogoutImmediatelyKillsDeviceAndReplay(t *testing.T) {
	e := newTestEnv(t)
	ctx := e.ctx

	victim := e.login("dev-logout")
	other := e.login("dev-other")

	if err := e.tokens.LogoutDevice(ctx, victim.AccessToken); err != nil {
		t.Fatalf("logout: %v", err)
	}

	// 旧访问令牌立即校验失败。
	if _, err := e.tokens.ValidateToken(ctx, victim.AccessToken, model.AccessToken); !isAuthSentinel(err) {
		t.Fatalf("validate after logout err=%v, want revoked/invalid", err)
	}
	// 刷新被拒绝。
	if _, err := e.auth.RefreshToken(ctx, victim.RefreshToken); !isAuthSentinel(err) {
		t.Fatalf("refresh after logout err=%v, want unauthorized sentinel", err)
	}
	// 登出重放返回未授权。
	if err := e.tokens.LogoutDevice(ctx, victim.AccessToken); !isAuthSentinel(err) {
		t.Fatalf("logout replay err=%v, want unauthorized sentinel", err)
	}

	// 另一设备完全不受影响。
	if _, err := e.tokens.ValidateToken(ctx, other.AccessToken, model.AccessToken); err != nil {
		t.Fatalf("other device access token should survive: %v", err)
	}
	if _, err := e.auth.RefreshToken(ctx, other.RefreshToken); err != nil {
		t.Fatalf("other device refresh should survive: %v", err)
	}

	count, _ := e.concrete().sessions.CountSessions(ctx)
	if count != 1 {
		t.Fatalf("remaining sessions = %d, want 1 (other device)", count)
	}
}

// TestRefreshLogoutRaceConvergesLoggedOut 反复制造“刷新 vs 登出”并发，
// 断言最终状态一定收敛为登出：竞态中产出的任何新令牌都必须已失效，
// 设备会话键必须不存在。
func TestRefreshLogoutRaceConvergesLoggedOut(t *testing.T) {
	if testing.Short() {
		t.Skip("race convergence stress skipped in -short mode")
	}
	e := newTestEnv(t)
	ctx := e.ctx

	const iterations = 60
	for i := 0; i < iterations; i++ {
		device := fmt.Sprintf("race-%d", i)
		pair := e.login(device)
		sess := SessionKey{AppID: "app-1", UserID: "user-1", DeviceID: device}

		var wg sync.WaitGroup
		wg.Add(2)
		var refreshResp *model.ExtendedLoginResponse
		var refreshErr error
		go func() {
			defer wg.Done()
			refreshResp, refreshErr = e.auth.RefreshToken(ctx, pair.RefreshToken)
		}()
		go func() {
			defer wg.Done()
			_ = e.tokens.LogoutDevice(ctx, pair.AccessToken)
		}()
		wg.Wait()

		// 无论刷新成功与否，登出必须是最终状态。
		if _, err := e.tokens.ValidateToken(ctx, pair.AccessToken, model.AccessToken); !isAuthSentinel(err) {
			t.Fatalf("iter %d: original access token still valid after race", i)
		}
		if refreshErr == nil && refreshResp != nil {
			// 竞态中刷新若抢先成功，它签发的新 RT/AT 也必须被随后的登出作废。
			if _, err := e.auth.RefreshToken(ctx, refreshResp.RefreshToken); !isAuthSentinel(err) {
				t.Fatalf("iter %d: refresh-resurrected session is usable after logout race", i)
			}
			if _, err := e.tokens.ValidateToken(ctx, refreshResp.AccessToken, model.AccessToken); !isAuthSentinel(err) {
				t.Fatalf("iter %d: racing new access token still valid after logout", i)
			}
		}

		exists, err := e.redis.Exists(ctx, sess.SessionKey())
		if err != nil {
			t.Fatalf("iter %d: exists session: %v", i, err)
		}
		if exists {
			t.Fatalf("iter %d: session key survived refresh/logout race", i)
		}
	}

	// 所有竞态设备会话均已收敛删除；没有误伤其它设备（本用例只有竞态设备）。
	count, _ := e.concrete().sessions.CountSessions(ctx)
	if count != 0 {
		t.Fatalf("after races active sessions = %d, want 0", count)
	}
}

// TestLoad200Devices20Refreshes 服务层压测：200 设备并发登录，
// 每设备串行刷新 20 次；校验零错误、延迟分位与最终会话数。
func TestLoad200Devices20Refreshes(t *testing.T) {
	if testing.Short() {
		t.Skip("load test skipped in -short mode")
	}
	e := newTestEnv(t)
	ctx := e.ctx

	const devices = 200
	const rounds = 20

	// 并发登录 200 台设备。
	loginPairs := make([]*model.TokenPair, devices)
	var wg sync.WaitGroup
	wg.Add(devices)
	loginStart := make(chan struct{})
	for i := 0; i < devices; i++ {
		i := i
		go func() {
			defer wg.Done()
			<-loginStart
			loginPairs[i] = e.login(fmt.Sprintf("load-dev-%03d", i))
		}()
	}
	close(loginStart)
	wg.Wait()

	// 每设备连续刷新 20 次，记录每次刷新延迟。
	latencies := make([]time.Duration, 0, devices*rounds)
	var latMu sync.Mutex
	var errCount int64
	var errMu sync.Mutex

	runStart := time.Now()
	wg.Add(devices)
	runBarrier := make(chan struct{})
	for i := 0; i < devices; i++ {
		i := i
		go func() {
			defer wg.Done()
			<-runBarrier
			cur := loginPairs[i]
			for r := 0; r < rounds; r++ {
				start := time.Now()
				resp, err := e.auth.RefreshToken(ctx, cur.RefreshToken)
				d := time.Since(start)
				latMu.Lock()
				latencies = append(latencies, d)
				latMu.Unlock()
				if err != nil {
					errMu.Lock()
					errCount++
					errMu.Unlock()
					return
				}
				cur = &model.TokenPair{
					AccessToken:  resp.AccessToken,
					RefreshToken: resp.RefreshToken,
				}
			}
		}()
	}
	close(runBarrier)
	wg.Wait()
	elapsed := time.Since(runStart)

	if errCount != 0 {
		t.Fatalf("refresh errors = %d, want 0", errCount)
	}
	if len(latencies) != devices*rounds {
		t.Fatalf("recorded latencies = %d, want %d", len(latencies), devices*rounds)
	}

	sorted := make([]time.Duration, len(latencies))
	copy(sorted, latencies)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	p95 := percentile(sorted, 0.95)
	p99 := percentile(sorted, 0.99)
	t.Logf("service-layer load: %d refreshes in %s, p50=%s p95=%s p99=%s",
		len(latencies), elapsed, sorted[len(sorted)/2], p95, p99)

	// 性能护栏：
	//  - 默认只做宽松回归护栏（P95<1s/P99<2s），避免 -race 插桩或慢 CI 误报；
	//  - 设置 AUTH_STRICT_PERF=1 时按验收口径严格断言 P95≤150ms、P99≤300ms
	//    （不带 -race、本机 miniredis/真实 Redis）。
	// 权威的 HTTP 端到端 P95/P99 阈值由 scripts/load_test.py 对真实服务测量。
	strict := os.Getenv("AUTH_STRICT_PERF") == "1"
	if strict {
		if p95 > 150*time.Millisecond {
			t.Errorf("P95 = %s exceeds 150ms", p95)
		}
		if p99 > 300*time.Millisecond {
			t.Errorf("P99 = %s exceeds 300ms", p99)
		}
	} else {
		if p95 > time.Second {
			t.Errorf("P95 = %s is unreasonably high", p95)
		}
		if p99 > 2*time.Second {
			t.Errorf("P99 = %s is unreasonably high", p99)
		}
	}

	count, err := e.concrete().sessions.CountSessions(ctx)
	if err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if count != devices {
		t.Fatalf("final active sessions = %d, want %d (no residue)", count, devices)
	}
}

// TestRedisOutageSelfHeals 模拟 Redis 短暂不可用后恢复：
// 故障期间刷新报错但不产生永久锁死；恢复后新登录与刷新链路立即正常。
func TestRedisOutageSelfHeals(t *testing.T) {
	ctx := context.Background()
	addr := "127.0.0.1:16399"

	mr := miniredis.NewMiniRedis()
	if err := mr.StartAddr(addr); err != nil {
		t.Fatalf("start miniredis at %s: %v", addr, err)
	}
	redisClient, err := pkgredis.NewClient(&pkgredis.Config{Host: "127.0.0.1", Port: 16399})
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	t.Cleanup(func() { _ = redisClient.Close() })

	userRepo := newFakeUserRepo()
	ts := NewTokenService(redisClient, "outage-secret", time.Hour, 24*time.Hour)
	authSvc := newAuthTokenService(userRepo, ts, newUserProfileCache(time.Minute))
	user := userRepo.users["user-1"]

	pair, err := ts.GenerateTokenPair(ctx, user, "read", "outage-dev")
	if err != nil {
		t.Fatalf("login before outage: %v", err)
	}

	// Redis 短暂不可用。
	mr.Close()
	if _, err := authSvc.RefreshToken(ctx, pair.RefreshToken); err == nil {
		t.Fatal("refresh during Redis outage should fail")
	}

	// Redis 恢复（同地址重启；go-redis 连接池自动重连，无需重建服务）。
	mr2 := miniredis.NewMiniRedis()
	if err := mr2.StartAddr(addr); err != nil {
		t.Fatalf("restart miniredis at %s: %v", addr, err)
	}
	t.Cleanup(mr2.Close)

	// 旧会话数据随进程消失属于“数据丢失”场景；系统不得永久锁死：
	// 用户重新登录后刷新立即恢复正常。
	newPair, err := ts.GenerateTokenPair(ctx, user, "read", "outage-dev")
	if err != nil {
		t.Fatalf("login after Redis recovery failed (permanent lockout?): %v", err)
	}
	resp, err := authSvc.RefreshToken(ctx, newPair.RefreshToken)
	if err != nil {
		t.Fatalf("refresh after Redis recovery failed: %v", err)
	}
	if resp.AccessToken == "" || resp.RefreshToken == "" {
		t.Fatal("empty token pair after recovery refresh")
	}
}

func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}
