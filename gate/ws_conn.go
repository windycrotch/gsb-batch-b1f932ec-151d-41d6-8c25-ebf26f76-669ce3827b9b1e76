package main

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gohappy/glog"
	"gohappy/pb"

	"github.com/AsynkronIT/protoactor-go/actor"
	"github.com/gorilla/websocket"
)

const (
	writeWait      = 10 * time.Second    // Time allowed to write a message to the peer.
	pongWait       = 60 * time.Second    // Time allowed to read the next pong message from the peer.
	pingPeriod     = (pongWait * 9) / 10 // Send pings to peer with this period. Must be less than pongWait.
	maxMessageSize = 1024                // Maximum message size allowed from peer.
	waitForLogin   = 20 * time.Second    // 连接建立后5秒内没有收到登陆请求,断开socket
)

// wsConnSeq 为每个 WSConn 分配进程内唯一连接 ID，与会话世代一起构成
// 旧连接清理事件的围栏令牌。
var wsConnSeq atomic.Uint64

type WSPING int

// 通道关闭信号
type closeFlag int

// wsKickClose 是 writePump 的内部哨兵：排在踢人帧之后入队，
// writePump 按 FIFO 先写出 SLoginOut 踢人消息，再关闭底层连接，
// 保证“先通知、后关闭”且不存在并发写。
type wsKickClose struct {
	reason      int32
	committedAt time.Time // 登录接管提交时刻，用于 P95/P99 计时
}

type WebsocketConnSet map[*websocket.Conn]struct{}

type WSConn struct {
	conn *websocket.Conn // websocket连接

	maxMsgLen uint32 // 最大消息长度

	stopCh chan struct{}    // 关闭通道
	msgCh  chan interface{} // 消息通道

	pid     *actor.PID // ws进程ID（始终是本连接的 WS actor，不再被角色进程覆盖）
	rolePid *actor.PID // 中心角色服务（登录鉴权用，来自 SetLogined）
	rsPid   *actor.PID // 登录成功后的本账号角色进程（业务消息路由目标）

	// 会话围栏信息：id 为连接唯一 ID；account/gen 在登录接管成功后赋值，
	// 之后该连接的所有断开/关闭事件都携带 (account,gen,id) 与会话表比对。
	id      uint64
	account string
	gen     uint64

	online bool //在线状态

	closeOnce sync.Once // 保证 Close 幂等，杜绝重复 close(stopCh) panic
}

// 创建连接
func newWSConn(conn *websocket.Conn, pendingWriteNum int, maxMsgLen uint32) *WSConn {
	return &WSConn{
		conn:      conn,
		maxMsgLen: maxMsgLen,
		msgCh:     make(chan interface{}, pendingWriteNum),
		stopCh:    make(chan struct{}),
		id:        wsConnSeq.Add(1),
	}
}

// 连接地址
func (ws *WSConn) localAddr() string {
	return ws.conn.LocalAddr().String()
}

func (ws *WSConn) remoteAddr() string {
	return ws.conn.RemoteAddr().String()
}

func (ws *WSConn) GetIPAddr() string {
	return strings.Split(ws.remoteAddr(), ":")[0]
}

// 断开连接。并发/重复调用安全：sync.Once 保证 stopCh 只关闭一次。
func (ws *WSConn) Close() {
	ws.closeOnce.Do(func() {
		//唤醒 writePump（closeFlag 在 write 中被识别为退出信号）
		ws.Send(closeFlag(1))
		//停止发送消息
		close(ws.stopCh)
		//关闭连接，阻塞中的 readPump/write 立即返回
		_ = ws.conn.Close()
	})
}

// kickClose 以“先写踢人帧、再关连接”的有序方式驱逐本连接。
// 踢人帧与 wsKickClose 哨兵都进入同一个 FIFO msgCh，由唯一的
// writePump 顺序消费，因此 SLoginOut 会在连接关闭前尽量发出，
// 且不会出现两个 goroutine 并发写 websocket。
func (ws *WSConn) kickClose(reason int32, committedAt time.Time) {
	msg := new(pb.SLoginOut)
	msg.Rtype = reason
	if code, sid, body, err := pb.Packet(msg); err == nil {
		frame := pack(code, sid, body)
		select {
		case <-ws.stopCh:
			return
		case ws.msgCh <- frame:
		default:
			// 队列积压时不阻塞驱逐流程；关闭哨兵仍会入队。
			glog.Warningf("kick frame queue full, drop kick notice conn=%d", ws.id)
		}
	}
	select {
	case <-ws.stopCh:
	case ws.msgCh <- wsKickClose{reason: reason, committedAt: committedAt}:
	default:
		// 队列已满：直接关闭兜底，保证旧连接在短时间内一定被关闭。
		ws.Close()
	}
}

// handleDisconnect 在 readPump 结束、HTTP handler 清理连接时调用。
// 只有当本连接仍是会话表中的当前世代时，才把账号转入离线缓存并通知
// 角色进程做离线收尾；旧连接的迟到清理在此被世代围栏拦截，
// 绝不会把新会话误踢。
func (ws *WSConn) handleDisconnect() {
	if ws.account == "" || ws.gen == 0 {
		return // 尚未完成登录的连接
	}
	if !sessionHub.Detach(ws.account, ws.gen, ws.id) {
		glog.Infof("stale connection cleanup ignored account=%s conn=%d gen=%d",
			ws.account, ws.id, ws.gen)
		return
	}
	if ws.rsPid != nil {
		ws.rsPid.Tell(&roleDisconnected{
			Account: ws.account,
			Gen:     ws.gen,
			ConnID:  ws.id,
		})
	}
}

// proto(4byte) msg
func (ws *WSConn) readPump() {
	defer ws.Close()
	ws.conn.SetReadLimit(maxMessageSize)
	ws.conn.SetReadDeadline(time.Now().Add(pongWait))
	ws.conn.SetPongHandler(func(string) error { ws.conn.SetReadDeadline(time.Now().Add(pongWait)); return nil })
	//
	for {
		n, message, err := ws.conn.ReadMessage()
		if err != nil {
			glog.Errorf("Read error: %s, %d\n", err, n)
			return
		}
		if len(message) > 1024 {
			glog.Errorf("message too long -> %d", len(message))
			return
		}
		if len(message) < 4 {
			glog.Errorf("message error: %#v\n", message)
			return
		}
		//路由
		ws.Router(decodeUint32(message[:4]), message[4:])
	}
}

// 消息写入
func (ws *WSConn) writePump() {
	for {
		select {
		case msg, ok := <-ws.msgCh:
			if !ok {
				_ = ws.write(websocket.CloseMessage, []byte{})
				return
			}
			if _, isKick := msg.(wsKickClose); isKick {
				// 排在前面的踢人帧已经写完（FIFO），记录接管→关闭耗时并关闭连接。
				if k, ok := msg.(wsKickClose); ok && !k.committedAt.IsZero() {
					sessionHub.ObserveTakeoverClose(time.Since(k.committedAt))
				}
				ws.Close()
				return
			}
			err := ws.write(websocket.BinaryMessage, msg)
			if err != nil {
				return
			}
		}
	}
}

// Send pings
func (ws *WSConn) pingPump() {
	tick := time.Tick(pingPeriod)
	for {
		select {
		case <-tick:
			ws.Send(WSPING(1))
		case <-ws.stopCh:
			return
		}
	}
}

// 写入
func (ws *WSConn) write(mt int, msg interface{}) error {
	var message []byte
	switch msg.(type) {
	case closeFlag:
		return errors.New("msg channel closed")
	case WSPING:
		mt = websocket.PingMessage
	case []byte:
		message = msg.([]byte)
	default:
		code, sid, body, err := pb.Packet(msg)
		if err != nil {
			glog.Errorf("write msg err %v", msg)
			return err
		}
		message = pack(code, sid, body)
	}
	if uint32(len(message)) > ws.maxMsgLen {
		glog.Errorf("write msg too long -> %d", len(message))
		//return errors.New("write msg too long")
	}
	ws.conn.SetWriteDeadline(time.Now().Add(writeWait))
	return ws.conn.WriteMessage(mt, message)
}
