// Copyright 2020 the go-etl Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package exchange

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/Breeze0806/go-etl/datax/core/transport/channel"
	"github.com/Breeze0806/go-etl/datax/transform"
	"github.com/Breeze0806/go-etl/element"
)

// Error Enumeration - An enumeration of possible errors
var (
	ErrTerminate = errors.New("reader is terminated")
	ErrEmpty     = errors.New("chan is empty")
	ErrShutdown  = errors.New("exchange is shutdowned")
)

// RecordExchanger - A component responsible for exchanging records
type RecordExchanger struct {
	tran transform.Transformer

	channelMu sync.RWMutex
	ch        *channel.Channel

	// lifecycle is armed once per execution attempt. Shutdown cancels the
	// lifecycle context and closes done, which unblocks any receiver or
	// producer parked on the channel so that goroutines exit promptly.
	lifecycleMu sync.Mutex
	lifecycle   *exchangeLifecycle
	shutdown    atomic.Bool
}

// exchangeLifecycle bundles the cancellation signal for one attempt.
type exchangeLifecycle struct {
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
}

func newExchangeLifecycle() *exchangeLifecycle {
	ctx, cancel := context.WithCancel(context.Background())
	return &exchangeLifecycle{
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
	}
}

// stop cancels the lifecycle and closes done exactly once.
func (l *exchangeLifecycle) stop() {
	l.once.Do(func() {
		l.cancel()
		close(l.done)
	})
}

// NewRecordExchangerWithoutTransformer - Creates a new instance of a RecordExchanger without a transformer
func NewRecordExchangerWithoutTransformer(ch *channel.Channel) *RecordExchanger {
	return NewRecordExchanger(ch, &transform.NilTransformer{})
}

// NewRecordExchanger - Creates a new instance of a RecordExchanger based on a channel (ch) and a transformer (tran)
func NewRecordExchanger(ch *channel.Channel, tran transform.Transformer) *RecordExchanger {
	return &RecordExchanger{
		tran:      tran,
		ch:        ch,
		lifecycle: newExchangeLifecycle(),
	}
}

// Channel returns the underlying record channel of the current attempt.
func (r *RecordExchanger) Channel() *channel.Channel {
	r.channelMu.RLock()
	defer r.channelMu.RUnlock()
	return r.ch
}

// Reset replaces the underlying channel with ch and re-arms the lifecycle so
// that a container-level retry starts from an empty, consistent data path.
// The previous lifecycle is stopped to unblock any lingering operation.
func (r *RecordExchanger) Reset(ch *channel.Channel) {
	r.lifecycleMu.Lock()
	old := r.lifecycle
	r.lifecycle = newExchangeLifecycle()
	r.shutdown.Store(false)
	r.lifecycleMu.Unlock()
	old.stop()

	r.channelMu.Lock()
	r.ch = ch
	r.channelMu.Unlock()
}

func (r *RecordExchanger) lifecycleContext() context.Context {
	r.lifecycleMu.Lock()
	defer r.lifecycleMu.Unlock()
	return r.lifecycle.ctx
}

// GetFromReader - Retrieves records from the Reader
// An error will be reported if the exchanger is closed, the channel is empty, or a termination message is received
func (r *RecordExchanger) GetFromReader() (newRecord element.Record, err error) {
	if r.shutdown.Load() {
		return nil, ErrShutdown
	}

	ch := r.Channel()
	ctx := r.lifecycleContext()
	record, ok := ch.PopContext(ctx)
	if !ok {
		// A non-ok pop either means the channel/context was canceled or the
		// lifecycle was shut down. Report shutdown so callers stop polling.
		if r.shutdown.Load() {
			return nil, ErrShutdown
		}
		return nil, ErrEmpty
	}

	switch record.(type) {
	case *element.TerminateRecord:
		return nil, ErrTerminate
	default:
		if newRecord, err = r.tran.DoTransform(record); err != nil {
			return nil, err
		}
		return
	}
}

// Shutdown - Closes the exchanger and unblocks all pending exchange operations.
// It is safe to call multiple times and concurrently with GetFromReader/SendWriter.
func (r *RecordExchanger) Shutdown() error {
	r.shutdown.Store(true)
	r.lifecycleMu.Lock()
	l := r.lifecycle
	r.lifecycleMu.Unlock()
	l.stop()
	return nil
}

// CreateRecord - Creates a new record
func (r *RecordExchanger) CreateRecord() (element.Record, error) {
	return element.NewDefaultRecord(), nil
}

// SendWriter - Writes a record (recode) to the writer, potentially transforming it through a transformer
// An error will be reported if the transformation fails or if the channel is closed
func (r *RecordExchanger) SendWriter(record element.Record) (err error) {
	if r.shutdown.Load() {
		return ErrShutdown
	}

	ch := r.Channel()
	ctx := r.lifecycleContext()
	if _, err = ch.PushContext(ctx, record); err != nil {
		return err
	}
	if r.shutdown.Load() {
		return ErrShutdown
	}
	return
}

// Flush - Flushes any pending data, but is an empty method in this context
func (r *RecordExchanger) Flush() error {
	return nil
}

// Terminate - Terminates the record exchange process
func (r *RecordExchanger) Terminate() error {
	r.Channel().PushTerminate()
	return nil
}
