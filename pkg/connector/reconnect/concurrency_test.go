package reconnect

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// TestConcurrentReconnect proves the concurrency budget: for one session many
// simultaneous reconnect triggers result in exactly ONE effective attempt; all
// losers return ErrBusy immediately (never queue), the network is dialed once
// per wave, and the winner converges to connected with a correct message
// stream. Run under -race in the probe.
func TestConcurrentReconnect(t *testing.T) {
	const waves = 3
	const contenders = 32

	for wave := 1; wave <= waves; wave++ {
		t.Run(string(rune('a'+wave-1))+"-wave", func(t *testing.T) {
			runConcurrencyWave(t, wave, contenders)
		})
	}
}

func runConcurrencyWave(t *testing.T, wave, contenders int) {
	t.Helper()
	ctx := context.Background()

	blockDial := make(chan struct{})
	dialStarted := make(chan struct{}, 1)
	net := NewSimNetwork(DialPlan{
		Delay:     0,
		BlockDial: blockDial,
		OnDialStart: func(int) {
			select {
			case dialStarted <- struct{}{}:
			default:
			}
		},
	})
	src := NewMessageSource(SourceConfig{
		SessionID:         "conc",
		ThreadCount:       2,
		MessagesPerThread: 4,
		ReplayLastN:       2,
		ReplayEvery:       1,
		Seed:              11,
	})
	s := NewSession(SessionConfig{
		ID:               "conc",
		Network:          net,
		Source:           src,
		Cache:            NewMemoryCache(),
		Sink:             NewCollectingSink(0),
		RetryBaseDelay:   time.Millisecond,
		LoopGraceTimeout: time.Second,
	})
	t.Cleanup(s.Close)

	// The winner acquires the gate and parks inside the blocked dial.
	winnerErr := make(chan error, 1)
	go func() { winnerErr <- s.Reconnect(ctx) }()
	select {
	case <-dialStarted:
	case <-time.After(testTimeout):
		t.Fatalf("wave %d: winner dial never started", wave)
	}

	// Launch all contenders simultaneously behind a barrier.
	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	type callResult struct {
		err     error
		latency time.Duration
	}
	results := make([]callResult, contenders)
	for i := 0; i < contenders; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			begin := time.Now()
			err := s.Reconnect(ctx)
			mu.Lock()
			results[i] = callResult{err: err, latency: time.Since(begin)}
			mu.Unlock()
		}(i)
	}
	close(start)

	// Every contender must fast-fail with ErrBusy while the winner is still
	// blocked in dial (so nothing is queued behind it).
	deadline := time.Now().Add(testTimeout)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := 0
		for _, r := range results {
			if r.err != nil || r.latency != 0 {
				done++
			}
		}
		mu.Unlock()
		if done == contenders {
			break
		}
		time.Sleep(time.Millisecond * 5)
	}

	busyCount := 0
	var maxBusy time.Duration
	mu.Lock()
	for i, r := range results {
		if r.err == nil && r.latency == 0 {
			t.Fatalf("wave %d: contender %d did not return", wave, i)
		}
		if errors.Is(r.err, ErrBusy) {
			busyCount++
			if r.latency > maxBusy {
				maxBusy = r.latency
			}
		} else {
			t.Fatalf("wave %d: contender %d got unexpected error %v", wave, i, r.err)
		}
	}
	mu.Unlock()
	if busyCount != contenders {
		t.Fatalf("wave %d: %d/%d contenders returned ErrBusy", wave, busyCount, contenders)
	}
	if maxBusy > 250*time.Millisecond {
		t.Fatalf("wave %d: slowest busy rejection took %v (>250ms) — requests are queueing", wave, maxBusy)
	}

	// The winner must still be in flight (blocked dial), proving contenders
	// did not wait for or block the effective attempt.
	select {
	case err := <-winnerErr:
		t.Fatalf("wave %d: winner finished before dial release with err=%v", wave, err)
	default:
	}

	// Exactly one dial attempt happened.
	if attempts := dialAttempts(t, net); attempts != 1 {
		t.Fatalf("wave %d: dial attempts = %d, want exactly 1 effective", wave, attempts)
	}
	if acq, rej := s.gate.Stats(); acq != 1 || rej != uint64(contenders) {
		t.Fatalf("wave %d: gate stats acquisitions=%d rejections=%d, want 1/%d", wave, acq, rej, contenders)
	}

	// Release the winner and wait for recovery.
	close(blockDial)
	select {
	case err := <-winnerErr:
		if err != nil {
			t.Fatalf("wave %d: winner reconnect failed: %v", wave, err)
		}
	case <-time.After(testTimeout):
		t.Fatalf("wave %d: winner did not finish after dial release", wave)
	}
	waitConnected(t, s)
	assertSinkCount(t, s, src.TotalMessages())
	assertNoDuplicates(t, s)

	s.Close()
	if active, loops := s.Resources(); active != 0 || loops != 0 {
		t.Fatalf("wave %d: resources remain after Close: conns=%d loops=%d", wave, active, loops)
	}
}
