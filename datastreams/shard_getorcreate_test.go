package datastreams

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestShardedStoreGetOrCreateSinglePartition hammers GetOrCreate with the same
// key from many goroutines: every caller must observe the exact same
// Partition instance, so a key can never be split across two partitions.
func TestShardedStoreGetOrCreateSinglePartition(t *testing.T) {
	t.Parallel()
	store := NewShardedPartitionStore[int, string](&ShardedStoreOpts[string]{
		ShardKeyFunc: ModulusHash[string],
		ShardCount:   4,
	})
	store.Initialize()

	const goroutines = 64
	created := make([]Partition[int, string], goroutines)
	var createCalls int64
	var mu sync.Mutex

	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			created[idx] = store.GetOrCreate("same-key", func() Partition[int, string] {
				mu.Lock()
				createCalls++
				mu.Unlock()
				return &MockPartition[int, string]{}
			})
		}(i)
	}
	wg.Wait()

	assert.Equal(t, int64(1), createCalls, "create must run exactly once per key")
	for i := 1; i < goroutines; i++ {
		assert.Same(t, created[0], created[i], "all callers must get the same partition")
	}
}

// TestShardedStoreGetOrCreateDistinctKeys verifies distinct keys still get
// distinct partitions.
func TestShardedStoreGetOrCreateDistinctKeys(t *testing.T) {
	t.Parallel()
	store := NewShardedPartitionStore[int, string](&ShardedStoreOpts[string]{
		ShardKeyFunc: ModulusHash[string],
		ShardCount:   4,
	})
	store.Initialize()

	a := store.GetOrCreate("key-a", func() Partition[int, string] { return &MockPartition[int, string]{} })
	b := store.GetOrCreate("key-b", func() Partition[int, string] { return &MockPartition[int, string]{} })
	assert.NotSame(t, a, b)
	assert.Same(t, a, store.GetOrCreate("key-a", func() Partition[int, string] {
		t.Fatal("create must not run for an existing key")
		return nil
	}))
}
