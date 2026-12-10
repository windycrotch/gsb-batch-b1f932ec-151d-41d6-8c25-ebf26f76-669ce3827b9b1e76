package reconnect

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestReconnectCancelRecovery verifies that a reconnect cancelled mid-dial or
// mid-fetch tears down all resources, and that a subsequent trigger rebuilds a
// clean generation and reaches connected with exactly-once delivery. It also
// covers missing/corrupt cache fallback to the full path.
//
// The probe runs this with -count=5.
func TestReconnectCancelRecovery(t *testing.T) {
	t.Run("cancel during dial then recover repeatedly", func(t *testing.T) {
		ctx := context.Background()
		src := NewMessageSource(SourceConfig{
			SessionID:         "cancel-dial",
			ThreadCount:       2,
			MessagesPerThread: 4,
			ReplayLastN:       2,
			ReplayEvery:       1,
			Seed:              21,
		})
		net := NewSimNetwork(DialPlan{Delay: time.Millisecond})
		s := NewSession(SessionConfig{
			ID:               "cancel-dial",
			Network:          net,
			Source:           src,
			Cache:            NewMemoryCache(),
			Sink:             NewCollectingSink(0),
			RetryBaseDelay:   time.Millisecond,
			LoopGraceTimeout: time.Second,
		})
		t.Cleanup(s.Close)

		for cycle := 1; cycle <= 5; cycle++ {
			block := make(chan struct{})
			started := make(chan struct{}, 1)
			net.SetPlan(DialPlan{
				Delay:     0,
				BlockDial: block,
				OnDialStart: func(int) {
					select {
					case started <- struct{}{}:
					default:
					}
				},
			})

			cancelCtx, cancel := context.WithCancel(ctx)
			errCh := make(chan error, 1)
			go func() { errCh <- s.Reconnect(cancelCtx) }()

			select {
			case <-started:
			case <-time.After(testTimeout):
				cancel()
				t.Fatalf("cycle %d: blocked dial never started", cycle)
			}

			cancel()
			select {
			case err := <-errCh:
				if !errors.Is(err, ErrCanceled) {
					t.Fatalf("cycle %d: cancel error = %v, want ErrCanceled", cycle, err)
				}
			case <-time.After(testTimeout):
				t.Fatalf("cycle %d: cancelled reconnect did not return", cycle)
			}

			// Cancellation must release the gate, the (never-established)
			// connection and any generation loops immediately.
			if s.GateActive() {
				t.Fatalf("cycle %d: gate still active after cancel", cycle)
			}
			if active := net.ActiveConns(); active != 0 {
				t.Fatalf("cycle %d: active connections after cancel = %d, want 0", cycle, active)
			}
			if _, loops := s.Resources(); loops != 0 {
				t.Fatalf("cycle %d: generation loops alive after cancel = %d", cycle, loops)
			}
			if s.LeakCount() != 0 {
				t.Fatalf("cycle %d: cleanup leak count = %d", cycle, s.LeakCount())
			}
			if got := s.State(); got != StateIdle {
				t.Fatalf("cycle %d: state after cancel = %s, want idle", cycle, got)
			}

			// Re-issue from a clean state with a healthy network.
			net.SetPlan(DialPlan{Delay: 2 * time.Millisecond})
			if err := s.Reconnect(ctx); err != nil {
				t.Fatalf("cycle %d: recovery reconnect failed: %v", cycle, err)
			}
			waitConnected(t, s)
			assertSinkCount(t, s, src.TotalMessages())
			assertNoDuplicates(t, s)

			// The recovered connection must be closable cleanly on the next
			// cancel cycle's teardown; verify accounting stays balanced.
			opened, closed, _, _ := net.DialCounters()
			if opened <= closed {
				t.Fatalf("cycle %d: conn accounting opened=%d closed=%d", cycle, opened, closed)
			}
		}

		s.Close()
		if active := net.ActiveConns(); active != 0 {
			t.Fatalf("after final Close active conns = %d", active)
		}
	})

	t.Run("cancel during message fetch then recover", func(t *testing.T) {
		ctx := context.Background()
		src := NewMessageSource(SourceConfig{SessionID: "cancel-fetch", ThreadCount: 1, MessagesPerThread: 4, Seed: 31})
		net := NewSimNetwork(DialPlan{Delay: time.Millisecond})
		s := NewSession(SessionConfig{
			ID:               "cancel-fetch",
			Network:          net,
			Source:           src,
			Cache:            NewMemoryCache(),
			Sink:             NewCollectingSink(0),
			LoopGraceTimeout: time.Second,
		})
		t.Cleanup(s.Close)

		fetchStarted := make(chan struct{}, 1)
		blockFetch := make(chan struct{})
		src.SetFetchHook(func(hookCtx context.Context, _ int, _ int64) error {
			select {
			case fetchStarted <- struct{}{}:
			default:
			}
			select {
			case <-blockFetch:
				return nil
			case <-hookCtx.Done():
				return hookCtx.Err()
			}
		})

		cancelCtx, cancel := context.WithCancel(ctx)
		errCh := make(chan error, 1)
		go func() { errCh <- s.Reconnect(cancelCtx) }()
		select {
		case <-fetchStarted:
		case <-time.After(testTimeout):
			cancel()
			t.Fatal("fetch hook never started")
		}
		cancel()
		select {
		case err := <-errCh:
			if !errors.Is(err, ErrCanceled) {
				t.Fatalf("fetch cancel error = %v, want ErrCanceled", err)
			}
		case <-time.After(testTimeout):
			t.Fatal("cancelled fetch reconnect did not return")
		}
		close(blockFetch) // unblock the hook if the cancellation path raced

		if active := net.ActiveConns(); active != 0 {
			t.Fatalf("active conns after fetch cancel = %d, want 0", active)
		}

		// Remove the blocking hook and recover.
		src.SetFetchHook(nil)
		if err := s.Reconnect(ctx); err != nil {
			t.Fatalf("recovery after fetch cancel: %v", err)
		}
		waitConnected(t, s)
		assertSinkCount(t, s, src.TotalMessages())
		assertNoDuplicates(t, s)
	})

	t.Run("missing cache falls back to full path", func(t *testing.T) {
		dir := t.TempDir()
		cache, err := NewFileCache(dir, "missing-cache-session")
		if err != nil {
			t.Fatal(err)
		}
		src := NewMessageSource(SourceConfig{SessionID: "cache-missing", ThreadCount: 2, MessagesPerThread: 3, Seed: 41})
		s := NewSession(SessionConfig{
			ID:               "cache-missing",
			Network:          NewSimNetwork(DialPlan{Delay: time.Millisecond}),
			Source:           src,
			Cache:            cache,
			Sink:             NewCollectingSink(0),
			LoopGraceTimeout: time.Second,
		})
		t.Cleanup(s.Close)

		if err := s.Connect(context.Background()); err != nil {
			t.Fatalf("connect with missing cache: %v", err)
		}
		waitConnected(t, s)
		if mode := s.BootstrapMode(); mode != BootstrapFull {
			t.Fatalf("bootstrap mode = %s, want full (missing cache)", mode)
		}
		if s.CacheFallbackCount() == 0 {
			t.Fatal("expected missing cache to be counted as a fallback")
		}
		assertSinkCount(t, s, src.TotalMessages())
		assertNoDuplicates(t, s)
	})

	t.Run("corrupt cache falls back to full path", func(t *testing.T) {
		cases := []struct {
			name string
			raw  []byte
		}{
			{"garbage-json", []byte("{this is not json")},
			{"wrong-version", []byte(`{"version":999,"session_id":"corrupt"}`)},
			{"wrong-session", []byte(`{"version":1,"session_id":"other-session","sync_cursor":1}`)},
			{"empty-payload", []byte{}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				cache, err := NewFileCache(dir, "corrupt-cache-session")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(cache.Path(), tc.raw, 0o644); err != nil {
					t.Fatal(err)
				}
				src := NewMessageSource(SourceConfig{SessionID: "cache-corrupt", ThreadCount: 1, MessagesPerThread: 4, Seed: 51})
				s := NewSession(SessionConfig{
					ID:               "cache-corrupt",
					Network:          NewSimNetwork(DialPlan{Delay: time.Millisecond}),
					Source:           src,
					Cache:            cache,
					Sink:             NewCollectingSink(0),
					LoopGraceTimeout: time.Second,
				})
				t.Cleanup(s.Close)

				if err := s.Connect(context.Background()); err != nil {
					t.Fatalf("connect with corrupt cache (%s): %v", tc.name, err)
				}
				waitConnected(t, s)
				if mode := s.BootstrapMode(); mode != BootstrapFull {
					t.Fatalf("bootstrap mode = %s, want full for corrupt cache %s", mode, tc.name)
				}
				if s.CacheFallbackCount() == 0 {
					t.Fatal("corrupt cache fallback not counted")
				}
				// The corrupt record is discarded and the successful full sync
				// commits a fresh valid checkpoint at the same path.
				raw, err := os.ReadFile(cache.Path())
				if err != nil {
					t.Fatalf("fresh checkpoint should be written: %v", err)
				}
				cp, err := DecodeCheckpoint(raw)
				if err != nil {
					t.Fatalf("replacement checkpoint invalid: %v (raw=%q)", err, raw)
				}
				if cp.SessionID != "cache-corrupt" {
					t.Fatalf("replacement checkpoint session = %q", cp.SessionID)
				}
				assertSinkCount(t, s, src.TotalMessages())
				assertNoDuplicates(t, s)
			})
		}
	})

	t.Run("valid cache resumes cached path without duplicates", func(t *testing.T) {
		cache := NewMemoryCache()
		src := NewMessageSource(SourceConfig{
			SessionID:         "cache-valid",
			ThreadCount:       2,
			MessagesPerThread: 6,
			ReplayLastN:       4,
			ReplayEvery:       1,
			Seed:              61,
		})
		s := NewSession(SessionConfig{
			ID:               "cache-valid",
			Network:          NewSimNetwork(DialPlan{Delay: time.Millisecond}),
			Source:           src,
			Cache:            cache,
			Sink:             NewCollectingSink(0),
			LoopGraceTimeout: time.Second,
		})
		t.Cleanup(s.Close)

		if err := s.Connect(context.Background()); err != nil {
			t.Fatal(err)
		}
		waitConnected(t, s)
		if mode := s.BootstrapMode(); mode != BootstrapFull {
			t.Fatalf("initial mode = %s, want full", mode)
		}
		if saved, _ := cache.Counts(); saved != 1 {
			t.Fatalf("expected one checkpoint save after initial connect, got %d", saved)
		}

		for i := 0; i < 8; i++ {
			if err := s.Reconnect(context.Background()); err != nil {
				t.Fatalf("reconnect %d: %v", i+1, err)
			}
			waitConnected(t, s)
		}
		if mode := s.BootstrapMode(); mode != BootstrapCached {
			t.Fatalf("after reconnects mode = %s, want cached", mode)
		}
		assertSinkCount(t, s, src.TotalMessages())
		assertNoDuplicates(t, s)
		if s.Progress().SuppressedCount() < int64(8*4) {
			t.Fatalf("expected replay suppression >= %d, got %d", 8*4, s.Progress().SuppressedCount())
		}
	})

	t.Run("file cache survives a new session instance", func(t *testing.T) {
		// Simulate process restart: a fresh Session over the same FileCache,
		// sharing the durable processing-progress record and downstream sink
		// (the bridge's Matrix DB). The cached cursor is at the head, so the
		// restarted session resumes via the cached path and must not re-deliver
		// the pool even when the source replays its trailing batch.
		dir := t.TempDir()
		cache, err := NewFileCache(dir, "restart-session")
		if err != nil {
			t.Fatal(err)
		}
		durableProgress := NewProgressTracker()
		sharedSink := NewCollectingSink(0)
		src1 := NewMessageSource(SourceConfig{
			SessionID: "restart-session", ThreadCount: 1, MessagesPerThread: 5,
			ReplayLastN: 3, ReplayEvery: 1, Seed: 71,
		})
		s1 := NewSession(SessionConfig{
			ID: "restart-session", Network: NewSimNetwork(DialPlan{Delay: time.Millisecond}),
			Source: src1, Cache: cache, Progress: durableProgress, Sink: sharedSink,
			LoopGraceTimeout: time.Second,
		})
		if err := s1.Connect(context.Background()); err != nil {
			t.Fatal(err)
		}
		waitConnected(t, s1)
		s1.Close()

		cache2, err := NewFileCache(dir, "restart-session")
		if err != nil {
			t.Fatal(err)
		}
		src2 := NewMessageSource(SourceConfig{
			SessionID: "restart-session", ThreadCount: 1, MessagesPerThread: 5,
			ReplayLastN: 3, ReplayEvery: 1, Seed: 71,
		})
		s2 := NewSession(SessionConfig{
			ID: "restart-session", Network: NewSimNetwork(DialPlan{Delay: time.Millisecond}),
			Source: src2, Cache: cache2, Progress: durableProgress, Sink: sharedSink,
			LoopGraceTimeout: time.Second,
		})
		t.Cleanup(s2.Close)
		if err := s2.Connect(context.Background()); err != nil {
			t.Fatalf("restart connect: %v", err)
		}
		waitConnected(t, s2)
		if mode := s2.BootstrapMode(); mode != BootstrapCached {
			t.Fatalf("restart mode = %s, want cached", mode)
		}
		// The durable sink received the pool exactly once across both instances;
		// the restart's replayed trailing batch was suppressed by progress.
		assertSinkCount(t, s2, src1.TotalMessages())
		assertNoDuplicates(t, s2)
		if durableProgress.SuppressedCount() == 0 {
			t.Fatal("expected restart replay to be suppressed by durable progress")
		}
		if _, err := os.Stat(filepath.Join(dir, "restart-session.checkpoint.json")); err != nil {
			t.Fatalf("checkpoint file missing after restart: %v", err)
		}
	})
}
