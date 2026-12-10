package connector

import (
	"errors"
	"sync"
)

// SessionMap keeps the live agents of a connector.
//
// Consistency guarantees (safe for concurrent use):
//   - the session counter never goes negative: it is incremented exactly once
//     per stored session id and decremented exactly once when that stored
//     agent is removed;
//   - DelSession is idempotent per agent, so duplicated close paths
//     (heartbeat timeout vs. kick vs. shutdown) cannot corrupt the counter;
//   - a player (userId) maps to at most one agent: BindUser replaces any
//     previous binding and reports the evicted agent so the caller can
//     terminate the stale connection.
type SessionMap struct {
	mu       sync.RWMutex
	sessions map[int64]Agent // sessionId -> Agent
	users    map[int64]Agent // userId -> Agent
	counter  int32
}

func (s *SessionMap) lazyInit() {
	if s.sessions == nil {
		s.sessions = make(map[int64]Agent)
	}
	if s.users == nil {
		s.users = make(map[int64]Agent)
	}
}

// AddSession stores the agent under its session id. If the id was already
// present the previous entry is replaced and the counter is left unchanged.
func (s *SessionMap) AddSession(a Agent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lazyInit()
	id := a.GetSession().GetSessionId()
	if _, ok := s.sessions[id]; !ok {
		s.counter++
	}
	s.sessions[id] = a
}

// DelSession removes the agent. It only affects the counter when the stored
// agent is exactly this one, so calling it twice (or after a replacement)
// never drives the counter negative.
func (s *SessionMap) DelSession(a Agent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions == nil {
		return
	}
	id := a.GetSession().GetSessionId()
	if cur, ok := s.sessions[id]; ok && cur == a {
		delete(s.sessions, id)
		s.counter--
	}
	// drop the player mapping too if it still points at this agent
	if uid := a.GetSession().GetUserId(); uid != 0 {
		if cur, ok := s.users[uid]; ok && cur == a {
			delete(s.users, uid)
		}
	}
}

// BindUser associates userId with the agent. If another agent already holds
// this userId it is evicted from the user index and returned so the caller
// can kick it; the new agent takes over the player session.
func (s *SessionMap) BindUser(userId int64, a Agent) (old Agent, replaced bool) {
	if userId == 0 {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lazyInit()
	if cur, ok := s.users[userId]; ok {
		if cur == a {
			return nil, false
		}
		old = cur
		replaced = true
	}
	s.users[userId] = a
	return old, replaced
}

// UnbindUser drops the userId mapping only if it still belongs to this agent.
func (s *SessionMap) UnbindUser(userId int64, a Agent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.users == nil {
		return
	}
	if cur, ok := s.users[userId]; ok && cur == a {
		delete(s.users, userId)
	}
}

func (s *SessionMap) GetAgent(sessionId int64) (Agent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a, ok := s.sessions[sessionId]
	if !ok || a == nil {
		return nil, errors.New("No Sesssion found")
	}
	return a, nil
}

// GetAgentByUserId returns the agent currently holding the player session.
func (s *SessionMap) GetAgentByUserId(userId int64) (Agent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a, ok := s.users[userId]
	if !ok || a == nil {
		return nil, errors.New("No Sesssion found")
	}
	return a, nil
}

func (s *SessionMap) Range(f func(k, v interface{}) bool) {
	s.mu.RLock()
	agents := make([]Agent, 0, len(s.sessions))
	for id, a := range s.sessions {
		agents = append(agents, a)
		_ = id
	}
	s.mu.RUnlock()
	for _, a := range agents {
		if !f(a.GetSession().GetSessionId(), a) {
			return
		}
	}
}

func (s *SessionMap) GetSessionCount() int32 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.counter
}
