package windower

import (
	"fmt"
	"sync"

	"github.com/elastiflow/pipelines/datastreams"
)

// errReporter carries the pipeline's error stream into partitions. It is
// safe for concurrent use and may be installed before or after partitions
// are created. Reports are delivered with a blocking send: a locatable
// record must actually reach the error stream, so callers are expected to
// drain the pipeline's error channel (the standard pipeline convention).
type errReporter struct {
	mu sync.RWMutex
	ch chan<- error
}

func (e *errReporter) set(ch chan<- error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ch = ch
}

// reportDropped records that count elements could not be emitted by the
// given segment/partition for reason. No record is kept if no error stream
// was installed.
func (e *errReporter) reportDropped(segment string, count int, reason error) {
	e.mu.RLock()
	ch := e.ch
	e.mu.RUnlock()
	if ch == nil || count <= 0 {
		return
	}
	ch <- datastreams.NewWindowError(
		segment,
		fmt.Errorf("%d element(s) not emitted by partition: %w", count, reason),
	)
}
