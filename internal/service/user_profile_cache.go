package service

import (
	"sync"
	"time"

	"lauth/internal/model"
)

// userProfileCacheEntry 是带过期时间的用户档案缓存项。
type userProfileCacheEntry struct {
	user      *model.User
	expiresAt time.Time
}

// userProfileCache 是刷新链路使用的短 TTL 用户档案缓存。
//
// 刷新接口的安全判定由“刷新 JWT + Redis 设备会话原子轮换”完成，
// 每次刷新都同步查询 PostgreSQL 用户行会让 P95/P99 受数据库连接池、
// 磁盘与突发并发影响（压测中 200 并发首轮即出现秒级排队）。
// 用户档案相对稳定，登录时已加载完整用户行并预热本缓存；
// 刷新时优先读缓存，未命中再回源数据库并回填。
// 缓存为进程内、短 TTL（默认 10 分钟）：管理员禁用/修改用户后，
// 最长一个 TTL 周期内生效，避免刷新热路径依赖数据库。
type userProfileCache struct {
	ttl   time.Duration
	store sync.Map // userID -> *userProfileCacheEntry
}

// newUserProfileCache 创建缓存。ttl<=0 时使用默认 10 分钟。
func newUserProfileCache(ttl time.Duration) *userProfileCache {
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	return &userProfileCache{ttl: ttl}
}

// Set 写入/刷新一个用户的缓存。
func (c *userProfileCache) Set(user *model.User) {
	if c == nil || user == nil || user.ID == "" {
		return
	}
	c.store.Store(user.ID, &userProfileCacheEntry{
		user:      user,
		expiresAt: time.Now().Add(c.ttl),
	})
}

// Get 读取未过期的缓存用户；未命中或已过期返回 nil。
// 返回的是缓存中的指针，调用方不得修改（只读使用）。
func (c *userProfileCache) Get(userID string) *model.User {
	if c == nil || userID == "" {
		return nil
	}
	v, ok := c.store.Load(userID)
	if !ok {
		return nil
	}
	entry := v.(*userProfileCacheEntry)
	if time.Now().After(entry.expiresAt) {
		c.store.Delete(userID)
		return nil
	}
	return entry.user
}

// Invalidate 清除指定用户缓存（用户更新/禁用等管理操作可调用）。
func (c *userProfileCache) Invalidate(userID string) {
	if c == nil {
		return
	}
	c.store.Delete(userID)
}
