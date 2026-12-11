// handlers.go - 服务器处理函数
package server

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"

	"github.com/telepace/voiceflow/pkg/config"
	"github.com/telepace/voiceflow/pkg/logger"

	"github.com/gorilla/websocket"
	"github.com/telepace/voiceflow/internal/storage"
	"github.com/telepace/voiceflow/internal/stt"
	"github.com/telepace/voiceflow/internal/tts"
)

var (
	// 服务实例和锁
	serviceLock sync.RWMutex
	sttService  stt.Service
	ttsService  tts.Service
	// llmService     llm.Service
	storageService storage.Service
)

// InitServices 初始化服务实例。
func InitServices() {
	cfg, err := config.GetConfig()
	if err != nil {
		logger.Fatalf("配置初始化失败: %v", err)
	}
	sttService, err = stt.NewService(cfg.STT.Provider)
	if err != nil {
		logger.Fatalf("STT 服务初始化失败: %v", err)
	}
	ttsService = tts.NewService(cfg.TTS.Provider)
	// llmService = llm.NewService(cfg.LLM.Provider)
	storageService = storage.NewService()
}

// currentServices 返回当前服务快照。
func currentServices() services {
	serviceLock.RLock()
	defer serviceLock.RUnlock()
	return services{stt: sttService, tts: ttsService, storage: storageService}
}

// TextMessage 文本消息结构
type TextMessage struct {
	Text       string `json:"text"`
	RequireTTS bool   `json:"require_tts"`
}

// controlEnvelope 解析文本消息中的控制字段。
// 兼容两类字段名：session_id / session。
type controlEnvelope struct {
	Type       string `json:"type"`
	SessionID  string `json:"session_id"`
	Session    string `json:"session"`
	SessionRaw string `json:"sessionId"`
	OneShot    bool   `json:"one_shot"`

	Text       string `json:"text"`
	RequireTTS bool   `json:"require_tts"`
}

func (c controlEnvelope) sessionID() string {
	switch {
	case c.SessionID != "":
		return c.SessionID
	case c.Session != "":
		return c.Session
	default:
		return c.SessionRaw
	}
}

func (s *Server) handleConnections(w http.ResponseWriter, r *http.Request) {
	ws, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		logger.Errorf("WebSocket upgrade error: %v", err)
		return
	}

	conn := newConnection(s.shutdownCtx, ws)
	if !s.track(conn) {
		logger.Warn("服务正在关停，拒绝新的 WebSocket 连接")
		conn.close()
		return
	}

	// 读循环只有这一个 goroutine，因此同一连接内的开始/追加/结束严格按到达顺序处理。
	defer func() {
		// 连接断开：先取消在途任务（防止新的写），再释放缓存、关闭连接，最后等待任务收敛。
		conn.cancelTasks()
		conn.sm.ReleaseAll()
		conn.close()
		conn.waitTasks()
		s.untrack(conn)
	}()

	// 保证每个连接只有一次读取循环，避免并发读。
	for {
		mt, data, err := ws.ReadMessage()
		if err != nil {
			if websocket.IsCloseError(err, websocket.CloseGoingAway, websocket.CloseNormalClosure) ||
				websocket.IsUnexpectedCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				logger.Info("WebSocket connection closed")
			} else {
				logger.Error("WebSocket read error", "error", err)
			}
			return
		}

		switch mt {
		case websocket.TextMessage:
			s.handleTextFrame(conn, data)
		case websocket.BinaryMessage:
			s.handleBinaryFrame(conn, data)
		}
	}
}

// handleTextFrame 处理文本帧：控制消息（audio_start/audio_end/audio_metadata）或普通文本。
func (s *Server) handleTextFrame(conn *connection, data []byte) {
	var msg controlEnvelope
	if err := json.Unmarshal(data, &msg); err != nil {
		logger.Error("解析消息失败", "error", err)
		return
	}

	switch msg.Type {
	case "audio_start":
		sid := msg.sessionID()
		if s.isDraining() {
			conn.sendJSON(map[string]interface{}{
				"type":       "session_error",
				"session_id": sid,
				"error":      "server shutting down",
			})
			return
		}
		if _, err := conn.sm.StartSessionWithMode(sid, msg.OneShot); err != nil {
			logger.Error("开始会话失败", "error", err)
			conn.sendJSON(map[string]interface{}{
				"type":       "session_error",
				"session_id": sid,
				"error":      err.Error(),
			})
		}
	case "audio_metadata":
		// 客户端在二进制帧前发送的元数据，用于显式路由。
		if sid := msg.sessionID(); sid != "" {
			if s.isDraining() {
				return
			}
			if err := conn.sm.RouteAudio(sid); err != nil {
				logger.Error("设置音频路由失败", "error", err)
			}
		}
	case "audio_end":
		sid := msg.sessionID()
		s.handleAudioEnd(conn, sid, msg.OneShot)
	default:
		if msg.Type != "" {
			logger.Warnf("未知的消息类型: %s", msg.Type)
			return
		}
		// 普通文本消息（TTS）
		if msg.Text != "" || msg.RequireTTS {
			s.handleTextMessage(conn, TextMessage{Text: msg.Text, RequireTTS: msg.RequireTTS})
		}
	}
}

// handleBinaryFrame 把二进制音频追加到该连接上正确的会话。
func (s *Server) handleBinaryFrame(conn *connection, data []byte) {
	if err := conn.sm.AppendToCurrent(data); err != nil {
		logger.Warnf("丢弃无法归属的二进制音频: %v", err)
	}
}

// handleAudioEnd 是唯一的会话结束入口：原子 detach 后建立且仅建立一个收尾任务。
func (s *Server) handleAudioEnd(conn *connection, sessionID string, oneShot bool) {
	if sessionID == "" {
		// 与旧行为一致：缺少 session_id 的结束信号无法定位会话，直接忽略。
		return
	}

	audio, ok, sessionOneShot := conn.sm.EndSessionWithMode(sessionID)
	if !ok {
		// 重复 end 或未知会话：不产生第二份存储/第二条完成消息。
		logger.Debugf("忽略重复或未知的结束信号: %s", sessionID)
		return
	}

	s.endSessionTask(conn, sessionID, audio, oneShot || sessionOneShot)
}

// handleTextMessage 处理普通文本（TTS）消息。异步执行，避免阻塞读循环。
func (s *Server) handleTextMessage(conn *connection, msg TextMessage) {
	if !msg.RequireTTS {
		return
	}
	svc := s.services()
	s.startTask(conn, func(ctx context.Context) {
		audio, err := synthesizeWithContext(ctx, svc.tts, msg.Text)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			conn.sendJSONFromTask(ctx, map[string]interface{}{
				"type":  "tts_error",
				"error": err.Error(),
			})
			return
		}

		audioURL, err := storeWithContext(ctx, svc.storage, audio)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			conn.sendJSONFromTask(ctx, map[string]interface{}{
				"type":  "tts_error",
				"error": err.Error(),
			})
			return
		}

		conn.sendJSONFromTask(ctx, map[string]interface{}{
			"type":      "tts_complete",
			"text":      msg.Text,
			"audio_url": audioURL,
		})
	})
}

// HandleConfig 配置更新处理函数
func (s *Server) HandleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Service  string `json:"service"`
		Provider string `json:"provider"`
	}

	err := json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	// 更新配置，使用写锁保护
	serviceLock.Lock()
	defer serviceLock.Unlock()

	err = config.SetProvider(req.Service, req.Provider)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write([]byte("Configuration updated"))
}
