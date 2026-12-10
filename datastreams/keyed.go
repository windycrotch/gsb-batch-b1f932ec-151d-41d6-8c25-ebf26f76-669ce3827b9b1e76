package datastreams

import (
	"fmt"
	"sync"
	"time"
)

// KeyedDataStream represents a stream of data elements partitioned by a key of type K, derived using a key function.
type KeyedDataStream[T any, K comparable] struct {
	DataStream[KeyableElement[T, K]]
	keyFunc     KeyFunc[T, K]
	waterMarker WatermarkGenerator[T]
	timeMarker  TimeMarker
}

// WithWatermarkGenerator attaches a watermark generator to the KeyedDataStream.
func (k KeyedDataStream[T, K]) WithWatermarkGenerator(
	waterMarker WatermarkGenerator[T],
) KeyedDataStream[T, K] {
	k.waterMarker = waterMarker
	return k
}

// WithTimeMarker attaches a time marker to the KeyedDataStream.
func (k KeyedDataStream[T, K]) WithTimeMarker(
	timeMarker TimeMarker,
) KeyedDataStream[T, K] {
	k.timeMarker = timeMarker
	return k
}

// KeyBy  a DataStream into multiple channels (one channel per computed key)
// so that all items with the same key travel through the same DataStream[T].
func KeyBy[T any, K comparable](
	ds DataStream[T],
	keyFunc KeyFunc[T, K],
	params ...Params,
) KeyedDataStream[T, K] {
	param := applyParams(params...)
	nextPipe, outChannels := next[KeyableElement[T, K]](standard, param, len(ds.inStreams), ds.ctx, ds.errStream, ds.wg)
	kds := KeyedDataStream[T, K]{
		DataStream: nextPipe,
		keyFunc:    keyFunc,
	}

	for i, inStream := range ds.inStreams {
		ds.incrementWaitGroup(1)
		go func(inStream <-chan T, outChannel chan<- KeyableElement[T, K]) {
			defer ds.decrementWaitGroup()
			defer close(outChannel)
			for item := range inStream {
				select {
				case outChannel <- NewKeyedElement(keyFunc(item), item):
				case <-ds.ctx.Done():
					return
				}
			}
		}(inStream, outChannels[i])
	}

	return kds
}

// Window applies a windowing function to a KeyedDataStream, producing a new KeyedDataStream with re-partitioned output.
// It uses the provided Partitioner[T], KeyFunc, and optional Params to define the windowing behavior.
func Window[T any, K comparable, R any](
	keyedDs KeyedDataStream[T, K],
	wf WindowFunc[T, R],
	partitioner Partitioner[T, K],
	param ...Params,
) DataStream[R] {
	params := applyParams(param...)
	// If the partitioner can report errors, hand it the pipeline's error
	// stream so dropped elements leave a locatable record.
	if esa, ok := partitioner.(ErrStreamAware); ok {
		esa.SetErrStream(keyedDs.errStream)
	}
	shardedStore := NewShardedPartitionStore[T, K](&ShardedStoreOpts[K]{
		ShardKeyFunc: ModulusHash[K],
		ShardCount:   params.ShardCount,
	})
	shardedStore.Initialize()

	var dispatchWg sync.WaitGroup

	windowOut, windowOutChans := next[[]T](standard, params, len(keyedDs.inStreams), keyedDs.ctx, keyedDs.errStream, keyedDs.wg)
	for i, inStream := range keyedDs.inStreams {
		dispatchWg.Add(1)
		keyedDs.incrementWaitGroup(1)

		go func(in <-chan KeyableElement[T, K], windowsChan chan<- []T) {
			defer dispatchWg.Done()
			defer keyedDs.decrementWaitGroup()

			for {
				select {
				case item, ok := <-in:
					if !ok {
						return
					}
					// GetOrCreate is atomic per key: the same key is always
					// routed to the same partition, even when multiple input
					// streams race to create it.
					p := shardedStore.GetOrCreate(item.Key(), func() Partition[T, K] {
						return partitioner.Create(keyedDs.ctx, windowsChan)
					})

					p.Push(NewTimedKeyedElement(item, time.Now()))
				case <-keyedDs.ctx.Done():
					return
				}
			}
		}(inStream, windowOutChans[i])
	}

	// The closer is tracked by the pipeline WaitGroup so that Wait() only
	// returns after the partitioner has flushed every window and all error
	// records have been handed to the error stream.
	keyedDs.incrementWaitGroup(1)
	go func() {
		defer keyedDs.decrementWaitGroup()
		dispatchWg.Wait()
		partitioner.Close()
		shardedStore.Close()
		windowOutChans.Close()
	}()

	nextPipe, outChans := next[R](standard, params, len(keyedDs.inStreams), keyedDs.ctx, keyedDs.errStream, keyedDs.wg)
	for i, windowIn := range windowOut.inStreams {
		keyedDs.incrementWaitGroup(1)
		go func(in <-chan []T, out chan<- R) {
			defer keyedDs.decrementWaitGroup()
			defer close(out)
			for window := range in {
				result, err := wf(window)
				if err != nil {
					keyedDs.errStream <- newWindowError(params.SegmentName, err)
					continue
				}
				select {
				case out <- result:
				case <-keyedDs.ctx.Done():
					// The result could not be delivered because the pipeline
					// is shutting down. Leave a locatable record instead of
					// blocking forever or dropping it silently.
					keyedDs.errStream <- newWindowError(
						params.SegmentName,
						errWindowResultDropped(len(window)),
					)
					return
				}
			}
		}(windowIn, outChans[i])
	}

	return nextPipe
}

func errWindowResultDropped(windowLen int) error {
	return fmt.Errorf("window result dropped on shutdown: %d elements in window", windowLen)
}

type keyedElement[T any, K comparable] struct {
	k K
	v T
}

// NewKeyedElement creates a new KeyableElement with the given key and value.
func NewKeyedElement[T any, K comparable](key K, value T) KeyableElement[T, K] {
	return &keyedElement[T, K]{k: key, v: value}
}

func (ke *keyedElement[T, K]) Key() K {
	return ke.k
}

func (ke *keyedElement[T, K]) Value() T {
	return ke.v
}

type timedKeyedElement[T any, K comparable] struct {
	KeyableElement[T, K]
	t time.Time
}

// NewTimedKeyedElement creates a new TimedKeyableElement with the given key, value, and time.
func NewTimedKeyedElement[T any, K comparable](v KeyableElement[T, K], t time.Time) TimedKeyableElement[T, K] {
	return &timedKeyedElement[T, K]{
		KeyableElement: v,
		t:              t,
	}
}

func (tke *timedKeyedElement[T, K]) Time() time.Time {
	return tke.t
}
