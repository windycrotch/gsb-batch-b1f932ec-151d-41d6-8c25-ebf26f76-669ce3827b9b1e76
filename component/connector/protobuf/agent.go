package protobuf

import (
	"encoding/binary"
	"github.com/kudoochui/kudos/log"
	"github.com/kudoochui/kudos/network"
	"github.com/kudoochui/kudos/protocol"
	"github.com/kudoochui/kudos/protocol/protobuf/pkg"
	"github.com/kudoochui/kudos/rpc"
	"github.com/kudoochui/kudos/service/codecService"
	"github.com/kudoochui/kudos/rpcx/client"
	"net"
	"reflect"
	"sync"
	"sync/atomic"
	"time"
)

type agent struct {
	conn      network.Conn
	connector *Connector
	session   *rpc.Session
	userData  interface{}
	agentHandler	*agentHandler
	chanRet		chan *client.Call
	writeChan 	chan *[]byte

	// see the pomelo agent for the lifecycle rationale: done is closed once,
	// OnClose is idempotent, and pending tracks queued/in-flight writes so
	// shutdown can drain gracefully.
	done 		chan struct{}
	closeOnce 	sync.Once
	onCloseOnce sync.Once
	pending 	int32
}

func NewAgent(conn network.Conn, connector *Connector) *agent{
	a := &agent{
		conn:      conn,
		connector: connector,
		session:   rpc.NewSession(connector.nodeId),
		userData:  nil,
		chanRet: make(chan *client.Call, 100),
		writeChan: make(chan *[]byte, 100),
		done: make(chan struct{}),
	}
	a.agentHandler = NewAgentHandler(a)
	// arm the heartbeat window from the moment the connection is accepted:
	// a client that never heartbeats is disconnected once the configured
	// renewal window elapses.
	a.agentHandler.resetHeartbeatTimer()
	return a
}

func (a *agent) Run() {
	go func() {
		defer a.conn.Close()
		for {
			select {
			case ri := <-a.chanRet:
				if ri.Error != nil {
					log.Error("failed to call: %v", ri.Error)
				} else {
					args := ri.Args.(*rpc.Args)
					if a.connector.handlerFilter != nil {
						a.connector.handlerFilter.After(ri.ServicePath + "." + ri.ServiceMethod, ri)
					}

					a.WriteResponse(args.MsgId, ri.Reply)
				}
			case b := <-a.writeChan:
				if !a.writeAndFree(b) {
					return
				}
			case <-a.done:
				// flush queued writes (e.g. the shutdown notification), then
				// leave; the deferred conn.Close unblocks the read loop.
				for {
					select {
					case b := <-a.writeChan:
						if !a.writeAndFree(b) {
							return
						}
					default:
						return
					}
				}
			}
		}
	}()

	switch a.conn.(type) {
	case *network.WSConn:
		for {
			buffer := protocol.GetPoolMsg()
			err := a.conn.ReadMsg(buffer)
			if err != nil {
				log.Debug("read message: %v", err)
				buffer.Reset()
				protocol.FreePoolMsg(buffer)
				break
			}

			_, pkgType, body := pkg.Decode(buffer.Bytes())
			a.agentHandler.Handle(pkgType, body)
			buffer.Reset()
			protocol.FreePoolMsg(buffer)
		}
		break
	case *network.TCPConn:
		for {
			headBuffer := protocol.GetUint32PoolData()

			// read len
			if _, err := a.conn.Read(*headBuffer); err != nil {
				protocol.PutUint32PoolData(headBuffer)
				break
			}

			// parse len
			var msgLen uint32
			if pkg.GetByteOrder() {
				msgLen = binary.LittleEndian.Uint32(*headBuffer)
			} else {
				msgLen = binary.BigEndian.Uint32(*headBuffer)
			}

			// check len
			//if msgLen > p.maxMsgLen {
			//	return nil, errors.New("message too long")
			//} else if msgLen < p.minMsgLen {
			//	return nil, errors.New("message too short")
			//}

			// data
			payloadBuffer := protocol.GetPoolBuffer(int(msgLen))
			protocol.PutUint32PoolData(headBuffer)
			if _, err := a.conn.Read(*payloadBuffer); err != nil {
				protocol.FreePoolBuffer(payloadBuffer)
				break
			}

			//pkgType, body := pkg.Decode(*payloadBuffer)
			var pkgType uint32
			if pkg.GetByteOrder() {
				pkgType = binary.LittleEndian.Uint32((*payloadBuffer)[:pkg.PKG_TYPE_BYTES])
			} else {
				pkgType = binary.BigEndian.Uint32((*payloadBuffer)[:pkg.PKG_TYPE_BYTES])
			}
			body := (*payloadBuffer)[pkg.PKG_TYPE_BYTES:]
			a.agentHandler.Handle(pkgType, body)
			protocol.FreePoolBuffer(payloadBuffer)
		}
		break
	}

	a.closeOnce.Do(func() { close(a.done) })
}

// writeAndFree writes b to the wire and releases it back to the pool.
// Returns false when the write failed and the writer goroutine should exit.
func (a *agent) writeAndFree(b *[]byte) bool {
	if b == nil {
		return true
	}
	err := a.conn.WriteMessage(*b)
	protocol.FreePoolBuffer(b)
	atomic.AddInt32(&a.pending, -1)
	if err != nil {
		log.Error("ws WriteMessage: %s", err.Error())
		return false
	}
	return true
}

// OnClose is idempotent: only the first invocation clears the heartbeat
// timer, fires the disconnect listener and releases the session.
func (a *agent) OnClose() {
	a.onCloseOnce.Do(func() {
		if a.agentHandler.timerHandler != nil {
			a.connector.timers.ClearTimeout(a.agentHandler.timerHandler)
		}
		if a.connector.connection != nil {
			a.connector.connection.OnDisconnect(a.session)
		}
		a.connector.sessions.DelSession(a)
	})
}

func (a *agent) WriteResponse(msgId int, msg interface{}) {
	_codec := codecService.GetCodecService()
	if _codec != nil {
		data, err := _codec.Marshal(msg)
		if err != nil {
			log.Error("marshal message %v error: %v", reflect.TypeOf(msg), err)
			return
		}
		buffer := pkg.Encode(uint32(msgId), data)
		err = a.conn.WriteMessage(*buffer)
		protocol.FreePoolBuffer(buffer)
		if err != nil {
			log.Error("write message %v error: %v", reflect.TypeOf(msg), err)
		}
	}
}

// Write to channel. Make sure buffer from protocol.GetPoolBuffer().
// It never panics and never blocks forever: once the agent is done, the
// buffer is returned to the pool and dropped instead of being written to a
// closed connection.
func (a *agent) Write(data *[]byte) {
	select {
	case <-a.done:
		protocol.FreePoolBuffer(data)
		return
	default:
	}

	atomic.AddInt32(&a.pending, 1)
	select {
	case a.writeChan <- data:
	case <-a.done:
		atomic.AddInt32(&a.pending, -1)
		protocol.FreePoolBuffer(data)
	}
}

// PendingWrites reports how many writes are queued or in flight.
func (a *agent) PendingWrites() int32 {
	return atomic.LoadInt32(&a.pending)
}

func (a *agent) LocalAddr() net.Addr {
	return a.conn.LocalAddr()
}

func (a *agent) RemoteAddr() net.Addr {
	return a.conn.RemoteAddr()
}

func (a *agent) Close() {
	a.closeOnce.Do(func() { close(a.done) })
	// give the writer a brief, bounded window to flush queued messages
	// (e.g. the kick notification) before the socket goes away
	deadline := time.Now().Add(200 * time.Millisecond)
	for atomic.LoadInt32(&a.pending) > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	a.conn.Close()
}

func (a *agent) UserData() interface{} {
	return a.userData
}

func (a *agent) SetUserData(data interface{}) {
	a.userData = data
}

func (a *agent) GetSession() *rpc.Session {
	return a.session
}

func (a *agent) PushMessage(routeId uint32, data []byte) {
	buffer := pkg.Encode(routeId, data)
	a.Write(buffer)
}

func (a *agent) KickMessage(reason string) {
	ret := &pkg.RespResult{Code:int32(pkg.EErrorCode_ERROR_KICK_BY_SERVER), Msg:reason}
	buffer,_ := codecService.GetCodecService().Marshal(ret)
	a.Write(pkg.Encode(uint32(pkg.EMsgType_TYPE_KICK_BY_SERVER), buffer))
}