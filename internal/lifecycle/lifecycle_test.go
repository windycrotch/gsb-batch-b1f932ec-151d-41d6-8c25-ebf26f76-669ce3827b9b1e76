package lifecycle

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNew_NotShuttingDown(t *testing.T) {
	lc := New()
	assert.False(t, lc.IsShuttingDown())
	assert.Equal(t, int64(0), lc.Active())

	// Before shutdown the channel must remain open.
	select {
	case <-lc.ShutdownChan():
		t.Fatal("ShutdownChan closed before BeginShutdown")
	default:
	}
}

func TestShutdownChan_ClosedOnBeginShutdown(t *testing.T) {
	lc := New()
	lc.BeginShutdown()

	select {
	case <-lc.ShutdownChan():
	case <-time.After(time.Second):
		t.Fatal("ShutdownChan was not closed by BeginShutdown")
	}
}

func TestBegin_EndTracksActiveCount(t *testing.T) {
	lc := New()

	end1, err := lc.Begin()
	require.NoError(t, err)
	require.NotNil(t, end1)
	assert.Equal(t, int64(1), lc.Active())

	end2, err := lc.Begin()
	require.NoError(t, err)
	assert.Equal(t, int64(2), lc.Active())

	end1()
	assert.Equal(t, int64(1), lc.Active())
	end2()
	assert.Equal(t, int64(0), lc.Active())

	// End must be idempotent.
	end1()
	assert.Equal(t, int64(0), lc.Active())
}

func TestBegin_RejectedAfterShutdown(t *testing.T) {
	lc := New()

	end, err := lc.Begin()
	require.NoError(t, err)

	lc.BeginShutdown()
	assert.True(t, lc.IsShuttingDown())

	_, err = lc.Begin()
	assert.ErrorIs(t, err, ErrServerShuttingDown)

	// In-flight work can still complete.
	end()
	assert.Equal(t, int64(0), lc.Active())

	// Repeated Begin keeps failing; repeated BeginShutdown is harmless.
	lc.BeginShutdown()
	_, err = lc.Begin()
	assert.ErrorIs(t, err, ErrServerShuttingDown)
}

func TestBeginShutdown_WithNoInFlightWork_UnblocksWait(t *testing.T) {
	lc := New()
	lc.BeginShutdown()

	done := make(chan struct{})
	go func() {
		lc.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Wait did not return after shutdown with no in-flight work")
	}
}

func TestWait_BlocksUntilInFlightEnds(t *testing.T) {
	lc := New()
	end, err := lc.Begin()
	require.NoError(t, err)

	lc.BeginShutdown()

	finished := make(chan struct{})
	go func() {
		lc.Wait()
		close(finished)
	}()

	// Still in flight: Wait must remain blocked.
	select {
	case <-finished:
		t.Fatal("Wait returned while work was still in flight")
	case <-time.After(50 * time.Millisecond):
	}

	end()

	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("Wait did not return after in-flight work ended")
	}
}

func TestWaitCtx_Deadline(t *testing.T) {
	lc := New()
	end, err := lc.Begin()
	require.NoError(t, err)
	defer end()
	lc.BeginShutdown()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	assert.ErrorIs(t, lc.WaitCtx(ctx), context.DeadlineExceeded)
}

func TestWaitCtx_CompletesWhenDrained(t *testing.T) {
	lc := New()
	end, err := lc.Begin()
	require.NoError(t, err)
	lc.BeginShutdown()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	go func() {
		time.Sleep(20 * time.Millisecond)
		end()
	}()

	require.NoError(t, lc.WaitCtx(ctx))
}

func TestWaitChan_ClosedAfterDrain(t *testing.T) {
	lc := New()
	end, err := lc.Begin()
	require.NoError(t, err)
	lc.BeginShutdown()

	select {
	case <-lc.WaitChan():
		t.Fatal("WaitChan closed before work ended")
	default:
	}

	end()

	select {
	case <-lc.WaitChan():
	case <-time.After(2 * time.Second):
		t.Fatal("WaitChan was not closed after drain")
	}
}

// TestBeginShutdown_ConcurrentBegins exercises the shutdown/begin race:
// work registered before the flip completes; work after the flip is rejected.
func TestBeginShutdown_ConcurrentBegins(t *testing.T) {
	lc := New()

	const workers = 100
	var accepted, rejected atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})

	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			end, err := lc.Begin()
			if err != nil {
				if errors.Is(err, ErrServerShuttingDown) {
					rejected.Add(1)
				}
				return
			}
			accepted.Add(1)
			end()
		}()
	}

	close(start)
	lc.BeginShutdown()
	wg.Wait()

	assert.Equal(t, int64(workers), accepted.Load()+rejected.Load())
	// After the flip, every further Begin must be rejected deterministically.
	_, err := lc.Begin()
	assert.ErrorIs(t, err, ErrServerShuttingDown)

	// And the drain channel must eventually close (all accepted work ended).
	lc.Wait()
}
