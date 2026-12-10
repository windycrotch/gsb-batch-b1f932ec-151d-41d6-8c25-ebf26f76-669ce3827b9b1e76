package network

import (
	"github.com/Cyinx/einx/event"
	"github.com/Cyinx/einx/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const TCP_ACCEPT_SLEEP = 150

// TCP_SHUTDOWN_DRAIN_TIMEOUT bounds how long CloseAndWait waits for accepted
// connection goroutines to finish after the listener has been closed. The
// acceptance contract requires full resource release within 2s; 1.5s leaves
// headroom for the surrounding module/ping shutdown.
const TCP_SHUTDOWN_DRAIN_TIMEOUT = 1500 * time.Millisecond

type TcpServerMgr struct {
	name         string
	listener     net.Listener
	componentID  ComponentID
	module       EventReceiver
	agentHandler SessionHandler
	addr         string
	closeFlag    int32
	option       TransportOption

	// active tracks every accepted connection that has been published to the
	// module. It is guarded by activeMu; activeWg counts the per-connection
	// worker goroutines (the goroutine that runs TcpConn.Run and posts
	// EVENT_TCP_CLOSED).
	activeMu  sync.Mutex
	active    map[AgentID]*TcpConn
	activeWg  sync.WaitGroup
	acceptWg  sync.WaitGroup
	closeOnce sync.Once
	drainedCh chan struct{}
}

func NewTcpServerMgr(opts ...Option) Component {
	tcpServer := &TcpServerMgr{
		componentID: GenComponentID(),
		closeFlag:   0,
		option:      newTransportOption(),
		active:      make(map[AgentID]*TcpConn),
		drainedCh:   make(chan struct{}),
	}

	for _, opt := range opts {
		opt(tcpServer)
	}

	if tcpServer.agentHandler == nil {
		panic("option agent handler is nil")
	}

	if tcpServer.module == nil {
		panic("option agent handler is nil")
	}

	return tcpServer
}

func (this *TcpServerMgr) GetID() ComponentID {
	return this.componentID
}

func (this *TcpServerMgr) GetType() ComponentType {
	return COMPONENT_TYPE_TCP_SERVER
}

func (this *TcpServerMgr) Address() net.Addr {
	if this.listener == nil {
		return nil
	}
	return this.listener.Addr()
}

func (this *TcpServerMgr) Start() bool {
	listener, err := net.Listen("tcp", this.addr)
	if err != nil {
		slog.LogError("tcp_server", "ListenTCP addr:[%s],Error:%s", this.addr, err.Error())
		return false
	}
	this.listener = listener
	this.acceptWg.Add(1)
	go this.doTcpAccept()
	return true
}

// Close initiates shutdown and waits for the accept loop and all tracked
// connections to be released (bounded by TCP_SHUTDOWN_DRAIN_TIMEOUT). It is
// idempotent and safe to call concurrently with itself.
func (this *TcpServerMgr) Close() {
	_ = this.CloseAndWait(TCP_SHUTDOWN_DRAIN_TIMEOUT)
}

// CloseAndWait closes the listener, rejects any accept that races shutdown,
// terminates every tracked connection and waits for all worker goroutines.
// It returns true if everything drained within the timeout. A server that has
// already fully drained returns immediately (Close may be called again by
// the module's doClose after the harness drained it explicitly).
func (this *TcpServerMgr) CloseAndWait(timeout time.Duration) bool {
	// Fast path: a previous successful drain already joined all workers.
	select {
	case <-this.drainedCh:
		return true
	default:
	}

	this.closeOnce.Do(func() {
		atomic.StoreInt32(&this.closeFlag, 1)
		if this.listener != nil {
			_ = this.listener.Close()
		}
	})

	// Snapshot the tracked connections. Registrations that lose the race with
	// closeFlag are rejected in addActive and never enter this map.
	this.activeMu.Lock()
	conns := make([]*TcpConn, 0, len(this.active))
	for _, c := range this.active {
		conns = append(conns, c)
	}
	this.activeMu.Unlock()

	for _, c := range conns {
		c.CloseWithReason(CloseReasonServerShutdown)
	}

	done := make(chan struct{})
	go func() {
		this.acceptWg.Wait()
		this.activeWg.Wait()
		close(done)
	}()

	if timeout <= 0 {
		timeout = TCP_SHUTDOWN_DRAIN_TIMEOUT
	}
	select {
	case <-done:
		select {
		case <-this.drainedCh:
		default:
			close(this.drainedCh)
		}
		return true
	case <-time.After(timeout):
		slog.LogError("tcp_server", "server [%s] drain timed out after %v, active=%d",
			this.name, timeout, this.ActiveCount())
		return false
	}
}

// Drained returns a channel that is closed once the last CloseAndWait drain
// completed (or immediately if already drained).
func (this *TcpServerMgr) Drained() <-chan struct{} {
	return this.drainedCh
}

// ActiveCount returns the number of currently tracked connections.
func (this *TcpServerMgr) ActiveCount() int {
	this.activeMu.Lock()
	defer this.activeMu.Unlock()
	return len(this.active)
}

func (this *TcpServerMgr) isRunning() bool {
	close_flag := atomic.LoadInt32(&this.closeFlag)
	return close_flag == 0
}

// addActive registers a freshly accepted connection. It returns false when
// shutdown has started: the caller must close the raw connection and must not
// publish an EVENT_TCP_ACCEPTED, so an in-flight accept during shutdown can
// never become an online session.
func (this *TcpServerMgr) addActive(tcpAgent *TcpConn) bool {
	this.activeMu.Lock()
	defer this.activeMu.Unlock()
	if atomic.LoadInt32(&this.closeFlag) != 0 {
		return false
	}
	this.active[tcpAgent.GetID()] = tcpAgent
	this.activeWg.Add(1)
	return true
}

func (this *TcpServerMgr) removeActive(id AgentID) {
	this.activeMu.Lock()
	delete(this.active, id)
	this.activeMu.Unlock()
}

func (this *TcpServerMgr) doTcpAccept() {
	defer this.acceptWg.Done()
	m := this.module
	h := this.agentHandler
	listener := this.listener

	for this.isRunning() {
		rawConn, err := listener.Accept()
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Temporary() {
				time.Sleep(TCP_ACCEPT_SLEEP)
			} else if this.isRunning() {
				slog.LogError("tcp_server", "Accept Error: %v", err)
			}
			continue
		}

		tcpAgent := newTcpConn(rawConn, h, Linker_TCP_InComming, &this.option)
		if this.addActive(tcpAgent) == false {
			// Shutdown raced the accept: release the socket directly and do
			// not register the session in the module.
			_ = rawConn.Close()
			continue
		}

		m.PostEvent(event.EVENT_TCP_ACCEPTED, tcpAgent, this.componentID)

		go func(conn *TcpConn) {
			defer this.activeWg.Done()
			defer this.removeActive(conn.GetID())

			pingMgr.AddPing(conn)
			err := conn.Run()
			pingMgr.RemovePing(conn)
			m.PostEvent(event.EVENT_TCP_CLOSED, conn, this.componentID, err)
		}(tcpAgent)
	}
}

func (this *TcpServerMgr) GetOption() *TransportOption {
	return &this.option
}
