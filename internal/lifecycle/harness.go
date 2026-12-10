// Package lifecycle provides the reproducible end-to-end verification harness
// for the connection/session lifecycle fixes in github.com/Cyinx/einx.
//
// It wires the REAL stack together:
//
//	net.TCP client  ->  network.TcpServerMgr (frame protocol + ping manager)
//	                ->  module event loop (EVENT_TCP_ACCEPTED / READ_MSG / CLOSED)
//	                ->  network.SessionRegistry (generation-fenced, idempotent)
//
// The probe tests under network/lifecycletest and module/shutdowntest use it
// to exercise single-connection lifecycle, reconnect fencing, concurrent
// close/timeout races, the 200-connection load budget and shutdown drain.
package lifecycle

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Cyinx/einx/event"
	"github.com/Cyinx/einx/module"
	"github.com/Cyinx/einx/network"
	"github.com/Cyinx/einx/slog"
)

// Message IDs used by the verification protocol.
const (
	MsgLogin uint32 = 1
	MsgLoad  uint32 = 2
)

// Config tunes a harness generation.
type Config struct {
	// PingMS is the server heartbeat timer interval in milliseconds.
	PingMS int64
}

// DefaultConfig is the balanced configuration used by most lifecycle tests.
func DefaultConfig() Config {
	return Config{PingMS: 300}
}

// LifecycleEvent is a recorded registry callback for assertions/reporting.
type LifecycleEvent struct {
	At     time.Time
	ConnID uint64
	Key    string
	Gen    uint64
	Reason network.OfflineReason
	Stale  bool
}

// Report is the measurable outcome of a harness run / shutdown.
type Report struct {
	DrainElapsed time.Duration
	DrainOK      bool

	ActiveServerConns int
	PingLinkers       int64
	ModuleStopped     bool

	GoroutineBase int
	GoroutineEnd  int

	RSSBase        uint64
	RSSAfter       uint64
	RSSDelta       int64
	HeapAllocBase  uint64
	HeapAllocAfter uint64

	SampleCount int
	E2EP50      time.Duration
	E2EP95      time.Duration
	E2EP99      time.Duration
	HandlerP95  time.Duration
	HandlerP99  time.Duration

	Connects         int64
	PlayerBinds      int64
	OfflineCallbacks int64
	StaleFenced      int64
	DuplicateSuppr   int64
}

// String renders the budget-relevant numbers as a single log line block.
func (r Report) String() string {
	return fmt.Sprintf(
		"drain=%v ok=%v activeConns=%d pingTimers=%d moduleStopped=%v goroutines %d->%d | "+
			"RSS %dMB->%dMB delta=%+dMB (budget 64MB) heapAlloc %dMB->%dMB | "+
			"event samples=%d e2e P50=%v P95=%v P99=%v (budget P95<=20ms P99<=50ms) handler P95=%v P99=%v | "+
			"connects=%d binds=%d offlineCB=%d staleFenced=%d dupSuppressed=%d",
		r.DrainElapsed, r.DrainOK, r.ActiveServerConns, r.PingLinkers, r.ModuleStopped,
		r.GoroutineBase, r.GoroutineEnd,
		r.RSSBase>>20, r.RSSAfter>>20, r.RSSDelta>>20,
		r.HeapAllocBase>>20, r.HeapAllocAfter>>20,
		r.SampleCount, r.E2EP50, r.E2EP95, r.E2EP99, r.HandlerP95, r.HandlerP99,
		r.Connects, r.PlayerBinds, r.OfflineCallbacks, r.StaleFenced, r.DuplicateSuppr,
	)
}

type moduleRunner interface{ Run(*sync.WaitGroup) }
type moduleCloser interface{ Close() }
type moduleRouter interface {
	RegisterHandler(module.ProtoTypeID, module.MsgHandler)
}

type tcpDispatcher struct {
	h *Harness
}

func (d *tcpDispatcher) ServeHandler(a network.Agent, msgID network.ProtoTypeID, body []byte) {
	// Mirror a real game manager: decode on the network goroutine and route
	// the message into the module event loop for serialized handling.
	d.h.er.PostData(event.EVENT_TCP_READ_MSG, msgID, a, body)
}

func (d *tcpDispatcher) ServeRpc(_ network.Agent, _ network.ProtoTypeID, _ []byte) {
	// The lifecycle verification only uses 'P' frames.
}

// customReadyEvent is an ordered marker enqueued after COMPONENT_CREATE so the
// harness knows the registry is registered in the module's commgrMap before
// the server starts accepting.
type customReadyEvent struct {
	ready chan struct{}
	once  sync.Once
}

func (e *customReadyEvent) GetType() event.EventType { return event.EVENT_COMPONENT_CUSTOM }
func (e *customReadyEvent) Reset()                   {}
func (e *customReadyEvent) GetSender() event.Agent   { return nil }
func (e *customReadyEvent) GetAction() func(event.CustomActionEventMsg) {
	return func(event.CustomActionEventMsg) {
		e.once.Do(func() { close(e.ready) })
	}
}

// Harness owns one server generation: module event loop, TCP server, registry
// and all connected test clients.
type Harness struct {
	t   *testing.T
	cfg Config

	reg  *network.SessionRegistry
	er   event.EventReceiver
	mod  module.Module
	run  moduleRunner
	clos moduleCloser
	rout moduleRouter
	srv  *network.TcpServerMgr
	addr string

	modWG   sync.WaitGroup
	modDone chan struct{}

	clientsMu sync.Mutex
	clients   []*Client

	latMu sync.Mutex
	e2e   []int64 // end-to-end send->module-handler latency in nanoseconds

	obsMu sync.Mutex
	obs   map[event.EventType][]int64

	recMu         sync.Mutex
	connectEvents []LifecycleEvent
	onlineEvents  []LifecycleEvent
	offlineEvents []LifecycleEvent
	staleEvents   []LifecycleEvent

	logins int64

	drained     bool
	pingStopped bool
	observerSet bool
}

// New starts a full server generation on an ephemeral local port.
func New(t *testing.T, cfg Config) *Harness {
	t.Helper()
	if cfg.PingMS <= 0 {
		cfg = DefaultConfig()
	}
	// Keep the framework's asynchronous logger quiet in tests; real errors
	// still pass through (level ERROR). The slog writer stays parked on its
	// init channel and buffered records never touch disk or stdout.
	slog.SetDebugLevel(slog.ERROR)

	h := &Harness{
		t:       t,
		cfg:     cfg,
		reg:     network.NewSessionRegistry(),
		modDone: make(chan struct{}),
		obs:     make(map[event.EventType][]int64),
	}

	h.reg.OnConnect = func(s *network.Session) {
		h.record(&h.connectEvents, LifecycleEvent{At: time.Now(), ConnID: s.ID, Key: s.Key, Gen: s.Generation})
	}
	h.reg.OnPlayerOnline = func(s *network.Session) {
		h.record(&h.onlineEvents, LifecycleEvent{At: time.Now(), ConnID: s.ID, Key: s.Key, Gen: s.Generation})
	}
	h.reg.OnOffline = func(s *network.Session, reason network.OfflineReason) {
		h.record(&h.offlineEvents, LifecycleEvent{At: time.Now(), ConnID: s.ID, Key: s.Key, Gen: s.Generation, Reason: reason})
	}
	h.reg.OnStaleClose = func(s *network.Session) {
		h.record(&h.staleEvents, LifecycleEvent{At: time.Now(), ConnID: s.ID, Key: s.Key, Gen: s.Generation, Stale: true})
	}

	h.mod = module.NewModule(fmt.Sprintf("lifecycle-%p", h))
	var ok bool
	h.er, ok = h.mod.(event.EventReceiver)
	if !ok {
		t.Fatalf("module does not implement event.EventReceiver")
	}
	h.run, ok = h.mod.(moduleRunner)
	if !ok {
		t.Fatalf("module does not expose Run(*sync.WaitGroup)")
	}
	h.clos, ok = h.mod.(moduleCloser)
	if !ok {
		t.Fatalf("module does not expose Close()")
	}
	h.rout, ok = h.mod.(moduleRouter)
	if !ok {
		t.Fatalf("module does not expose RegisterHandler")
	}
	h.rout.RegisterHandler(MsgLogin, h.handleLogin)
	h.rout.RegisterHandler(MsgLoad, h.handleLoad)

	module.EventProcessObserver = func(et event.EventType, d time.Duration) {
		h.obsMu.Lock()
		h.obs[et] = append(h.obs[et], int64(d))
		h.obsMu.Unlock()
	}
	h.observerSet = true

	h.srv = network.NewTcpServerMgr(
		network.Name("lifecycle-server"),
		network.ListenAddr("127.0.0.1:0"),
		network.Module(h.er),
		network.ServeHandler(&tcpDispatcher{h: h}),
		network.TransportKeepAlive(true, cfg.PingMS),
	).(*network.TcpServerMgr)

	go func() {
		h.run.Run(&h.modWG)
		close(h.modDone)
	}()

	// Register the registry as the component's SessionMgr/ComponentMgr via
	// the same event path einx.AddTcpServerMgr uses.
	h.er.PushEventMsg(&event.ComponentEventMsg{
		MsgType: event.EVENT_COMPONENT_CREATE,
		Sender:  h.srv,
		Attach:  h.reg,
	})
	ready := &customReadyEvent{ready: make(chan struct{})}
	h.er.PushEventMsg(ready)
	select {
	case <-ready.ready:
	case <-time.After(2 * time.Second):
		t.Fatalf("module did not process COMPONENT_CREATE in time")
	}

	network.StartPing()

	if !h.srv.Start() {
		t.Fatalf("TcpServerMgr.Start failed")
	}
	h.addr = h.srv.Address().String()

	t.Cleanup(h.cleanup)
	return h
}

func (h *Harness) record(slice *[]LifecycleEvent, ev LifecycleEvent) {
	h.recMu.Lock()
	*slice = append(*slice, ev)
	h.recMu.Unlock()
}

func (h *Harness) handleLogin(ctx module.Context, data interface{}) {
	body, _ := data.([]byte)
	key := string(body)
	h.reg.BindPlayer(ctx.GetSender(), key)
	atomic.AddInt64(&h.logins, 1)
}

func (h *Harness) handleLoad(_ module.Context, data interface{}) {
	body, _ := data.([]byte)
	if len(body) >= 8 {
		sendNano := int64(binary.BigEndian.Uint64(body[:8]))
		d := time.Since(time.Unix(0, sendNano)).Nanoseconds()
		h.latMu.Lock()
		h.e2e = append(h.e2e, d)
		h.latMu.Unlock()
	}
}

// Addr returns the actual listening address (ephemeral port resolved).
func (h *Harness) Addr() string { return h.addr }

// Registry exposes the generation-fenced session registry.
func (h *Harness) Registry() *network.SessionRegistry { return h.reg }

// NewClient dials the server and starts the frame reader.
func (h *Harness) NewClient() *Client {
	h.t.Helper()
	conn, err := net.DialTimeout("tcp", h.addr, 3*time.Second)
	if err != nil {
		h.t.Fatalf("dial %s: %v", h.addr, err)
	}
	c := &Client{
		h:      h,
		conn:   conn,
		stopCh: make(chan struct{}),
	}
	c.wg.Add(1)
	go c.readLoop()

	h.clientsMu.Lock()
	h.clients = append(h.clients, c)
	h.clientsMu.Unlock()
	return c
}

// Clients returns a snapshot of created clients.
func (h *Harness) Clients() []*Client {
	h.clientsMu.Lock()
	defer h.clientsMu.Unlock()
	out := make([]*Client, len(h.clients))
	copy(out, h.clients)
	return out
}

// CloseClients closes every client created by the harness and waits for their
// reader/traffic goroutines to exit.
func (h *Harness) CloseClients() {
	for _, c := range h.Clients() {
		c.Close()
	}
}

// ResetLatencySamples clears recorded end-to-end latency samples (used to
// discard the warmup window before the measured steady phase).
func (h *Harness) ResetLatencySamples() {
	h.latMu.Lock()
	h.e2e = h.e2e[:0]
	h.latMu.Unlock()
}

// WaitFor polls cond until it returns true or the deadline elapses.
func (h *Harness) WaitFor(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return cond()
}

// WaitPlayer waits until key has a current session with the given conn ID
// (pass wantID=0 to only wait for existence).
func (h *Harness) WaitPlayer(key string, wantID uint64, timeout time.Duration) bool {
	return h.WaitFor(timeout, func() bool {
		s, ok := h.reg.PlayerSession(key)
		if !ok {
			return false
		}
		return wantID == 0 || s.ID == wantID
	})
}

// ServerSessionForClient resolves the server-side Session for a client by
// matching the client's local address against the connection remote address.
func (h *Harness) ServerSessionForClient(c *Client) *network.Session {
	local := c.conn.LocalAddr().String()
	var found *network.Session
	ok := h.WaitFor(3*time.Second, func() bool {
		for _, s := range h.reg.ActiveSessions() {
			if tc, ok := s.Agent.(*network.TcpConn); ok && tc.RemoteAddr() != nil &&
				tc.RemoteAddr().String() == local {
				found = s
				return true
			}
		}
		return false
	})
	if !ok {
		return nil
	}
	return found
}

// OfflineEvents returns a copy of recorded OnOffline events.
func (h *Harness) OfflineEvents() []LifecycleEvent {
	h.recMu.Lock()
	defer h.recMu.Unlock()
	out := make([]LifecycleEvent, len(h.offlineEvents))
	copy(out, h.offlineEvents)
	return out
}

// StaleEvents returns a copy of recorded stale-close events.
func (h *Harness) StaleEvents() []LifecycleEvent {
	h.recMu.Lock()
	defer h.recMu.Unlock()
	out := make([]LifecycleEvent, len(h.staleEvents))
	copy(out, h.staleEvents)
	return out
}

// DrainServer performs the ordered service-shutdown sequence:
//
//  1. TcpServerMgr.CloseAndWait: listener closed, in-flight accepts
//     rejected/fenced, all connections terminated and worker goroutines
//     joined (bounded by timeout).
//  2. Wait for the module loop to drain the resulting CLOSED events so the
//     registry converges to the real live set.
//  3. Stop the module event loop (its doClose closes components/agents
//     again; all teardown is idempotent).
//  4. Wait for the ping supervisor to remove every heartbeat timer.
//
// The global ping loop itself is left running with an empty timer table so
// callers can observe the post-shutdown quiet period; call StopPing when the
// process/test generation is fully done.
func (h *Harness) DrainServer(timeout time.Duration) Report {
	h.t.Helper()
	start := time.Now()

	goroutineBase := runtime.NumGoroutine()
	rssBase := processRSSBytes()
	var msBase runtime.MemStats
	runtime.ReadMemStats(&msBase)

	drainOK := h.srv.CloseAndWait(timeout)

	_ = h.WaitFor(timeout, func() bool {
		return h.reg.ConnCount() == 0 && h.reg.PlayerCount() == 0
	})

	h.clos.Close()
	select {
	case <-h.modDone:
	case <-time.After(timeout):
	}
	moduleStopped := true
	select {
	case <-h.modDone:
	default:
		moduleStopped = false
	}

	_ = h.WaitFor(timeout, func() bool { return network.PingLinkerCount() == 0 })

	h.drained = true

	elapsed := time.Since(start)
	rep := h.buildReport(elapsed, drainOK, moduleStopped, goroutineBase, rssBase, msBase)
	return rep
}

// StopPing stops the process-global heartbeat supervisor and releases its
// goroutine and any residual timers.
func (h *Harness) StopPing() {
	if h.pingStopped {
		return
	}
	h.pingStopped = true
	network.StopPing()
}

// MeasureAfterShutdown forces GC and collects the post-shutdown resource
// metrics used by the memory budget assertion.
func (h *Harness) MeasureAfterShutdown() (rssAfter uint64, heapAfter uint64, goroutines int) {
	runtime.GC()
	runtime.GC()
	// Give the scavenger/finalizers a brief moment to settle.
	time.Sleep(150 * time.Millisecond)
	runtime.GC()
	rssAfter = processRSSBytes()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return rssAfter, ms.HeapAlloc, runtime.NumGoroutine()
}

// MemorySnapshot forces two GC cycles and returns the native RSS, heap
// allocation and live goroutine count. Used for the before/after memory
// budget measurement.
func (h *Harness) MemorySnapshot() (rss uint64, heapAlloc uint64, goroutines int) {
	runtime.GC()
	runtime.GC()
	rss = processRSSBytes()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return rss, ms.HeapAlloc, runtime.NumGoroutine()
}

func (h *Harness) buildReport(elapsed time.Duration, drainOK, moduleStopped bool, goroutineBase int, rssBase uint64, msBase runtime.MemStats) Report {
	h.latMu.Lock()
	samples := append([]int64(nil), h.e2e...)
	h.latMu.Unlock()

	h.obsMu.Lock()
	handlerSamples := append([]int64(nil), h.obs[event.EVENT_TCP_READ_MSG]...)
	h.obsMu.Unlock()

	rssAfter, heapAfter, goroutineEnd := h.MeasureAfterShutdown()

	rep := Report{
		DrainElapsed:      elapsed,
		DrainOK:           drainOK,
		ActiveServerConns: h.srv.ActiveCount(),
		PingLinkers:       network.PingLinkerCount(),
		ModuleStopped:     moduleStopped,
		GoroutineBase:     goroutineBase,
		GoroutineEnd:      goroutineEnd,
		RSSBase:           rssBase,
		RSSAfter:          rssAfter,
		RSSDelta:          int64(rssAfter) - int64(rssBase),
		HeapAllocBase:     msBase.HeapAlloc,
		HeapAllocAfter:    heapAfter,
		SampleCount:       len(samples),
		Connects:          h.reg.TotalConnects(),
		PlayerBinds:       h.reg.PlayerBinds(),
		OfflineCallbacks:  h.reg.OfflineCallbacks(),
		StaleFenced:       h.reg.StaleFenced(),
		DuplicateSuppr:    h.reg.DuplicateSuppressed(),
	}
	if len(samples) > 0 {
		sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
		rep.E2EP50 = time.Duration(percentile(samples, 0.50))
		rep.E2EP95 = time.Duration(percentile(samples, 0.95))
		rep.E2EP99 = time.Duration(percentile(samples, 0.99))
	}
	if len(handlerSamples) > 0 {
		sort.Slice(handlerSamples, func(i, j int) bool { return handlerSamples[i] < handlerSamples[j] })
		rep.HandlerP95 = time.Duration(percentile(handlerSamples, 0.95))
		rep.HandlerP99 = time.Duration(percentile(handlerSamples, 0.99))
	}
	return rep
}

func percentile(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	// Nearest-rank method.
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}

func (h *Harness) cleanup() {
	// Best-effort ordered teardown for tests that fail or forget to drain.
	if !h.drained {
		_ = h.srv.CloseAndWait(2 * time.Second)
		h.clos.Close()
		select {
		case <-h.modDone:
		case <-time.After(2 * time.Second):
		}
	}
	h.CloseClients()
	h.StopPing()
	if h.observerSet {
		module.EventProcessObserver = nil
		h.observerSet = false
	}
}

// ---------------------------------------------------------------------------
// Test TCP client implementing the einx frame protocol.
//
// Frame layout (see network/tcp_transport.go):
//
//	[type byte][bodyLength uint16 BE][flag byte][msgID uint32 BE][body...]
//
// Heartbeat is the 4-byte frame "T\x00\x00\x00" (bodyLength 0).
// ---------------------------------------------------------------------------

var pingFrameBytes = []byte{'T', 0, 0, 0}

func encodeFrame(msgType byte, msgID uint32, body []byte) []byte {
	bodyLen := uint16(len(body) + 4)
	out := make([]byte, 4+4+len(body))
	out[0] = msgType
	binary.BigEndian.PutUint16(out[1:3], bodyLen)
	out[3] = 0
	binary.BigEndian.PutUint32(out[4:8], msgID)
	copy(out[8:], body)
	return out
}

// Client is a single TCP player connection used by the verification samples.
type Client struct {
	h       *Harness
	conn    net.Conn
	writeMu sync.Mutex

	stopCh chan struct{}
	once   sync.Once

	wg      sync.WaitGroup // reader
	traffic sync.WaitGroup // traffic sender

	closedFlag int32
	readErr    atomic.Value // error
	heartbeats int64
	messages   int64
	seq        uint64
}

func (c *Client) readLoop() {
	defer c.wg.Done()
	header := make([]byte, 4)
	for {
		if _, err := io.ReadFull(c.conn, header); err != nil {
			c.readErr.Store(err)
			return
		}
		msgType := header[0]
		bodyLen := int(binary.BigEndian.Uint16(header[1:3]))
		if msgType == 'T' {
			atomic.AddInt64(&c.heartbeats, 1)
			continue
		}
		if bodyLen > 0 {
			body := make([]byte, bodyLen)
			if _, err := io.ReadFull(c.conn, body); err != nil {
				c.readErr.Store(err)
				return
			}
		}
		atomic.AddInt64(&c.messages, 1)
	}
}

func (c *Client) writeFrame(b []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	for off := 0; off < len(b); {
		n, err := c.conn.Write(b[off:])
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		off += n
	}
	return nil
}

// SendPing sends one heartbeat 'T' frame.
func (c *Client) SendPing() error { return c.writeFrame(pingFrameBytes) }

// Login sends a login business message carrying the player key.
func (c *Client) Login(key string) error {
	return c.writeFrame(encodeFrame('P', MsgLogin, []byte(key)))
}

// SendBusiness sends one load business frame with a send timestamp and seq.
func (c *Client) SendBusiness() error {
	seq := atomic.AddUint64(&c.seq, 1)
	payload := make([]byte, 16)
	binary.BigEndian.PutUint64(payload[0:8], uint64(time.Now().UnixNano()))
	binary.BigEndian.PutUint64(payload[8:16], seq)
	return c.writeFrame(encodeFrame('P', MsgLoad, payload))
}

// StartTraffic sends one heartbeat and one business message every interval
// (i.e. 20 of each per second at interval=50ms).
func (c *Client) StartTraffic(interval time.Duration) {
	c.traffic.Add(1)
	go func() {
		defer c.traffic.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-c.stopCh:
				return
			case <-ticker.C:
				_ = c.SendPing()
				_ = c.SendBusiness()
			}
		}
	}()
}

// HeartbeatsReceived returns the number of 'T' frames drained from the server.
func (c *Client) HeartbeatsReceived() int64 { return atomic.LoadInt64(&c.heartbeats) }

// ReadError returns the terminal read error, if any.
func (c *Client) ReadError() (error, bool) {
	v := c.readErr.Load()
	if v == nil {
		return nil, false
	}
	err, ok := v.(error)
	return err, ok
}

// LocalAddr returns the client-side local address (used to correlate with the
// server-side connection).
func (c *Client) LocalAddr() net.Addr { return c.conn.LocalAddr() }

// Close terminates the client connection and waits for its goroutines. It is
// idempotent.
func (c *Client) Close() {
	c.once.Do(func() {
		atomic.StoreInt32(&c.closedFlag, 1)
		close(c.stopCh)
		_ = c.conn.Close()
	})
	c.wg.Wait()
	c.traffic.Wait()
}

// DialRaw dials the harness address without registering a Client (used by the
// post-shutdown rejection probe and the in-flight accept storm). The caller
// owns the returned connection.
func (h *Harness) DialRaw(timeout time.Duration) (net.Conn, error) {
	return net.DialTimeout("tcp", h.addr, timeout)
}
