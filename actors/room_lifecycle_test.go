package actors

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kooinam/fab.io/helpers"
)

// roomTestEnv bundles an actor manager + room manager with deterministic
// cleanup. Each test gets its own manager so goroutine accounting is local.
type roomTestEnv struct {
	t     *testing.T
	mgr   *Manager
	rooms *RoomManager
}

func newRoomTestEnv(t *testing.T) *roomTestEnv {
	t.Helper()

	mgr := &Manager{}
	mgr.Setup(nil)

	env := &roomTestEnv{
		t:     t,
		mgr:   mgr,
		rooms: NewRoomManager(mgr),
	}

	t.Cleanup(func() {
		mgr.Close()
	})

	return env
}

func waitForCondition(t *testing.T, timeout time.Duration, fn func() bool, message string) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	if !fn() {
		t.Fatalf("condition not met within %v: %s", timeout, message)
	}
}

func memberByID(snapshot *RoomSnapshot, playerID string) *Member {
	for i := range snapshot.Members {
		if snapshot.Members[i].PlayerID == playerID {
			return &snapshot.Members[i]
		}
	}

	return nil
}

// TestRoomMembership covers A1 (reconnect keeps one valid connection and old
// connection messages are ignored), A2 (disconnect removes membership and
// online count promptly) and A6 (500 connect/disconnect/reconnect cycles leave
// member count == live connection count with no goroutine growth).
//
// This is the actor event entry variant; the real socket.io link variant is
// in controllers/room_socket_test.go.
func TestRoomMembership(t *testing.T) {
	env := newRoomTestEnv(t)

	room, err := env.rooms.CreateRoom("membership-room")
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}

	// --- A2: a player joins and is counted exactly once. ---
	snapshot, err := room.Join("alice", "conn-alice--1", 1)
	if err != nil {
		t.Fatalf("Join alice: %v", err)
	}

	if snapshot.Count != 1 || memberByID(snapshot, "alice") == nil {
		t.Fatalf("unexpected snapshot after join: %+v", snapshot)
	}

	// --- A1: immediate reconnect with a new connection. ---
	snapshot, err = room.Join("alice", "conn-alice-2", 2)
	if err != nil {
		t.Fatalf("reconnect Join alice: %v", err)
	}

	if snapshot.Count != 1 {
		t.Fatalf("reconnect must keep exactly one member, got count=%d", snapshot.Count)
	}

	alice := memberByID(snapshot, "alice")
	if alice.ConnID != "conn-alice-2" || alice.Generation != 2 {
		t.Fatalf("membership must point at the new connection, got %+v", alice)
	}

	// The OLD connection's event must be rejected and must not change state.
	_, err = room.Message("alice", "conn-alice-1", 1, "move", helpers.H{"seq": 1})
	if err == nil || !strings.Contains(err.Error(), "stale connection") {
		t.Fatalf("old connection message must be rejected as stale, got err=%v", err)
	}

	// The NEW connection's event is accepted.
	if _, err := room.Message("alice", "conn-alice-2", 2, "move", helpers.H{"seq": 2}); err != nil {
		t.Fatalf("new connection message must be accepted: %v", err)
	}

	afterStale, _ := room.Query()
	aliceAfter := memberByID(afterStale, "alice")
	if aliceAfter.MessageCount != 1 {
		t.Fatalf("only the valid message may count, got messageCount=%d", aliceAfter.MessageCount)
	}

	// A late disconnect from the superseded old connection must not remove
	// the new connection's membership (the H1 ordering hazard).
	if _, err := room.Leave("alice", "conn-alice-1", 1); err != nil {
		t.Fatalf("stale leave must be a no-op success: %v", err)
	}

	snapshot, _ = room.Query()
	if snapshot.Count != 1 || memberByID(snapshot, "alice").ConnID != "conn-alice-2" {
		t.Fatalf("stale leave removed/replaced current membership: %+v", snapshot.Members)
	}

	// --- A2: the active connection disconnects -> removed promptly. ---
	snapshot, err = room.Leave("alice", "conn-alice-2", 2)
	if err != nil {
		t.Fatalf("active leave: %v", err)
	}

	if snapshot.Count != 0 || len(snapshot.Members) != 0 {
		t.Fatalf("disconnect must remove the member, got %+v", snapshot.Members)
	}

	// --- A6: 500 connect/disconnect/reconnect cycles over a fixed pool. ---
	const cycles = 500
	const pool = 10

	// Test-side mirror of the actual live connections per player.
	liveConn := make(map[string]string, pool)
	genOf := make(map[string]uint64, pool)

	// Warm up and settle runtime goroutine accounting before measuring.
	warmRoom, _ := env.rooms.CreateRoom("cycles-warmup")
	for i := 0; i < 5; i++ {
		player := fmt.Sprintf("warm-%d", i%pool)
		genOf[player]++
		if _, err := warmRoom.Join(player, fmt.Sprintf("warm-c-%d", i), genOf[player]); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = warmRoom.Close(2 * time.Second)
	runtime.GC()
	time.Sleep(150 * time.Millisecond)
	runtime.GC()

	goroutineBaseline := stableNumGoroutine()

	cycleRoom, err := env.rooms.CreateRoom("cycles-500")
	if err != nil {
		t.Fatalf("CreateRoom cycles: %v", err)
	}

	for cycle := 0; cycle < cycles; cycle++ {
		player := fmt.Sprintf("player-%02d", cycle%pool)

		// connect (new connection generation)
		genOf[player]++
		connA := fmt.Sprintf("c%d-%s-a", cycle, player)

		if _, err := cycleRoom.Join(player, connA, genOf[player]); err != nil {
			t.Fatalf("cycle %d join A: %v", cycle, err)
		}

		liveConn[player] = connA

		// disconnect that connection
		if _, err := cycleRoom.Leave(player, connA, genOf[player]); err != nil {
			t.Fatalf("cycle %d leave A: %v", cycle, err)
		}

		delete(liveConn, player)

		// immediate reconnect with a fresh connection
		genOf[player]++
		connB := fmt.Sprintf("c%d-%s-b", cycle, player)

		if _, err := cycleRoom.Join(player, connB, genOf[player]); err != nil {
			t.Fatalf("cycle %d reconnect B: %v", cycle, err)
		}

		liveConn[player] = connB

		// Every 50 cycles, observe consistency through the actor query entry.
		if cycle%50 == 49 {
			snap, qErr := cycleRoom.Query()
			if qErr != nil {
				t.Fatalf("cycle %d query: %v", cycle, qErr)
			}

			if snap.Count != len(liveConn) {
				t.Fatalf("cycle %d: member count %d != live connections %d",
					cycle, snap.Count, len(liveConn))
			}
		}
	}

	// Final consistency: authoritative member set must equal the mirror of
	// actual online connections, one valid connection per player.
	finalSnapshot, err := cycleRoom.Query()
	if err != nil {
		t.Fatalf("final query: %v", err)
	}

	if finalSnapshot.Count != pool {
		t.Fatalf("after 500 cycles: room members=%d, want %d", finalSnapshot.Count, pool)
	}

	memberByConn := make(map[string]*Member, len(finalSnapshot.Members))
	for i := range finalSnapshot.Members {
		member := &finalSnapshot.Members[i]
		memberByConn[member.ConnID] = member
	}

	for player, connID := range liveConn {
		member := memberByID(finalSnapshot, player)
		if member == nil {
			t.Fatalf("player %s missing from room after cycles", player)
		}

		if member.ConnID != connID {
			t.Fatalf("player %s: room conn=%s but actual live conn=%s",
				player, member.ConnID, connID)
		}

		if memberByConn[connID] == nil {
			t.Fatalf("live conn %s has no room member", connID)
		}
	}

	if len(memberByConn) != pool {
		t.Fatalf("distinct active connections=%d, want %d", len(memberByConn), pool)
	}

	// Goroutine stability: the cycle loop creates no persistent goroutines.
	runtime.GC()
	time.Sleep(200 * time.Millisecond)
	runtime.GC()

	goroutineAfter := stableNumGoroutine()
	growth := goroutineAfter - goroutineBaseline
	t.Logf("goroutines baseline=%d after500cycles=%d growth=%d",
		goroutineBaseline, goroutineAfter, growth)

	if growth > 10 {
		t.Fatalf("resident goroutine growth %d exceeds budget of 10 (baseline=%d after=%d)",
			growth, goroutineBaseline, goroutineAfter)
	}
}

// stableNumGoroutine samples NumGoroutine until two readings agree or the
// settle window elapses, returning the last reading.
func stableNumGoroutine() int {
	last := runtime.NumGoroutine()

	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)

		current := runtime.NumGoroutine()
		if current == last {
			return current
		}

		last = current
	}

	return runtime.NumGoroutine()
}

// TestReconnectRace hammers concurrent reconnects and stale messages under
// the race detector. Only the highest-generation connection may ever have
// its messages counted; the serial actor must stay race-free and the final
// membership must converge to exactly one connection.
func TestReconnectRace(t *testing.T) {
	env := newRoomTestEnv(t)

	room, err := env.rooms.CreateRoom("reconnect-race")
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}

	const connections = 16
	const messagesPerConn = 100

	// Establish the first generation.
	if _, err := room.Join("racer", "race-conn-00", 1); err != nil {
		t.Fatalf("seed join: %v", err)
	}

	var wg sync.WaitGroup

	var accepted int64
	var rejected int64
	var joinErrors int64

	for i := 0; i < connections; i++ {
		wg.Add(1)

		go func(index int) {
			defer wg.Done()

			connID := fmt.Sprintf("race-conn-%02d", index)
			generation := uint64(index + 1)

			if _, joinErr := room.Join("racer", connID, generation); joinErr != nil {
				atomic.AddInt64(&joinErrors, 1)
			}

			for j := 0; j < messagesPerConn; j++ {
				_, msgErr := room.Message("racer", connID, generation, "tick", helpers.H{"j": j})
				if msgErr == nil {
					atomic.AddInt64(&accepted, 1)
				} else {
					atomic.AddInt64(&rejected, 1)
				}
			}
		}(i)
	}

	wg.Wait()

	snapshot, err := room.Query()
	if err != nil {
		t.Fatalf("final query: %v", err)
	}

	if snapshot.Count != 1 {
		t.Fatalf("race must converge to one member, got %d (%+v)", snapshot.Count, snapshot.Members)
	}

	winner := memberByID(snapshot, "racer")
	if winner.ConnID != "race-conn-15" || winner.Generation != 16 {
		t.Fatalf("expected highest generation conn race-conn-15/gen16 to win, got conn=%s gen=%d",
			winner.ConnID, winner.Generation)
	}

	acceptedCount := atomic.LoadInt64(&accepted)
	rejectedCount := atomic.LoadInt64(&rejected)

	if winner.MessageCount != acceptedCount {
		t.Fatalf("actor counted %d accepted messages but callers observed %d successes",
			winner.MessageCount, acceptedCount)
	}

	expectedTotal := int64(connections * messagesPerConn)
	if acceptedCount+rejectedCount != expectedTotal {
		t.Fatalf("message accounting mismatch: accepted=%d rejected=%d total=%d want %d",
			acceptedCount, rejectedCount, acceptedCount+rejectedCount, expectedTotal)
	}

	t.Logf("race result: accepted=%d rejected=%d joinErrors=%d winnerMessages=%d",
		acceptedCount, rejectedCount, atomic.LoadInt64(&joinErrors), winner.MessageCount)

	// The winning connection's own messages must all be accepted.
	if acceptedCount < messagesPerConn {
		t.Fatalf("winning connection messages were not all accepted: accepted=%d", acceptedCount)
	}
}

// percentile returns the p-th percentile (0-100) of durations using the
// nearest-rank method on a sorted copy.
func percentile(samples []time.Duration, p float64) time.Duration {
	if len(samples) == 0 {
		return 0
	}

	sorted := append([]time.Duration(nil), samples...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })

	rank := int(math.Ceil(p / 100 * float64(len(sorted))))
	if rank < 1 {
		rank = 1
	}

	if rank > len(sorted) {
		rank = len(sorted)
	}

	return sorted[rank-1]
}

// TestRoomLatency verifies the P95/P99 budgets for member queries and event
// delivery at the actor event entry while 200 members are present and
// concurrently entering/leaving.
func TestRoomLatency(t *testing.T) {
	env := newRoomTestEnv(t)

	room, err := env.rooms.CreateRoom("latency-room")
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}

	const members = 200

	// Populate 200 members concurrently through the actor entry.
	var joinWG sync.WaitGroup
	joinErrCh := make(chan error, members)

	for i := 0; i < members; i++ {
		joinWG.Add(1)

		go func(index int) {
			defer joinWG.Done()

			_, joinErr := room.Join(
				fmt.Sprintf("player-%03d", index),
				fmt.Sprintf("conn-%03d", index),
				uint64(index+1),
			)
			joinErrCh <- joinErr
		}(i)
	}

	joinWG.Wait()
	close(joinErrCh)

	for joinErr := range joinErrCh {
		if joinErr != nil {
			t.Fatalf("concurrent join failed: %v", joinErr)
		}
	}

	snapshot, err := room.Query()
	if err != nil {
		t.Fatalf("query after joins: %v", err)
	}

	if snapshot.Count != members {
		t.Fatalf("expected %d members, got %d", members, snapshot.Count)
	}

	// Background churn: each churn player is owned by ONE dedicated worker
	// that joins/leaves it with a strictly monotonic per-player generation,
	// modelling concurrent member entry/exit without out-of-order generations.
	churnStop := make(chan struct{})
	var churnWG sync.WaitGroup

	churnPlayers := 40

	for playerIndex := 0; playerIndex < churnPlayers; playerIndex++ {
		churnWG.Add(1)

		go func(index int) {
			defer churnWG.Done()

			player := fmt.Sprintf("churn-%02d", index)

			var step uint64
			var lastConn string
			var lastGen uint64

			for {
				select {
				case <-churnStop:
					// Defensive final removal if a binding is still open.
					if lastConn != "" {
						_, _ = room.Leave(player, lastConn, lastGen)
					}

					return
				default:
				}

				step++

				connID := fmt.Sprintf("churn-conn-%02d-%d", index, step)
				generation := step // monotonic per player

				if _, joinErr := room.Join(player, connID, generation); joinErr != nil {
					t.Errorf("churn join %s: %v", player, joinErr)
					return
				}

				lastConn, lastGen = connID, generation

				if _, leaveErr := room.Leave(player, connID, generation); leaveErr != nil {
					t.Errorf("churn leave %s: %v", player, leaveErr)
					return
				}

				lastConn = ""
			}
		}(playerIndex)
	}

	// Warm up.
	for i := 0; i < 100; i++ {
		if _, pingErr := room.Ping(); pingErr != nil {
			t.Fatalf("warmup ping: %v", pingErr)
		}
	}

	const samples = 1200

	querySamples := make([]time.Duration, 0, samples)
	deliverSamples := make([]time.Duration, 0, samples)

	var sampleMu sync.Mutex
	var sampleWG sync.WaitGroup

	// Concurrent samplers issue queries and ping events (event delivery =
	// enqueue through the actor mailbox + serial handling + ack round trip).
	const samplers = 24

	for worker := 0; worker < samplers; worker++ {
		sampleWG.Add(1)

		go func(workerID int) {
			defer sampleWG.Done()

			for i := 0; i < samples/samplers; i++ {
				started := time.Now()
				if _, queryErr := room.Query(); queryErr != nil {
					t.Errorf("latency query: %v", queryErr)
					return
				}

				queryDuration := time.Since(started)

				started = time.Now()
				if _, pingErr := room.Ping(); pingErr != nil {
					t.Errorf("latency ping: %v", pingErr)
					return
				}

				deliverDuration := time.Since(started)

				sampleMu.Lock()
				querySamples = append(querySamples, queryDuration)
				deliverSamples = append(deliverSamples, deliverDuration)
				sampleMu.Unlock()
			}
		}(worker)
	}

	sampleWG.Wait()
	close(churnStop)
	churnWG.Wait()

	queryP95 := percentile(querySamples, 95)
	queryP99 := percentile(querySamples, 99)
	deliverP95 := percentile(deliverSamples, 95)
	deliverP99 := percentile(deliverSamples, 99)

	t.Logf("query   n=%d p50=%v p95=%v p99=%v max=%v",
		len(querySamples), percentile(querySamples, 50), queryP95, queryP99, percentile(querySamples, 100))
	t.Logf("deliver n=%d p50=%v p95=%v p99=%v max=%v",
		len(deliverSamples), percentile(deliverSamples, 50), deliverP95, deliverP99, percentile(deliverSamples, 100))

	const p95Budget = 20 * time.Millisecond
	const p99Budget = 50 * time.Millisecond

	if queryP95 > p95Budget {
		t.Errorf("member query P95=%v exceeds budget %v", queryP95, p95Budget)
	}

	if queryP99 > p99Budget {
		t.Errorf("member query P99=%v exceeds budget %v", queryP99, p99Budget)
	}

	if deliverP95 > p95Budget {
		t.Errorf("event delivery P95=%v exceeds budget %v", deliverP95, p95Budget)
	}

	if deliverP99 > p99Budget {
		t.Errorf("event delivery P99=%v exceeds budget %v", deliverP99, p99Budget)
	}

	finalSnapshot, err := room.Query()
	if err != nil {
		t.Fatalf("final query: %v", err)
	}

	// Churn workers perform join+leave as a unit, so the churn pool drains
	// back to zero after the stop signal; only the 200 load members remain.
	if finalSnapshot.Count != members {
		t.Fatalf("final membership count=%d want %d (churn pool must be drained)",
			finalSnapshot.Count, members)
	}
}

// BenchmarkRoomEvent benchmarks the synchronous actor event delivery path
// (enqueue -> serial room actor -> ack) for a room with one member.
func BenchmarkRoomEvent(b *testing.B) {
	mgr := &Manager{}
	mgr.Setup(nil)
	defer mgr.Close()

	rooms := NewRoomManager(mgr)

	room, err := rooms.CreateRoom("bench-room")
	if err != nil {
		b.Fatal(err)
	}

	if _, err := room.Join("bench-player", "bench-conn", 1); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		if _, err := room.Ping(); err != nil {
			b.Fatal(err)
		}
	}
}

// TestRoomShutdownDrain verifies the close protocol: the gate stops new
// events first, already-queued events are processed in order, resources are
// released, and post-close events get an explicit rejection without waiting.
func TestRoomShutdownDrain(t *testing.T) {
	env := newRoomTestEnv(t)

	room, err := env.rooms.CreateRoom("drain-room")
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}

	const queuedRecords = 500

	// Enqueue records asynchronously through the actor event entry.
	for i := 1; i <= queuedRecords; i++ {
		if recordErr := room.Record(int64(i)); recordErr != nil {
			t.Fatalf("Record %d: %v", i, recordErr)
		}
	}

	// Close runs the ordered gate -> marker -> drain -> release protocol.
	report, closeErr := room.Close(10 * time.Second)
	if closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}

	if report == nil {
		t.Fatal("Close returned nil report")
	}

	if report.RecordCount != queuedRecords || len(report.Records) != queuedRecords {
		t.Fatalf("drained records=%d (len=%d), want %d",
			report.RecordCount, len(report.Records), queuedRecords)
	}

	for i, seq := range report.Records {
		if seq != int64(i+1) {
			t.Fatalf("drain order broken at index %d: seq=%d want %d", i, seq, i+1)
		}
	}

	if room.Phase() != RoomPhaseClosed {
		t.Fatalf("room phase=%v want closed", room.Phase())
	}

	// A3: every post-close entry point must return an explicit error fast.
	postCloseCalls := map[string]func() error{
		"Query": func() error {
			_, err := room.Request(RoomActionQuery, helpers.H{}, time.Second)
			return err
		},
		"Join": func() error {
			_, err := room.Join("late-player", "late-conn", 1)
			return err
		},
		"Message": func() error {
			_, err := room.Message("late-player", "late-conn", 1, "x", nil)
			return err
		},
		"Tell": func() error {
			return room.Tell(RoomActionPing, helpers.H{})
		},
	}

	for name, call := range postCloseCalls {
		started := time.Now()
		err := call()
		elapsed := time.Since(started)

		if err == nil {
			t.Errorf("post-close %s must be rejected", name)
			continue
		}

		if !errors.Is(err, ErrRoomClosed) && !strings.Contains(err.Error(), "room is closed") {
			t.Errorf("post-close %s returned unexpected error: %v", name, err)
		}

		if elapsed > time.Second {
			t.Errorf("post-close %s blocked for %v (caller would wait)", name, elapsed)
		}

		t.Logf("post-close %s rejected in %v: %v", name, elapsed, err)
	}

	// The actor itself was deregistered during Close: direct manager entry
	// must fail explicitly instead of panicking or hanging.
	_, err = env.mgr.RequestResultTimeout(room.ActorID(), RoomActionQuery, helpers.H{}, time.Second)
	if err == nil || !strings.Contains(err.Error(), "not registered") {
		t.Fatalf("direct manager request after close must report not registered, got %v", err)
	}

	// Close is idempotent and never blocks.
	secondReport, secondErr := room.Close(time.Second)
	if secondErr != nil {
		t.Fatalf("second Close: %v", secondErr)
	}

	if secondReport == nil || secondReport.RecordCount != queuedRecords {
		t.Fatalf("idempotent Close returned unexpected report: %+v", secondReport)
	}

	// Concurrent close-vs-submit race on a second room: every caller must
	// either succeed or receive an explicit error, never hang.
	raceRoom, err := env.rooms.CreateRoom("close-race")
	if err != nil {
		t.Fatalf("CreateRoom close-race: %v", err)
	}

	var raceWG sync.WaitGroup
	const raceCallers = 32

	for caller := 0; caller < raceCallers; caller++ {
		raceWG.Add(1)

		go func(callerID int) {
			defer raceWG.Done()

			for i := 0; i < 50; i++ {
				action := i % 3

				switch action {
				case 0:
					_, _ = raceRoom.Request(RoomActionQuery, helpers.H{}, 2*time.Second)
				case 1:
					_ = raceRoom.Record(int64(callerID*1000 + i))
				case 2:
					_, _ = raceRoom.Join(fmt.Sprintf("race-close-%d", callerID),
						fmt.Sprintf("rc-%d-%d", callerID, i), uint64(i+1))
				}
			}
		}(caller)
	}

	// Give callers a moment to queue, then close concurrently.
	time.Sleep(20 * time.Millisecond)

	closeDone := make(chan struct{})
	go func() {
		_, _ = raceRoom.Close(10 * time.Second)
		close(closeDone)
	}()

	waitDone := make(chan struct{})
	go func() {
		raceWG.Wait()
		close(waitDone)
	}()

	select {
	case <-waitDone:
	case <-time.After(15 * time.Second):
		t.Fatal("concurrent submitters hung during close race")
	}

	select {
	case <-closeDone:
	case <-time.After(15 * time.Second):
		t.Fatal("Close hung under concurrent submitters")
	}

	if raceRoom.Phase() != RoomPhaseClosed {
		t.Fatalf("race room phase=%v want closed", raceRoom.Phase())
	}
}
