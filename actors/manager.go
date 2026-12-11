package actors

import (
	"fmt"
	"sync"
	"time"

	"github.com/kooinam/fab.io/helpers"
	"github.com/kooinam/fab.io/logger"
	"github.com/kooinam/fab.io/views"
)

// Manager is singleton manager for actor module
type Manager struct {
	viewsManager *views.Manager
	*Mailbox

	stopCh   chan struct{}
	stopOnce sync.Once
}

// Setup used to setup actor manager
func (manager *Manager) Setup(viewsManager *views.Manager) {
	manager.viewsManager = viewsManager
	manager.Mailbox = makeMailbox(manager)
	manager.stopCh = make(chan struct{})

	go func() {
		t1 := time.Now()
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-manager.stopCh:
				return
			case <-ticker.C:
			}

			t2 := time.Now()
			dt := t2.Sub(t1).Seconds()
			t1 = t2

			manager.update(dt)
		}
	}()
}

// Close stops the periodic update loop and deregisters every root actor,
// draining their mailboxes and releasing their pump goroutines. It is safe
// to call once; subsequent calls are no-ops.
func (manager *Manager) Close() {
	if manager.stopCh != nil {
		manager.stopOnce.Do(func() {
			close(manager.stopCh)
		})
	}

	if manager.Mailbox == nil {
		return
	}

	for _, actor := range manager.GetActors() {
		if actor.isRoot {
			if err := manager.DeregisterActor(actor.Identifier()); err != nil {
				logger.Debug("actor manager close deregister %v: %v", actor.Identifier(), err)
			}
		}
	}
}

// RegisterActor used for registering an actor
func (manager *Manager) RegisterActor(actable Actable) error {
	err := manager.registerActor(actable)

	return err
}

// DeregisterActor used for deregistering an actor
func (manager *Manager) DeregisterActor(actorIdentifier string) error {
	err := manager.deregisterActor(actorIdentifier)

	return err
}

// RegisterActorWithOptions used for registering an actor with options
func (manager *Manager) RegisterActorWithOptions(actable Actable) error {
	err := manager.registerActor(actable)

	return err
}

// RegisterChildActor used to creating an actor instance for model
func (manager *Manager) RegisterChildActor(parent Actable, actable Actable) error {
	var err error

	err = manager.registerChildActor(actable, parent)

	return err
}

// Tell used to delegating a task to an actor asynchronously
func (manager *Manager) Tell(actorIdentifier string, eventName string, params map[string]interface{}) {
	actor := manager.getActor(actorIdentifier)

	if actor == nil {
		panic(fmt.Sprintf("%v not registered", actorIdentifier))
	}

	manager.tell(actor, eventName, params, false)
}

// Request used to delegating a task to an actor synchronously without a response
func (manager *Manager) Request(actorIdentifier string, eventName string, params map[string]interface{}) (interface{}, error) {
	actor := manager.getActor(actorIdentifier)

	if actor == nil {
		return nil, fmt.Errorf("%w: %v", ErrActorNotRegistered, actorIdentifier)
	}

	response, err := actor.request(eventName, params, defaultRequestTimeout)
	if err != nil {
		return response, err
	}

	if response.status != 0 {
		err = fmt.Errorf("%s", response.message)
	}

	return response, err
}

// RequestResult used to delegating a task to an actor synchronously with a response
func (manager *Manager) RequestResult(actorIdentifier string, eventName string, params map[string]interface{}) (interface{}, error) {
	actor := manager.getActor(actorIdentifier)

	if actor == nil {
		return nil, fmt.Errorf("%w: %v", ErrActorNotRegistered, actorIdentifier)
	}

	response, err := actor.request(eventName, params, defaultRequestTimeout)
	if err != nil {
		return nil, err
	}

	if response.status != 0 {
		err = fmt.Errorf("%s", response.message)
	}

	return response.result, err
}

// RequestResultTimeout is RequestResult with an explicit deadline. It lets
// callers enforce their own wait budget for close/drain races.
func (manager *Manager) RequestResultTimeout(actorIdentifier string, eventName string, params map[string]interface{}, timeout time.Duration) (interface{}, error) {
	actor := manager.getActor(actorIdentifier)

	if actor == nil {
		return nil, fmt.Errorf("%w: %v", ErrActorNotRegistered, actorIdentifier)
	}

	response, err := actor.request(eventName, params, timeout)
	if err != nil {
		return nil, err
	}

	if response.status != 0 {
		err = fmt.Errorf("%s", response.message)
	}

	return response.result, err
}

// Deliver used to deliver message
func (manager *Manager) Deliver(actorIdentifier string, topic string, params map[string]interface{}) error {
	actor := manager.getActor(actorIdentifier)

	if actor == nil {
		return fmt.Errorf("%w: %v", ErrActorNotRegistered, actorIdentifier)
	}

	message := makeMessage(topic, params)
	actor.pushMessage(message)

	return nil
}

// GetActors used to return all registered actors
func (manager *Manager) GetActors() []*Actor {
	manager.mutex.RLock()
	defer manager.mutex.RUnlock()

	actors := []*Actor{}

	for _, actor := range manager.addresses {
		actors = append(actors, actor)
	}

	return actors
}

// GetActor used to return all registered actors
func (manager *Manager) GetActor(actorIdentifier string) *Actor {
	return manager.getActor(actorIdentifier)
}

func (manager *Manager) update(dt float64) {
	manager.mutex.RLock()
	defer manager.mutex.RUnlock()

	for _, actor := range manager.addresses {
		if actor.isRoot {
			manager.tell(actor, "Update", helpers.H{
				"dt": dt,
			}, true)
		}
	}
}

// tell used to delegating a task to an actor asynchronously
func (manager *Manager) tell(actor *Actor, eventName string, params map[string]interface{}, cascade bool) {
	event := makeEvent(actor.Identifier(), eventName, params, nil, cascade)

	if err := actor.sendEvent(event); err != nil {
		// A rejected asynchronous event is a lifecycle/backpressure signal,
		// never a panic and never a blocking wait.
		logger.Debug("actor %v rejected event %v: %v", actor.Identifier(), eventName, err)
	}
}
