package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"lauth/internal/model"
	pkgredis "lauth/pkg/redis"

	"github.com/redis/go-redis/v9"
)

// 会话存储的 Redis 键空间设计（全部按“应用 + 用户 + 设备”维度隔离）：
//
//	lauth:sess:{appID}:{userID}:{deviceID}  HASH
//	    rjti : 当前有效刷新令牌的 jti（刷新轮换时原子 CAS）
//	    rot  : 已完成的刷新轮换次数
//	    iat  : 会话创建时间（Unix 秒）
//	    TTL  = 刷新令牌有效期，每次登录/刷新滑动续期
//
//	lauth:atjti:{appID}:{userID}:{deviceID}  SET
//	    该设备会话签发过的全部访问令牌 jti；登出时批量加入吊销集合，
//	    从而让登出前签发的、可能仍在有效期内的旧访问令牌立即失效。
//	    TTL 与会话键一致。
//
//	lauth:jti:{jti}  STRING "1"
//	    已作废令牌的 jti 标记，ValidateToken 每次校验时检查。
//	    TTL 取对应令牌的最长剩余寿命。
//
// 旧版本使用的 revoked_token:<完整token> 键继续写入/检查，兼容历史令牌。
const (
	sessionKeyPrefix = "lauth:sess:"
	accessSetPrefix  = "lauth:atjti:"
	jtiRevokePrefix  = "lauth:jti:"
	legacyRevokePfx  = "revoked_token:"

	// defaultDeviceID 是登录请求未携带设备标识时的兜底设备维度。
	defaultDeviceID = "default"

	// sessionOpRetry 是 Redis 短暂抖动时对会话状态操作的额外重试次数。
	sessionOpRetry = 2
)

// RotateOutcome 刷新轮换脚本的结果。
type RotateOutcome int64

const (
	// RotateOK 轮换成功，新令牌对已落库。
	RotateOK RotateOutcome = 1
	// RotateNoSession 设备会话不存在（已登出 / 已过期 / Redis 数据丢失）。
	RotateNoSession RotateOutcome = 0
	// RotateStale 提交的旧刷新 jti 与会话当前 jti 不一致
	// （旧令牌重放，或并发刷新中的落败请求）。
	RotateStale RotateOutcome = -1
)

// ErrSessionUnavailable 表示 Redis 暂时不可用且重试后仍失败。
var ErrSessionUnavailable = errors.New("session store unavailable")

// NormalizeDeviceID 归一化设备标识：空值落到 default，截断过长输入。
func NormalizeDeviceID(deviceID string) string {
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return defaultDeviceID
	}
	if len(deviceID) > 128 {
		deviceID = deviceID[:128]
	}
	return deviceID
}

func sessionKey(appID, userID, deviceID string) string {
	return sessionKeyPrefix + appID + ":" + userID + ":" + NormalizeDeviceID(deviceID)
}

func accessJTIKey(appID, userID, deviceID string) string {
	return accessSetPrefix + appID + ":" + userID + ":" + NormalizeDeviceID(deviceID)
}

func jtiRevokeKey(jti string) string {
	return jtiRevokePrefix + jti
}

func legacyRevokeKey(tokenString string) string {
	return legacyRevokePfx + tokenString
}

// loginReplaceScript 同一设备重复登录时“替换旧会话”的原子脚本：
// 作废旧会话的刷新/访问令牌 jti，然后用新令牌对整体覆盖会话。
//
// KEYS[1] = 会话 HASH 键
// KEYS[2] = 访问 jti 集合键
// ARGV[1] = 新刷新令牌 jti
// ARGV[2] = 新访问令牌 jti
// ARGV[3] = 刷新 TTL（秒）
// ARGV[4] = 访问 TTL（秒）
// ARGV[5] = 创建时间 Unix 秒
const loginReplaceScript = `
local sess = KEYS[1]
local atset = KEYS[2]
local new_rjti = ARGV[1]
local new_atjti = ARGV[2]
local refresh_ttl = tonumber(ARGV[3])
local access_ttl = tonumber(ARGV[4])
local iat = ARGV[5]

local old_rjti = redis.call('HGET', sess, 'rjti')
if old_rjti ~= false and old_rjti ~= '' then
  redis.call('SET', 'lauth:jti:' .. old_rjti, '1', 'EX', refresh_ttl)
end

local old_ajt = redis.call('SMEMBERS', atset)
for _, j in ipairs(old_ajt) do
  redis.call('SET', 'lauth:jti:' .. j, '1', 'EX', access_ttl)
end

redis.call('HSET', sess, 'rjti', new_rjti)
redis.call('HSET', sess, 'rot', '0')
redis.call('HSET', sess, 'iat', iat)
redis.call('DEL', atset)
redis.call('SADD', atset, new_atjti)
redis.call('EXPIRE', sess, refresh_ttl)
redis.call('EXPIRE', atset, refresh_ttl)
return 1
`

// rotateRefreshScript 刷新轮换的原子 CAS：
// 仅当会话仍存在且当前 rjti 等于提交的旧 jti 时才轮换，
// 同时立即把旧刷新 jti 写入吊销集合、登记新访问 jti、滑动 TTL。
// 并发的两个相同刷新请求中只有一个能拿到 RotateOK。
//
// KEYS[1] = 会话 HASH 键
// KEYS[2] = 访问 jti 集合键
// ARGV[1] = 旧刷新令牌 jti
// ARGV[2] = 新刷新令牌 jti
// ARGV[3] = 新访问令牌 jti
// ARGV[4] = 刷新 TTL（秒）
// ARGV[5] = 访问 TTL（秒）
const rotateRefreshScript = `
local sess = KEYS[1]
local atset = KEYS[2]
local old_rjti = ARGV[1]
local new_rjti = ARGV[2]
local new_atjti = ARGV[3]
local refresh_ttl = tonumber(ARGV[4])
local access_ttl = tonumber(ARGV[5])

if redis.call('EXISTS', sess) == 0 then
  return 0
end

local cur = redis.call('HGET', sess, 'rjti')
if cur ~= old_rjti then
  return -1
end

-- 旧刷新令牌立即作废
redis.call('SET', 'lauth:jti:' .. old_rjti, '1', 'EX', refresh_ttl)

redis.call('HSET', sess, 'rjti', new_rjti)
redis.call('HINCRBY', sess, 'rot', 1)
redis.call('SADD', atset, new_atjti)
redis.call('EXPIRE', sess, refresh_ttl)
redis.call('EXPIRE', atset, refresh_ttl)
return 1
`

// logoutDeviceScript 设备登出的原子收敛脚本：
// 作废当前刷新 jti 与该会话全部访问 jti，然后删除会话与集合。
// 与轮换脚本在 Redis 单线程内串行执行，因此刷新/登出并发时
// 最终状态必然收敛为登出，不会出现登出后会话被刷新重建。
//
// KEYS[1] = 会话 HASH 键
// KEYS[2] = 访问 jti 集合键
// ARGV[1] = 刷新 TTL（秒）
// ARGV[2] = 访问 TTL（秒）
// 返回 1 表示会话存在并已登出，0 表示会话本就不存在。
const logoutDeviceScript = `
local sess = KEYS[1]
local atset = KEYS[2]
local refresh_ttl = tonumber(ARGV[1])
local access_ttl = tonumber(ARGV[2])

local existed = redis.call('EXISTS', sess)

local rjti = redis.call('HGET', sess, 'rjti')
if rjti ~= false and rjti ~= '' then
  redis.call('SET', 'lauth:jti:' .. rjti, '1', 'EX', refresh_ttl)
end

local ajts = redis.call('SMEMBERS', atset)
for _, j in ipairs(ajts) do
  redis.call('SET', 'lauth:jti:' .. j, '1', 'EX', access_ttl)
end

redis.call('DEL', sess)
redis.call('DEL', atset)
return existed
`

// sessionStore 封装设备会话在 Redis 中的原子状态转移。
type sessionStore struct {
	client *pkgredis.Client
}

// newSessionStore 创建会话存储。
func newSessionStore(client *pkgredis.Client) *sessionStore {
	return &sessionStore{client: client}
}

// evalScript 执行 Lua 脚本，并对连接级瞬时错误做有限重试。
// 三个状态脚本本身都是原子 CAS/收敛操作；重试仅针对“命令未到达
// Redis / 连接被重置”这类没有明确执行结果的错误。
func (s *sessionStore) evalScript(ctx context.Context, script string, keys []string, args ...interface{}) (int64, error) {
	var lastErr error
	for attempt := 0; attempt <= sessionOpRetry; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-time.After(time.Duration(attempt*25) * time.Millisecond):
			}
		}
		n, err := s.client.Eval(ctx, script, keys, args...).Int64()
		if err == nil {
			return n, nil
		}
		lastErr = err
		if !isTransientRedisErr(err) || ctx.Err() != nil {
			break
		}
	}
	if lastErr != nil {
		return 0, fmt.Errorf("%w: %v", ErrSessionUnavailable, lastErr)
	}
	return 0, nil
}

// isTransientRedisErr 判断是否为值得重试的连接级瞬时错误。
func isTransientRedisErr(err error) bool {
	if errors.Is(err, redis.ErrClosed) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "i/o timeout") ||
		strings.Contains(msg, "dial tcp") ||
		strings.Contains(msg, "server is closing") ||
		strings.Contains(msg, "connection pool")
}

// LoginReplace 以新令牌对替换设备旧会话。
func (s *sessionStore) LoginReplace(ctx context.Context, key SessionKey, newRefreshJTI, newAccessJTI string, refreshTTL, accessTTL time.Duration, now time.Time) error {
	_, err := s.evalScript(ctx, loginReplaceScript,
		[]string{key.SessionKey(), key.AccessSetKey()},
		newRefreshJTI, newAccessJTI,
		refreshTTL.Seconds(), accessTTL.Seconds(), now.Unix(),
	)
	return err
}

// Rotate 原子轮换刷新令牌。
func (s *sessionStore) Rotate(ctx context.Context, key SessionKey, oldRefreshJTI, newRefreshJTI, newAccessJTI string, refreshTTL, accessTTL time.Duration) (RotateOutcome, error) {
	n, err := s.evalScript(ctx, rotateRefreshScript,
		[]string{key.SessionKey(), key.AccessSetKey()},
		oldRefreshJTI, newRefreshJTI, newAccessJTI,
		refreshTTL.Seconds(), accessTTL.Seconds(),
	)
	if err != nil {
		return RotateOK, err
	}
	return RotateOutcome(n), nil
}

// Logout 原子登出设备会话，返回会话是否此前存在。
func (s *sessionStore) Logout(ctx context.Context, key SessionKey, refreshTTL, accessTTL time.Duration) (bool, error) {
	n, err := s.evalScript(ctx, logoutDeviceScript,
		[]string{key.SessionKey(), key.AccessSetKey()},
		refreshTTL.Seconds(), accessTTL.Seconds(),
	)
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// RevokeJTI 写入令牌 jti 吊销标记。
func (s *sessionStore) RevokeJTI(ctx context.Context, jti string, ttl time.Duration) error {
	if jti == "" {
		return nil
	}
	return s.client.Set(ctx, jtiRevokeKey(jti), "1", ttl)
}

// IsJTIRevoked 检查 jti 是否已吊销。
func (s *sessionStore) IsJTIRevoked(ctx context.Context, jti string) (bool, error) {
	if jti == "" {
		return false, nil
	}
	return s.client.Exists(ctx, jtiRevokeKey(jti))
}

// RevokeLegacyToken 写入旧版完整令牌字符串的吊销键。
func (s *sessionStore) RevokeLegacyToken(ctx context.Context, tokenString string, ttl time.Duration) error {
	return s.client.Set(ctx, legacyRevokeKey(tokenString), "revoked", ttl)
}

// IsLegacyTokenRevoked 检查旧版完整令牌吊销键。
func (s *sessionStore) IsLegacyTokenRevoked(ctx context.Context, tokenString string) (bool, error) {
	return s.client.Exists(ctx, legacyRevokeKey(tokenString))
}

// CountSessions 统计当前存活的设备会话数（SCAN，避免 KEYS 阻塞）。
func (s *sessionStore) CountSessions(ctx context.Context) (int64, error) {
	return s.CountKeys(ctx, sessionKeyPrefix+"*")
}

// CountKeys 按 glob 模式统计键数量。
func (s *sessionStore) CountKeys(ctx context.Context, pattern string) (int64, error) {
	var count int64
	var cursor uint64
	for {
		batch, next, err := s.client.Scan(ctx, cursor, pattern, 500).Result()
		if err != nil {
			return 0, err
		}
		count += int64(len(batch))
		if next == 0 {
			break
		}
		cursor = next
	}
	return count, nil
}

// SessionKey 标识一个“应用 + 用户 + 设备”会话的 Redis 键组。
type SessionKey struct {
	AppID    string
	UserID   string
	DeviceID string
}

// SessionKey 会话 HASH 键。
func (k SessionKey) SessionKey() string {
	return sessionKey(k.AppID, k.UserID, k.DeviceID)
}

// AccessSetKey 访问 jti 集合键。
func (k SessionKey) AccessSetKey() string {
	return accessJTIKey(k.AppID, k.UserID, k.DeviceID)
}

// FromClaims 从令牌声明构造会话键。
func SessionKeyFromClaims(claims *model.TokenClaims) SessionKey {
	return SessionKey{
		AppID:    claims.AppID,
		UserID:   claims.UserID,
		DeviceID: NormalizeDeviceID(claims.DeviceID),
	}
}
