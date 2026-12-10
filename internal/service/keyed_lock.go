package service

import "sync"

// KeyedMutex 按任意字符串 key 提供互斥锁。
//
// 用于把同一“应用 + 用户 + 动作”的验证会话编排（创建会话 -> 校验状态 ->
// 清理）串行化：验证会话子系统采用“先删除旧活动会话再创建新会话”的模型，
// 同一账号并发登录时，交错的删除/创建/查询会让部分请求找不到自己的会话。
// 该锁是单实例内的编排级保护；令牌会话的核心一致性由 Redis 原子脚本保证，
// 不依赖此锁。
type KeyedMutex struct {
	mu sync.Mutex
	m  map[string]*sync.Mutex
}

// NewKeyedMutex 创建 KeyedMutex。
func NewKeyedMutex() *KeyedMutex {
	return &KeyedMutex{m: make(map[string]*sync.Mutex)}
}

// Lock 获取 key 对应的锁，返回释放函数。
//
//	unlock := km.Lock("app|user|login")
//	defer unlock()
func (k *KeyedMutex) Lock(key string) func() {
	k.mu.Lock()
	l, ok := k.m[key]
	if !ok {
		l = &sync.Mutex{}
		k.m[key] = l
	}
	k.mu.Unlock()

	l.Lock()
	return l.Unlock
}
