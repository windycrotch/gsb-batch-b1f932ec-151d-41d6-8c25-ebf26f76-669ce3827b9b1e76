// Command seatload drives the A7/A8 workload against a running game-server:
// N WebSocket connections in one room, each sending `rate` position updates
// per second, while every delivered player_moved broadcast is timed against
// the server event timestamp. It reports P50/P95/P99/max latency and delivery
// counts.
//
// Example:
//
//	go run ./cmd/seatload -url http://127.0.0.1:19092 -conns 50 -rate 20 -duration 300s
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const ringCap = 500_000

type event struct {
	Type      string    `json:"type"`
	PlayerID  string    `json:"playerId"`
	Timestamp time.Time `json:"timestamp"`
	Payload   any       `json:"payload"`
}

type latencyRing struct {
	mu     sync.Mutex
	ring   []int64
	head   int
	filled int
	count  atomic.Int64
	sumNS  atomic.Int64
}

func newLatencyRing() *latencyRing { return &latencyRing{ring: make([]int64, ringCap)} }

func (r *latencyRing) add(d time.Duration) {
	ns := d.Nanoseconds()
	if ns < 0 {
		ns = 0
	}
	r.count.Add(1)
	r.sumNS.Add(ns)
	r.mu.Lock()
	r.ring[r.head] = ns
	r.head = (r.head + 1) % ringCap
	if r.filled < ringCap {
		r.filled++
	}
	r.mu.Unlock()
}

func (r *latencyRing) percentiles() (p50, p95, p99, pMax time.Duration, ringN int, total int64, mean time.Duration) {
	r.mu.Lock()
	samples := make([]int64, r.filled)
	copy(samples, r.ring[:r.filled])
	r.mu.Unlock()
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	if len(samples) == 0 {
		return 0, 0, 0, 0, 0, r.count.Load(), 0
	}
	p50 = time.Duration(samples[int(float64(len(samples)-1)*0.50)])
	p95 = time.Duration(samples[int(float64(len(samples)-1)*0.95)])
	p99 = time.Duration(samples[int(float64(len(samples)-1)*0.99)])
	pMax = time.Duration(samples[len(samples)-1])
	total = r.count.Load()
	mean = time.Duration(r.sumNS.Load() / maxInt64(1, total))
	return p50, p95, p99, pMax, len(samples), total, mean
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func createRoom(base string) (string, error) {
	resp, err := http.Post(base+"/create-room", "application/json",
		bytes.NewReader([]byte(`{"name":"seatload","max-players":0}`)))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("create-room status %d: %s", resp.StatusCode, raw)
	}
	var ar struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &ar); err != nil {
		return "", err
	}
	if ar.Data.ID == "" {
		return "", fmt.Errorf("empty room id: %s", raw)
	}
	return ar.Data.ID, nil
}

func joinRoom(base, roomID, playerID string) error {
	body := fmt.Sprintf(`{"roomId":%q,"playerId":%q}`, roomID, playerID)
	resp, err := http.Post(base+"/join-room", "application/json", bytes.NewReader([]byte(body)))
	if err != nil {
		return err
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("join %s status %d", playerID, resp.StatusCode)
	}
	return nil
}

func main() {
	baseURL := flag.String("url", "http://127.0.0.1:19092", "game-server base URL")
	roomID := flag.String("room", "", "existing room ID (created when empty)")
	conns := flag.Int("conns", 50, "number of WebSocket connections")
	rate := flag.Int("rate", 20, "move messages per second per connection")
	duration := flag.Duration("duration", 300*time.Second, "load duration")
	enforce := flag.Bool("enforce", true, "exit non-zero when A7 latency budgets are breached")
	flag.Parse()

	base := strings.TrimRight(*baseURL, "/")

	rid := *roomID
	if rid == "" {
		var err error
		rid, err = createRoom(base)
		if err != nil {
			fmt.Fprintf(os.Stderr, "create room: %v\n", err)
			os.Exit(1)
		}
	}
	fmt.Printf("seatload: url=%s room=%s conns=%d rate=%d/s duration=%s\n", base, rid, *conns, *rate, *duration)

	ring := newLatencyRing()
	var delivered atomic.Int64
	var sendFailed atomic.Int64

	wsBase := "ws" + strings.TrimPrefix(base, "http")
	clients := make([]*websocket.Conn, *conns)
	var readerWG sync.WaitGroup

	for i := 0; i < *conns; i++ {
		pid := fmt.Sprintf("load-%02d", i)
		if err := joinRoom(base, rid, pid); err != nil {
			fmt.Fprintf(os.Stderr, "join %s: %v\n", pid, err)
			os.Exit(1)
		}
		u := wsBase + "/ws?roomId=" + url.QueryEscape(rid) +
			"&playerId=" + url.QueryEscape(pid) +
			"&nickname=" + url.QueryEscape(pid)
		c, _, err := websocket.DefaultDialer.Dial(u, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "dial %s: %v\n", pid, err)
			os.Exit(1)
		}
		clients[i] = c

		readerWG.Add(1)
		go func(c *websocket.Conn) {
			defer readerWG.Done()
			for {
				_, msg, err := c.ReadMessage()
				if err != nil {
					return
				}
				var ev event
				if json.Unmarshal(msg, &ev) != nil || ev.Type != "player_moved" {
					continue
				}
				delivered.Add(1)
				ring.add(time.Since(ev.Timestamp))
			}
		}(c)
	}

	time.Sleep(500 * time.Millisecond) // let registration settle

	start := time.Now()
	deadline := start.Add(*duration)
	var senderWG sync.WaitGroup
	for i := 0; i < *conns; i++ {
		senderWG.Add(1)
		go func(idx int, c *websocket.Conn) {
			defer senderWG.Done()
			ticker := time.NewTicker(time.Second / time.Duration(*rate))
			defer ticker.Stop()
			var seq int64
			for {
				if time.Now().After(deadline) {
					return
				}
				<-ticker.C
				seq++
				// Encode sequence in x and sender index in y (load-only convention).
				msg := fmt.Sprintf(`{"type":"move","x":%d,"y":%d}`, seq, idx)
				_ = c.SetWriteDeadline(time.Now().Add(2 * time.Second))
				if err := c.WriteMessage(websocket.TextMessage, []byte(msg)); err != nil {
					sendFailed.Add(1)
					return
				}
			}
		}(i, clients[i])
	}

	// Progress ticker.
	stopProgress := make(chan struct{})
	var progressWG sync.WaitGroup
	progressWG.Add(1)
	go func() {
		defer progressWG.Done()
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stopProgress:
				return
			case <-t.C:
				fmt.Printf("  t=%4ds delivered=%d sendFailed=%d\n",
					int(time.Since(start).Seconds()), delivered.Load(), sendFailed.Load())
			}
		}
	}()

	senderWG.Wait()
	time.Sleep(500 * time.Millisecond) // drain last broadcasts
	close(stopProgress)
	progressWG.Wait()

	for _, c := range clients {
		_ = c.Close()
	}
	readerWG.Wait()

	p50, p95, p99, pMax, ringN, total, mean := ring.percentiles()
	elapsed := time.Since(start)
	fmt.Printf("\n=== seatload result (elapsed=%s) ===\n", elapsed.Round(time.Millisecond))
	fmt.Printf("delivered_move_events=%d (ring samples=%d) send_failed=%d\n", total, ringN, sendFailed.Load())
	fmt.Printf("latency mean=%v P50=%v P95=%v P99=%v max=%v\n", mean, p50, p95, p99, pMax)
	fmt.Printf("budget A7: P95<=50ms (%v)  P99<=120ms (%v)\n",
		p95 <= 50*time.Millisecond, p99 <= 120*time.Millisecond)

	if *enforce && (p95 > 50*time.Millisecond || p99 > 120*time.Millisecond) {
		fmt.Fprintln(os.Stderr, "A7 latency budget BREACHED")
		os.Exit(2)
	}
}
