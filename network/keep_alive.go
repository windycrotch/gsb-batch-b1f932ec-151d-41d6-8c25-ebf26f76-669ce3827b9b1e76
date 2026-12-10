package network

import (
	"github.com/Cyinx/einx/event"
	"github.com/Cyinx/einx/slog"
	"github.com/Cyinx/einx/timer"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

type EventQueue = event.EventQueue

const KEEP_ALIVE_POLL_COUNT = 128

type PingEventMsg struct {
	Sender Linker
	Op     int
	Tick   int64
}

func (this *PingEventMsg) GetType() event.EventType {
	return 0
}

func (this *PingEventMsg) GetSender() Agent {
	return nil
}

func (this *PingEventMsg) Reset() {
	this.Sender = nil
	this.Op = 0
}

const (
	PING_OP_TYPE_ADD_PING = iota
	PING_OP_TYPE_REMOVE_PING
	PING_OP_TYPE_DO_PONG
)

var (
	//CHECKTIME is the maximum interval between two timer-wheel executions.
	CHECKTIME int64 = 256 //Millisecond
)

type TimerHandler = timer.TimerHandler
type TimerManager = timer.TimerManager

// PingMgr owns the heartbeat timer wheel and the per-linker recurring timer
// table. All map and timer-wheel mutations happen on its single run goroutine
// (events and timer callbacks are serialized there), which keeps the timer
// structure lock-free and race-free.
//
// Lifecycle: Start launches the loop (idempotent); Stop wakes it, drains
// queued control events, deletes every remaining timer and waits for the loop
// to exit. Start may be called again after Stop, which is needed when a test
// process runs several server generations against the process-global ping
// supervisor.
type PingMgr struct {
	timer_manager *TimerManager
	linkers       map[Linker]uint64
	linkerCount   int64 // atomic snapshot of len(linkers), maintained on the loop goroutine
	ev_queue      *EventQueue
	event_pool    *sync.Pool
	event_list    []interface{}
	event_count   uint32
	event_index   uint32

	lifecycleMu sync.Mutex
	loopActive  bool
	stopCh      chan struct{}
	doneCh      chan struct{}
}

var pingMgr = &PingMgr{
	timer_manager: timer.NewTimerManager(),
	linkers:       make(map[Linker]uint64),
	ev_queue:      event.NewEventQueue(),
	event_pool:    &sync.Pool{New: func() interface{} { return new(PingEventMsg) }},
	event_list:    make([]interface{}, KEEP_ALIVE_POLL_COUNT),
}

var beginTime = time.Now()

func UnixTS() int64 {
	tick := time.Since(beginTime).Nanoseconds()
	return int64(tick / 1e6)
}

// LinkerCount returns the number of linkers that currently own a heartbeat
// timer. It is the observable "residual heartbeat timers" gauge used by the
// shutdown acceptance checks.
func (p *PingMgr) LinkerCount() int64 {
	return atomic.LoadInt64(&p.linkerCount)
}

func (p *PingMgr) OnPing(args []interface{}) {
	linker := args[0].(Linker)
	if linker.Ping() == true {
		timer_id := p.timer_manager.AddTimer(uint64(linker.GetOption().ping_time), p.OnPing, linker)
		p.linkers[linker] = timer_id
		atomic.StoreInt64(&p.linkerCount, int64(len(p.linkers)))
	} else {
		// Ping() already terminated the connection; the recurring timer is
		// not re-armed and the linker leaves the table.
		delete(p.linkers, linker)
		atomic.StoreInt64(&p.linkerCount, int64(len(p.linkers)))
	}
}

func (p *PingMgr) AddPing(linker Linker) {
	if linker.GetOption().enable_ping == false {
		return
	}
	event_msg := p.event_pool.Get().(*PingEventMsg)
	event_msg.Sender = linker
	event_msg.Op = PING_OP_TYPE_ADD_PING
	p.ev_queue.Push(event_msg)
}

func (p *PingMgr) RemovePing(linker Linker) {
	event_msg := p.event_pool.Get().(*PingEventMsg)
	event_msg.Sender = linker
	event_msg.Op = PING_OP_TYPE_REMOVE_PING
	p.ev_queue.Push(event_msg)
}

func (p *PingMgr) DoPong(linker Linker, tick int64) {
	event_msg := p.event_pool.Get().(*PingEventMsg)
	event_msg.Sender = linker
	event_msg.Op = PING_OP_TYPE_DO_PONG
	event_msg.Tick = tick
	p.ev_queue.Push(event_msg)
}

// Start launches the ping event/timer loop. It is safe to call repeatedly.
func (p *PingMgr) Start() {
	p.lifecycleMu.Lock()
	if p.loopActive {
		p.lifecycleMu.Unlock()
		return
	}
	p.loopActive = true
	p.stopCh = make(chan struct{})
	p.doneCh = make(chan struct{})
	stopCh := p.stopCh
	doneCh := p.doneCh
	p.lifecycleMu.Unlock()

	go p.runLoop(stopCh, doneCh)
}

// Run keeps the historical entry point used by network.Run: it ensures the
// supervisor loop is running.
func (p *PingMgr) Run() {
	p.Start()
}

// Stop requests the loop to exit and waits (up to 2s) until all heartbeat
// timers have been deleted and the goroutine has returned.
func (p *PingMgr) Stop() {
	p.lifecycleMu.Lock()
	if !p.loopActive {
		p.lifecycleMu.Unlock()
		return
	}
	p.loopActive = false
	stopCh := p.stopCh
	doneCh := p.doneCh
	p.lifecycleMu.Unlock()

	close(stopCh)

	select {
	case <-doneCh:
	case <-time.After(2 * time.Second):
		slog.LogError("ping_mgr", "ping manager stop timed out waiting for loop exit")
	}
}

func (p *PingMgr) runLoop(stopCh <-chan struct{}, doneCh chan struct{}) {
	defer close(doneCh)
	defer func() {
		if r := recover(); r != nil {
			slog.LogError("ping_recovery", "recover error :%v", r)
			slog.LogError("ping_recovery", "%s", string(debug.Stack()))

			p.lifecycleMu.Lock()
			stopping := false
			select {
			case <-stopCh:
				stopping = true
			default:
			}
			if !stopping {
				p.loopActive = false
			}
			p.lifecycleMu.Unlock()

			if !stopping {
				// Continue serving heartbeat events after an unexpected
				// handler panic, matching the original self-healing behavior.
				p.Start()
			}
		}
	}()

	// A fresh loop starts with a clean batch window; any stale batch pointers
	// from a previous generation are discarded.
	p.event_count = 0
	p.event_index = 0

	var ticker = time.NewTicker(time.Duration(CHECKTIME) * time.Millisecond)
	defer ticker.Stop()

	timer_manager := p.timer_manager
	ev_queue := p.ev_queue
	event_list := p.event_list

	for {
		p.drainOneBatch(ev_queue, event_list)

		timer_manager.Execute(256)

		select {
		case <-stopCh:
			p.shutdownOnLoop(ev_queue, event_list)
			return
		default:
		}

		if ev_queue.WaitNotify() == false {
			continue
		}

		select {
		case <-stopCh:
			p.shutdownOnLoop(ev_queue, event_list)
			return
		case <-ev_queue.SemaChan():
		case <-ticker.C:
		}

		ev_queue.WaiterWake()
	}
}

// drainOneBatch processes at most KEEP_ALIVE_POLL_COUNT queued events.
func (p *PingMgr) drainOneBatch(ev_queue *EventQueue, event_list []interface{}) {
	if p.event_index >= p.event_count {
		p.event_count = ev_queue.Get(event_list, uint32(KEEP_ALIVE_POLL_COUNT))
		p.event_index = 0
	}

	for p.event_index < p.event_count {
		ping_event := event_list[p.event_index].(*PingEventMsg)
		event_list[p.event_index] = nil
		p.event_index++
		p.handle_event(ping_event)
		ping_event.Reset()
		p.event_pool.Put(ping_event)
	}
}

// shutdownOnLoop runs on the ping loop goroutine: it first drains every
// pending control event (so REMOVE_PING deletes its timer through the normal
// path), then deletes any timer still registered. Afterwards no heartbeat
// callback can ever fire again for this manager generation.
func (p *PingMgr) shutdownOnLoop(ev_queue *EventQueue, event_list []interface{}) {
	for {
		count := ev_queue.Get(event_list, uint32(KEEP_ALIVE_POLL_COUNT))
		if count == 0 {
			break
		}
		for i := uint32(0); i < count; i++ {
			ping_event := event_list[i].(*PingEventMsg)
			event_list[i] = nil
			p.handle_event(ping_event)
			ping_event.Reset()
			p.event_pool.Put(ping_event)
		}
	}

	for linker, timer_id := range p.linkers {
		p.timer_manager.DeleteTimer(timer_id)
		delete(p.linkers, linker)
	}
	atomic.StoreInt64(&p.linkerCount, 0)
}

func (p *PingMgr) handle_event(e *PingEventMsg) {
	linker := e.Sender
	switch e.Op {
	case PING_OP_TYPE_ADD_PING:
		timer_id := p.timer_manager.AddTimer(uint64(linker.GetOption().ping_time), p.OnPing, linker)
		p.linkers[linker] = timer_id
		atomic.StoreInt64(&p.linkerCount, int64(len(p.linkers)))
	case PING_OP_TYPE_REMOVE_PING:
		if timer_id, ok := p.linkers[linker]; ok == true {
			delete(p.linkers, linker)
			p.timer_manager.DeleteTimer(timer_id)
			atomic.StoreInt64(&p.linkerCount, int64(len(p.linkers)))
		}
	case PING_OP_TYPE_DO_PONG:
		linker.DoPong(e.Tick)
	default:
		slog.LogDebug("pingMgr", "unknown ping event type [%v]", e.Op)
	}
}
