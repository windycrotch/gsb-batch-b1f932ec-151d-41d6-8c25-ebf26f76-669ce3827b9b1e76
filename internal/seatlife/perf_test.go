//go:build seatperf

package seatlife_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"game-server/internal/server/domain"

	"github.com/gorilla/websocket"
)

// This file contains the A7/A8 load harnesses. It is excluded from the
// default `go test ./...` run (build tag seatperf) because it runs for
// tens of seconds / five minutes. Run manually:
//
//	go test -tags seatperf -run TestPerf_BroadcastLatency -v ./internal/seatlife/
//	SEATLOAD_URL=http://127.0.0.1:18080 SEAT_SOAK_SECONDS=300 \
//	  go test -tags seatperf -run TestPerf_MemorySoak -v ./internal/seatlife/

const latencyRingCap = 500000

func loadBaseURL(t *testing.T) string {
	t.Helper()
	if u := os.Getenv("SEATLOAD_URL"); u != "" {
		return strings.TrimRight(u, "/")
	}
	e := newEnv(t)
	return e.server.URL
}

func createPerfRoom(t *testing.T, baseURL string) string {
	t.Helper()
	resp, err := http.Post(baseURL+"/create-room", "application/json",
		strings.NewReader(`{"name":"perf","max-players":0}`))
	if err != nil {
		t.Fatalf("create perf room: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var ar struct {
		Success bool `json:"success"`
		Data    struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &ar); err != nil {
		t.Fatalf("decode perf room: %v body=%s", err, raw)
	}
	if ar.Data.ID == "" {
		t.Fatalf("empty room id in %s", raw)
	}
	return ar.Data.ID
}

// latencyCollector records one latency sample per delivered move broadcast:
// the interval from the server's event Timestamp (set at ingress, just
// before fan-out) to the client read. Samples live in a fixed-size ring so a
// 5-minute soak cannot grow the driver's memory.
type latencyCollector struct {
	mu     sync.Mutex
	ring   []int64
	head   int
	filled int
	count  atomic.Int64
	sumNS  atomic.Int64
}

func newLatencyCollector() *latencyCollector {
	return &latencyCollector{ring: make([]int64, latencyRingCap)}
}

func (lc *latencyCollector) observe(ev domain.Event, recvAt time.Time) {
	d := recvAt.Sub(ev.Timestamp).Nanoseconds()
	if d < 0 {
		d = 0 // clock/rounding guard
	}
	lc.count.Add(1)
	lc.sumNS.Add(d)
	lc.mu.Lock()
	lc.ring[lc.head] = d
	lc.head = (lc.head + 1) % latencyRingCap
	if lc.filled < latencyRingCap {
		lc.filled++
	}
	lc.mu.Unlock()
}

func (lc *latencyCollector) percentiles() (p50, p95, p99, pMax time.Duration, n int) {
	lc.mu.Lock()
	samples := make([]int64, lc.filled)
	if lc.filled < latencyRingCap {
		copy(samples, lc.ring[:lc.filled])
	} else {
		// Ring wrapped: order doesn't matter for percentile sorting.
		copy(samples, lc.ring)
	}
	lc.mu.Unlock()
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	if len(samples) == 0 {
		return 0, 0, 0, 0, 0
	}
	p50 = time.Duration(samples[int(float64(len(samples)-1)*0.50)])
	p95 = time.Duration(samples[int(float64(len(samples)-1)*0.95)])
	p99 = time.Duration(samples[int(float64(len(samples)-1)*0.99)])
	pMax = time.Duration(samples[len(samples)-1])
	return p50, p95, p99, pMax, len(samples)
}

type perfSender struct {
	conn  *websocket.Conn
	pid   string
	index int
	rate  time.Duration
	seq   atomic.Int64
}

// runBroadcastLoad drives nConns connections each sending rateHz encoded
// moves for duration. Move encoding: x=sequence number, y=sender index.
func runBroadcastLoad(t *testing.T, baseURL, roomID string, nConns, rateHz int, duration time.Duration, lc *latencyCollector) {
	t.Helper()

	hc := &http.Client{Timeout: 5 * time.Second}
	for i := 0; i < nConns; i++ {
		pid := fmt.Sprintf("load-%02d", i)
		body := fmt.Sprintf(`{"roomId":%q,"playerId":%q}`, roomID, pid)
		resp, err := hc.Post(baseURL+"/join-room", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("join %s: %v", pid, err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("join %s status %d", pid, resp.StatusCode)
		}
	}

	stop := make(chan struct{})
	var readerWG sync.WaitGroup
	senders := make([]*perfSender, nConns)
	conns := make([]*websocket.Conn, nConns)

	for i := 0; i < nConns; i++ {
		pid := fmt.Sprintf("load-%02d", i)
		wsURL := "ws" + strings.TrimPrefix(baseURL, "http") +
			"/ws?roomId=" + url.QueryEscape(roomID) +
			"&playerId=" + url.QueryEscape(pid) +
			"&nickname=" + url.QueryEscape(pid)
		c, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
		if err != nil {
			t.Fatalf("dial %s: %v", pid, err)
		}
		conns[i] = c
		senders[i] = &perfSender{conn: c, pid: pid, index: i, rate: time.Second / time.Duration(rateHz)}

		// Blocking read loop; the connection is closed at the end of the
		// load phase, which unblocks ReadMessage and exits the goroutine.
		readerWG.Add(1)
		go func(c *websocket.Conn) {
			defer readerWG.Done()
			for {
				_, msg, err := c.ReadMessage()
				if err != nil {
					return
				}
				var ev domain.Event
				if json.Unmarshal(msg, &ev) != nil || ev.Type != domain.EventPlayerMoved {
					continue
				}
				lc.observe(ev, time.Now())
			}
		}(c)
	}

	// Settle registration and drain the initial join/state burst.
	time.Sleep(500 * time.Millisecond)

	deadline := time.Now().Add(duration)
	var senderWG sync.WaitGroup
	for i := 0; i < nConns; i++ {
		senderWG.Add(1)
		go func(ps *perfSender) {
			defer senderWG.Done()
			ticker := time.NewTicker(ps.rate)
			defer ticker.Stop()
			for {
				if time.Now().After(deadline) {
					return
				}
				select {
				case <-ticker.C:
				case <-stop:
					return
				}
				seq := ps.seq.Add(1)
				msg := fmt.Sprintf(`{"type":"move","x":%d,"y":%d}`, seq, ps.index)
				_ = ps.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
				if err := ps.conn.WriteMessage(websocket.TextMessage, []byte(msg)); err != nil {
					return
				}
			}
		}(senders[i])
	}
	senderWG.Wait()

	// Let the last broadcasts arrive.
	time.Sleep(500 * time.Millisecond)
	close(stop)
	for _, c := range conns {
		_ = c.Close()
	}
	readerWG.Wait()
}

func reportLatencies(t *testing.T, lc *latencyCollector) {
	t.Helper()
	p50, p95, p99, pMax, ringN := lc.percentiles()
	total := lc.count.Load()
	mean := time.Duration(lc.sumNS.Load() / maxInt64(1, total))
	t.Logf("broadcast latency deliveries=%d ringSamples=%d mean=%v P50=%v P95=%v P99=%v max=%v",
		total, ringN, mean, p50, p95, p99, pMax)

	if ringN == 0 {
		t.Fatal("no latency samples collected")
	}
	if p95 > 50*time.Millisecond {
		t.Errorf("A7 P95=%v exceeds 50ms budget", p95)
	}
	if p99 > 120*time.Millisecond {
		t.Errorf("A7 P99=%v exceeds 120ms budget", p99)
	}
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// TestPerf_BroadcastLatency runs the A7 workload against the in-process stack
// by default. Set SEATLOAD_URL to target a running server binary.
func TestPerf_BroadcastLatency(t *testing.T) {
	baseURL := loadBaseURL(t)
	roomID := createPerfRoom(t, baseURL)
	lc := newLatencyCollector()
	runBroadcastLoad(t, baseURL, roomID, 50, 20, 30*time.Second, lc)
	reportLatencies(t, lc)
}

// TestPerf_MemorySoak runs the workload for SEAT_SOAK_SECONDS (default 300 =
// 5 minutes) and reports driver-side runtime stats. When targeting a real
// binary via SEATLOAD_URL, sample the server process RSS externally.
func TestPerf_MemorySoak(t *testing.T) {
	seconds := 300
	if v := os.Getenv("SEAT_SOAK_SECONDS"); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err != nil || n <= 0 {
			t.Fatalf("bad SEAT_SOAK_SECONDS %q", v)
		}
		seconds = n
	}

	baseURL := loadBaseURL(t)
	roomID := createPerfRoom(t, baseURL)
	lc := newLatencyCollector()

	stopStats := make(chan struct{})
	var statsWG sync.WaitGroup
	statsWG.Add(1)
	start := time.Now()
	go func() {
		defer statsWG.Done()
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		var ms runtime.MemStats
		for {
			select {
			case <-stopStats:
				return
			case <-ticker.C:
				runtime.ReadMemStats(&ms)
				t.Logf("soak elapsed=%ds HeapAlloc=%.1fMB HeapSys=%.1fMB Sys=%.1fMB NumGoroutine=%d",
					int(time.Since(start).Seconds()),
					float64(ms.HeapAlloc)/(1<<20),
					float64(ms.HeapSys)/(1<<20),
					float64(ms.Sys)/(1<<20),
					runtime.NumGoroutine())
			}
		}
	}()

	runBroadcastLoad(t, baseURL, roomID, 50, 20, time.Duration(seconds)*time.Second, lc)
	close(stopStats)
	statsWG.Wait()
	reportLatencies(t, lc)
}
