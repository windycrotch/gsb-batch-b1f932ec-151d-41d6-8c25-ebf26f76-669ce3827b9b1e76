package network

import (
	"sync"
	"sync/atomic"

	"github.com/Cyinx/einx/context"
)

// OfflineReason records which of the four lifecycle sources terminated a
// session. All sources converge on SessionRegistry.Offline, whose CAS
// transition guarantees exactly one effective offline notification per
// connection incarnation.
type OfflineReason int32

const (
	OfflineReasonUnknown          OfflineReason = iota
	OfflineReasonPeerClose                      // 对端主动断开 / 读失败
	OfflineReasonHeartbeatTimeout               // 心跳超时
	OfflineReasonServerShutdown                 // 服务关停
	OfflineReasonLocalClose                     // 本地主动关闭
)

// String returns the stable textual name of an offline reason.
func (r OfflineReason) String() string {
	switch r {
	case OfflineReasonPeerClose:
		return "peer_close"
	case OfflineReasonHeartbeatTimeout:
		return "heartbeat_timeout"
	case OfflineReasonServerShutdown:
		return "server_shutdown"
	case OfflineReasonLocalClose:
		return "local_close"
	default:
		return "unknown"
	}
}

// OfflineFromCloseReason maps transport-level close reasons to registry
// offline reasons.
func OfflineFromCloseReason(r CloseReason) OfflineReason {
	switch r {
	case CloseReasonHeartbeat:
		return OfflineReasonHeartbeatTimeout
	case CloseReasonServerShutdown:
		return OfflineReasonServerShutdown
	case CloseReasonWrite, CloseReasonPeer:
		return OfflineReasonPeerClose
	case CloseReasonLocal:
		return OfflineReasonLocalClose
	default:
		return OfflineReasonUnknown
	}
}

// Session is one connection's valid lifecycle incarnation. A connection gets
// exactly one Session; a player reconnect creates a NEW Session with a higher
// Generation for the same player key. A late close of an old generation is
// fenced by the registry and can never remove the current session.
type Session struct {
	ID         AgentID
	Agent      Agent
	Key        string
	Generation uint64

	state  int32 // 0 = active, 1 = terminal
	reason int32 // OfflineReason
}

// Active reports whether the session has not yet completed its lifecycle.
func (s *Session) Active() bool {
	return atomic.LoadInt32(&s.state) == 0
}

// Reason returns the termination reason once the session is terminal.
func (s *Session) Reason() OfflineReason {
	return OfflineReason(atomic.LoadInt32(&s.reason))
}

// SessionRegistry is the reference implementation of the session lifecycle
// coordinator required by the connection/session contract:
//
//   - Connect registers every accepted connection exactly once (idempotent by
//     AgentID) and fires OnConnect.
//   - BindPlayer attaches a stable player identity to a connection and bumps
//     that player's generation; a reconnect supersedes the previous session.
//   - Offline is the single choke point for peer disconnect, heartbeat timeout
//     and shutdown. The active->terminal CAS ensures the offline hook fires at
//     most once per session; duplicate calls are counted and suppressed.
//   - When a closing session is not the current generation for its player key
//     (the classic stale-close-after-reconnect race), its close is recorded as
//     stale and OnOffline is NOT invoked for the player; the new session stays
//     online.
//   - Shutdown flips a gate that rejects further registration and terminates
//     every current session with OfflineReasonServerShutdown.
//
// It structurally implements module.ComponentMgr (OnComponentCreate /
// OnComponentError), network.SessionMgr (OnLinkerConnected /
// OnLinkerClosed) and network.SessionHandler (ServeHandler / ServeRpc), so it
// can be passed as the single application manager to AddTcpServerMgr /
// NewTcpServerMgr exactly like a real game player manager.
type SessionRegistry struct {
	mu       sync.RWMutex
	conns    map[AgentID]*Session
	players  map[string]*Session
	gens     map[string]uint64
	shutting int32

	connTotal     int64 // total Connect calls that created a session
	onlineConns   int64 // current active connection sessions
	playerBinds   int64 // total successful player bindings/generations
	offlineFired  int64 // OnOffline callbacks actually delivered
	staleFenced   int64 // late closes of superseded generations suppressed
	dupSuppressed int64 // redundant Offline calls suppressed

	// Hooks are invoked outside the registry lock. They may be nil.
	OnConnect      func(s *Session)
	OnPlayerOnline func(s *Session)
	OnOffline      func(s *Session, reason OfflineReason)
	OnStaleClose   func(s *Session)
	OnMessage      func(a Agent, msgID ProtoTypeID, body []byte)
	OnRpc          func(a Agent, msgID ProtoTypeID, body []byte)
}

// NewSessionRegistry creates an empty registry ready to attach to a server.
func NewSessionRegistry() *SessionRegistry {
	return &SessionRegistry{
		conns:   make(map[AgentID]*Session),
		players: make(map[string]*Session),
		gens:    make(map[string]uint64),
	}
}

// OnComponentCreate implements module.ComponentMgr. The registry owns no
// component-specific resources; server lifecycle is driven through the
// SessionMgr callbacks and Shutdown.
func (r *SessionRegistry) OnComponentCreate(_ context.Context, _ ComponentID) {}

// OnComponentError implements module.ComponentMgr.
func (r *SessionRegistry) OnComponentError(_ context.Context, _ error) {}

// ServeHandler implements SessionHandler by forwarding decoded business
// messages to the configured OnMessage hook (typically routing them into the
// module event loop, mirroring a real game manager).
func (r *SessionRegistry) ServeHandler(a Agent, msgID ProtoTypeID, body []byte) {
	if r.OnMessage != nil {
		r.OnMessage(a, msgID, body)
	}
}

// ServeRpc implements SessionHandler.
func (r *SessionRegistry) ServeRpc(a Agent, msgID ProtoTypeID, body []byte) {
	if r.OnRpc != nil {
		r.OnRpc(a, msgID, body)
	}
}

// OnLinkerConnected implements SessionMgr. It is invoked by the module event
// loop for every EVENT_TCP_ACCEPTED / EVENT_TCP_CONNECTED.
func (r *SessionRegistry) OnLinkerConnected(_ AgentID, a Agent) {
	r.Connect(a)
}

// OnLinkerClosed implements SessionMgr. It is invoked by the module event
// loop for every EVENT_TCP_CLOSED. The transport connection carries the
// winning close source, which is translated into the offline reason.
func (r *SessionRegistry) OnLinkerClosed(id AgentID, a Agent, _ error) {
	reason := OfflineReasonPeerClose
	if tc, ok := a.(*TcpConn); ok {
		reason = OfflineFromCloseReason(tc.CloseReason())
	}
	r.Offline(id, reason)
}

// Connect registers a connection session. Calling it twice for the same AgentID
// returns the existing session. During/after Shutdown the connection is closed
// and no session is registered.
func (r *SessionRegistry) Connect(a Agent) *Session {
	if a == nil {
		return nil
	}
	if atomic.LoadInt32(&r.shutting) != 0 {
		if c, ok := a.(interface{ Close() }); ok {
			c.Close()
		}
		return nil
	}

	id := a.GetID()
	s := &Session{
		ID:    id,
		Agent: a,
	}

	r.mu.Lock()
	if existing, ok := r.conns[id]; ok {
		r.mu.Unlock()
		return existing
	}
	r.conns[id] = s
	r.mu.Unlock()

	atomic.AddInt64(&r.onlineConns, 1)
	atomic.AddInt64(&r.connTotal, 1)

	if r.OnConnect != nil {
		r.OnConnect(s)
	}
	return s
}

// BindPlayer associates a registered connection with a stable player key and
// opens a new generation for that key. If the player already has a current
// session (fast reconnect before the old connection's close arrives), the old
// session is superseded: its eventual close will be fenced.
//
// Returns nil if the connection is unknown or already terminal.
func (r *SessionRegistry) BindPlayer(a Agent, key string) *Session {
	if a == nil || key == "" {
		return nil
	}
	id := a.GetID()

	r.mu.Lock()
	s, ok := r.conns[id]
	if !ok || atomic.LoadInt32(&s.state) != 0 {
		r.mu.Unlock()
		return nil
	}
	r.gens[key]++
	s.Key = key
	s.Generation = r.gens[key]
	r.players[key] = s
	r.mu.Unlock()

	atomic.AddInt64(&r.playerBinds, 1)

	if r.OnPlayerOnline != nil {
		r.OnPlayerOnline(s)
	}
	return s
}

// Offline is the idempotent lifecycle convergence point. It returns true when
// this call performed the terminal transition (the first winning source),
// false when the session was already gone/terminal and the duplicate was
// suppressed.
//
// For a player-keyed session that is no longer the current generation, the
// transition is recorded but the player offline hook is suppressed and the
// current session is untouched.
func (r *SessionRegistry) Offline(id AgentID, reason OfflineReason) bool {
	r.mu.Lock()
	s, ok := r.conns[id]
	if !ok {
		r.mu.Unlock()
		atomic.AddInt64(&r.dupSuppressed, 1)
		return false
	}

	if !atomic.CompareAndSwapInt32(&s.state, 0, 1) {
		r.mu.Unlock()
		atomic.AddInt64(&r.dupSuppressed, 1)
		return false
	}
	atomic.StoreInt32(&s.reason, int32(reason))
	delete(r.conns, id)
	atomic.AddInt64(&r.onlineConns, -1)

	stale := false
	if s.Key != "" {
		if current := r.players[s.Key]; current == s {
			delete(r.players, s.Key)
		} else {
			// A newer reconnect generation owns the player now.
			stale = true
		}
	}

	hookOffline := r.OnOffline
	hookStale := r.OnStaleClose
	r.mu.Unlock()

	if stale {
		atomic.AddInt64(&r.staleFenced, 1)
		if hookStale != nil {
			hookStale(s)
		}
		return true
	}

	atomic.AddInt64(&r.offlineFired, 1)
	if hookOffline != nil {
		hookOffline(s, reason)
	}
	return true
}

// Shutdown is the server-shutdown source: it flips the registration gate and
// terminates every active session exactly once with
// OfflineReasonServerShutdown. New Connect calls after Shutdown are rejected.
func (r *SessionRegistry) Shutdown() int {
	atomic.StoreInt32(&r.shutting, 1)

	r.mu.RLock()
	sessions := make([]*Session, 0, len(r.conns))
	for _, s := range r.conns {
		sessions = append(sessions, s)
	}
	r.mu.RUnlock()

	for _, s := range sessions {
		r.Offline(s.ID, OfflineReasonServerShutdown)
	}
	return len(sessions)
}

// Shutting reports whether Shutdown has been called.
func (r *SessionRegistry) Shutting() bool {
	return atomic.LoadInt32(&r.shutting) != 0
}

// ConnCount is the number of active connection sessions.
func (r *SessionRegistry) ConnCount() int64 {
	return atomic.LoadInt64(&r.onlineConns)
}

// PlayerCount is the number of player keys with a current session.
func (r *SessionRegistry) PlayerCount() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.players)
}

// TotalConnects returns the number of sessions ever registered.
func (r *SessionRegistry) TotalConnects() int64 {
	return atomic.LoadInt64(&r.connTotal)
}

// PlayerBinds returns the number of player generations bound.
func (r *SessionRegistry) PlayerBinds() int64 {
	return atomic.LoadInt64(&r.playerBinds)
}

// OfflineCallbacks returns the number of delivered OnOffline callbacks.
func (r *SessionRegistry) OfflineCallbacks() int64 {
	return atomic.LoadInt64(&r.offlineFired)
}

// StaleFenced returns the number of late closes suppressed by generation.
func (r *SessionRegistry) StaleFenced() int64 {
	return atomic.LoadInt64(&r.staleFenced)
}

// DuplicateSuppressed returns the number of redundant Offline calls ignored.
func (r *SessionRegistry) DuplicateSuppressed() int64 {
	return atomic.LoadInt64(&r.dupSuppressed)
}

// PlayerSession returns the current session for a player key.
func (r *SessionRegistry) PlayerSession(key string) (*Session, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	s, ok := r.players[key]
	return s, ok
}

// HasConn reports whether a connection session is still active.
func (r *SessionRegistry) HasConn(id AgentID) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.conns[id]
	return ok
}

// ActiveSessions returns a snapshot of all active connection sessions.
func (r *SessionRegistry) ActiveSessions() []*Session {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*Session, 0, len(r.conns))
	for _, s := range r.conns {
		out = append(out, s)
	}
	return out
}
