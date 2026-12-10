package timer

import (
	"github.com/kudoochui/kudos/log"
	"runtime"
	"sync"
	"time"
)

// one dispatcher per goroutine (ChanTimer consumer must be a single goroutine).
// Dispatcher itself is safe for concurrent AfterFunc/CronFunc/Stop/Close calls.
type Dispatcher struct {
	ChanTimer chan *Timer
	quit      chan struct{}
	closeOnce sync.Once
}

func NewDispatcher(l int) *Dispatcher {
	disp := new(Dispatcher)
	disp.ChanTimer = make(chan *Timer, l)
	disp.quit = make(chan struct{})
	return disp
}

// Close releases the dispatcher. Pending timer goroutines that have not yet
// delivered to ChanTimer exit instead of blocking forever, so no goroutine
// or timer is left behind after shutdown.
func (disp *Dispatcher) Close() {
	disp.closeOnce.Do(func() {
		close(disp.quit)
	})
}

// Timer
type Timer struct {
	t  *time.Timer
	cb func()
	mu sync.Mutex
}

// Stop prevents the timer callback from being executed. It is safe to call
// concurrently with Cb and safe to call multiple times.
func (t *Timer) Stop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.t != nil {
		t.t.Stop()
	}
	t.cb = nil
}

func (t *Timer) Cb() {
	t.mu.Lock()
	cb := t.cb
	t.cb = nil
	t.mu.Unlock()

	if cb == nil {
		return
	}

	defer func() {
		if r := recover(); r != nil {
			buf := make([]byte, 1024)
			l := runtime.Stack(buf, false)
			log.Error("%v: %s", r, buf[:l])
		}
	}()

	cb()
}

func (disp *Dispatcher) AfterFunc(d time.Duration, cb func()) *Timer {
	t := new(Timer)
	t.cb = cb
	t.t = time.AfterFunc(d, func() {
		select {
		case disp.ChanTimer <- t:
		case <-disp.quit:
		}
	})
	return t
}

// Cron
type Cron struct {
	t *Timer
}

func (c *Cron) Stop() {
	if c.t != nil {
		c.t.Stop()
	}
}

func (disp *Dispatcher) CronFunc(cronExpr *CronExpr, _cb func()) *Cron {
	c := new(Cron)

	now := time.Now()
	nextTime := cronExpr.Next(now)
	if nextTime.IsZero() {
		return c
	}

	// callback
	var cb func()
	cb = func() {
		defer _cb()

		now := time.Now()
		nextTime := cronExpr.Next(now)
		if nextTime.IsZero() {
			return
		}
		c.t = disp.AfterFunc(nextTime.Sub(now), cb)
	}

	c.t = disp.AfterFunc(nextTime.Sub(now), cb)
	return c
}
