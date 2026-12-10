package storage_test

import (
	"context"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/honestbank/event-driver/storage"
)

// TestInMemoryStoreConcurrentAccess hammers the store from many goroutines to
// prove the internal locking makes the map safe for concurrent join traffic
// (duplicate events of the same order arriving in parallel).
func TestInMemoryStoreConcurrentAccess(t *testing.T) {
	store := storage.NewInMemoryStore()
	ctx := context.Background()

	const keys = 32
	const sources = 3
	const goroutines = 32
	sourceNames := []string{"order", "payment", "inventory"}

	var wg sync.WaitGroup
	start := make(chan struct{})
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for k := 0; k < keys; k++ {
				key := "order-" + strconv.Itoa(k)
				for s := 0; s < sources; s++ {
					source := sourceNames[s]
					assert.NoError(t, store.Persist(ctx, key, source, "content"))
					msg, err := store.LookUp(ctx, key, source)
					assert.NoError(t, err)
					assert.NotNil(t, msg)
					_, err = store.LookUpByKey(ctx, key)
					assert.NoError(t, err)
					_, err = store.ListSourcesByKey(ctx, key)
					assert.NoError(t, err)
				}
			}
		}()
	}
	close(start)
	wg.Wait()

	for k := 0; k < keys; k++ {
		key := "order-" + strconv.Itoa(k)
		messages, err := store.LookUpByKey(ctx, key)
		require.NoError(t, err)
		assert.Len(t, messages, sources)
		names, err := store.ListSourcesByKey(ctx, key)
		require.NoError(t, err)
		assert.ElementsMatch(t, sourceNames, names)
	}
}
