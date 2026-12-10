package httpsign

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	replayTestReqKey  = bytes.Repeat([]byte{0x11}, 64)
	replayTestRespKey = bytes.Repeat([]byte{0x22}, 64)
)

// replayTestSignRequest signs a request (fixed created + nonce, so tests are
// deterministic) and returns the headers to attach and the body bytes.
func replayTestSignRequest(t *testing.T, method, target string, body []byte, created int64, nonce string) (http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, target, bytes.NewReader(body))
	require.NoError(t, err)
	closer := io.NopCloser(bytes.NewReader(body))
	digest, err := GenerateContentDigestHeader(&closer, []string{DigestSha256})
	require.NoError(t, err)
	req.Header.Set("Content-Digest", digest)
	signer, err := NewHMACSHA256Signer(replayTestReqKey,
		NewSignConfig().SetKeyID("client-key").setFakeCreated(created).SetNonce(nonce),
		Headers("@method", "content-digest"))
	require.NoError(t, err)
	sigInput, sig, err := SignRequest("sig1", *signer, req)
	require.NoError(t, err)
	req.Header.Set("Signature-Input", sigInput)
	req.Header.Set("Signature", sig)
	return req.Header, body
}

// replayTestServer starts a verifying gateway with a replay cache around the
// given business handler, and returns the server, the cache, and a counter of
// business-handler invocations.
func replayTestServer(t *testing.T, business http.HandlerFunc, calls *int64) (*httptest.Server, *ReplayCache) {
	t.Helper()
	fetchVerifier := func(r *http.Request) (string, *Verifier) {
		verifier, err := NewHMACSHA256Verifier(replayTestReqKey,
			NewVerifyConfig().SetKeyID("client-key"), Headers("@method", "content-digest"))
		require.NoError(t, err)
		return "sig1", verifier
	}
	cache := NewReplayCache(0, 0)
	config := NewHandlerConfig().SetFetchVerifier(fetchVerifier).
		SetReplayCache(cache).SetLogger(nil)
	counted := func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(calls, 1)
		business(w, r)
	}
	ts := httptest.NewServer(WrapHandler(http.HandlerFunc(counted), *config))
	t.Cleanup(func() {
		ts.Close()
		cache.Close()
	})
	return ts, cache
}

func replayTestSend(t *testing.T, client *http.Client, target string, header http.Header, body []byte) *http.Response {
	t.Helper()
	req, err := http.NewRequest("POST", target, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header = header.Clone()
	res, err := client.Do(req)
	require.NoError(t, err)
	_, _ = io.ReadAll(res.Body)
	_ = res.Body.Close()
	return res
}

func TestReplayCacheCheckAndRecord(t *testing.T) {
	cache := NewReplayCache(time.Minute, 0)
	defer cache.Close()
	now := time.Now()
	assert.True(t, cache.CheckAndRecord("k1", now.Add(time.Minute)), "first use must be admitted")
	assert.False(t, cache.CheckAndRecord("k1", now.Add(time.Minute)), "replay must be rejected")
	assert.True(t, cache.CheckAndRecord("k2", now.Add(time.Minute)), "distinct key must be admitted")
	assert.Equal(t, 2, cache.Len())
}

func TestReplayCacheExpiry(t *testing.T) {
	cache := NewReplayCache(time.Minute, 0)
	defer cache.Close()
	base := time.Now()
	now := base
	cache.now = func() time.Time { return now }
	assert.True(t, cache.CheckAndRecord("k", base.Add(10*time.Second)))
	assert.False(t, cache.CheckAndRecord("k", base.Add(10*time.Second)))
	now = base.Add(11 * time.Second) // past the recorded deadline
	assert.True(t, cache.CheckAndRecord("k", now.Add(10*time.Second)), "expired entry must be reusable")
}

func TestReplayCacheBounded(t *testing.T) {
	cache := NewReplayCache(time.Minute, 64) // 1 entry per shard
	defer cache.Close()
	now := time.Now()
	for i := 0; i < 10000; i++ {
		cache.CheckAndRecord("k"+strconv.Itoa(i), now.Add(time.Minute))
	}
	assert.LessOrEqual(t, cache.Len(), 64*2, "cache must stay bounded")
}

func TestReplayCacheConcurrentSingleWinner(t *testing.T) {
	cache := NewReplayCache(0, 0)
	defer cache.Close()
	const goroutines = 64
	var wins int64
	var wg sync.WaitGroup
	deadline := time.Now().Add(time.Minute)
	start := make(chan struct{})
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if cache.CheckAndRecord("same-key", deadline) {
				atomic.AddInt64(&wins, 1)
			}
		}()
	}
	close(start)
	wg.Wait()
	assert.Equal(t, int64(1), atomic.LoadInt64(&wins), "exactly one concurrent caller may win")
}

func TestReplayCacheCloseFailsClosed(t *testing.T) {
	cache := NewReplayCache(0, 0)
	done := make(chan struct{})
	go func() {
		cache.Close()
		cache.Close() // idempotent
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close hung")
	}
	assert.False(t, cache.CheckAndRecord("k", time.Now().Add(time.Minute)), "closed cache must fail closed")
}

func TestReplayIdentityNonceAndSignatureKeys(t *testing.T) {
	cfg := NewVerifyConfig()
	now := time.Now()
	created := now.Unix()
	withNonce := &psiSignature{params: map[string]interface{}{"keyid": "k", "nonce": "n1", "created": created}}
	k1, d1 := replayIdentity("sig1", withNonce, []byte{1, 2, 3}, cfg, now)
	k2, _ := replayIdentity("sig1", withNonce, []byte{9, 9, 9}, cfg, now)
	assert.Equal(t, k1, k2, "nonce key must not depend on the raw signature")
	assert.True(t, d1.After(now), "deadline must be in the future")

	noNonce := &psiSignature{params: map[string]interface{}{"keyid": "k", "created": created}}
	k3, _ := replayIdentity("sig1", noNonce, []byte{1, 2, 3}, cfg, now)
	k4, _ := replayIdentity("sig1", noNonce, []byte{4, 5, 6}, cfg, now)
	assert.NotEqual(t, k3, k4, "without nonce, distinct signatures must yield distinct keys")
	k5, _ := replayIdentity("sig1", noNonce, []byte{1, 2, 3}, cfg, now)
	assert.Equal(t, k3, k5, "identical raw signature must yield identical key")
}

func TestWrapHandlerRejectsReplay(t *testing.T) {
	var calls int64
	ts, _ := replayTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}, &calls)

	created := time.Now().Unix()
	header, body := replayTestSignRequest(t, "POST", ts.URL, []byte(`{"transfer":100}`), created, "nonce-1")

	res := replayTestSend(t, ts.Client(), ts.URL, header, body)
	assert.Equal(t, 200, res.StatusCode, "first request must succeed")

	res = replayTestSend(t, ts.Client(), ts.URL, header, body)
	assert.Equal(t, http.StatusUnauthorized, res.StatusCode, "replay must be rejected")
	assert.Equal(t, int64(1), atomic.LoadInt64(&calls), "business handler must run exactly once")
}

func TestWrapHandlerConcurrentReplaySingleSuccess(t *testing.T) {
	var calls int64
	ts, _ := replayTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}, &calls)

	created := time.Now().Unix()
	header, body := replayTestSignRequest(t, "POST", ts.URL, []byte(`{"transfer":100}`), created, "nonce-concurrent")

	const goroutines = 50
	var ok, rejected int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			req, err := http.NewRequest("POST", ts.URL, bytes.NewReader(body))
			if err != nil {
				return
			}
			req.Header = header.Clone()
			res, err := ts.Client().Do(req)
			if err != nil {
				return
			}
			_, _ = io.ReadAll(res.Body)
			_ = res.Body.Close()
			if res.StatusCode == 200 {
				atomic.AddInt64(&ok, 1)
			} else if res.StatusCode == http.StatusUnauthorized {
				atomic.AddInt64(&rejected, 1)
			}
		}()
	}
	close(start)
	wg.Wait()
	assert.Equal(t, int64(1), atomic.LoadInt64(&ok), "exactly one concurrent replay may succeed")
	assert.Equal(t, int64(goroutines-1), atomic.LoadInt64(&rejected))
	assert.Equal(t, int64(1), atomic.LoadInt64(&calls), "business handler must run exactly once")
}

func TestWrapHandlerForgedSignatureNotAdmitted(t *testing.T) {
	var calls int64
	ts, _ := replayTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}, &calls)

	created := time.Now().Unix()
	header, body := replayTestSignRequest(t, "POST", ts.URL, []byte(`{"transfer":100}`), created, "nonce-forged")

	// Tamper with the signature: must be rejected, and must NOT consume the nonce.
	forged := header.Clone()
	forged.Set("Signature", "sig1=:AAAA:")
	res := replayTestSend(t, ts.Client(), ts.URL, forged, body)
	assert.Equal(t, http.StatusUnauthorized, res.StatusCode)
	assert.Equal(t, int64(0), atomic.LoadInt64(&calls), "forged request must not reach the business handler")

	// The legitimate request with the same nonce must still be admitted.
	res = replayTestSend(t, ts.Client(), ts.URL, header, body)
	assert.Equal(t, 200, res.StatusCode, "forgery attempt must not poison the nonce")
	assert.Equal(t, int64(1), atomic.LoadInt64(&calls))
}

func TestWrapHandlerRejectsNonceReuseWithDifferentBody(t *testing.T) {
	var calls int64
	ts, _ := replayTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}, &calls)

	created := time.Now().Unix()
	h1, b1 := replayTestSignRequest(t, "POST", ts.URL, []byte(`{"transfer":100}`), created, "nonce-reuse")
	h2, b2 := replayTestSignRequest(t, "POST", ts.URL, []byte(`{"transfer":999}`), created, "nonce-reuse")

	res := replayTestSend(t, ts.Client(), ts.URL, h1, b1)
	assert.Equal(t, 200, res.StatusCode)
	res = replayTestSend(t, ts.Client(), ts.URL, h2, b2)
	assert.Equal(t, http.StatusUnauthorized, res.StatusCode, "nonce reuse with a different payload must be rejected")
	assert.Equal(t, int64(1), atomic.LoadInt64(&calls))
}

// replayTestSendChunked sends body slowly, in small chunks (chunked transfer
// encoding), carrying the given (pre-signed) headers.
func replayTestSendChunked(t *testing.T, client *http.Client, target string, header http.Header, body []byte, chunkSize int, delay time.Duration) *http.Response {
	t.Helper()
	pr, pw := io.Pipe()
	req, err := http.NewRequest("POST", target, pr)
	require.NoError(t, err)
	req.Header = header.Clone()
	go func() {
		for off := 0; off < len(body); off += chunkSize {
			end := off + chunkSize
			if end > len(body) {
				end = len(body)
			}
			if _, err := pw.Write(body[off:end]); err != nil {
				return
			}
			if delay > 0 {
				time.Sleep(delay)
			}
		}
		_ = pw.Close()
	}()
	res, err := client.Do(req)
	require.NoError(t, err)
	_, _ = io.ReadAll(res.Body)
	_ = res.Body.Close()
	return res
}

func TestWrapHandlerSlowChunkedBodyFullyReadBeforeBusiness(t *testing.T) {
	var calls int64
	var sawBody atomic.Value
	ts, _ := replayTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		sawBody.Store(string(b))
		w.WriteHeader(200)
	}, &calls)

	sentBody := []byte(strings.Repeat("chunk-", 100)) // 600 bytes, sent 16 bytes at a time
	created := time.Now().Unix()
	header, _ := replayTestSignRequest(t, "POST", ts.URL, sentBody, created, "nonce-chunked")

	res := replayTestSendChunked(t, ts.Client(), ts.URL, header, sentBody, 16, 2*time.Millisecond)
	assert.Equal(t, 200, res.StatusCode)
	assert.Equal(t, int64(1), atomic.LoadInt64(&calls))
	require.NotNil(t, sawBody.Load(), "business handler must see the body")
	assert.Equal(t, string(sentBody), sawBody.Load().(string), "business handler must see the complete body")
}

func TestWrapHandlerSlowChunkedBodyDigestMismatchNeverReachesBusiness(t *testing.T) {
	var calls int64
	ts, _ := replayTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}, &calls)

	// Sign a digest of body X, then slowly stream a *different* body Y.
	signedBody := []byte(strings.Repeat("a", 300))
	actualBody := []byte(strings.Repeat("b", 300))
	created := time.Now().Unix()
	header, _ := replayTestSignRequest(t, "POST", ts.URL, signedBody, created, "nonce-mismatch")

	res := replayTestSendChunked(t, ts.Client(), ts.URL, header, actualBody, 16, 2*time.Millisecond)
	assert.Equal(t, http.StatusUnauthorized, res.StatusCode, "digest mismatch must be rejected")
	assert.Equal(t, int64(0), atomic.LoadInt64(&calls), "business handler must not run on digest mismatch")
}

func TestDrainRequestBodyCanceledContext(t *testing.T) {
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, "POST", "http://example.com", pr)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- drainRequestBody(req, 0) }()
	time.Sleep(50 * time.Millisecond)
	cancel() // simulate shutdown while the peer is still trickling the body
	select {
	case err := <-done:
		require.Error(t, err, "canceled context must abort the body read")
	case <-time.After(5 * time.Second):
		t.Fatal("drainRequestBody hung after context cancellation")
	}
}

// --- Response signing: the signature must match the bytes the client receives ---

// replayTestSigningServer starts a gateway that only signs responses.
func replayTestSigningServer(t *testing.T, business http.HandlerFunc) *httptest.Server {
	t.Helper()
	fetchSigner := func(res http.Response, r *http.Request) (string, *Signer) {
		signer, err := NewHMACSHA256Signer(replayTestRespKey,
			NewSignConfig().SetKeyID("server-key"),
			Headers("@status", "content-digest", "date"))
		require.NoError(t, err)
		return "sig1", signer
	}
	config := NewHandlerConfig().SetFetchSigner(fetchSigner).SetLogger(nil)
	ts := httptest.NewServer(WrapHandler(http.HandlerFunc(business), *config))
	t.Cleanup(ts.Close)
	return ts
}

func replayTestVerifyingClient(t *testing.T) *Client {
	t.Helper()
	verifier, err := NewHMACSHA256Verifier(replayTestRespKey,
		NewVerifyConfig().SetKeyID("server-key"), *NewFields())
	require.NoError(t, err)
	return NewDefaultClient(NewClientConfig().SetSignatureName("sig1").SetVerifier(verifier))
}

func TestSignResponseEmptyBody(t *testing.T) {
	ts := replayTestSigningServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200) // no body at all
	})
	client := replayTestVerifyingClient(t)
	res, err := client.Get(ts.URL)
	require.NoError(t, err, "empty signed response must verify")
	_, _ = io.ReadAll(res.Body)
	_ = res.Body.Close()
	assert.Equal(t, 200, res.StatusCode)
	assert.NotEmpty(t, res.Header.Get("Signature"))
	assert.NotEmpty(t, res.Header.Get("Content-Digest"), "empty body must still carry a digest")
}

func TestSignResponseNeverWritten(t *testing.T) {
	ts := replayTestSigningServer(t, func(w http.ResponseWriter, r *http.Request) {
		// handler writes nothing at all: implicit 200 with empty body
	})
	client := replayTestVerifyingClient(t)
	res, err := client.Get(ts.URL)
	require.NoError(t, err)
	_, _ = io.ReadAll(res.Body)
	_ = res.Body.Close()
	assert.Equal(t, 200, res.StatusCode)
}

func TestSignResponseChunkedWritesAndIoCopy(t *testing.T) {
	payload := []byte(strings.Repeat("0123456789abcdef", 64*1024)) // 1 MiB
	ts := replayTestSigningServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		// Multiple small writes (chunked-style)...
		for i := 0; i < 16; i++ {
			_, _ = fmt.Fprintf(w, "chunk-%d;", i)
		}
		// ...a flush in the middle (must not leak unsigned content)...
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		// ...and a large io.Copy, which must not bypass the signing buffer.
		_, _ = io.Copy(w, bytes.NewReader(payload))
	})
	client := replayTestVerifyingClient(t)
	res, err := client.Get(ts.URL)
	require.NoError(t, err, "response signed over chunked/copied body must verify")
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	_ = res.Body.Close()
	var prefix strings.Builder
	for i := 0; i < 16; i++ {
		fmt.Fprintf(&prefix, "chunk-%d;", i)
	}
	assert.Equal(t, prefix.String()+string(payload), string(body), "client must receive the exact signed bytes")
}

func TestSignResponseFailureSendsNoUnsignedContent(t *testing.T) {
	fetchSigner := func(res http.Response, r *http.Request) (string, *Signer) {
		return "sig1", nil // signing cannot proceed
	}
	config := NewHandlerConfig().SetFetchSigner(fetchSigner).SetLogger(nil)
	ts := httptest.NewServer(WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintln(w, "sensitive payload")
	}), *config))
	defer ts.Close()

	res, err := http.Get(ts.URL)
	require.NoError(t, err)
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusInternalServerError, res.StatusCode)
	assert.NotContains(t, string(body), "sensitive payload", "unsigned content must not be sent when signing fails")
	assert.Empty(t, res.Header.Get("Signature"))
}

// --- Performance: verification path latency and memory under load ---

func TestVerifyPathPerformance(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping performance test in short mode")
	}
	duration := 30 * time.Second
	if d := os.Getenv("HTTPSIGN_PERF_DURATION"); d != "" {
		parsed, err := time.ParseDuration(d)
		require.NoError(t, err)
		duration = parsed
	}

	// The gateway under test: verify (with digest + replay cache) and sign.
	fetchVerifier := func(r *http.Request) (string, *Verifier) {
		verifier, err := NewHMACSHA256Verifier(replayTestReqKey,
			NewVerifyConfig().SetKeyID("client-key"), Headers("@method", "content-digest"))
		require.NoError(t, err)
		return "sig1", verifier
	}
	fetchSigner := func(res http.Response, r *http.Request) (string, *Signer) {
		signer, err := NewHMACSHA256Signer(replayTestRespKey,
			NewSignConfig().SetKeyID("server-key"), Headers("@status", "content-digest", "date"))
		require.NoError(t, err)
		return "sig1", signer
	}
	cache := NewReplayCache(0, 0)
	t.Cleanup(cache.Close)
	config := NewHandlerConfig().SetFetchVerifier(fetchVerifier).
		SetFetchSigner(fetchSigner).SetReplayCache(cache).SetLogger(nil)
	var calls int64
	gateway := WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&calls, 1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(200)
	}), *config)

	const workers = 50
	deadline := time.Now().Add(duration)
	latencies := make([][]time.Duration, workers)
	var wg sync.WaitGroup
	var failures int64

	runtime.GC()
	var memBefore runtime.MemStats
	runtime.ReadMemStats(&memBefore)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			var lat []time.Duration
			body := []byte(`{"transfer":100}`)
			for i := 0; time.Now().Before(deadline); i++ {
				header, _ := replayTestSignRequest(t, "POST", "http://gateway.local/transfer", body,
					time.Now().Unix(), fmt.Sprintf("w%d-%d", worker, i))
				req, err := http.NewRequest("POST", "http://gateway.local/transfer", bytes.NewReader(body))
				if err != nil {
					atomic.AddInt64(&failures, 1)
					continue
				}
				req.Header = header
				rec := httptest.NewRecorder()
				start := time.Now()
				gateway.ServeHTTP(rec, req) // the signature verification + signing path
				lat = append(lat, time.Since(start))
				if rec.Code != 200 {
					atomic.AddInt64(&failures, 1)
				}
			}
			latencies[worker] = lat
		}(w)
	}
	wg.Wait()

	runtime.GC()
	var memAfter runtime.MemStats
	runtime.ReadMemStats(&memAfter)

	var all []time.Duration
	for _, l := range latencies {
		all = append(all, l...)
	}
	require.NotEmpty(t, all)
	sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })
	percentile := func(p float64) time.Duration {
		idx := int(p * float64(len(all)))
		if idx >= len(all) {
			idx = len(all) - 1
		}
		return all[idx]
	}
	p95, p99 := percentile(0.95), percentile(0.99)
	heapGrowth := int64(memAfter.HeapAlloc) - int64(memBefore.HeapAlloc)
	t.Logf("requests=%d failures=%d p95=%v p99=%v max=%v heapGrowth=%dMiB cacheEntries=%d",
		len(all), failures, p95, p99, all[len(all)-1], heapGrowth/(1024*1024), cache.Len())

	assert.Zero(t, failures, "unique nonces must never be rejected as replays")
	assert.Equal(t, int64(len(all)), atomic.LoadInt64(&calls), "every admitted request must reach the business handler exactly once")
	assert.LessOrEqual(t, p95, 20*time.Millisecond, "P95 of the verification path must not exceed 20ms")
	assert.LessOrEqual(t, p99, 50*time.Millisecond, "P99 of the verification path must not exceed 50ms")
	assert.LessOrEqual(t, heapGrowth, int64(64*1024*1024), "resident memory growth must not exceed 64MiB")
}
