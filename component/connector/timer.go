package connector

import (
	"github.com/kudoochui/kudos/utils/timer"
	"sync"
	"sync/atomic"
	"time"
)


type Timers struct {
	dispatcher  *timer.Dispatcher
	timerDispatcherLen int
	closed 		int32
	closeOnce	sync.Once
}

func NewTimer() *Timers {
	return &Timers{
		timerDispatcherLen: 20,
		dispatcher:         timer.NewDispatcher(20),
	}
}

type TimeJob struct {
	timeout 	time.Duration
	cronExpr *timer.CronExpr
	f 		func()
}

// RunTimer consumes fired timers until closeSig is closed. After it returns
// the dispatcher is closed and no timer goroutine is left behind.
func (t *Timers) RunTimer(closeSig chan bool) {
	for {
		select {
		case <-closeSig:
			t.Close()
			return
		case tt := <-t.dispatcher.ChanTimer:
			tt.Cb()
		}
	}
}

func (t *Timers) AfterFunc(d time.Duration, cb func()) *timer.Timer {
	if atomic.LoadInt32(&t.closed) == 1 {
		return nil
	}
	return t.dispatcher.AfterFunc(d, cb)
}

func (t *Timers) CronFunc(cronExpr *timer.CronExpr, cb func()) *timer.Cron {
	if atomic.LoadInt32(&t.closed) == 1 {
		return nil
	}
	return t.dispatcher.CronFunc(cronExpr, cb)
}

// ClearTimeout stops a pending timer. It is safe to call with a nil handler,
// after the timer fired, and after the timers loop was closed.
func (t *Timers) ClearTimeout(handler *timer.Timer){
	if handler == nil {
		return
	}
	handler.Stop()
}

// Close shuts the dispatcher down: pending timer goroutines exit instead of
// leaking, and subsequent AfterFunc/CronFunc calls become no-ops.
func (t *Timers) Close() {
	t.closeOnce.Do(func() {
		atomic.StoreInt32(&t.closed, 1)
		t.dispatcher.Close()
	})
}
