package server

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/telepace/voiceflow/pkg/logger"
)

// ErrConnectionClosed 在连接已经关闭后仍需发送消息时返回。
var ErrConnectionClosed = errors.New("websocket connection closed")

const writeTimeout = 10 * time.Second

// connection 包装一条 WebSocket 连接：
//   - 所有写操作串行化，避免 gorilla/websocket 的并发写 panic；
//   - 关闭后拒绝任何写入，保证关停/断开后不会继续向已关闭连接写消息；
//   - 持有该连接自己的 SessionManager，会话数据不跨连接共享；
//   - 通过 ctx 取消在途任务（转写/存储），防止关停后任务泄漏。
type connection struct {
	ws  *websocket.Conn
	sm  *SessionManager
	ctx context.Context
	// cancelLocal 取消本连接（派生自 Server.shutdownCtx）。
	cancelLocal context.CancelFunc
	cancelOnce  sync.Once

	// closed 由 stateMu 保护；写锁 writeMu 只串行化实际写操作，
	// 两者独立以避免锁顺序问题。
	stateMu sync.Mutex
	closed  bool

	writeMu sync.Mutex

	tasks sync.WaitGroup // 该连接上尚未完成的异步任务
}

func newConnection(parent context.Context, ws *websocket.Conn) *connection {
	ctx, cancel := context.WithCancel(parent)
	return &connection{
		ws:          ws,
		sm:          NewSessionManager(),
		ctx:         ctx,
		cancelLocal: cancel,
	}
}

// sendJSON 在写锁内检查连接状态后发送消息。
func (c *connection) sendJSON(payload interface{}) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	c.stateMu.Lock()
	closed := c.closed
	c.stateMu.Unlock()
	if closed {
		return ErrConnectionClosed
	}

	if err := c.ws.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
		return err
	}
	return c.ws.WriteJSON(payload)
}

// sendJSONFromTask 用于异步任务：若连接已关闭或 ctx 已取消，直接放弃发送。
func (c *connection) sendJSONFromTask(ctx context.Context, payload interface{}) {
	if ctx != nil && ctx.Err() != nil {
		return
	}
	if err := c.sendJSON(payload); err != nil && !errors.Is(err, ErrConnectionClosed) {
		logger.Warnf("发送消息失败（会话可能已断开）: %v", err)
	}
}

// close 幂等地关闭底层连接。关闭后 sendJSON 一律失败。
//
// gorilla/websocket 明确支持 Close 与并发 Write 同时调用（进行中的写会返回错误），
// 因此这里不持有 writeMu，保证关停不会因某个慢写而被拖住。
func (c *connection) close() {
	c.stateMu.Lock()
	if c.closed {
		c.stateMu.Unlock()
		return
	}
	c.closed = true
	c.stateMu.Unlock()

	_ = c.ws.Close()
}

func (c *connection) isClosed() bool {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return c.closed
}

// cancelTasks 取消该连接上所有在途任务。
func (c *connection) cancelTasks() {
	c.cancelOnce.Do(func() { c.cancelLocal() })
}

// waitTasks 等待该连接上的任务全部收敛。
func (c *connection) waitTasks() {
	c.tasks.Wait()
}
