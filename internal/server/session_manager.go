package server

import (
	"bytes"
	"errors"
	"fmt"
	"sync"
)

var (
	// ErrNoActiveSession 表示当前连接上没有可接收二进制音频的会话
	ErrNoActiveSession = errors.New("no active audio session on this connection")
	// ErrEmptySessionID 表示控制消息中缺少 session_id
	ErrEmptySessionID = errors.New("empty session id")
	// ErrUnknownSession 表示指定会话不存在或已经结束
	ErrUnknownSession = errors.New("unknown or already ended session")
	// ErrSessionEnded 表示会话已经结束，不能再接收数据
	ErrSessionEnded = errors.New("session already ended")
)

// audioSession 保存单个会话在内存中的音频数据。
// 每个会话独占一个 buffer，生命周期与会话本身一致。
type audioSession struct {
	id      string
	buf     bytes.Buffer
	oneShot bool
}

// SessionManager 管理隶属于“单个 WebSocket 连接”的所有会话。
//
// 关键约束：
//   - 每个 sessionID 拥有独立 buffer，绝不共享、绝不覆盖；
//   - 二进制帧默认追加到“最近开始且尚未结束”的会话（current），
//     也支持通过 audio_metadata 显式指定会话；
//   - 重复 audio_start 是幂等的（不会重置已有音频）；
//   - audio_end 通过原子 detach 保证只会有一次处理（重复 end 直接忽略）；
//   - 连接关闭/服务关停时 ReleaseAll 释放全部缓存。
type SessionManager struct {
	mu       sync.Mutex
	sessions map[string]*audioSession
	active   []string // 尚未结束的会话，按开始顺序排列
	current  string   // 二进制帧的默认路由目标
}

func NewSessionManager() *SessionManager {
	return &SessionManager{
		sessions: make(map[string]*audioSession),
		active:   make([]string, 0, 4),
	}
}

// StartSession 为一个新会话分配独立 buffer。
// 重复的 audio_start 是幂等的：返回 created=false，已有音频保持不变。
func (sm *SessionManager) StartSession(sessionID string) (created bool, err error) {
	return sm.StartSessionWithMode(sessionID, false)
}

// StartSessionWithMode 同上，并登记该会话是否为单次模式。
// 重复开始不会重置 oneShot（取或），也不会清空音频。
func (sm *SessionManager) StartSessionWithMode(sessionID string, oneShot bool) (created bool, err error) {
	if sessionID == "" {
		return false, ErrEmptySessionID
	}

	sm.mu.Lock()
	defer sm.mu.Unlock()

	if s, exists := sm.sessions[sessionID]; exists {
		s.oneShot = s.oneShot || oneShot
		sm.current = sessionID
		return false, nil
	}

	sm.sessions[sessionID] = &audioSession{id: sessionID, oneShot: oneShot}
	sm.active = append(sm.active, sessionID)
	sm.current = sessionID
	return true, nil
}

// RouteAudio 让后续二进制帧归属到 sessionID。
// 若该会话尚未登记（例如客户端只发送 audio_metadata），则隐式创建。
func (sm *SessionManager) RouteAudio(sessionID string) error {
	if sessionID == "" {
		return ErrEmptySessionID
	}

	sm.mu.Lock()
	defer sm.mu.Unlock()

	if _, exists := sm.sessions[sessionID]; !exists {
		sm.sessions[sessionID] = &audioSession{id: sessionID}
		sm.active = append(sm.active, sessionID)
	}
	sm.current = sessionID
	return nil
}

// GetCurrentSession 返回二进制帧默认路由到的会话 ID。
func (sm *SessionManager) GetCurrentSession() string {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.current
}

// AppendAudioData 将数据追加到指定会话。
func (sm *SessionManager) AppendAudioData(sessionID string, data []byte) error {
	if len(data) == 0 {
		return nil
	}

	sm.mu.Lock()
	defer sm.mu.Unlock()

	s, exists := sm.sessions[sessionID]
	if !exists {
		return fmt.Errorf("%w: %s", ErrUnknownSession, sessionID)
	}
	_, err := s.buf.Write(data)
	return err
}

// AppendToCurrent 将数据追加到当前会话（即最近一次 audio_start/audio_metadata 指向的会话）。
func (sm *SessionManager) AppendToCurrent(data []byte) error {
	if len(data) == 0 {
		return nil
	}

	sm.mu.Lock()
	defer sm.mu.Unlock()

	if sm.current == "" {
		return ErrNoActiveSession
	}
	s, exists := sm.sessions[sm.current]
	if !exists {
		sm.current = ""
		return ErrNoActiveSession
	}
	_, err := s.buf.Write(data)
	return err
}

// EndSession 原子地摘下会话并交出它独占的音频数据。
// 只有第一次调用会成功；重复或未知的 sessionID 返回 ok=false，
// 因此绝不会触发第二次存储或第二条完成消息。
func (sm *SessionManager) EndSession(sessionID string) (audio []byte, ok bool) {
	audio, ok, _ = sm.EndSessionWithMode(sessionID)
	return audio, ok
}

// EndSessionWithMode 同 EndSession，并返回该会话登记的单次模式。
func (sm *SessionManager) EndSessionWithMode(sessionID string) (audio []byte, ok bool, oneShot bool) {
	if sessionID == "" {
		return nil, false, false
	}

	sm.mu.Lock()
	defer sm.mu.Unlock()

	s, exists := sm.sessions[sessionID]
	if !exists {
		return nil, false, false
	}
	delete(sm.sessions, sessionID)
	sm.removeActiveLocked(sessionID)
	if sm.current == sessionID {
		// 不把 current 回退到其他仍活跃的会话：否则结束后的迟到帧会串到别的会话。
		// 宁可丢弃（ErrNoActiveSession），也不产生跨会话污染；需要继续追加时客户端
		// 用 audio_metadata 显式路由。
		sm.current = ""
	}

	audio = s.buf.Bytes()
	oneShot = s.oneShot
	s.buf = bytes.Buffer{} // 让返回的切片独占底层数组
	return audio, true, oneShot
}

// ReleaseAll 丢弃该连接上所有未完成的会话缓存（连接断开/服务关停时调用）。
func (sm *SessionManager) ReleaseAll() {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	for id, s := range sm.sessions {
		s.buf = bytes.Buffer{}
		delete(sm.sessions, id)
	}
	sm.sessions = make(map[string]*audioSession)
	sm.active = sm.active[:0]
	sm.current = ""
}

// Len 返回当前仍在缓存的会话数量（供测试与可观测性使用）。
func (sm *SessionManager) Len() int {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return len(sm.sessions)
}

func (sm *SessionManager) removeActiveLocked(sessionID string) {
	for i, id := range sm.active {
		if id == sessionID {
			sm.active = append(sm.active[:i], sm.active[i+1:]...)
			return
		}
	}
}
