package pomelo

import (
	"github.com/kudoochui/kudos/log"
	"github.com/kudoochui/kudos/network"
	"github.com/kudoochui/kudos/protocol"
	"github.com/kudoochui/kudos/protocol/pomelo/message"
	"github.com/kudoochui/kudos/protocol/pomelo/pkg"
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

	// lifecycle: done is closed exactly once when the agent stops accepting
	// writes; onCloseOnce makes the cleanup path idempotent so concurrent
	// close sources (heartbeat timeout, kick, shutdown) cannot corrupt the
	// session counter.
	done 		chan struct{}
	closeOnce 	sync.Once
	onCloseOnce sync.Once
	// number of queued/in-flight writes, used to drain gracefully on shutdown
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
				// flush whatever is still queued (e.g. the shutdown
				// notification), then leave; the deferred conn.Close
				// unblocks the read loop.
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

	for {
		buffer := protocol.GetPoolMsg()
		err := a.conn.ReadMsg(buffer)
		if err != nil {
			log.Debug("read message: %v", err)
			buffer.Reset()
			protocol.FreePoolMsg(buffer)
			break
		}

		a.agentHandler.Handle(buffer)
		buffer.Reset()
		protocol.FreePoolMsg(buffer)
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
		//routeId := msgService.GetMsgService().GetRouteId(route)
		buffer := message.Encode(msgId, message.TYPE_RESPONSE, 0, data)
		err = a.conn.WriteMessage(*pkg.Encode(pkg.TYPE_DATA, buffer))
		protocol.FreePoolBuffer(&buffer)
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
	buffer := message.Encode(0, message.TYPE_PUSH, uint16(routeId), data)
	a.Write(pkg.Encode(pkg.TYPE_DATA, buffer))
}

func (a *agent) KickMessage(reason string) {
	ret := map[string]string{
		"reason": reason,
	}
	buffer,_ := codecService.GetCodecService().Marshal(ret)
	a.Write(pkg.Encode(pkg.TYPE_KICK, buffer))
}