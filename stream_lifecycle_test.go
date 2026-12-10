package ringbuf_test

// Verification samples for the live-stream lifecycle: reconnect resume,
// out-of-window resume targets, Close() racing writes (drain-on-shutdown)
// and slow-subscriber eviction. All assertions are deterministic, so repeated
// runs (-count=N) are stable.

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/golang-cz/ringbuf"
)

// readAll drains the subscriber until an error and returns the items and the
// terminal error.
func readAll[T any](sub *ringbuf.Subscriber[T], batch int) ([]T, error) {
	var out []T
	items := make([]T, batch)
	for {
		n, err := sub.Read(items)
		out = append(out, items[:n]...)
		if err != nil {
			return out, err
		}
	}
}

// Scenario 1: normal resume. A reconnecting subscriber resumes exactly after the
// last processed event while the target is still in the readable window.
func TestReconnectResumeWithinWindow(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for iter := range 100 {
		stream := ringbuf.New[int](256)
		// Subscribed before the first write: sees every event.
		sub1 := stream.Subscribe(ctx, nil)
		for id := 0; id < 100; id++ {
			stream.Write(id)
		}

		// The first incarnation processes events 0..39.
		got, err := readAllN(sub1, 40)
		if err != nil {
			t.Fatalf("iter %d: %v", iter, err)
		}
		for i, v := range got {
			if v != i {
				t.Fatalf("iter %d: first read got %v at %d", iter, v, i)
			}
		}
		lastProcessed := got[len(got)-1] // 39

		// Reconnect: resume right after the last processed event.
		sub2 := stream.Subscribe(ctx, &ringbuf.SubscribeOpts{MaxLag: 200})
		if !sub2.SeekAfter(func(v int) int { return v - lastProcessed }) {
			t.Fatalf("iter %d: target %d should be in the window", iter, lastProcessed)
		}

		// More events arrive after the reconnect.
		for id := 100; id < 110; id++ {
			stream.Write(id)
		}
		stream.Close()

		rest, err := readAll(sub2, 8)
		if !errors.Is(err, io.EOF) {
			t.Fatalf("iter %d: expected EOF after drain, got %v", iter, err)
		}
		// No duplicates, no loss: exactly 40..109.
		if len(rest) != 70 {
			t.Fatalf("iter %d: expected 70 events after resume, got %d", iter, len(rest))
		}
		for i, v := range rest {
			if v != 40+i {
				t.Fatalf("iter %d: resume got %v, want %d", iter, v, 40+i)
			}
		}
	}
}

func readAllN[T any](sub *ringbuf.Subscriber[T], count int) ([]T, error) {
	var out []T
	items := make([]T, 1)
	for len(out) < count {
		n, err := sub.Read(items)
		out = append(out, items[:n]...)
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

// Scenario 2: resume target outside the window. The subscriber must tail the
// stream and must never return an overwritten (stale) event.
func TestReconnectTargetOutsideWindow(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stream := ringbuf.New[int](256)

	// 300 events through a 256-slot buffer: events 0..43 are overwritten.
	for id := 0; id < 300; id++ {
		stream.Write(id)
	}

	sub := stream.Subscribe(ctx, &ringbuf.SubscribeOpts{MaxLag: 200})

	// Target long overwritten: no exact match, subscriber tails.
	if sub.SeekAfter(func(v int) int { return v - 5 }) {
		t.Fatal("overwritten target must not be found")
	}

	// Target not written yet: no exact match, subscriber tails.
	sub2 := stream.Subscribe(ctx, &ringbuf.SubscribeOpts{MaxLag: 200})
	if sub2.SeekAfter(func(v int) int { return v - 10_000 }) {
		t.Fatal("future target must not be found")
	}

	// Only events written after the failed seeks may arrive.
	for id := 300; id < 310; id++ {
		stream.Write(id)
	}
	stream.Close()

	for name, s := range map[string]*ringbuf.Subscriber[int]{"overwritten": sub, "future": sub2} {
		got, err := readAll(s, 4)
		if !errors.Is(err, io.EOF) {
			t.Fatalf("%s: expected EOF, got %v", name, err)
		}
		if len(got) != 10 {
			t.Fatalf("%s: expected the 10 new events, got %d (%v)", name, len(got), got)
		}
		for i, v := range got {
			if v != 300+i {
				t.Fatalf("%s: got stale/out-of-order event %v, want %d", name, v, 300+i)
			}
		}
	}
}

// Scenario 3a: drain-on-shutdown. A subscriber that fell behind past MaxLag while
// the stream was open must still drain everything intact once the stream is
// closed: the writer is gone, so no slot can be overwritten anymore.
func TestCloseDrainAfterFallingBehind(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stream := ringbuf.New[int](1000)

	// Subscriber stalls at position 0 while 950 events land: lag 950 > MaxLag 100.
	sub := stream.Subscribe(ctx, &ringbuf.SubscribeOpts{MaxLag: 100})
	for id := 0; id < 950; id++ {
		stream.Write(id)
	}
	stream.Close()

	got, err := readAll(sub, 64)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF after draining a closed stream, got %v (read %d items)", err, len(got))
	}
	if len(got) != 950 {
		t.Fatalf("expected all 950 written events to drain after Close, got %d", len(got))
	}
	for i, v := range got {
		if v != i {
			t.Fatalf("drained event %v at position %d", v, i)
		}
	}

	// Data already overwritten at Close() time stays lost: lag 1200 > size 1000.
	stream2 := ringbuf.New[int](1000)
	slow := stream2.Subscribe(ctx, &ringbuf.SubscribeOpts{MaxLag: 100})
	for id := 0; id < 1200; id++ {
		stream2.Write(id)
	}
	stream2.Close()
	if _, err := readAll(slow, 64); !errors.Is(err, ringbuf.ErrTooSlow) {
		t.Fatalf("expected ErrTooSlow for overwritten data, got %v", err)
	}
}

// Scenario 3b: resume against a closed stream. The searchable window widens to
// the whole frozen buffer, so a target further back than MaxLag still locates.
func TestReconnectSeekOnClosedStream(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stream := ringbuf.New[int](1000)
	for id := 0; id < 950; id++ {
		stream.Write(id)
	}
	stream.Close()

	// Target 50 is 900 behind the tail: beyond MaxLag 100, but intact in the buffer.
	sub := stream.Subscribe(ctx, &ringbuf.SubscribeOpts{MaxLag: 100})
	if !sub.SeekAfter(func(v int) int { return v - 50 }) {
		t.Fatal("target intact in the frozen buffer should be found after Close")
	}
	got, err := readAll(sub, 128)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF, got %v", err)
	}
	if len(got) != 899 || got[0] != 51 || got[len(got)-1] != 949 {
		t.Fatalf("expected events 51..949, got %d items (%v...)", len(got), got[:min(3, len(got))])
	}
}

// Scenario 3c: Close() racing concurrent writes. Every subscriber drains exactly
// the written prefix and then gets io.EOF; nobody blocks past the shutdown budget.
func TestCloseDrainRacingWrites(t *testing.T) {
	for iter := range 100 {
		stream := ringbuf.New[int](2048)
		ctx := context.Background()

		const subs = 16
		subs_ := make([]*ringbuf.Subscriber[int], subs)
		for i := range subs_ {
			// Subscribed before the first write: must see every event.
			subs_[i] = stream.Subscribe(ctx, &ringbuf.SubscribeOpts{MaxLag: 1500})
		}

		// Writer races with Close(). At most 1000 events: lag stays below MaxLag,
		// so no subscriber can be evicted and every written event must drain.
		total := make(chan int, 1)
		go func() {
			n := 0
			for id := 0; id < 1000; id++ {
				if err := stream.Write(id); err != nil {
					break
				}
				n++
				time.Sleep(10 * time.Microsecond)
			}
			total <- n
		}()

		// Close at a varying point in the writer's run.
		time.Sleep(time.Duration(iter%10) * 300 * time.Microsecond)
		closeStart := time.Now()
		stream.Close()
		want := <-total

		var wg sync.WaitGroup
		counts := make([]int, subs)
		errs := make([]error, subs)
		for i, sub := range subs_ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var got []int
				got, errs[i] = readAll(sub, 13)
				for j, v := range got {
					if v != j {
						errs[i] = errors.New("out-of-order or missing event during drain")
						break
					}
				}
				counts[i] = len(got)
			}()
		}
		wg.Wait()
		drain := time.Since(closeStart)

		if drain > 2*time.Second {
			t.Fatalf("iter %d: drain took %v, budget is 2s", iter, drain)
		}
		for i := range subs_ {
			if !errors.Is(errs[i], io.EOF) {
				t.Fatalf("iter %d sub %d: expected EOF, got %v", iter, i, errs[i])
			}
			if counts[i] != want {
				t.Fatalf("iter %d sub %d: drained %d events, writer wrote %d", iter, i, counts[i], want)
			}
		}
	}
}

// Scenario 4: slow-subscriber eviction. While the stream is open, a subscriber
// lapped past MaxLag is dropped with ErrTooSlow; everything it read before the
// eviction was complete and in order.
func TestSlowSubscriberEvictedCleanly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stream := ringbuf.New[int](500)
	sub := stream.Subscribe(ctx, &ringbuf.SubscribeOpts{MaxLag: 200})

	for id := 0; id < 50; id++ {
		stream.Write(id)
	}

	// The subscriber keeps up so far: every event, in order.
	got, err := readAllN(sub, 50)
	if err != nil {
		t.Fatalf("unexpected error while keeping up: %v", err)
	}
	for i, v := range got {
		if v != i {
			t.Fatalf("got %v at position %d before eviction", v, i)
		}
	}

	// The subscriber stalls; the writer laps it past MaxLag.
	for id := 50; id < 1050; id++ {
		stream.Write(id)
	}

	// Evicted: ErrTooSlow, and it stays evicted. No torn or out-of-order event
	// is ever handed out.
	items := make([]int, 16)
	for range 3 {
		n, err := sub.Read(items)
		if !errors.Is(err, ringbuf.ErrTooSlow) {
			t.Fatalf("expected ErrTooSlow, got n=%d err=%v", n, err)
		}
		if n != 0 {
			t.Fatalf("evicted subscriber got %d items", n)
		}
	}
}

// Scenario 5 (scale): 1000 clients reconnecting at once against a live stream.
// Every located resume must start exactly after the client's last processed
// event, the P99 locate latency must stay under 5ms, and the whole fleet must
// drain within 2s of Close().
func TestReconnectStormDrain(t *testing.T) {
	const (
		clients = 1000
		size    = 8192
		maxLag  = 7000
		prefill = 2000
		more    = 2000 // total 4000 events: always within MaxLag, nobody laps
	)

	stream := ringbuf.New[int](size)
	ctx := context.Background()

	for id := 0; id < prefill; id++ {
		stream.Write(id)
	}

	// Continuous writer for the duration of the reconnect storm.
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for id := prefill; id < prefill+more; id++ {
			stream.Write(id)
			if id%50 == 0 {
				time.Sleep(50 * time.Microsecond)
			}
		}
	}()

	latencies := make([]time.Duration, clients)
	var wg sync.WaitGroup
	wg.Add(clients)
	for c := range clients {
		go func() {
			defer wg.Done()

			// Each client reconnects with its own last processed event.
			target := c % prefill
			sub := stream.Subscribe(ctx, &ringbuf.SubscribeOpts{MaxLag: maxLag})

			start := time.Now()
			found := sub.SeekAfter(func(v int) int { return v - target })
			latencies[c] = time.Since(start)

			if !found {
				t.Errorf("client %d: target %d must be in the window", c, target)
				return
			}

			// Resume exactly after the target, then read to the end of the stream.
			want := target + 1
			items := make([]int, 64)
			for {
				n, err := sub.Read(items)
				for _, v := range items[:n] {
					if v != want {
						t.Errorf("client %d: got event %d, want %d", c, v, want)
						return
					}
					want++
				}
				if err != nil {
					if !errors.Is(err, io.EOF) {
						t.Errorf("client %d: %v", c, err)
					}
					break
				}
			}
			if want != prefill+more {
				t.Errorf("client %d: drained up to event %d, want %d", c, want-1, prefill+more-1)
			}
		}()
	}

	<-writerDone
	closeStart := time.Now()
	stream.Close()
	wg.Wait()
	drain := time.Since(closeStart)

	slices.Sort(latencies)
	p50 := latencies[clients/2]
	p99 := latencies[clients*99/100]
	t.Logf("reconnect locate: p50=%v p99=%v max=%v; fleet drained in %v", p50, p99, latencies[clients-1], drain)

	if p99 > 5*time.Millisecond {
		t.Fatalf("reconnect locate P99 = %v, budget is 5ms", p99)
	}
	if drain > 2*time.Second {
		t.Fatalf("fleet drain took %v after Close, budget is 2s", drain)
	}
}
