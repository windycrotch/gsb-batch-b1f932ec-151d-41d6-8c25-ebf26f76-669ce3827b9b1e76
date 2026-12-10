package network

import (
	"errors"
	"github.com/Cyinx/einx/agent"
	"github.com/Cyinx/einx/queue"
	"github.com/Cyinx/einx/slog"
	"net"
	"runtime/debug"
	"sync"
	"sync/atomic"
)

// CloseReason identifies which lifecycle source terminated a connection.
// The value is carried on the connection and consumed by the session registry
// when the single EVENT_TCP_CLOSED event is handled, so heartbeat timeout,
// peer disconnect and server shutdown can be distinguished while still
// converging on one idempotent offline transition.
type CloseReason int32

const (
	CloseReasonUnknown        CloseReason = iota
	CloseReasonPeer                       // peer closed / read failed
	CloseReasonWrite                      // write path failed
	CloseReasonHeartbeat                  // heartbeat timer judged the peer dead
	CloseReasonServerShutdown             // the server component is shutting down
	CloseReasonLocal                      // explicit Close() by local code
)

func (r CloseReason) String() string {
	switch r {
	case CloseReasonPeer:
		return "peer_close"
	case CloseReasonWrite:
		return "write_error"
	case CloseReasonHeartbeat:
		return "heartbeat_timeout"
	case CloseReasonServerShutdown:
		return "server_shutdown"
	case CloseReasonLocal:
		return "local_close"
	default:
		return "unknown"
	}
}

type TcpConn struct {
	agentID      AgentID
	conn         net.Conn
	closeFlag    uint32
	closeReason  int32
	destroyOnce  sync.Once
	writeQueue   *queue.CondQueue
	serveHandler SessionHandler
	lastPingTick int64
	remoteAddr   string
	connType     int16
	pingClose    int32
	userType     interface{}

	writeBuf      *BytesBuffer
	msgPacket     transPacket
	recvCheckTime int64
	msgRecvCount  int64
	option        *TransportOption
}

func newTcpConn(raw_conn net.Conn, h SessionHandler, conn_type int16, opt *TransportOption) *TcpConn {
	nowTime := UnixTS()
	tcpAgent := &TcpConn{
		conn:         raw_conn,
		closeFlag:    0,
		writeQueue:   queue.NewCondQueue(),
		agentID:      agent.GenAgentID(),
		serveHandler: h,
		remoteAddr:   raw_conn.RemoteAddr().(*net.TCPAddr).String(),
		connType:     conn_type,
		userType:     0,

		writeBuf:      bufferPool.Get().(*BytesBuffer),
		option:        opt,
		lastPingTick:  nowTime,
		recvCheckTime: nowTime,
	}
	return tcpAgent
}

func (n *TcpConn) GetID() AgentID {
	return n.agentID
}

func (n *TcpConn) GetType() int16 {
	return n.connType
}

func (n *TcpConn) GetUserType() interface{} {
	return n.userType
}

func (n *TcpConn) SetUserType(t interface{}) {
	n.userType = t
}

func (n *TcpConn) ReadMsg() ([]byte, error) {
	return nil, nil
}

func (n *TcpConn) IsClosed() bool {
	close_flag := atomic.LoadUint32(&n.closeFlag)
	return close_flag == 1
}

func (n *TcpConn) doPushWrite(wrapper ITransportMsg) bool {
	n.writeQueue.Push(wrapper)
	return true
}

func (n *TcpConn) MultipleMsg() ITranMsgMultiple {
	x := &TransportMultiple{}
	x.trans = n
	return x
}

var writePool *sync.Pool = &sync.Pool{New: func() interface{} { return new(TransportMsgPack) }}

func (n *TcpConn) WriteMsg(msgID ProtoTypeID, b []byte) bool {
	if n.IsClosed() == true {
		return false
	}

	w := writePool.Get().(*TransportMsgPack)
	w.msgType = 'P'
	w.msgID = msgID
	w.Buf = b

	return n.doPushWrite(w)
}

func (n *TcpConn) RpcCall(msgID ProtoTypeID, b []byte) bool {
	if n.IsClosed() == true {
		return false
	}

	w := writePool.Get().(*TransportMsgPack)
	w.msgType = 'R'
	w.msgID = msgID
	w.Buf = b

	return n.doPushWrite(w)
}

func (n *TcpConn) LocalAddr() net.Addr {
	return nil
}

func (n *TcpConn) RemoteAddr() net.Addr {
	return n.conn.RemoteAddr()
}

// setCloseReason records the first reason that wins the termination race.
// Later sources (heartbeat vs. peer close vs. shutdown) keep the original
// reason; the lifecycle transition itself is gated by closeFlag CAS.
func (n *TcpConn) setCloseReason(reason CloseReason) {
	if reason == CloseReasonUnknown {
		return
	}
	atomic.CompareAndSwapInt32(&n.closeReason, int32(CloseReasonUnknown), int32(reason))
}

func (n *TcpConn) CloseReason() CloseReason {
	return CloseReason(atomic.LoadInt32(&n.closeReason))
}

// HeartbeatTimedOut reports whether the heartbeat watcher was the first source
// to terminate this connection.
func (n *TcpConn) HeartbeatTimedOut() bool {
	return n.CloseReason() == CloseReasonHeartbeat || atomic.LoadInt32(&n.pingClose) == 1
}

// Close signals the write goroutine to flush-and-exit by pushing the nil
// sentinel exactly once. It is safe to call from any goroutine and may be
// called repeatedly; only the first call enqueues the shutdown marker.
func (n *TcpConn) Close() {
	if atomic.CompareAndSwapUint32(&n.closeFlag, 0, 1) == true {
		n.setCloseReason(CloseReasonLocal)
		n.doPushWrite(nil)
	}
}

// CloseWithReason is Close with an explicit termination source. The reason is
// only recorded if no earlier source already won.
func (n *TcpConn) CloseWithReason(reason CloseReason) {
	n.setCloseReason(reason)
	n.Close()
}

// Destroy closes the underlying TCP socket exactly once. Closing the socket
// unblocks a blocked Read/Write so the recv/write goroutines can finish.
func (n *TcpConn) Destroy() {
	n.destroyOnce.Do(func() {
		if n.conn != nil {
			_ = n.conn.Close()
		}
	})
}

// terminateFromRecv is invoked when the read loop ends (peer EOF/error or a
// protocol violation). Without this the server-side socket and the blocked
// writer goroutine could leak because the read path previously only returned.
func (n *TcpConn) terminateFromRecv() {
	n.setCloseReason(CloseReasonPeer)
	n.Close()
	n.Destroy()
}

func (n *TcpConn) Run() error {
	defer n.recover()

	go func() {
		defer n.recover()
		if n.Write() == false {
			n.setCloseReason(CloseReasonWrite)
			n.Close()
			n.Destroy()
		}
	}()

	if n.Recv() == false {
		n.terminateFromRecv()
		return errors.New("tcp transport recv error")
	}
	return nil
}

func (n *TcpConn) Pong(nowTick int64) {
	if n.IsClosed() == true {
		return
	}

	pingMgr.DoPong(n, nowTick)
}

func (n *TcpConn) DoPong(nowTick int64) {
	n.lastPingTick = nowTick

	if n.connType != Linker_TCP_InComming {
		return
	}

	n.DoPing()
}

func (n *TcpConn) Ping() bool {
	if n.IsClosed() == true {
		return false
	}

	duration := n.option.ping_time
	checkTime := UnixTS() - n.lastPingTick
	if checkTime <= (duration*2 + 500) {
		if n.connType == Linker_TCP_OutGoing {
			n.DoPing()
		}
		return true
	}

	atomic.StoreInt32(&n.pingClose, 1)
	n.CloseWithReason(CloseReasonHeartbeat)
	return false
}

func (n *TcpConn) DoPing() {
	wrapper := &TransportMsgPack{
		msgType: 'T',
		msgID:   0,
		Buf:     nil,
	}
	n.doPushWrite(wrapper)
}

func (n *TcpConn) recover() {
	r := recover()
	if r == nil {
		return
	}
	slog.LogError("tcp_recovery", "recover error :%v", r)
	slog.LogError("tcp_recovery", "%s", string(debug.Stack()))
	n.Close()
	n.Destroy()
}

func (n *TcpConn) GetOption() *TransportOption {
	return n.option
}
