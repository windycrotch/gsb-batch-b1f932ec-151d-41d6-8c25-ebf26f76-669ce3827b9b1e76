package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inja-online/llm-gateway/config"
	"github.com/inja-online/llm-gateway/hooks"
)

// waitForEvents blocks until the collector holds exactly n events or the
// deadline passes, then returns whatever it has.
func waitForEvents(t *testing.T, col *collector, n int, timeout time.Duration) []hooks.UsageEvent {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		col.mu.Lock()
		got := len(col.events)
		col.mu.Unlock()
		if got >= n {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("want %d usage events, got %d", n, got)
		}
		time.Sleep(2 * time.Millisecond)
	}
	col.mu.Lock()
	defer col.mu.Unlock()
	return append([]hooks.UsageEvent(nil), col.events...)
}

func sseChunks(chunks ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		for _, c := range chunks {
			io.WriteString(w, c)
			fl.Flush()
		}
	}
}

// The final upstream usage report must win; a smaller mid-stream usage event
// must not shrink the recorded totals.
func TestStreamUsageFinalReportWins(t *testing.T) {
	upstream := httptest.NewServer(sseChunks(
		`data: {"id":"c1","choices":[{"delta":{"content":"hello"}}]}`+"\n\n",
		// Mid-stream partial usage (smaller) — must not be the final word.
		`data: {"id":"c1","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2}}`+"\n\n",
		`data: {"id":"c1","choices":[{"delta":{"content":" world"}}]}`+"\n\n",
		// Final cumulative report.
		`data: {"id":"c1","choices":[],"usage":{"prompt_tokens":12,"completion_tokens":40}}`+"\n\n",
		"data: [DONE]\n\n",
	))
	gw, col := newTestGateway(t, upstream)

	resp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	ev := col.one(t)
	if ev.TokensIn != 12 || ev.TokensOut != 40 || ev.Estimated || ev.Status != hooks.StatusOK {
		t.Errorf("final usage must win over mid-stream events: %+v", ev)
	}
}

// A trailing smaller usage event must not shrink an already-recorded larger
// cumulative total either.
func TestStreamUsageNeverShrinks(t *testing.T) {
	upstream := httptest.NewServer(sseChunks(
		`data: {"id":"c1","choices":[{"delta":{"content":"hi"}}]}`+"\n\n",
		`data: {"id":"c1","choices":[],"usage":{"prompt_tokens":12,"completion_tokens":40}}`+"\n\n",
		`data: {"id":"c1","choices":[],"usage":{"prompt_tokens":12,"completion_tokens":4}}`+"\n\n",
		"data: [DONE]\n\n",
	))
	gw, col := newTestGateway(t, upstream)

	resp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	ev := col.one(t)
	if ev.TokensIn != 12 || ev.TokensOut != 40 || ev.Estimated || ev.Status != hooks.StatusOK {
		t.Errorf("usage must not shrink below the largest cumulative report: %+v", ev)
	}
}

// Anthropic passthrough: message_delta output_tokens is cumulative; a later
// smaller delta must not overwrite it.
func TestAnthropicStreamUsageMonotonic(t *testing.T) {
	events := []string{
		`event: message_start` + "\n" + `data: {"type":"message_start","message":{"id":"m","model":"x","usage":{"input_tokens":12,"output_tokens":0}}}` + "\n\n",
		`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello world"}}` + "\n\n",
		`event: message_delta` + "\n" + `data: {"type":"message_delta","delta":{},"usage":{"output_tokens":6}}` + "\n\n",
		`event: message_delta` + "\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}` + "\n\n",
		`event: message_stop` + "\n" + `data: {"type":"message_stop"}` + "\n\n",
	}
	upstream := httptest.NewServer(sseChunks(events...))
	gw, col := newAnthropicGateway(t, upstream)

	resp, err := http.Post(gw.URL+"/v1/messages", "application/json",
		strings.NewReader(`{"model":"m","max_tokens":10,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	ev := col.one(t)
	if ev.TokensIn != 12 || ev.TokensOut != 6 || ev.Estimated || ev.Status != hooks.StatusOK {
		t.Errorf("anthropic usage must be monotonic: %+v", ev)
	}
}

// A normally-completed stream whose upstream never reports usage must be
// recorded as estimated with non-zero heuristic tokens — never measured-zero.
func TestStreamNoUsageReportedIsEstimated(t *testing.T) {
	upstream := httptest.NewServer(sseChunks(
		`data: {"id":"c1","choices":[{"delta":{"content":"hello brave new world"}}]}`+"\n\n",
		`data: {"id":"c1","choices":[{"delta":{"content":"!"}}]}`+"\n\n",
		"data: [DONE]\n\n",
	))
	gw, col := newTestGateway(t, upstream)

	resp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	ev := col.one(t)
	if ev.Status != hooks.StatusOK || !ev.Estimated {
		t.Errorf("no-usage stream must be estimated: %+v", ev)
	}
	if ev.TokensIn == 0 || ev.TokensOut == 0 {
		t.Errorf("estimated record must carry non-zero tokens: %+v", ev)
	}
}

// Client cancel before the first upstream byte: accounting must settle within
// 200ms and the upstream connection must be released.
func TestClientCancelBeforeFirstByte(t *testing.T) {
	upstreamSawCancel := make(chan time.Time, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Read the body like a real upstream; Go's server only starts
		// disconnect detection once the body is consumed.
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done() // never respond; wait for the gateway to hang up
		upstreamSawCancel <- time.Now()
	}))
	gw, col := newTestGateway(t, upstream)

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", gw.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	respCh := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		respCh <- err
	}()

	time.Sleep(50 * time.Millisecond) // let the request reach the upstream
	cancelAt := time.Now()
	cancel()

	ev := col.one(t)
	if elapsed := time.Since(cancelAt); elapsed > 200*time.Millisecond {
		t.Errorf("accounting took %v after pre-byte cancel, want < 200ms", elapsed)
	}
	if ev.Status != hooks.StatusClientAbort {
		t.Errorf("status = %q, want client_abort: %+v", ev.Status, ev)
	}
	select {
	case at := <-upstreamSawCancel:
		if d := at.Sub(cancelAt); d > 200*time.Millisecond {
			t.Errorf("upstream connection released %v after cancel, want < 200ms", d)
		}
	case <-time.After(time.Second):
		t.Error("upstream never saw its connection released")
	}
	<-respCh
}

// Client cancel after the first byte: same 200ms settle + release guarantee,
// and the partial stream is recorded as estimated (not measured-zero).
func TestClientCancelAfterFirstByte(t *testing.T) {
	upstreamSawCancel := make(chan time.Time, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // consume body so disconnect is detected
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"hello streaming world"}}]}`+"\n\n")
		fl.Flush()
		<-r.Context().Done()
		upstreamSawCancel <- time.Now()
	}))
	gw, col := newTestGateway(t, upstream)

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", gw.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	// Wait for the first chunk, then cancel.
	br := bufio.NewReader(resp.Body)
	if _, err := br.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	cancelAt := time.Now()
	cancel()

	ev := col.one(t)
	if elapsed := time.Since(cancelAt); elapsed > 200*time.Millisecond {
		t.Errorf("accounting took %v after mid-stream cancel, want < 200ms", elapsed)
	}
	if ev.Status != hooks.StatusClientAbort || !ev.Estimated {
		t.Errorf("mid-stream cancel must be client_abort + estimated: %+v", ev)
	}
	if ev.TokensOut == 0 {
		t.Errorf("partial output must be estimated, not 0: %+v", ev)
	}
	select {
	case at := <-upstreamSawCancel:
		if d := at.Sub(cancelAt); d > 200*time.Millisecond {
			t.Errorf("upstream connection released %v after cancel, want < 200ms", d)
		}
	case <-time.After(time.Second):
		t.Error("upstream never saw its connection released")
	}
}

// 200 concurrent streams on one provider: 20% client-canceled at random
// times, 10% cut by the upstream. Every request must produce exactly one
// attributable usage record — 200 total, unique request ids, no duplicates.
func TestConcurrentStreamsExactlyOneRecordEach(t *testing.T) {
	const total, cancels, cuts = 200, 40, 20

	var upstreamCancels atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body) // consume body so disconnect is detected
		var parsed struct {
			Model string `json:"model"`
		}
		json.Unmarshal(body, &parsed)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		write := func(s string) {
			io.WriteString(w, s)
			fl.Flush()
		}
		// The gateway strips the provider prefix: the mock sees "cut"/"slow"/"ok".
		switch parsed.Model {
		case "cut":
			write(`data: {"choices":[{"delta":{"content":"partial data"}}]}` + "\n\n")
			// Upstream dies mid-stream without usage or [DONE].
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, _ := hj.Hijack()
				conn.Close()
			}
		case "slow":
			// First chunk immediately so clients are established, then a
			// slow trickle they cancel partway through.
			write(`data: {"choices":[{"delta":{"content":"start"}}]}` + "\n\n")
			for i := 0; i < 100; i++ {
				select {
				case <-r.Context().Done():
					upstreamCancels.Add(1)
					return
				case <-time.After(20 * time.Millisecond):
				}
				write(`data: {"choices":[{"delta":{"content":"tick"}}]}` + "\n\n")
			}
		default: // "ok"
			for i := 0; i < 5; i++ {
				write(fmt.Sprintf(`data: {"choices":[{"delta":{"content":"chunk%d"}}]}`+"\n\n", i))
				time.Sleep(2 * time.Millisecond)
			}
			write(`data: {"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":20}}` + "\n\n")
			write("data: [DONE]\n\n")
		}
	}))
	gw, col := newTestGateway(t, upstream)

	var wg sync.WaitGroup
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var model string
			switch {
			case i < cancels:
				model = "up/slow"
			case i < cancels+cuts:
				model = "up/cut"
			default:
				model = "up/ok"
			}
			ctx := context.Background()
			cancel := func() {}
			if i < cancels {
				var c context.CancelFunc
				ctx, c = context.WithCancel(ctx)
				cancel = c
			}
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, "POST", gw.URL+"/v1/chat/completions",
				strings.NewReader(fmt.Sprintf(`{"model":%q,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, model)))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return // client-side cancel before/during response
			}
			defer resp.Body.Close()
			if i < cancels {
				// Wait for the stream to establish, then cancel at a random
				// moment mid-stream. (A request canceled before the gateway
				// accepts it legitimately produces no record.)
				br := bufio.NewReader(resp.Body)
				if _, err := br.ReadString('\n'); err == nil {
					time.Sleep(time.Duration(rand.Intn(40)) * time.Millisecond)
				}
				cancel()
			}
			io.Copy(io.Discard, resp.Body)
		}(i)
	}
	wg.Wait()

	events := waitForEvents(t, col, total, 30*time.Second)
	if len(events) != total {
		t.Fatalf("record count = %d, want exactly %d (no missing, no duplicates)", len(events), total)
	}
	ids := map[string]int{}
	var nOK, nAbort, nCut int
	for _, ev := range events {
		ids[ev.RequestID]++
		if ev.Provider != "up" || ev.Model == "" || ev.UpstreamModel == "" {
			t.Errorf("record not attributable: %+v", ev)
		}
		if !ev.Stream {
			t.Errorf("stream flag lost: %+v", ev)
		}
		switch ev.Status {
		case hooks.StatusOK:
			nOK++
			if ev.Estimated || ev.TokensIn != 10 || ev.TokensOut != 20 {
				t.Errorf("completed stream must use measured upstream usage: %+v", ev)
			}
		case hooks.StatusClientAbort:
			nAbort++
			if !ev.Estimated {
				t.Errorf("canceled stream must be estimated: %+v", ev)
			}
		case hooks.StatusUpstreamError:
			nCut++
			if !ev.Estimated {
				t.Errorf("cut stream must be estimated: %+v", ev)
			}
		default:
			t.Errorf("unexpected status: %+v", ev)
		}
	}
	for id, n := range ids {
		if n != 1 {
			t.Errorf("request %s accounted %d times", id, n)
		}
	}
	if nOK != total-cancels-cuts || nAbort != cancels || nCut != cuts {
		t.Errorf("status split ok=%d abort=%d cut=%d, want %d/%d/%d",
			nOK, nAbort, nCut, total-cancels-cuts, cancels, cuts)
	}
}

// On shutdown, in-flight streams must converge into attributable records
// within the drain budget, and new requests must be rejected afterwards.
func TestShutdownConvergesInflightStreams(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // consume body so disconnect is detected
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"started"}}]}`+"\n\n")
		fl.Flush()
		<-r.Context().Done() // hold the stream open until the gateway hangs up
	}))
	t.Cleanup(upstream.Close)

	cfg, err := config.Parse([]byte(fmt.Sprintf(`
providers:
  up: { kind: openai_compat, base_url: %q }
defaults:
  openai_dialect: up
`, upstream.URL)))
	if err != nil {
		t.Fatal(err)
	}
	col := &collector{}
	srv := NewServer(cfg, col)
	gw := httptest.NewServer(srv.Handler())
	t.Cleanup(gw.Close)

	const inFlight = 6
	started := make(chan struct{}, inFlight)
	var wg sync.WaitGroup
	for i := 0; i < inFlight; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json",
				strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
			if err != nil {
				return
			}
			defer resp.Body.Close()
			br := bufio.NewReader(resp.Body)
			if _, err := br.ReadString('\n'); err == nil {
				started <- struct{}{}
			}
			io.Copy(io.Discard, resp.Body)
		}()
	}
	for i := 0; i < inFlight; i++ {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("streams did not start")
		}
	}

	drainStart := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if d := time.Since(drainStart); d > 5*time.Second {
		t.Fatalf("drain took %v, want < 5s", d)
	}

	events := waitForEvents(t, col, inFlight, 2*time.Second)
	for _, ev := range events {
		if ev.Status != hooks.StatusShutdown {
			t.Errorf("status = %q, want shutdown: %+v", ev.Status, ev)
		}
		if ev.Provider != "up" || ev.Model == "" {
			t.Errorf("record not attributable: %+v", ev)
		}
		if !ev.Estimated || ev.TokensOut == 0 {
			t.Errorf("cut stream must be estimated with non-zero tokens: %+v", ev)
		}
	}

	// No new requests accepted after draining begins.
	resp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"m","messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("new request during drain: status %d, want 503", resp.StatusCode)
	}
	wg.Wait()
}

// Translated path (Anthropic client → OpenAI upstream): an upstream cut
// mid-stream must still produce an estimated, attributable record.
func TestTranslatedStreamCutIsEstimated(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		io.WriteString(w, `data: {"id":"c","choices":[{"delta":{"content":"translated partial"}}]}`+"\n\n")
		fl.Flush()
		if hj, ok := w.(http.Hijacker); ok {
			conn, _, _ := hj.Hijack()
			conn.Close()
		}
	}))
	gw, col := newAnthropicToOpenAIGateway(t, upstream)

	resp, err := http.Post(gw.URL+"/v1/messages", "application/json",
		strings.NewReader(`{"model":"m","max_tokens":10,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	ev := col.one(t)
	if ev.Status != hooks.StatusUpstreamError || !ev.Estimated {
		t.Errorf("translated cut stream must be upstream_error + estimated: %+v", ev)
	}
	if ev.TokensOut == 0 || ev.TokensIn == 0 {
		t.Errorf("translated cut stream must carry estimates: %+v", ev)
	}
	if ev.DialectIn != DialectAnthropic || ev.Provider != "up" {
		t.Errorf("record not attributable: %+v", ev)
	}
}
