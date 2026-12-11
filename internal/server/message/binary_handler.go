package message

import (
	"bytes"
	"fmt"
	"strings"
	"sync"

	"github.com/gorilla/websocket"
	"github.com/telepace/voiceflow/internal/storage"
	"github.com/telepace/voiceflow/internal/stt"
	"github.com/telepace/voiceflow/internal/tts"
	"github.com/telepace/voiceflow/pkg/logger"
)

// sessionBuffer 是单个会话独占的音频缓存。
type sessionBuffer struct {
	id      string
	buf     *bytes.Buffer
	ended   bool
	oneShot bool
}

// BinaryMessageHandler 管理每个会话的音频缓存与收尾流程。
//
// 与会话管理器相同的约束：每个 sessionID 独立缓存；重复开始幂等；
// 结束通过原子 detach 保证只处理一次（不会二次存储 / 二次完成消息）。
type BinaryMessageHandler struct {
	stt     stt.Service
	tts     tts.Service
	storage storage.Service

	mu       sync.Mutex
	sessions map[string]*sessionBuffer
	current  string
}

func NewBinaryMessageHandler(sttSvc stt.Service, ttsSvc tts.Service, storageSvc storage.Service) *BinaryMessageHandler {
	return &BinaryMessageHandler{
		stt:      sttSvc,
		tts:      ttsSvc,
		storage:  storageSvc,
		sessions: make(map[string]*sessionBuffer),
	}
}

// HandleStart 处理音频开始信号。重复开始是幂等的，不会清空已有音频。
func (h *BinaryMessageHandler) HandleStart(sessionID string, oneShot bool) error {
	return h.Start(sessionID, oneShot)
}

func (h *BinaryMessageHandler) Start(sessionID string, oneShot bool) error {
	if sessionID == "" {
		return fmt.Errorf("empty session id")
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if s, exists := h.sessions[sessionID]; exists {
		// 幂等：保留已有音频，只登记 oneShot。
		s.oneShot = s.oneShot || oneShot
		h.current = sessionID
		return nil
	}

	h.sessions[sessionID] = &sessionBuffer{id: sessionID, buf: &bytes.Buffer{}, oneShot: oneShot}
	h.current = sessionID
	return nil
}

// Route 显式把后续音频路由到 sessionID（不存在则隐式创建）。
func (h *BinaryMessageHandler) Route(sessionID string, oneShot bool) error {
	return h.Start(sessionID, oneShot)
}

// HandleAudioData 处理音频二进制数据。
func (h *BinaryMessageHandler) HandleAudioData(sessionID string, data []byte) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	s, exists := h.sessions[sessionID]
	if !exists {
		return fmt.Errorf("no active session found: %s", sessionID)
	}
	if s.ended {
		return fmt.Errorf("session already ended: %s", sessionID)
	}
	_, err := s.buf.Write(data)
	if err != nil {
		return fmt.Errorf("failed to write audio data: %w", err)
	}
	return nil
}

// HandleAppendToCurrent 把数据追加到当前会话。
func (h *BinaryMessageHandler) HandleAppendToCurrent(data []byte) error {
	h.mu.Lock()
	sid := h.current
	h.mu.Unlock()
	if sid == "" {
		return fmt.Errorf("no active session")
	}
	return h.HandleAudioData(sid, data)
}

// detach 原子移除并返回某个会话的音频数据；只有第一次调用成功。
func (h *BinaryMessageHandler) detach(sessionID string) ([]byte, bool, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	s, exists := h.sessions[sessionID]
	if !exists {
		return nil, false, false
	}
	delete(h.sessions, sessionID)
	if h.current == sessionID {
		h.current = ""
	}
	audio := s.buf.Bytes()
	oneShot := s.oneShot
	s.buf = &bytes.Buffer{}
	return audio, true, oneShot
}

// HandleEnd 处理音频结束信号：存储一次、识别一次、推送一次完成消息。
// 重复或未知的结束信号直接忽略。
func (h *BinaryMessageHandler) HandleEnd(sessionID string, conn *websocket.Conn) error {
	audioData, ok, oneShot := h.detach(sessionID)
	if !ok {
		return fmt.Errorf("no audio data found for session: %s", sessionID)
	}

	var audioURL string
	if len(audioData) > 0 && h.storage != nil {
		url, err := h.storage.StoreAudio(audioData)
		if err != nil {
			return fmt.Errorf("failed to store audio: %w", err)
		}
		audioURL = url
	}

	if err := conn.WriteJSON(map[string]interface{}{
		"type":       "audio_stored",
		"session_id": sessionID,
		"audio_url":  audioURL,
	}); err != nil {
		return fmt.Errorf("failed to send audio storage response: %w", err)
	}

	go func() {
		if h.stt == nil {
			return
		}
		text, err := h.stt.Recognize(audioData, audioURL)
		if err != nil {
			if strings.Contains(err.Error(), "使用默认语言重试失败") {
				conn.WriteJSON(map[string]interface{}{
					"type":       "recognition_error",
					"session_id": sessionID,
					"error":      err.Error(),
				})
				return
			}
			logger.Warnf("语音识别出现错误（可能正在重试）: %v", err)
			return
		}

		conn.WriteJSON(map[string]interface{}{
			"type":       "recognition_complete",
			"session_id": sessionID,
			"text":       text,
		})
	}()

	if oneShot {
		conn.Close()
	}
	return nil
}

// CleanupSession 清理指定会话的资源。
func (h *BinaryMessageHandler) CleanupSession(sessionID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.sessions, sessionID)
	if h.current == sessionID {
		h.current = ""
	}
}

// CleanupAll 释放全部会话缓存（连接断开/关停时使用）。
func (h *BinaryMessageHandler) CleanupAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sessions = make(map[string]*sessionBuffer)
	h.current = ""
}
