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

package channel

import (
	"context"
	"sync"

	"github.com/Breeze0806/go-etl/config"
	coreconst "github.com/Breeze0806/go-etl/datax/common/config/core"
	"github.com/Breeze0806/go-etl/element"
	"golang.org/x/time/rate"
)

// Channel represents a communication path or data flow.
type Channel struct {
	limiter *rate.Limiter
	records *element.RecordChan
	ctx     context.Context
	stats   Stats
}

// Stats provides statistical information about the Channel.
type Stats struct {
	sync.RWMutex
	StatsJSON
}

// StatsJSON represents the statistical information of the Channel in JSON format.
type StatsJSON struct {
	TotalByte   int64 `json:"totalByte"`
	TotalRecord int64 `json:"totalRecord"`
	Byte        int64 `json:"byte"`
	Record      int64 `json:"record"`
}

func (s *Stats) increase(b int64) {
	s.Lock()
	defer s.Unlock()
	s.TotalByte += b
	s.Byte += b
	s.TotalRecord++
	s.Record++
}

func (s *Stats) reduce(b int64) {
	s.Lock()
	defer s.Unlock()
	s.Byte -= b
	// The current backlog gauge must never go negative: every counted push is
	// paired with exactly one pop, but termination records, size changes and
	// concurrent shutdown paths can otherwise make the gauge transiently
	// inconsistent. Clamp at zero so observable remaining counts stay valid.
	if s.Record > 0 {
		s.Record--
	}
}

// statsJSON is a struct that returns statistical data in JSON format.
func (s *Stats) statsJSON() StatsJSON {
	s.RLock()
	defer s.RUnlock()
	return s.StatsJSON
}

// NewChannel creates a new instance of a Channel.
func NewChannel(ctx context.Context, conf *config.JSON) *Channel {
	r := -1
	b := -1.0
	if conf != nil {
		b = conf.GetFloat64OrDefaullt(coreconst.DataxCoreTransportChannelSpeedByte, -1.0)
		r = int(conf.GetInt64OrDefaullt(coreconst.DataxCoreTransportChannelSpeedRecord, -1))
	}
	var limiter *rate.Limiter
	if b > 0 {
		limiter = rate.NewLimiter(rate.Limit(b), int(b))
	}
	if r < 0 {
		r = 0
	}
	return &Channel{
		records: element.NewRecordChanBuffer(ctx, r),
		ctx:     ctx,
		limiter: limiter,
	}
}

// Size indicates the number of records present in the Channel.
func (c *Channel) Size() int {
	return c.records.Buffered()
}

// IsEmpty checks whether the Channel is empty, i.e., it has no records.
func (c *Channel) IsEmpty() bool {
	return c.Size() == 0
}

// Push adds a record, r, to the Channel.
func (c *Channel) Push(r element.Record) (n int, err error) {
	return c.PushContext(c.ctx, r)
}

// PushContext adds a record, r, to the Channel. The wait on the rate limiter
// and the enqueue operation are interrupted when ctx is canceled, allowing
// shutdown to unblock a producer that would otherwise block on a full channel.
func (c *Channel) PushContext(ctx context.Context, r element.Record) (n int, err error) {
	if ctx == nil {
		ctx = c.ctx
	}
	if c.limiter != nil {
		if err = c.limiter.WaitN(ctx, int(r.ByteSize())); err != nil {
			return 0, err
		}
	}
	if r.ByteSize() > 0 {
		c.stats.increase(r.ByteSize())
	}
	return c.records.PushBackContext(r, ctx), nil
}

// Pop removes and returns a record from the Channel. If no records are present, it returns false.
func (c *Channel) Pop() (r element.Record, ok bool) {
	return c.PopContext(c.ctx)
}

// PopContext removes and returns a record from the Channel. It unblocks with
// ok=false when ctx is canceled so that consumers can participate in a
// coordinated shutdown instead of spinning or blocking forever.
func (c *Channel) PopContext(ctx context.Context) (r element.Record, ok bool) {
	if ctx == nil {
		ctx = c.ctx
	}
	r, ok = c.records.PopFrontContext(ctx)
	if r != nil && r.ByteSize() > 0 {
		c.stats.reduce(r.ByteSize())
	}
	return
}

// PushAll adds multiple records to the Channel using the fetchRecord function.
func (c *Channel) PushAll(fetchRecord func() (element.Record, error)) error {
	return c.records.PushBackAll(fetchRecord)
}

// PopAll removes and returns multiple records from the Channel using the onRecord function.
func (c *Channel) PopAll(onRecord func(element.Record) error) error {
	return c.records.PopFrontAll(onRecord)
}

// Close terminates or shuts down the Channel.
func (c *Channel) Close() {
	c.records.Close()
}

// PushTerminate adds a termination record to the Channel.
func (c *Channel) PushTerminate() (n int) {
	n, _ = c.Push(element.GetTerminateRecord())
	return
}

// StatsJSON returns the statistical information of the Channel in JSON format.
func (c *Channel) StatsJSON() StatsJSON {
	return c.stats.statsJSON()
}
