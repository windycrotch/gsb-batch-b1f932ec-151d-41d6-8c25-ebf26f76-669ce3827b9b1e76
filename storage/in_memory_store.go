package storage

import (
	"context"
	"sync"

	"github.com/honestbank/event-driver/event"
)

// InMemoryStore is an in-process EventStore backed by a nested map
// (key -> source -> content).
//
// All access is guarded by a RWMutex so the same store can be shared safely
// between concurrent pipeline executions (for example when duplicate events of
// the same order arrive in parallel).
type InMemoryStore struct {
	mu   sync.RWMutex
	data map[string]map[string]string
}

func NewInMemoryStore() *InMemoryStore {
	return &InMemoryStore{
		data: make(map[string]map[string]string),
	}
}

func (i *InMemoryStore) ListSourcesByKey(_ context.Context, key string) ([]string, error) {
	i.mu.RLock()
	defer i.mu.RUnlock()

	results := i.data[key]
	sources := make([]string, 0, len(results))
	for source := range results {
		sources = append(sources, source)
	}

	return sources, nil
}

func (i *InMemoryStore) LookUp(_ context.Context, key, source string) (*event.Message, error) {
	i.mu.RLock()
	defer i.mu.RUnlock()

	content, isHit := i.data[key][source]
	if !isHit {
		return nil, nil
	}

	return event.NewMessage(key, source, content), nil
}

func (i *InMemoryStore) LookUpByKey(_ context.Context, key string) ([]*event.Message, error) {
	i.mu.RLock()
	defer i.mu.RUnlock()

	results := i.data[key]
	messages := make([]*event.Message, 0, len(results))
	for source, content := range results {
		messages = append(messages, event.NewMessage(key, source, content))
	}

	return messages, nil
}

func (i *InMemoryStore) Persist(_ context.Context, key, source, content string) error {
	i.mu.Lock()
	defer i.mu.Unlock()

	sources, isKeyExist := i.data[key]
	if !isKeyExist {
		sources = make(map[string]string)
		i.data[key] = sources
	}
	sources[source] = content

	return nil
}
