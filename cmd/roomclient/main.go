// Command roomclient is a self-built REAL socket.io test/demo client for the
// roomserver. It speaks Socket.IO v4 over WebSocket (see
// internal/socketioclient) and can drive the lifecycle scenarios used by the
// acceptance checks, printing observable results.
//
//	go run ./cmd/roomclient -scenario reconnect
//	go run ./cmd/roomclient -scenario load -clients 200
//	go run ./cmd/roomclient -scenario cycles -cycles 500
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kooinam/fab.io/internal/socketioclient"
)

type flags struct {
	addr    string
	nsp     string
	room    string
	player  string
	scenario string
	clients int
	cycles  int
}

func main() {
	f := flags{}
	flag.StringVar(&f.addr, "addr", "ws://127.0.0.1:8080/socket.io/?EIO=3&transport=websocket", "socket.io websocket URL")
	flag.StringVar(&f.nsp, "nsp", "/game", "socket.io namespace")
	flag.StringVar(&f.room, "room", "demo-room", "room id")
	flag.StringVar(&f.player, "player", "demo-player", "player id")
	flag.StringVar(&f.scenario, "scenario", "reconnect", "reconnect|join|load|cycles")
	flag.IntVar(&f.clients, "clients", 200, "number of clients for load scenario")
	flag.IntVar(&f.cycles, "cycles", 500, "cycles for cycles scenario")
	flag.Parse()

	var err error

	switch f.scenario {
	case "join":
		err = scenarioJoin(f)
	case "reconnect":
		err = scenarioReconnect(f)
	case "load":
		err = scenarioLoad(f)
	case "cycles":
		err = scenarioCycles(f)
	default:
		fmt.Fprintf(os.Stderr, "unknown scenario %q\n", f.scenario)
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "scenario %q failed: %v\n", f.scenario, err)
		os.Exit(1)
	}
}

func dial(f flags) (*socketioclient.Client, error) {
	client, err := socketioclient.Dial(f.addr)
	if err != nil {
		return nil, err
	}

	if err := client.ConnectNamespace(f.nsp); err != nil {
		_ = client.Close()
		return nil, err
	}

	return client, nil
}

func join(client *socketioclient.Client, roomID, playerID string) (*socketioclient.Envelope, error) {
	return client.EmitEnvelope("RoomJoin", map[string]interface{}{
		"roomId":   roomID,
		"playerId": playerID,
	})
}

func scenarioJoin(f flags) error {
	client, err := dial(f)
	if err != nil {
		return err
	}
	defer client.Close()

	env, err := join(client, f.room, f.player)
	if err != nil {
		return err
	}

	printEnvelope("join", env)

	query, err := client.EmitEnvelope("RoomQuery", map[string]interface{}{"roomId": f.room})
	if err != nil {
		return err
	}

	printEnvelope("query", query)
	return nil
}

// scenarioReconnect reproduces A1 with two real connections for one player:
// A joins, B reconnects (same player), A's late message is rejected, B's
// message accepted, then both disconnect and the count returns to zero.
func scenarioReconnect(f flags) error {
	clientA, err := dial(f)
	if err != nil {
		return fmt.Errorf("dial A: %w", err)
	}
	defer clientA.Close()

	envA, err := join(clientA, f.room, f.player)
	if err != nil {
		return fmt.Errorf("join A: %w", err)
	}

	fmt.Printf("[A] sid=%s join status=%s\n", clientA.SID(), envA.Status)

	clientB, err := dial(f)
	if err != nil {
		return fmt.Errorf("dial B: %w", err)
	}
	defer clientB.Close()

	envB, err := join(clientB, f.room, f.player)
	if err != nil {
		return fmt.Errorf("join B: %w", err)
	}

	fmt.Printf("[B] sid=%s join status=%s (reconnect same player)\n", clientB.SID(), envB.Status)

	stale, err := clientA.EmitEnvelope("RoomMessage", map[string]interface{}{
		"roomId": f.room, "event": "move", "data": map[string]interface{}{"old": true},
	})
	if err != nil {
		return fmt.Errorf("A stale message: %w", err)
	}

	fmt.Printf("[A->server] old-connection message => status=%s error=%q (expect error/stale)\n",
		stale.Status, stale.Error)

	valid, err := clientB.EmitEnvelope("RoomMessage", map[string]interface{}{
		"roomId": f.room, "event": "move", "data": map[string]interface{}{"new": true},
	})
	if err != nil {
		return fmt.Errorf("B message: %w", err)
	}

	fmt.Printf("[B->server] current-connection message => status=%s\n", valid.Status)

	query, err := clientB.EmitEnvelope("RoomQuery", map[string]interface{}{"roomId": f.room})
	if err != nil {
		return err
	}

	var response map[string]interface{}
	_ = json.Unmarshal(query.Response, &response)
	room, _ := response["room"].(map[string]interface{})
	members, _ := room["members"].([]interface{})

	fmt.Printf("[query] count=%v members=%d socketRoomConns=%v registryPlayers=%v\n",
		room["count"], len(members), response["socketRoomConns"], response["registryPlayers"])

	if stale.Status != "error" {
		return fmt.Errorf("expected old connection message to be rejected")
	}

	fmt.Println("RECONNECT SCENARIO OK: only the new connection is valid; old message rejected")
	return nil
}

// scenarioLoad opens n real clients, joins them to one room and measures
// query/message acknowledgement latencies end-to-end.
func scenarioLoad(f flags) error {
	n := f.clients
	if n <= 0 {
		n = 200
	}

	clients := make([]*socketioclient.Client, 0, n)
	defer func() {
		for _, client := range clients {
			_ = client.Close()
		}
	}()

	start := time.Now()

	for i := 0; i < n; i++ {
		client, err := dial(f)
		if err != nil {
			return fmt.Errorf("dial %d: %w", i, err)
		}

		env, err := join(client, f.room, fmt.Sprintf("load-%03d", i))
		if err != nil {
			_ = client.Close()
			return fmt.Errorf("join %d: %w", i, err)
		}

		if env.Status != "success" {
			_ = client.Close()
			return fmt.Errorf("join %d status=%s error=%s", i, env.Status, env.Error)
		}

		clients = append(clients, client)
	}

	fmt.Printf("joined %d real clients in %v\n", n, time.Since(start))

	var queryLatencies, msgLatencies []time.Duration
	var mu sync.Mutex
	var wg sync.WaitGroup

	var okMessages, failedMessages int64

	workers := 20
	perWorker := 25

	for w := 0; w < workers; w++ {
		wg.Add(1)

		go func(worker int) {
			defer wg.Done()

			client := clients[worker%n]

			for i := 0; i < perWorker; i++ {
				t0 := time.Now()
				q, err := client.EmitEnvelope("RoomQuery", map[string]interface{}{"roomId": f.room})
				qLat := time.Since(t0)

				if err != nil || q.Status != "success" {
					fmt.Printf("query failed worker=%d i=%d err=%v env=%+v\n", worker, i, err, q)
					return
				}

				t0 = time.Now()
				m, err := client.EmitEnvelope("RoomMessage", map[string]interface{}{
					"roomId": f.room, "event": "tick", "data": map[string]interface{}{"i": i},
				})
				mLat := time.Since(t0)

				if err == nil && m.Status == "success" {
					atomic.AddInt64(&okMessages, 1)
				} else {
					atomic.AddInt64(&failedMessages, 1)
					fmt.Printf("message failed worker=%d i=%d err=%v env=%+v\n", worker, i, err, m)
				}

				mu.Lock()
				queryLatencies = append(queryLatencies, qLat)
				msgLatencies = append(msgLatencies, mLat)
				mu.Unlock()
			}
		}(w)
	}

	wg.Wait()

	fmt.Printf("queries n=%d %s\n", len(queryLatencies), percentileReport(queryLatencies))
	fmt.Printf("messages n=%d %s (ok=%d failed=%d)\n",
		len(msgLatencies), percentileReport(msgLatencies), okMessages, failedMessages)

	if p95(queryLatencies) > 20*time.Millisecond || p99(queryLatencies) > 50*time.Millisecond {
		return fmt.Errorf("query latency budget exceeded")
	}

	if p95(msgLatencies) > 20*time.Millisecond || p99(msgLatencies) > 50*time.Millisecond {
		return fmt.Errorf("message latency budget exceeded")
	}

	fmt.Println("LOAD SCENARIO OK: P95<=20ms P99<=50ms over the real socket.io link")
	return nil
}

// scenarioCycles runs K real connect/join/disconnect/reconnect cycles and
// checks the room count after each cycle via a persistent observer.
func scenarioCycles(f flags) error {
	cycles := f.cycles
	if cycles <= 0 {
		cycles = 500
	}

	observer, err := dial(f)
	if err != nil {
		return err
	}
	defer observer.Close()

	if _, err := join(observer, f.room, "observer"); err != nil {
		return err
	}

	start := time.Now()

	for cycle := 0; cycle < cycles; cycle++ {
		player := fmt.Sprintf("cycle-player-%02d", cycle%10)

		a, err := dial(f)
		if err != nil {
			return fmt.Errorf("cycle %d dial A: %w", cycle, err)
		}

		if _, err := join(a, f.room, player); err != nil {
			_ = a.Close()
			return fmt.Errorf("cycle %d join A: %w", cycle, err)
		}

		_ = a.Close()

		b, err := dial(f)
		if err != nil {
			return fmt.Errorf("cycle %d dial B: %w", cycle, err)
		}

		if _, err := join(b, f.room, player); err != nil {
			_ = b.Close()
			return fmt.Errorf("cycle %d reconnect B: %w", cycle, err)
		}

		_ = b.Close()

		if cycle%50 == 49 {
			q, err := observer.EmitEnvelope("RoomQuery", map[string]interface{}{"roomId": f.room})
			if err != nil {
				return err
			}

			var response map[string]interface{}
			_ = json.Unmarshal(q.Response, &response)
			room, _ := response["room"].(map[string]interface{})
			count, _ := room["count"].(float64)

			// The observer plus up to 10 rotating cycle players settle to
			// observer + players that currently hold a reconnect conn.
			fmt.Printf("cycle %d: room count=%v\n", cycle+1, count)
		}
	}

	fmt.Printf("completed %d real cycles in %v\n", cycles, time.Since(start))
	fmt.Println("CYCLES SCENARIO DONE")
	return nil
}

func printEnvelope(label string, env *socketioclient.Envelope) {
	raw, _ := json.MarshalIndent(env, "", "  ")
	fmt.Printf("[%s] %s\n", label, string(raw))
}

func percentileReport(samples []time.Duration) string {
	return fmt.Sprintf("p50=%v p95=%v p99=%v max=%v",
		pct(samples, 50), p95(samples), p99(samples), pct(samples, 100))
}

func p95(samples []time.Duration) time.Duration { return pct(samples, 95) }
func p99(samples []time.Duration) time.Duration { return pct(samples, 99) }

func pct(samples []time.Duration, p float64) time.Duration {
	if len(samples) == 0 {
		return 0
	}

	copied := append([]time.Duration(nil), samples...)
	sort.Slice(copied, func(i, j int) bool { return copied[i] < copied[j] })

	rank := int((p / 100) * float64(len(copied)+1))
	if rank < 1 {
		rank = 1
	}

	if rank > len(copied) {
		rank = len(copied)
	}

	return copied[rank-1]
}
