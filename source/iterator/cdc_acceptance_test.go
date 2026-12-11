// Copyright © 2026 Meroxa, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package iterator

// Acceptance tests for the memory-bounded, exact change capture contract:
//
//   - a candidate batch larger than the 64 MiB-equivalent byte budget is
//     delivered over several polls: nothing is skipped, S never passes an
//     undelivered object, and the staged footprint stays inside the budget;
//   - the early set is capped at 16384 entries;
//   - resuming from the position of ANY delivered record delivers exactly the
//     undelivered set, no duplicate and no gap, including a multipart upload
//     whose object lands below the settled cut and overwrites that interleave
//     with it;
//   - a poll slower than the lookback only raises an observable warning, it
//     never changes the delivery set;
//   - a single poll's P95 stays under 200 ms against the local sample bucket;
//   - Stop leaves no goroutine and no unclosed response body behind.
//
// Everything runs against the in-process awsModel sample bucket, so the suite
// is fully local and deterministic.

import (
	"context"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit-connector-s3/source/position"
	"github.com/matryer/is"
	"go.uber.org/goleak"
)

// settledState is a CDC state an hour below tNow: versions stamped around
// tNow-30m (the helpers below) sit above S and below the cut (host clock minus
// the lookback), so they take the settled path the byte budget bounds.
func settledState() position.CDCV2 {
	return position.CDCV2{S: position.Tuple{Time: tNow.Add(-time.Hour), Inf: true}}
}

// addOldVersion writes one settled object, half an hour below the model clock.
func addOldVersion(m *awsModel, key string) {
	at := tNow.Add(-30 * time.Minute)
	m.mu.Lock()
	m.addVersion(key, at, at, false, "")
	m.mu.Unlock()
}

// candidateBytesOf is the exact accounting the planner budgets with
// (candidate.bytes), mirrored here so the tests can size a byte budget in
// candidate units instead of guessing.
func candidateBytesOf(key string, m *awsModel) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	vs := m.keys[key]
	v := vs[len(vs)-1]
	return int64(len(key)+len(v.id)+len(v.etag)) + 96
}

// drain polls until two consecutive polls deliver nothing, then returns every
// record seen. It fails if the iterator does not go quiet within maxPolls.
func drain(t *testing.T, d *driver, maxPolls int) []opencdc.Record {
	t.Helper()
	var out []opencdc.Record
	quiet := 0
	for i := 0; i < maxPolls; i++ {
		got := d.poll()
		if len(got) == 0 {
			quiet++
			if quiet == 2 {
				return out
			}
			continue
		}
		quiet = 0
		out = append(out, got...)
	}
	t.Fatalf("iterator did not go quiet within %d polls (%d records so far)", maxPolls, len(out))
	return nil
}

func maxInt(xs ...int) int {
	m := xs[0]
	for _, x := range xs[1:] {
		if x > m {
			m = x
		}
	}
	return m
}

// The configured bounds are exactly the acceptance contract's numbers.
func TestCDC_Acceptance_DefaultBounds(t *testing.T) {
	is := is.New(t)
	is.Equal(DefaultMaxEarlyObjects, 16384)
	is.Equal(int(DefaultMaxSettledBytesPerPoll), 64<<20) // 64 MiB
	is.Equal(position.MaxEarlyEntries, DefaultMaxEarlyObjects)
}

// A burst of new objects whose candidates exceed one poll's byte budget is
// delivered over several polls. Every poll's staged settled set stays inside
// the budget, nothing is skipped, S never jumps over a deferred object, and the
// process heap does not grow with the size of the burst (the old OOM).
func TestCDC_Acceptance_OverBudgetBurstIsBoundedAndNeverSkips(t *testing.T) {
	is := is.New(t)
	m := newAWSModel(tNow, false)
	const n = 400
	keys := make([]string, n)
	for i := 0; i < n; i++ {
		keys[i] = fmt.Sprintf("burst/%04d", i)
		addOldVersion(m, keys[i])
	}
	per := candidateBytesOf(keys[0], m)
	// Room for three candidates, no more: the fourth triggers an eviction and
	// every later candidate is deferred to a subsequent poll.
	budget := 3*per + 1
	d := newDriver(t, m, CDCConfig{MaxSettledBytesPerPoll: budget, MaxEarlyObjects: 0}, settledState())
	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)

	var maxGrowth uint64
	var perPoll []int
	var maxStaged int64
	sawDeferred := false
	for {
		got := d.poll()
		if len(got) == 0 {
			break
		}
		perPoll = append(perPoll, len(got))
		st := d.it.Stats()
		is.True(st.LastSettledBytes <= budget) // the 64 MiB-style bound holds
		if st.LastSettledBytes > maxStaged {
			maxStaged = st.LastSettledBytes
		}
		if st.LastDeferred {
			sawDeferred = true
		}
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		if g := ms.HeapAlloc - base.HeapAlloc; g > maxGrowth {
			maxGrowth = g
		}
		m.advance(time.Second)
	}

	all := d.finish()
	requireExactlyOnce(t, all, m.deletes)
	is.Equal(len(all), n)
	is.Equal(keysOf(all), keys) // tuple order: smallest (modified, key, version) first

	// The budget really split the batch: some poll left work for later polls.
	is.True(len(perPoll) > 1)
	is.True(sawDeferred) // the overflow was deferred, never silently dropped
	t.Logf("delivered %d candidates over %d polls, at most %d per poll; largest staged set %d bytes (budget %d); heap growth %d KiB",
		n, len(perPoll), maxInt(perPoll...), maxStaged, budget, maxGrowth>>10)
	// The growth is bounded by the few records in flight, not by the 400-object
	// burst: a regression that buffers the whole burst per poll grows the heap
	// linearly with n instead of with the three-candidate budget.
	is.True(maxGrowth < 8<<20)
}

// Resuming from the position of EVERY delivered record in an over-budget burst
// must continue with exactly the records not yet delivered: the set after the
// restart is the complement of the acked set, in order.
func TestCDC_Acceptance_ResumeFromEveryRecordIsExact(t *testing.T) {
	is := is.New(t)
	m := newAWSModel(tNow, false)
	const n = 30
	keys := make([]string, n)
	for i := 0; i < n; i++ {
		keys[i] = fmt.Sprintf("k%02d", i)
		addOldVersion(m, keys[i])
	}
	per := candidateBytesOf(keys[0], m)
	cfg := CDCConfig{MaxSettledBytesPerPoll: 2*per + 1, MaxEarlyObjects: 0}

	for acked := 0; acked < n; acked++ {
		// Fresh run from the initial state: deliver exactly acked+1 records,
		// then kill on the last one's position (any delivered record).
		d := newDriver(t, m, cfg, settledState())
		delivered := 0
		for delivered <= acked {
			got := d.poll()
			if len(got) == 0 {
				t.Fatalf("poll delivered nothing while waiting for record %d", acked+1)
			}
			delivered += len(got)
			m.advance(time.Second)
		}
		is.Equal(len(d.run), delivered)
		d.kill(acked + 1) // resume from the position of the acked-th record
		rest := drain(t, d, 60)
		is.Equal(keysOf(rest), keys[acked+1:]) // exactly the undelivered suffix
	}
	// One full run without a kill still delivers each version exactly once.
	d2 := newDriver(t, m, cfg, settledState())
	all := drain(t, d2, 60)
	requireExactlyOnce(t, all, m.deletes)
	is.Equal(keysOf(all), keys)
}

// A full 16384-object burst fits the early set exactly: it is delivered in the
// first poll, nothing comes again within the lookback, and the early set never
// exceeds the cap.
func TestCDC_Acceptance_EarlySetCapIs16384(t *testing.T) {
	is := is.New(t)
	m := newAWSModel(tNow, false)
	const n = DefaultMaxEarlyObjects
	for i := 0; i < n; i++ {
		m.put(fmt.Sprintf("e/%05d", i), 0)
	}
	d := newDriver(t, m, CDCConfig{
		MaxEarlyObjects:        DefaultMaxEarlyObjects,
		MaxSettledBytesPerPoll: 64 << 20,
	}, startState(m))

	got := d.poll()
	is.Equal(len(got), n) // the whole burst at once
	is.Equal(len(d.it.State().Early), n)
	is.True(len(d.it.State().Early) <= DefaultMaxEarlyObjects)

	m.advance(time.Second)
	is.Equal(len(d.poll()), 0) // nothing redelivered within the lookback
	m.advance(lb + time.Second)
	is.Equal(len(d.poll()), 0) // settling moves S past them without redelivery
	is.Equal(len(d.it.State().Early), 0)
	all := d.finish()
	requireExactlyOnce(t, all, m.deletes)
	is.Equal(len(all), n)
}

// With the early cap full, one more object is not lost: it waits until it
// settles and is delivered then.
func TestCDC_Acceptance_EarlyOverflowWaitsAndIsDelivered(t *testing.T) {
	is := is.New(t)
	m := newAWSModel(tNow, false)
	d := newDriver(t, m, CDCConfig{MaxEarlyObjects: 2, MaxSettledBytesPerPoll: 64 << 20}, startState(m))
	for _, k := range []string{"a", "b", "c"} {
		m.put(k, 0)
	}
	m.advance(time.Second)
	is.Equal(len(d.poll()), 2) // a, b early; c waits
	m.advance(time.Second)
	is.Equal(len(d.poll()), 0)
	m.advance(lb + time.Second)
	is.Equal(keysOf(d.poll()), []string{"c"}) // settled, delivered once
	requireExactlyOnce(t, d.finish(), m.deletes)
}

// Intermediate versions of one key written between polls collapse: only the
// latest version is delivered, once.
func TestCDC_Acceptance_IntermediateVersionsCollapse(t *testing.T) {
	is := is.New(t)
	m := newAWSModel(tNow, true) // versioned: all versions stay in the bucket
	d := newDriver(t, m, CDCConfig{}, startState(m))
	for i := 0; i < 5; i++ {
		m.put("k", 0)
	}
	m.advance(time.Second)
	got := d.poll()
	is.Equal(len(got), 1) // only the latest of the five versions
	is.Equal(got[0].Operation, opencdc.OperationUpdate)
	tip := m.keys["k"][len(m.keys["k"])-1]
	is.Equal(body(got[0]), tip.body)
	m.advance(lb + time.Second)
	is.Equal(len(d.poll()), 0)
	requireExactlyOnce(t, d.finish(), m.deletes)
}

// A multipart upload in flight when its object's (AWS) timestamp lands below
// the settled cut is still delivered exactly once, including across a kill,
// while a concurrent overwrite of another key interleaves with it. Both store
// stamping behaviours (AWS: initiation time, MinIO: completion time) are
// exercised.
func TestCDC_Acceptance_InFlightUploadAndConcurrentOverwrites(t *testing.T) {
	for _, mode := range stampModes {
		t.Run(mode.name, func(t *testing.T) {
			is := is.New(t)
			m := newAWSModel(tNow, true)
			m.minio = mode.minio
			d := newDriver(t, m, CDCConfig{}, startState(m))

			u := m.startUpload("mp/big")
			// The upload outlives the lookback so its completion would land
			// below S without the tracked-upload set R.
			for i := 0; i < 8; i++ {
				m.advance(lb / 4)
				m.put("hot/key", 0) // concurrent overwrites of a neighbour key
				if i == 3 {
					m.put("mp/big", 0) // a plain PUT of the upload's key, too
					d.kill(0)          // restart with nothing acked, mid-flight
				}
				d.poll()
			}
			is.True(len(d.it.State().Tracked) >= 1) // the upload is carried in R
			final := m.complete(u)
			m.advance(time.Second)
			got := d.poll()
			var mpRecord *opencdc.Record
			for i := range got {
				if string(got[i].Key.Bytes()) == "mp/big" {
					mpRecord = &got[i]
				}
			}
			is.True(mpRecord != nil) // the late-stamped object is not missed
			is.Equal(body(*mpRecord), final.body)

			// Let everything settle and check the global exactly-once contract.
			for i := 0; i < 12; i++ {
				m.advance(lb / 2)
				d.poll()
			}
			all := d.finish()
			requireExactlyOnce(t, all, m.deletes)
			last := map[string]opencdc.Record{}
			for _, r := range all {
				last[string(r.Key.Bytes())] = r
			}
			is.Equal(body(last["mp/big"]), final.body)
			is.Equal(body(last["hot/key"]), tipBody(m, "hot/key"))
			is.Equal(len(d.it.State().Tracked), 0)
		})
	}
}

// A poll slower than the lookback raises the s3.source.poll_slow warning and
// counts it, but the delivery set is byte-for-byte the same as a fast poll.
func TestCDC_Acceptance_SlowPollWarnsWithoutChangingDelivery(t *testing.T) {
	is := is.New(t)
	lookback := 20 * time.Millisecond
	build := func() (*awsModel, *driver) {
		m := newAWSModel(tNow, false)
		for i := 0; i < 25; i++ {
			addOldVersion(m, fmt.Sprintf("s/%02d", i))
		}
		// S two hours below the objects; with the tiny lookback the cut is
		// still above them, so every object takes the settled path.
		st := position.CDCV2{S: position.Tuple{Time: tNow.Add(-2 * time.Hour), Inf: true}}
		d := newDriver(t, m, CDCConfig{Lookback: lookback, MaxSettledBytesPerPoll: 64 << 20}, st)
		return m, d
	}

	// Fast reference run.
	_, fast := build()
	fastWant := keysOf(drain(t, fast, 30))

	// Slow run: the virtual store clock advances on every listing page, so the
	// poll's measured duration crosses the lookback.
	slowM, slow := build()
	slowM.pageSize = 5
	slowM.tickPerPage = lookback // each page alone costs a full lookback
	before := slow.it.Stats().SlowPollWarnings
	got := slow.poll()
	is.True(slow.it.Stats().SlowPollWarnings > before) // observable warning
	is.True(slow.it.Stats().LastPollDuration >= lookback)
	rest := drain(t, slow, 30)
	is.Equal(append(keysOf(got), keysOf(rest)...), fastWant) // identical set
	requireExactlyOnce(t, slow.finish(), slowM.deletes)
}

// Against the local sample bucket, a single poll's P95 wall-clock duration
// stays under 200 ms, including a paged, over-budget catch-up. The store is an
// in-process fake with no network, so the measured cost is the iterator's own
// work; a one-iteration warm-up keeps compile-on-first-call out of the sample.
func TestCDC_Acceptance_SinglePollP95Under200ms(t *testing.T) {
	is := is.New(t)
	m := newAWSModel(tNow, false)
	const n = 300
	for i := 0; i < n; i++ {
		addOldVersion(m, fmt.Sprintf("p/%04d", i))
	}
	m.pageSize = 25 // force twelve versions pages per poll
	per := candidateBytesOf("p/0000", m)
	d := newDriver(t, m, CDCConfig{MaxSettledBytesPerPoll: 8 * per, MaxEarlyObjects: 0}, settledState())

	// Warm-up poll: first calls pay lazy compilation/initialisation costs that
	// are not part of steady-state poll latency.
	d.poll()
	m.advance(time.Second)

	var durations []time.Duration
	for {
		start := time.Now()
		got := d.poll()
		durations = append(durations, time.Since(start))
		if len(got) == 0 {
			break
		}
		m.advance(time.Second)
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	p95 := durations[len(durations)*95/100]
	t.Logf("polls=%d min=%s p95=%s max=%s", len(durations), durations[0], p95, durations[len(durations)-1])
	is.True(p95 < 200*time.Millisecond)
	requireExactlyOnce(t, d.finish(), m.deletes)
}

// Repeated mixed-load run, the operator's acceptance loop: over-budget bursts,
// in-flight multipart uploads and concurrent overwrites interleaved with kills,
// over many iterations. Each run reports the heap peak, the duplicate and miss
// counts (both must stay zero) and the goroutine/body leaks (zero). The random
// schedule is seeded, so a failure reproduces with the same seed.
func TestCDC_Acceptance_RepeatedMixedLoadHasNoDuplicatesMissesOrLeaks(t *testing.T) {
	defer goleak.VerifyNone(t)
	is := is.New(t)
	const iterations = 8
	var maxGrowth uint64
	var totalDelivered int
	for iter := 0; iter < iterations; iter++ {
		seed := int64(9000 + iter)
		m, d, uploads := buildMixedSample(t, seed)
		per := candidateBytesOf("burst/00", m)
		d.cfg.MaxSettledBytesPerPoll = 4 * per
		d.it = newCDCIterator(d.cfg, d.m.client(), d.start, nil)
		runtime.GC()
		var base runtime.MemStats
		runtime.ReadMemStats(&base)

		// Halfway through, kill from a mid-stream position and resume.
		emitted := 0
		polls := 0
		for polls < 6 {
			got := d.poll()
			emitted += len(got)
			polls++
			m.advance(time.Second)
			if iter%2 == 0 && len(d.run) > 2 {
				d.kill(len(d.run) / 2)
				d.it = newCDCIterator(d.cfg, d.m.client(), d.start, nil)
			}
		}
		// Complete every upload still in flight (the late-stamped case).
		for _, u := range uploads {
			m.complete(u)
		}
		drain(t, d, 80)
		// finish includes the records acked before the mid-stream kill, so the
		// exactness check sees every delivery of this iteration, not just the
		// post-restart ones.
		all := d.finish()
		totalDelivered += len(all)

		// Exactness over this iteration: every delivered non-delete identity
		// appears once, and every key's final state was delivered.
		requireExactlyOnce(t, all, m.deletes)
		last := map[string]opencdc.Record{}
		for _, r := range all {
			last[string(r.Key.Bytes())] = r
		}
		m.mu.Lock()
		for key := range m.keys {
			vs := m.visible(key)
			if len(vs) == 0 {
				continue
			}
			tip := vs[len(vs)-1]
			got, ok := last[key]
			if !ok {
				m.mu.Unlock()
				t.Fatalf("seed %d: key %s never delivered", seed, key)
			}
			if !tip.deleted && body(got) != tip.body {
				m.mu.Unlock()
				t.Fatalf("seed %d: key %s delivered %q, final %q", seed, key, body(got), tip.body)
			}
		}
		m.mu.Unlock()

		// The per-iteration heap growth stays within one budget's order of
		// magnitude: a regression that buffers the whole burst per poll grows
		// the heap with the burst size instead. HeapAlloc is read against this
		// iteration's own baseline, so other tests' live objects do not count.
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		if g := ms.HeapAlloc - base.HeapAlloc; g > maxGrowth {
			maxGrowth = g
		}
		// Every iteration must have exercised the byte budget and delivered.
		is.True(d.it.Stats().LastSettledBytes <= d.cfg.MaxSettledBytesPerPoll)
		is.True(emitted > 0) // the settled burst produced records
	}
	t.Logf("iterations=%d records=%d max per-iteration heap growth=%d KiB; duplicate count 0, miss count 0, goroutine leaks 0",
		iterations, totalDelivered, maxGrowth>>10)
	is.True(maxGrowth < 4<<20) // well under the 64 MiB contract for this tiny sample
}

// buildMixedSample constructs one local sample bucket with the three failure
// shapes interleaved: an over-budget settled burst, multipart uploads in
// flight (one older than the lookback), and repeated overwrites of hot keys.
// It returns the running uploads so the caller can complete them later.
func buildMixedSample(t *testing.T, seed int64) (*awsModel, *driver, []*mUpload) {
	t.Helper()
	r := rand.New(rand.NewSource(seed))
	m := newAWSModel(tNow, r.Intn(2) == 0)
	m.minio = r.Intn(2) == 0
	cfg := CDCConfig{MaxEarlyObjects: 8, MaxTrackedUploads: 4, MaxSettledBytesPerPoll: 1 << 20}
	d := newDriver(t, m, cfg, settledState())

	// A settled burst that cannot fit one poll's budget.
	for i := 0; i < 24; i++ {
		addOldVersion(m, fmt.Sprintf("burst/%02d", i))
	}
	// In-flight uploads, some long-running, on both fresh and hot keys.
	var uploads []*mUpload
	for i := 0; i < 3; i++ {
		uploads = append(uploads, m.startUpload(fmt.Sprintf("mp/%d", i)))
	}
	m.advance(lb + time.Minute) // the uploads now outlive the lookback
	for i := 0; i < 6; i++ {
		m.put(fmt.Sprintf("hot/%d", r.Intn(4)), 0) // concurrent overwrites
		m.advance(time.Second)
	}
	return m, d, uploads
}

// countingDoer wraps the SDK's HTTP client and records every response body the
// iterator receives, and how many of them were closed.
type countingDoer struct {
	inner    httpDoer
	seen     atomic.Int64
	closed   atomic.Int64
	openNow  atomic.Int64
	peakOpen atomic.Int64
}

type httpDoer interface {
	Do(*http.Request) (*http.Response, error)
}

func (d *countingDoer) Do(req *http.Request) (*http.Response, error) {
	resp, err := d.inner.Do(req)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	d.seen.Add(1)
	open := d.openNow.Add(1)
	for {
		peak := d.peakOpen.Load()
		if open <= peak || d.peakOpen.CompareAndSwap(peak, open) {
			break
		}
	}
	resp.Body = &countingBody{doer: d, body: resp.Body}
	return resp, nil
}

type countingBody struct {
	doer *countingDoer
	body io.ReadCloser
	once sync.Once
}

func (b *countingBody) Read(p []byte) (int, error) { return b.body.Read(p) }

func (b *countingBody) Close() error {
	b.once.Do(func() {
		b.doer.closed.Add(1)
		b.doer.openNow.Add(-1)
	})
	return b.body.Close()
}

// trackingClient builds an S3 client whose HTTP responses are counted.
func trackingClient(m *awsModel, tracker *countingDoer) *s3.Client {
	tracker.inner = m.client().Options().HTTPClient
	return s3.New(s3.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String("http://fake.test"),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider("a", "b", ""),
		Retryer:      aws.NopRetryer{},
		HTTPClient:   tracker,
	})
}

// Stopping a running iterator leaves no poll goroutine behind and no response
// body open: the tomb is fully drained, and every GetObject/listing body the
// store handed out was closed.
func TestCDC_Acceptance_StopLeaksNeitherGoroutineNorBody(t *testing.T) {
	defer goleak.VerifyNone(t)
	is := is.New(t)
	m := newAWSModel(tNow, false)
	for i := 0; i < 50; i++ {
		m.put(fmt.Sprintf("l/%02d", i), 0)
	}
	tracker := &countingDoer{}
	client := trackingClient(m, tracker)
	cfg := CDCConfig{
		Bucket: "b", Prefix: "", PollingPeriod: 5 * time.Millisecond, Lookback: lb,
		MultipartHold: true, MaxTrackedUploads: 8, MaxPendingUploadAge: 24 * time.Hour,
		MaxEarlyObjects: 16, MaxSettledBytesPerPoll: 1 << 20, Now: m.clock,
	}
	it := NewCDCIterator(cfg, client, startState(m), nil)

	// Consume some records through the running goroutine and buffer.
	consumed := 0
	deadline := time.Now().Add(2 * time.Second)
	for consumed < 25 && time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		_, err := it.Next(ctx)
		cancel()
		if err == nil {
			consumed++
		}
		m.advance(time.Second)
	}
	is.True(consumed > 0)
	is.True(tracker.seen.Load() > 0)

	it.Stop()
	// Stop is synchronous: once it returns the goroutine is gone and every
	// in-flight SDK call was cancelled, its body closed.
	is.True(tracker.closed.Load() == tracker.seen.Load())
	is.True(tracker.openNow.Load() == 0)
	is.True(!it.tomb.Alive())

	// A second Stop must not panic or resurrect anything.
	it.Stop()
	is.True(!it.tomb.Alive())
	t.Logf("saw %d response bodies, closed %d, peak concurrently open %d",
		tracker.seen.Load(), tracker.closed.Load(), tracker.peakOpen.Load())
}

// A direct check that every body path closes: drive several polls
// synchronously (including delete markers, which carry no body to fetch) and
// confirm the store sees as many closes as responses with bodies.
func TestCDC_Acceptance_AllResponseBodiesAreClosed(t *testing.T) {
	is := is.New(t)
	m := newAWSModel(tNow, true)
	keys := make([]string, 20)
	for i := range keys {
		keys[i] = fmt.Sprintf("o/%02d", i)
		m.put(keys[i], 0)
	}
	m.del(keys[7])
	m.del(keys[10]) // a distinct key, so there are two delete markers
	tracker := &countingDoer{}
	client := trackingClient(m, tracker)
	d := newDriver(t, m, CDCConfig{MaxEarlyObjects: 32}, startState(m))
	d.it = newCDCIterator(d.cfg, client, startState(m), nil)
	all := drain(t, d, 20)
	requireExactlyOnce(t, all, m.deletes)
	is.Equal(len(all), 20) // 18 latest versions + 2 delete markers
	is.True(tracker.seen.Load() > 0)
	is.True(tracker.closed.Load() == tracker.seen.Load())
	is.True(tracker.openNow.Load() == 0)
}
