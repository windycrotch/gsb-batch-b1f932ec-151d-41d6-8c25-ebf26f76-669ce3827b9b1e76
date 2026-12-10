package pomelo

import (
	"github.com/kudoochui/kudos/component"
	"github.com/kudoochui/kudos/component/connector"
	"github.com/kudoochui/kudos/component/proxy"
	"github.com/kudoochui/kudos/component/remote"
	"github.com/kudoochui/kudos/filter"
	"github.com/kudoochui/kudos/log"
	"github.com/kudoochui/kudos/network"
	"github.com/kudoochui/kudos/rpc"
	"sync/atomic"
	"time"
)

// shutdownDrainTimeout bounds how long OnDestroy waits for the offline
// notification to be flushed to online clients before their connections are
// closed. The whole drain must finish well within the 5s shutdown budget.
const shutdownDrainTimeout = 2 * time.Second

type Connector struct{
	opts 			*Options
	nodeId			string
	sessions		*connector.SessionMap
	sessionRemote	*connector.SessionRemote
	channelRemote 	*connector.ChannelRemote
	customerRoute 	rpc.CustomerRoute
	remote			*remote.Remote
	proxy 			*proxy.Proxy
	handlerFilter 	filter.Filter
	connection 		connector.Connection
	timers 			*connector.Timers
	wsServer 		*network.WSServer
	//tcpServer 		*network.TCPServer
}

func NewConnector(opts ...Option) *Connector{
	options := newOptions(opts...)
	c := &Connector{
		opts:			options,
		sessions:		 &connector.SessionMap{},
	}
	c.sessionRemote = connector.NewSessionRemote(c)
	c.channelRemote = connector.NewChannelRemote(c)
	c.timers = connector.NewTimer()
	return c
}

func (c *Connector) OnInit(server component.ServerImpl) {
	c.nodeId = server.GetServerId()
	//c.remote = server.GetComponent("remote").(*remote.Remote)
	if com := server.GetComponent("proxy"); com != nil {
		c.proxy = com.(*proxy.Proxy)
	}
}

func (c *Connector) OnRun(closeSig chan bool) {
	//c.remote.RegisterName(c.nodeId, c.sessionRemote,"")
	//c.remote.RegisterName(c.nodeId, c.channelRemote,"")
	if c.proxy != nil {
		c.proxy.Register(c.sessionRemote)
		c.proxy.Register(c.channelRemote)
	}

	go c.timers.RunTimer(closeSig)

	if c.opts.WSAddr != "" {
		c.wsServer = new(network.WSServer)
		c.wsServer.Addr = c.opts.WSAddr
		c.wsServer.MaxConnNum = c.opts.MaxConnNum
		c.wsServer.MaxMsgLen = c.opts.MaxMsgLen
		c.wsServer.HTTPTimeout = c.opts.HTTPTimeout
		c.wsServer.CertFile = c.opts.CertFile
		c.wsServer.KeyFile = c.opts.KeyFile
		c.wsServer.NewAgent = func(conn *network.WSConn) network.Agent {
			a := NewAgent(conn, c)
			//if c.AgentChanRPC != nil {
			//	c.AgentChanRPC.Go("NewAgent", a)
			//}
			c.sessions.AddSession(a)
			return a
		}
	}

	//var tcpServer *network.TCPServer
	//if c.opts.TCPAddr != "" {
	//	tcpServer = new(network.TCPServer)
	//	tcpServer.Addr = c.opts.TCPAddr
	//	tcpServer.MaxConnNum = c.opts.MaxConnNum
	//	tcpServer.PendingWriteNum = c.opts.PendingWriteNum
	//	tcpServer.LenMsgLen = c.opts.LenMsgLen
	//	tcpServer.MaxMsgLen = c.opts.MaxMsgLen
	//	tcpServer.LittleEndian = c.opts.LittleEndian
	//	tcpServer.NewAgent = func(conn *network.TCPConn) network.Agent {
	//		a := NewAgent(conn, c)
	//		//if c.AgentChanRPC != nil {
	//		//	c.AgentChanRPC.Go("NewAgent", a)
	//		//}
	//		c.sessions.AddSession(a)
	//		return a
	//	}
	//}

	if c.wsServer != nil {
		c.wsServer.Start()
		log.Info("websocket server start at: %s", c.opts.WSAddr)
	}
	//if tcpServer != nil {
	//	tcpServer.Start()
	//	log.Info("tcp server start at: %s", c.opts.TCPAddr)
	//}
}

// OnDestroy performs a graceful shutdown:
//  1. stop accepting new connections;
//  2. push an offline notification to every online connection and wait
//     (bounded) for the notifications to be flushed;
//  3. close the remaining connections and wait for their handlers to exit,
//     which releases every session (counter returns to zero);
//  4. close the timer dispatcher so no timer goroutine is left behind.
func (c *Connector) OnDestroy() {
	if c.wsServer != nil {
		c.wsServer.CloseListener()
	}

	c.notifyShutdown("server shutdown", shutdownDrainTimeout)

	if c.wsServer != nil {
		c.wsServer.Close()
		log.Info("websocket server %s closed", c.opts.WSAddr)
	}
	//if tcpServer != nil {
	//	tcpServer.Close()
	//	log.Info("tcp server %s closed", c.opts.TCPAddr)
	//}

	c.timers.Close()
}

// notifyShutdown sends a kick/offline message to every online agent and waits
// until all queued writes have been flushed or the timeout elapses.
func (c *Connector) notifyShutdown(reason string, timeout time.Duration) {
	var agents []*agent
	c.sessions.Range(func(_, v interface{}) bool {
		if a, ok := v.(*agent); ok {
			agents = append(agents, a)
		}
		return true
	})

	for _, a := range agents {
		a.KickMessage(reason)
	}

	deadline := time.Now().Add(timeout)
	for {
		var pending int32
		for _, a := range agents {
			pending += atomic.LoadInt32(&a.pending)
		}
		if pending == 0 || time.Now().After(deadline) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (c *Connector) Route(f rpc.CustomerRoute){
	c.customerRoute = f
}

func (c *Connector) SetConnectionListener(conn connector.Connection) {
	c.connection = conn
}

// Set a filter for client handler
func (c *Connector) SetHandlerFilter(f filter.Filter) {
	c.handlerFilter = f
}

func (c* Connector) GetSessionMap() *connector.SessionMap {
	return c.sessions
}