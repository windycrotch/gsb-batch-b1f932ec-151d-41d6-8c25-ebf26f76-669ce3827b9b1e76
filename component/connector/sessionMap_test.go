package connector

import (
	"net"
	"sync"
	"testing"

	"github.com/kudoochui/kudos/rpc"
)

type fakeAgent struct {
	session *rpc.Session
	kicked  int32
	closed  int32
	mu      sync.Mutex
}

func newFakeAgent(userId int64) *fakeAgent {
	s := rpc.NewSession("test")
	s.SetUserId(userId)
	return &fakeAgent{session: s}
}

func (f *fakeAgent) Write(data *[]byte)          {}
func (f *fakeAgent) LocalAddr() net.Addr         { return nil }
func (f *fakeAgent) RemoteAddr() net.Addr        { return nil }
func (f *fakeAgent) Close()                      { f.mu.Lock(); f.closed++; f.mu.Unlock() }
func (f *fakeAgent) UserData() interface{}       { return nil }
func (f *fakeAgent) SetUserData(data interface{}) {}
func (f *fakeAgent) GetSession() *rpc.Session    { return f.session }
func (f *fakeAgent) PushMessage(uint32, []byte)  {}
func (f *fakeAgent) KickMessage(string)          { f.mu.Lock(); f.kicked++; f.mu.Unlock() }

func TestSessionMapCounterConsistency(t *testing.T) {
	m := &SessionMap{}

	a := newFakeAgent(0)
	m.AddSession(a)
	m.AddSession(a) // duplicate add of the same session id must not inflate the counter
	if got := m.GetSessionCount(); got != 1 {
		t.Fatalf("count after adds = %d, want 1", got)
	}

	m.DelSession(a)
	m.DelSession(a) // duplicated close paths must not drive the counter negative
	if got := m.GetSessionCount(); got != 0 {
		t.Fatalf("count after double delete = %d, want 0", got)
	}
}

func TestSessionMapConcurrentNoNegative(t *testing.T) {
	m := &SessionMap{}
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				a := newFakeAgent(0)
				m.AddSession(a)
				m.DelSession(a)
				m.DelSession(a)
			}
		}()
	}
	wg.Wait()
	if got := m.GetSessionCount(); got != 0 {
		t.Fatalf("count = %d, want 0", got)
	}
}

func TestSessionMapBindUserReplace(t *testing.T) {
	m := &SessionMap{}

	old := newFakeAgent(1001)
	m.AddSession(old)
	if _, replaced := m.BindUser(1001, old); replaced {
		t.Fatal("first bind must not report a replacement")
	}

	// the same player reconnects on a new connection
	na := newFakeAgent(1001)
	m.AddSession(na)
	evicted, replaced := m.BindUser(1001, na)
	if !replaced || evicted != old {
		t.Fatal("re-bind must evict the stale agent")
	}

	// the stale connection closes afterwards: the new binding must survive
	m.DelSession(old)
	cur, err := m.GetAgentByUserId(1001)
	if err != nil || cur != na {
		t.Fatal("user mapping must point to the new agent after the stale one leaves")
	}
	if got := m.GetSessionCount(); got != 1 {
		t.Fatalf("count = %d, want 1", got)
	}

	m.DelSession(na)
	if got := m.GetSessionCount(); got != 0 {
		t.Fatalf("count = %d, want 0", got)
	}
	if _, err := m.GetAgentByUserId(1001); err == nil {
		t.Fatal("user mapping must be removed with the last connection")
	}
}
