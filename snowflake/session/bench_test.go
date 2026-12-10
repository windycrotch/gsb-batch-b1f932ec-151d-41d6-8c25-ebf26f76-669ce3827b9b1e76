package session

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/turbot/steampipe-plugin-snowflake/snowflake/session/fakesnow"
)

// runMixBench is the benchmark-friendly variant of the 20-query / 5-canceled
// performance mix used by TestPerformanceBudget20ConcurrentWith5Canceled.
func runMixBench(mgr *Manager, n, canceled int, cancelAfter time.Duration) {
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			if i < canceled {
				time.AfterFunc(cancelAfter, cancel)
				_, _ = mgr.QueryContext(ctx, "SLOW")
				return
			}
			rows, err := mgr.QueryContext(ctx, "NORMAL")
			if err != nil {
				return
			}
			_, _, _ = scanToken(rows)
			_ = rows.Close()
		}(i)
	}
	wg.Wait()
}

// BenchmarkConcurrentMix benchmarks the acceptance workload: 20 concurrent
// queries per iteration, 5 canceled after 2ms, fake normal latency 1ms.
//
//	go test ./snowflake/session/ -bench BenchmarkConcurrentMix -benchtime=200x
func BenchmarkConcurrentMix(b *testing.B) {
	bd := fakesnow.NewBackend("tok-bench")
	bd.QueryDelay = time.Millisecond
	mgr := New(
		func(_ context.Context, token string) (QueryExecutor, error) {
			return bd.OpenDB(token)
		},
		WithInitialToken("tok-bench"),
		WithAuthClassifier(fakeAuthClassifier),
	)
	b.Cleanup(func() { _ = mgr.Close() })

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		runMixBench(mgr, 20, 5, 2*time.Millisecond)
	}
}

// BenchmarkTokenRefreshDedup measures a burst of concurrent expired-token
// recoveries where the refresh itself is a fast in-memory function. Each
// iteration resets the backend to the expired state and uses a refresh that
// issues a fresh token.
func BenchmarkTokenRefreshDedup(b *testing.B) {
	bd := fakesnow.NewBackend("tok-old")
	refreshCalls := 0
	var refreshMu sync.Mutex
	mgr := New(
		func(_ context.Context, token string) (QueryExecutor, error) {
			return bd.OpenDB(token)
		},
		WithInitialToken("tok-old"),
		WithAuthClassifier(fakeAuthClassifier),
		WithTokenRefresher(func(context.Context) (string, error) {
			refreshMu.Lock()
			refreshCalls++
			n := refreshCalls
			refreshMu.Unlock()
			tok := "tok-new"
			bd.SetTokens(tok)
			// Simulate a small OAuth round-trip.
			time.Sleep(20 * time.Millisecond)
			_ = n
			return tok, nil
		}),
	)
	b.Cleanup(func() { _ = mgr.Close() })

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		bd.SetTokens("tok-old")
		bd.Expire("tok-old")
		var wg sync.WaitGroup
		for j := 0; j < 20; j++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rows, err := mgr.QueryContext(context.Background(), "SHOW DATABASES")
				if err == nil {
					_ = rows.Close()
				}
			}()
		}
		wg.Wait()
	}
}
