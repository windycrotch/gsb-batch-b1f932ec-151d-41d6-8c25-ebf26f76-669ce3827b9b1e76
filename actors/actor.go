package actors

import (
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kooinam/fab.io/logger"
)

// Actor mailbox lifecycle states.
const (
	actorStateOpen int32 = iota
	actorStateClosing
	actorStateClosed
)

// defaultMailboxCapacity bounds the per-root-actor event queue. It is large
// enough for bursty room traffic while sendEvent still rejects explicitly
// instead of blocking callers or growing memory without limit.
const defaultMailboxCapacity = 1024

// defaultRequestTimeout bounds synchronous Request/RequestResult waits so a
// misbehaving handler can never leave a caller waiting forever.
const defaultRequestTimeout = 10 * time.Second

// Actor is the base representation of actor in actor model
type Actor struct {
	manager        *Manager
	identifier     string
	root           *Actor
	parent         *Actor
	children       []*Actor
	actionsHandler *ActionsHandler
	ch             chan event
	isRoot         bool
	messages       []*Message
	mutex          *sync.Mutex
	lastRunnedAt   time.Time

	// lifecycle guards for a root actor's serial mailbox.
	state     int32
	sendMu    sync.Mutex
	done      chan struct{}
	closeOnce sync.Once
}

// makeRootActor used to instantiate root actor
func makeRootActor(manager *Manager, actable Actable) *Actor {
	identifier := actable.GetActorIdentifier()

	actor := &Actor{
		identifier: identifier,
		children:   []*Actor{},
		ch:         make(chan event, defaultMailboxCapacity),
		isRoot:     true,
		messages:   []*Message{},
		mutex:      &sync.Mutex{},
		done:       make(chan struct{}),
	}
	actor.actionsHandler = makeActionsHandler(manager, actor)
	actor.root = actor

	return actor
}

// makeChildActor used to instantiate actor instance
func makeChildActor(manager *Manager, actable Actable, parent *Actor) *Actor {
	root := parent.root
	identifier := actable.GetActorIdentifier()

	actor := &Actor{
		identifier: identifier,
		root:       root,
		parent:     parent,
		children:   []*Actor{},
		ch:         root.ch,
		messages:   []*Message{},
		mutex:      &sync.Mutex{},
	}
	actor.actionsHandler = makeActionsHandler(manager, actor)

	return actor
}

// Identifier used to identify mailbox's address of actor
func (actor *Actor) Identifier() string {
	return actor.identifier
}

// Root used to retrieve root parent of actor
func (actor *Actor) Root() *Actor {
	return actor.root
}

// RootIdentifier used to retrieve root parent's identifier of actor
func (actor *Actor) RootIdentifier() string {
	return actor.root.Identifier()
}

// Children used to retrieve actor's children actors
func (actor *Actor) Children() []*Actor {
	return actor.children
}

// ChildrenIdentifiers used to retrieve actor's children actors' identifiers
func (actor *Actor) ChildrenIdentifiers() []string {
	identifiers := []string{}

	for _, child := range actor.children {
		identifiers = append(identifiers, child.Identifier())
	}

	return identifiers
}

// LastRunnedAt used to retrieve actor's last runned at
func (actor *Actor) LastRunnedAt() time.Time {
	return actor.lastRunnedAt
}

func (actor *Actor) pushMessage(message *Message) {
	actor.mutex.Lock()
	defer actor.mutex.Unlock()

	actor.messages = append(actor.messages, message)
}

// start launches the serial event pump for a root actor. Child actors share
// their root's channel and never start their own pump.
func (actor *Actor) start() {
	if actor.ch == nil {
		actor.ch = make(chan event, defaultMailboxCapacity)
	}

	if actor.done == nil {
		actor.done = make(chan struct{})
	}

	go actor.pump()
}

// pump is the single serial consumer of the actor mailbox. Events are
// processed in FIFO order; a panic in one event is recovered so the pump and
// the actor's membership state keep serving subsequent events.
func (actor *Actor) pump() {
	defer close(actor.done)

	for event := range actor.ch {
		func() {
			defer func() {
				if r := recover(); r != nil {
					logger.Debug("actor %v panic while handling %v: %v\n%s", actor.identifier, event.name, r, debug.Stack())

					event.nak(fmt.Sprintf("actor panic: %v", r))
				}
			}()

			handled := actor.handleEvent(event)

			if !handled {
				event.nak("no registered actor for action")
			}
		}()
	}
}

// sendEvent enqueues an event with lifecycle safety.
//
// The send is serialized against shutdown's channel close via sendMu: either
// the event is enqueued before shutdown closes the channel, or the caller
// receives an explicit rejection. A closed channel is never sent on, so a
// late event after room/actor close cannot panic or block.
func (actor *Actor) sendEvent(event *event) error {
	if atomic.LoadInt32(&actor.state) != actorStateOpen {
		return ErrActorClosing
	}

	actor.sendMu.Lock()
	defer actor.sendMu.Unlock()

	if atomic.LoadInt32(&actor.state) != actorStateOpen {
		return ErrActorClosing
	}

	select {
	case actor.ch <- *event:
		return nil
	default:
		return ErrMailboxFull
	}
}

// request enqueues a synchronous event and waits for its single reply with a
// deadline. The reply channel is buffered so the serial pump never blocks on
// answering.
func (actor *Actor) request(eventName string, params map[string]interface{}, timeout time.Duration) (Response, error) {
	if timeout <= 0 {
		timeout = defaultRequestTimeout
	}

	resCh := make(chan Response, 1)
	event := makeEvent(actor.identifier, eventName, params, resCh, false)

	if err := actor.sendEvent(event); err != nil {
		return Response{}, err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case response := <-resCh:
		return response, nil
	case <-timer.C:
		return Response{}, ErrRequestTimeout
	}
}

// shutdown stops accepting new events, closes the mailbox and waits for the
// pump to finish draining every already-enqueued event. It is safe to call
// once per root actor.
func (actor *Actor) shutdown() {
	actor.closeOnce.Do(func() {
		atomic.StoreInt32(&actor.state, actorStateClosing)

		actor.sendMu.Lock()
		if actor.ch != nil {
			close(actor.ch)
		}
		actor.sendMu.Unlock()
	})

	if actor.done != nil {
		<-actor.done
	}

	atomic.StoreInt32(&actor.state, actorStateClosed)
}

func (actor *Actor) handleEvent(event event) bool {
	handled := false

	for _, child := range actor.children {
		if child.handleEvent(event) {
			handled = true
		}
	}

	if event.cascade || actor.identifier == event.actorIdentifier {
		// execute event handler
		actor.actionsHandler.handleEvent(event)

		handled = true
	}

	return handled
}

func (actor *Actor) registered() {
	parent := actor.parent

	if parent != nil {
		// is child actor
		parent.children = append(parent.children, actor)
	}
}

func (actor *Actor) unregistered() {
	parent := actor.parent

	if parent != nil {
		// is child actor
		index := -1

		for i, child := range parent.children {
			if child.identifier == actor.identifier {
				index = i

				break
			}
		}

		if index != -1 {
			parent.children = append(parent.children[:index], parent.children[index+1:]...)
		}
	} else {
		// is root actor: stop accepting events, drain the mailbox and
		// release the pump goroutine.
		actor.shutdown()
	}
}
