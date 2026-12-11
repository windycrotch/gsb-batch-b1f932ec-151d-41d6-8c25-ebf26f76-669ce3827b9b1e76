package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// ---------- 测试替身 ----------

// fakeStorage 为每次存储记录内容，并根据内容长度返回地址，便于判断串台。
type fakeStorage struct {
	mu       sync.Mutex
	calls    int
	contents [][]byte
	delay    time.Duration
}

func (f *fakeStorage) StoreAudio(audio []byte) (string, error) {
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	f.mu.Lock()
	f.calls++
	f.contents = append(f.contents, append([]byte(nil), audio...))
	f.mu.Unlock()
	return fmt.Sprintf("fake://audio/%d", len(audio)), nil
}

func (f *fakeStorage) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeStorage) snapshot() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]byte, len(f.contents))
	copy(out, f.contents)
	return out
}

// fakeSTT 以音频字节本身作为转写文本，可精确验证归属与顺序。
type fakeSTT struct {
	delay time.Duration
}

func (f *fakeSTT) Recognize(audio []byte, audioURL string) (string, error) {
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	return string(audio), nil
}

type fakeTTS struct{}

func (f *fakeTTS) Synthesize(text string) ([]byte, error) { return []byte("tts:" + text), nil }

func testServices(sttDelay, storeDelay time.Duration) (services, *fakeStorage) {
	st := &fakeStorage{delay: storeDelay}
	return services{stt: &fakeSTT{delay: sttDelay}, tts: &fakeTTS{}, storage: st}, st
}

// ---------- 测试服务器 / 客户端 ----------

type testServer struct {
	srv  *Server
	http *httptest.Server
	mu   sync.Mutex
	cls  []*Client
}

func newTestServer(t *testing.T, svc services) *testServer {
	t.Helper()
	s := NewServer().WithServices(svc)
	mux := http.NewServeMux()
	s.SetupRoutes(mux)
	return &testServer{srv: s, http: httptest.NewServer(mux)}
}

// close 关闭客户端、HTTP 服务与 Server（幂等，可在 defer 中安全使用）。
func (ts *testServer) close(t *testing.T) {
	t.Helper()
	ts.mu.Lock()
	cls := ts.cls
	ts.cls = nil
	ts.mu.Unlock()
	for _, c := range cls {
		c.close()
	}
	ts.http.Close()
	ts.srv.Shutdown(200 * time.Millisecond)
}

func (ts *testServer) dial(t *testing.T) *Client {
	t.Helper()
	url := "ws" + ts.http.URL[len("http"):] + "/ws"
	conn, resp, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	resp.Body.Close()
	c := &Client{t: t, conn: conn}
	ts.mu.Lock()
	ts.cls = append(ts.cls, c)
	ts.mu.Unlock()
	return c
}

type Client struct {
	t    *testing.T
	conn *websocket.Conn

	mu     sync.Mutex
	closed bool
}

type wsMsg map[string]interface{}

func (c *Client) send(v interface{}) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	return c.conn.WriteJSON(v)
}

func (c *Client) sendBin(data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	return c.conn.WriteMessage(websocket.BinaryMessage, data)
}

func (c *Client) startSession(sid string) {
	_ = c.send(map[string]interface{}{"type": "audio_start", "session_id": sid})
}
func (c *Client) routeTo(sid string) {
	_ = c.send(map[string]interface{}{"type": "audio_metadata", "session_id": sid})
}
func (c *Client) endSession(sid string) {
	_ = c.send(map[string]interface{}{"type": "audio_end", "session_id": sid})
}
func (c *Client) appendBytes(b []byte) { _ = c.sendBin(b) }

// readOne 读取一条消息（带超时）。
func (c *Client) readOne(timeout time.Duration) (wsMsg, bool) {
	_ = c.conn.SetReadDeadline(time.Now().Add(timeout))
	_, data, err := c.conn.ReadMessage()
	if err != nil {
		return nil, false
	}
	var m wsMsg
	if err := json.Unmarshal(data, &m); err != nil {
		c.t.Errorf("unmarshal: %v", err)
		return nil, false
	}
	return m, true
}

// waitFor 持续读取直到 predicate 命中或超时；返回期间读到的所有消息。
func (c *Client) waitFor(pred func(wsMsg) bool, timeout time.Duration) ([]wsMsg, bool) {
	var collected []wsMsg
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		m, ok := c.readOne(time.Until(deadline))
		if !ok {
			return collected, false
		}
		collected = append(collected, m)
		if pred(m) {
			return collected, true
		}
	}
	return collected, false
}

func (c *Client) waitComplete(sid string, timeout time.Duration) ([]wsMsg, bool) {
	return c.waitFor(func(m wsMsg) bool {
		return m["type"] == "recognition_complete" && m["session_id"] == sid
	}, timeout)
}

// expectNoMessage 断言在 grace 期间没有新消息到达。
func (c *Client) expectNoMessage(grace time.Duration) wsMsg {
	_ = c.conn.SetReadDeadline(time.Now().Add(grace))
	_, data, err := c.conn.ReadMessage()
	if err != nil {
		return nil
	}
	var m wsMsg
	_ = json.Unmarshal(data, &m)
	return m
}

func (c *Client) close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.mu.Unlock()
	_ = c.conn.Close()
}

// ---------- A1 / A8：会话隔离 ----------

// TestSessionIsolation：同一连接上先后开始的两个会话，各自拿到自己的文本与音频地址。
func TestSessionIsolation(t *testing.T) {
	svc, _ := testServices(0, 0)
	ts := newTestServer(t, svc)
	defer ts.close(t)

	cl := ts.dial(t)

	// A 开始 -> 追加；B 在 A 未结束时开始 -> 追加（旧实现会让 B 顶掉 A）
	cl.startSession("A")
	cl.appendBytes([]byte("audio-of-A"))
	cl.startSession("B")
	cl.appendBytes([]byte("audio-of-B"))

	// 先结束 A，再结束 B
	cl.endSession("A")
	cl.endSession("B")

	var all []wsMsg
	seen := map[string]bool{}
	deadline := time.Now().Add(2 * time.Second)
	for len(seen) < 2 && time.Now().Before(deadline) {
		m, ok := cl.readOne(time.Until(deadline))
		if !ok {
			break
		}
		all = append(all, m)
		if m["type"] == "recognition_complete" {
			seen[string(m["session_id"].(string))] = true
		}
	}
	if !seen["A"] || !seen["B"] {
		t.Fatalf("sessions A and B must both complete; got %v", all)
	}

	for _, m := range all {
		switch m["type"] {
		case "recognition_complete":
			sid, _ := m["session_id"].(string)
			if want := "audio-of-" + sid; m["text"] != want {
				t.Errorf("session %s got text %q, want %q", sid, m["text"], want)
			}
		case "audio_stored":
			sid, _ := m["session_id"].(string)
			want := fmt.Sprintf("fake://audio/%d", len("audio-of-"+sid))
			if m["audio_url"] != want {
				t.Errorf("session %s got audio_url %v, want %s", sid, m["audio_url"], want)
			}
		}
	}
}

// TestSessionIsolationInterleavedAudio：交错追加时音频不串台。
func TestSessionIsolationInterleavedAudio(t *testing.T) {
	svc, _ := testServices(0, 0)
	ts := newTestServer(t, svc)
	defer ts.close(t)

	cl := ts.dial(t)

	cl.startSession("X")
	cl.appendBytes([]byte("x1"))
	cl.startSession("Y")
	cl.appendBytes([]byte("y1"))
	cl.routeTo("Y")
	cl.appendBytes([]byte("y2"))
	cl.routeTo("X")
	cl.appendBytes([]byte("x2"))

	cl.endSession("X")
	cl.endSession("Y")

	results := map[string]string{}
	deadline := time.Now().Add(2 * time.Second)
	for len(results) < 2 && time.Now().Before(deadline) {
		m, ok := cl.readOne(time.Until(deadline))
		if !ok {
			break
		}
		if m["type"] == "recognition_complete" {
			results[string(m["session_id"].(string))] = m["text"].(string)
		}
	}
	if results["X"] != "x1x2" {
		t.Errorf("session X text = %q, want x1x2", results["X"])
	}
	if results["Y"] != "y1y2" {
		t.Errorf("session Y text = %q, want y1y2", results["Y"])
	}
}

// ---------- A2：幂等 ----------

// TestDuplicateStartEndIdempotent：重复 start 不丢音频、不重置；重复 end 不二次存储/二次完成消息。
func TestDuplicateStartEndIdempotent(t *testing.T) {
	svc, store := testServices(0, 0)
	ts := newTestServer(t, svc)
	defer ts.close(t)

	cl := ts.dial(t)

	cl.startSession("S")
	cl.appendBytes([]byte("payload"))
	cl.startSession("S") // 重复开始
	cl.appendBytes([]byte("-more"))
	cl.endSession("S")
	cl.endSession("S") // 重复结束
	cl.endSession("S") // 第三次结束

	msgs, ok := cl.waitComplete("S", 2*time.Second)
	if !ok {
		t.Fatalf("session S never completed")
	}
	// 给重复结束一个可能产生消息的窗口
	if extra := cl.expectNoMessage(100 * time.Millisecond); extra != nil && extra["type"] == "recognition_complete" {
		t.Fatalf("duplicate end produced a second recognition_complete: %v", extra)
	}

	var complete, stored int
	for _, m := range msgs {
		switch m["type"] {
		case "recognition_complete":
			complete++
			if m["text"] != "payload-more" {
				t.Errorf("text = %v, want payload-more (duplicate start must not reset audio)", m["text"])
			}
		case "audio_stored":
			stored++
		}
	}
	if complete != 1 {
		t.Errorf("recognition_complete = %d, want 1", complete)
	}
	if stored != 1 {
		t.Errorf("audio_stored = %d, want 1", stored)
	}
	if got := store.count(); got != 1 {
		t.Errorf("StoreAudio calls = %d, want 1", got)
	}
	if got := store.snapshot(); len(got) != 1 || string(got[0]) != "payload-more" {
		t.Errorf("stored audio = %q, want payload-more", got)
	}
}

// TestEndBeforeStartIgnored：未知会话的结束信号被安静忽略，不触发存储、不产生消息。
func TestEndBeforeStartIgnored(t *testing.T) {
	svc, store := testServices(0, 0)
	ts := newTestServer(t, svc)
	defer ts.close(t)

	cl := ts.dial(t)
	cl.endSession("nope")
	if m := cl.expectNoMessage(150 * time.Millisecond); m != nil {
		t.Errorf("unknown end produced a message: %v", m)
	}
	if store.count() != 0 {
		t.Errorf("StoreAudio calls = %d, want 0", store.count())
	}
}

// TestTwoFinishedSessionsDoNotStealAudio：先结束的会话不会拿到后开会话的音频（H1 直接复现）。
func TestTwoFinishedSessionsDoNotStealAudio(t *testing.T) {
	svc, store := testServices(0, 0)
	ts := newTestServer(t, svc)
	defer ts.close(t)

	cl := ts.dial(t)
	// 两个会话各追加完全不同的音频；A 先结束
	cl.startSession("A")
	cl.appendBytes([]byte("AAAA"))
	cl.startSession("B")
	cl.appendBytes([]byte("BBBB"))
	cl.endSession("A")
	cl.endSession("B")

	got := map[string]string{}
	deadline := time.Now().Add(2 * time.Second)
	for len(got) < 2 && time.Now().Before(deadline) {
		m, ok := cl.readOne(time.Until(deadline))
		if !ok {
			break
		}
		if m["type"] == "recognition_complete" {
			got[string(m["session_id"].(string))] = m["text"].(string)
		}
	}
	if got["A"] != "AAAA" || got["B"] != "BBBB" {
		t.Errorf("cross-talk: got %v, want A=AAAA B=BBBB", got)
	}
	// 存储中也必须是两份各自独立的音频
	snapshot := store.snapshot()
	if len(snapshot) != 2 {
		t.Fatalf("StoreAudio calls = %d, want 2", len(snapshot))
	}
	content := string(snapshot[0]) + "|" + string(snapshot[1])
	if content != "AAAA|BBBB" && content != "BBBB|AAAA" {
		t.Errorf("stored audio = %q, want exactly AAAA and BBBB", content)
	}
}

// TestLateFrameAfterEndNotRoutedToOtherSession：一个会话结束后，迟到帧不得落到别的活跃会话。
func TestLateFrameAfterEndNotRoutedToOtherSession(t *testing.T) {
	svc, store := testServices(0, 0)
	ts := newTestServer(t, svc)
	defer ts.close(t)

	cl := ts.dial(t)
	cl.startSession("P")
	cl.appendBytes([]byte("P-audio"))
	cl.startSession("Q")
	cl.appendBytes([]byte("Q-audio"))

	// 结束 Q 后，又发送一段无归属的二进制帧
	cl.endSession("Q")
	cl.appendBytes([]byte("STRAY"))
	cl.endSession("P")

	got := map[string]string{}
	deadline := time.Now().Add(2 * time.Second)
	for len(got) < 2 && time.Now().Before(deadline) {
		m, ok := cl.readOne(time.Until(deadline))
		if !ok {
			break
		}
		if m["type"] == "recognition_complete" {
			got[string(m["session_id"].(string))] = m["text"].(string)
		}
	}
	if got["P"] != "P-audio" {
		t.Errorf("session P text = %q, want P-audio (stray frame must not be misrouted)", got["P"])
	}
	if got["Q"] != "Q-audio" {
		t.Errorf("session Q text = %q, want Q-audio", got["Q"])
	}
	for _, c := range store.snapshot() {
		if string(c) == "STRAY" {
			t.Errorf("stray audio was stored, want it dropped")
		}
	}
}

// ---------- A3：追加延迟 ----------

// TestAppendLatencyP95：200 段追加的 P95 <= 20ms。
func TestAppendLatencyP95(t *testing.T) {
	sm := NewSessionManager()
	if _, err := sm.StartSession("bench"); err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, 1024)
	const n = 200
	durations := make([]time.Duration, 0, n)
	for i := 0; i < n; i++ {
		start := time.Now()
		if err := sm.AppendAudioData("bench", payload); err != nil {
			t.Fatal(err)
		}
		durations = append(durations, time.Since(start))
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	p95 := durations[(n*95)/100]
	if p95 > 20*time.Millisecond {
		t.Errorf("P95 append latency = %v, want <= 20ms", p95)
	}
	t.Logf("P95 append latency = %v", p95)
}

func BenchmarkAppend(b *testing.B) {
	sm := NewSessionManager()
	_, _ = sm.StartSession("bench")
	payload := make([]byte, 1024)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = sm.AppendAudioData("bench", payload)
	}
}

// ---------- A4：20 会话并发 ----------

// TestConcurrentSessions：20 个连接各自一个会话，同时结束；3 秒内全部完成且无串台。
func TestConcurrentSessions(t *testing.T) {
	svc, _ := testServices(2*time.Millisecond, 2*time.Millisecond)
	ts := newTestServer(t, svc)
	defer ts.close(t)

	const sessions = 20
	var wg sync.WaitGroup
	errCh := make(chan error, sessions)
	start := time.Now()

	for i := 0; i < sessions; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cl := ts.dial(t)
			sid := fmt.Sprintf("sess-%d", i)
			cl.startSession(sid)
			cl.appendBytes([]byte(sid))
			cl.endSession(sid)

			msgs, ok := cl.waitComplete(sid, 3*time.Second)
			if !ok {
				errCh <- fmt.Errorf("session %s missing recognition_complete", sid)
				return
			}
			for _, m := range msgs {
				s, _ := m["session_id"].(string)
				switch m["type"] {
				case "recognition_complete", "audio_stored":
					if s != sid {
						errCh <- fmt.Errorf("session %s received foreign %s for %s", sid, m["type"], s)
						return
					}
				}
				if m["type"] == "recognition_complete" && m["text"] != sid {
					errCh <- fmt.Errorf("session %s text = %v, want %s", sid, m["text"], sid)
					return
				}
			}
		}(i)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("20 concurrent sessions took %v, want <= 3s", elapsed)
	}
}

// TestConcurrentSessionsSameConnection：同一连接上 20 会话交错录音，音频不串台。
func TestConcurrentSessionsSameConnection(t *testing.T) {
	svc, _ := testServices(2*time.Millisecond, 2*time.Millisecond)
	ts := newTestServer(t, svc)
	defer ts.close(t)

	cl := ts.dial(t)
	const n = 20
	for i := 0; i < n; i++ {
		cl.startSession(fmt.Sprintf("c-%d", i))
	}
	for round := 0; round < 5; round++ {
		for i := 0; i < n; i++ {
			sid := fmt.Sprintf("c-%d", i)
			cl.routeTo(sid)
			cl.appendBytes([]byte(sid))
		}
	}
	for i := 0; i < n; i++ {
		cl.endSession(fmt.Sprintf("c-%d", i))
	}

	results := map[string]string{}
	deadline := time.Now().Add(3 * time.Second)
	for len(results) < n && time.Now().Before(deadline) {
		m, ok := cl.readOne(time.Until(deadline))
		if !ok {
			break
		}
		if m["type"] == "recognition_complete" {
			results[string(m["session_id"].(string))] = m["text"].(string)
		}
	}
	for i := 0; i < n; i++ {
		sid := fmt.Sprintf("c-%d", i)
		want := sid + sid + sid + sid + sid
		if results[sid] != want {
			t.Errorf("session %s text = %q, want %q", sid, results[sid], want)
		}
	}
}

// ---------- A5：内存 ----------

// TestMemoryGrowthBounded：20 会话 × 200 段 4KB 音频期间堆增长 <= 64MB。
func TestMemoryGrowthBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("skip memory test in -short")
	}
	svc, _ := testServices(0, 0)
	ts := newTestServer(t, svc)
	defer ts.close(t)

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	for i := 0; i < 20; i++ {
		cl := ts.dial(t)
		cl.startSession(fmt.Sprintf("m-%d", i))
		chunk := make([]byte, 4096)
		for j := 0; j < 200; j++ {
			cl.appendBytes(chunk)
		}
	}
	runtime.GC()
	runtime.ReadMemStats(&after)

	growth := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	if growth > 64*1024*1024 {
		t.Errorf("heap growth = %d bytes, want <= 64MB", growth)
	}
	t.Logf("heap growth = %d bytes", growth)
}

// ---------- A6 / A7：关停与断开 ----------

// blockingStorage 阻塞到 release 关闭，用于制造“在途任务”。
type blockingStorage struct {
	release chan struct{}
	calls   int32
}

func newBlockingStorage() *blockingStorage {
	return &blockingStorage{release: make(chan struct{})}
}

func (b *blockingStorage) StoreAudio(audio []byte) (string, error) {
	atomic.AddInt32(&b.calls, 1)
	<-b.release
	return "fake://blocked", nil
}

func (b *blockingStorage) waitInvoked(t *testing.T, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for atomic.LoadInt32(&b.calls) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if atomic.LoadInt32(&b.calls) == 0 {
		t.Fatalf("storage was never invoked")
	}
}

// TestShutdownDoesNotWriteAfterClose：关停在途任务超时后关闭连接，之后不再写任何消息。
func TestShutdownDoesNotWriteAfterClose(t *testing.T) {
	bs := newBlockingStorage()
	svc := services{stt: &fakeSTT{}, tts: &fakeTTS{}, storage: bs}
	ts := newTestServer(t, svc)

	cl := ts.dial(t)
	cl.startSession("slow")
	cl.appendBytes([]byte("slow-audio"))
	cl.endSession("slow")
	bs.waitInvoked(t, 2*time.Second)

	// 关停超时短于存储阻塞时间，触发强制收敛
	start := time.Now()
	ts.srv.Shutdown(150 * time.Millisecond)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("shutdown took %v, want <= 2s", elapsed)
	}

	close(bs.release)

	// 连接应已被关闭；之后不应再收到任何消息
	cl.conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if _, _, err := cl.conn.ReadMessage(); err == nil {
		t.Errorf("received a message after shutdown closed the connection")
	}
	ts.http.Close()
}

// TestShutdownDrainsInFlight：在 5 秒排空窗口内能完成的任务正常送达，关停及时返回。
func TestShutdownDrainsInFlight(t *testing.T) {
	svc, store := testServices(30*time.Millisecond, 30*time.Millisecond)
	ts := newTestServer(t, svc)
	defer ts.http.Close()

	cl := ts.dial(t)
	cl.startSession("drain")
	cl.appendBytes([]byte("drain-audio"))
	cl.endSession("drain")

	time.Sleep(5 * time.Millisecond) // 让任务启动

	start := time.Now()
	ts.srv.Shutdown(5 * time.Second)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("shutdown drain took %v, want fast", elapsed)
	}
	if store.count() != 1 {
		t.Errorf("in-flight task was not drained: StoreAudio calls = %d, want 1", store.count())
	}
}

// TestConnectionCloseCancelsTasks：连接断开后未完成任务收敛，任务计数归零。
func TestConnectionCloseCancelsTasks(t *testing.T) {
	bs := newBlockingStorage()
	svc := services{stt: &fakeSTT{}, tts: &fakeTTS{}, storage: bs}
	ts := newTestServer(t, svc)
	defer ts.http.Close()

	cl := ts.dial(t)
	cl.startSession("drop")
	cl.appendBytes([]byte("drop-audio"))
	cl.endSession("drop")
	bs.waitInvoked(t, 2*time.Second)

	cl.close() // 模拟关闭标签页
	close(bs.release)

	// 任务应被取消并收敛
	done := make(chan struct{})
	go func() { ts.srv.WaitTasks(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("tasks did not converge after connection close")
	}
}

// TestShutdownRejectsNewSessions：关停过程中新的 audio_start 被拒绝，不进入存储。
func TestShutdownRejectsNewSessions(t *testing.T) {
	svc, store := testServices(0, 0)
	ts := newTestServer(t, svc)
	defer ts.http.Close()

	cl := ts.dial(t)
	defer cl.close()

	go ts.srv.Shutdown(200 * time.Millisecond)
	time.Sleep(30 * time.Millisecond) // 确保进入 draining

	cl.startSession("late")
	cl.appendBytes([]byte("late-audio"))
	cl.endSession("late")
	time.Sleep(150 * time.Millisecond)

	if store.count() != 0 {
		t.Errorf("shutdown should reject new sessions; StoreAudio calls = %d", store.count())
	}
}

// ---------- 端口/连接级顺序保证 ----------

// TestStrictOrderWithinSession：同一会话内开始、追加、结束必须严格有序，结束后的数据被丢弃。
func TestStrictOrderWithinSession(t *testing.T) {
	svc, store := testServices(0, 0)
	ts := newTestServer(t, svc)
	defer ts.close(t)

	cl := ts.dial(t)
	cl.startSession("order")
	for i := 0; i < 10; i++ {
		cl.appendBytes([]byte(fmt.Sprintf("%d,", i)))
	}
	cl.endSession("order")
	// 结束之后再来一段数据（应无会话可归属而被丢弃）
	cl.appendBytes([]byte("late"))

	msgs, ok := cl.waitComplete("order", 2*time.Second)
	if !ok {
		t.Fatal("session order never completed")
	}
	want := ""
	for i := 0; i < 10; i++ {
		want += fmt.Sprintf("%d,", i)
	}
	for _, m := range msgs {
		if m["type"] == "recognition_complete" && m["text"] != want {
			t.Errorf("text = %q, want %q", m["text"], want)
		}
	}
	if got := store.snapshot(); len(got) != 1 || string(got[0]) != want {
		t.Errorf("stored = %q, want %q", got, want)
	}
}
