package server

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/telepace/voiceflow/pkg/logger"

	"github.com/gorilla/websocket"
)

// DefaultShutdownDrainTimeout 是服务关停时等待在途任务收敛的默认上限。
const DefaultShutdownDrainTimeout = 5 * time.Second

// Server 持有 WebSocket 升级器与服务实例，并管理所有活动连接的生命周期。
type Server struct {
	upgrader websocket.Upgrader

	runner *audioTaskRunner

	// shutdownCtx 是关停信号：取消后所有连接上的任务都应停止并放弃写消息。
	shutdownCtx context.Context
	shutdown    context.CancelFunc

	mu       sync.Mutex
	conns    map[*connection]struct{}
	draining bool // 已进入关停流程：拒绝新连接与新会话
	tasksOff bool // 排空结束/超时：拒绝启动新任务
	tasks    int  // 在途任务计数（由 mu 保护）
	svc      *services
}

func NewServer() *Server {
	ctx, cancel := context.WithCancel(context.Background())
	return &Server{
		upgrader: websocket.Upgrader{
			ReadBufferSize:  1024,
			WriteBufferSize: 1024,
			CheckOrigin: func(r *http.Request) bool {
				return true
			},
		},
		shutdownCtx: ctx,
		shutdown:    cancel,
		conns:       make(map[*connection]struct{}),
		runner:      newAudioTaskRunner(64),
	}
}

// WithServices 注入服务实现（测试或自定义装配时使用）；
// 未注入时每个任务使用 handlers.go 中的当前全局服务快照。
func (s *Server) WithServices(svc services) *Server {
	s.mu.Lock()
	override := svc
	s.svc = &override
	s.mu.Unlock()
	return s
}

// services 返回本次任务要用的服务集合。
func (s *Server) services() services {
	s.mu.Lock()
	override := s.svc
	s.mu.Unlock()
	if override != nil {
		return *override
	}
	return currentServices()
}

func (s *Server) SetupRoutes(mux *http.ServeMux) {
	if s == nil {
		logger.Error("Server instance is nil in SetupRoutes")
		return
	}

	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		s.handleConnections(w, r)
	})

	mux.HandleFunc("/config", func(w http.ResponseWriter, r *http.Request) {
		s.HandleConfig(w, r)
	})
}

// track 注册连接。若服务正在关停，则拒绝新连接。
func (s *Server) track(conn *connection) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.draining {
		return false
	}
	s.conns[conn] = struct{}{}
	return true
}

func (s *Server) untrack(conn *connection) {
	s.mu.Lock()
	delete(s.conns, conn)
	s.mu.Unlock()
}

func (s *Server) isDraining() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.draining
}

// snapshotConns 返回当前活动连接的快照。
func (s *Server) snapshotConns() []*connection {
	s.mu.Lock()
	defer s.mu.Unlock()
	conns := make([]*connection, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	return conns
}

// Shutdown 收敛所有连接上的未完成任务，最多等待 timeout 排空。
//
// 流程：
//  1. 标记 draining：不再接受新连接，也不再接受新会话的开始/路由；
//  2. 等待在途转写/存储任务自然完成（最多 timeout）；
//  3. 排空结束或超时后关闭任务闸门、取消剩余任务、关闭所有连接并释放缓存，
//     因此关停之后不会再向已关闭连接写消息。
func (s *Server) Shutdown(timeout time.Duration) {
	if s == nil {
		return
	}
	if timeout <= 0 {
		timeout = DefaultShutdownDrainTimeout
	}

	s.mu.Lock()
	if s.draining {
		s.mu.Unlock()
		return
	}
	s.draining = true
	s.mu.Unlock()

	conns := s.snapshotConns()

	// 等待在途任务收敛。
	deadline := time.Now().Add(timeout)
	for {
		s.mu.Lock()
		n := s.tasks
		s.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			logger.Warnf("服务关停排空超时（%s），强制收敛剩余 %d 个任务", timeout, n)
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 关闭任务闸门，杜绝排空窗口内再启动新任务。
	s.mu.Lock()
	s.tasksOff = true
	s.mu.Unlock()

	// 取消所有在途任务（超时场景），并释放未结束会话的缓存。
	s.shutdown()
	for _, c := range conns {
		c.cancelTasks()
	}
	// 被取消的任务需要短暂时间退出；给它们一个有限的收敛窗口。
	cancelDeadline := time.Now().Add(100 * time.Millisecond)
	for {
		s.mu.Lock()
		n := s.tasks
		s.mu.Unlock()
		if n == 0 || time.Now().After(cancelDeadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	for _, c := range conns {
		c.sm.ReleaseAll()
	}
	for _, c := range conns {
		c.close()
	}
	s.untrackAll()
}

func (s *Server) untrackAll() {
	s.mu.Lock()
	s.conns = make(map[*connection]struct{})
	s.mu.Unlock()
}

// WaitTasks 等待 Server 上登记的所有任务结束（供测试使用）。
func (s *Server) WaitTasks() {
	for {
		s.mu.Lock()
		n := s.tasks
		s.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// startTask 在 Server 与连接上登记并启动一个异步任务。
// 排空结束（tasksOff）后拒绝启动，并且已取消的连接不会再产生任务。
func (s *Server) startTask(conn *connection, fn func(ctx context.Context)) {
	ctx := conn.ctx

	s.mu.Lock()
	if s.tasksOff || ctx.Err() != nil || conn.isClosed() {
		s.mu.Unlock()
		return
	}
	s.tasks++
	s.mu.Unlock()
	conn.tasks.Add(1)
	go func() {
		defer conn.tasks.Done()
		defer func() {
			s.mu.Lock()
			s.tasks--
			s.mu.Unlock()
		}()
		fn(ctx)
	}()
}

// endSessionTask 为一次唯一 detach 的会话启动收尾任务。
func (s *Server) endSessionTask(conn *connection, sessionID string, audio []byte, oneShot bool) {
	s.startTask(conn, func(ctx context.Context) {
		s.runner.run(ctx, s.services(), conn, sessionID, audio, oneShot)
	})
}
