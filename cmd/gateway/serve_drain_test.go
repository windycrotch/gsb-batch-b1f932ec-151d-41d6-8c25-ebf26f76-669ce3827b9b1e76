package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/inja-online/llm-gateway/config"
)

// End-to-end: SIGTERM must converge an in-flight streaming request into an
// attributable usage record (jsonl sink) within the 5s drain budget, and the
// process must stop accepting new requests afterwards.
func TestServeDrainsInflightStreamsOnSignal(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // consume body so disconnect is detected
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"started"}}]}`+"\n\n")
		fl.Flush()
		<-r.Context().Done() // hold the stream open until the gateway hangs up
	}))
	t.Cleanup(upstream.Close)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	jsonlPath := filepath.Join(t.TempDir(), "usage.jsonl")
	cfg, err := config.Parse([]byte(fmt.Sprintf(`
providers:
  up: { kind: openai_compat, base_url: %q }
defaults:
  openai_dialect: up
listen: 127.0.0.1:%d
hooks:
  jsonl: { output: %q }
`, upstream.URL, port, jsonlPath)))
	if err != nil {
		t.Fatal(err)
	}

	sigCh := make(chan os.Signal, 1)
	oldNotify := notifySignals
	notifySignals = func() (<-chan os.Signal, func()) { return sigCh, func() {} }
	t.Cleanup(func() { notifySignals = oldNotify })

	h, err := buildHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- serve(cfg, h) }()

	// Wait for the listener.
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := http.Get(base + "/healthz"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("gateway did not start listening")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Start a streaming request that stays in flight.
	firstByte := make(chan struct{})
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		resp, err := http.Post(base+"/v1/chat/completions", "application/json",
			strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			return
		}
		defer resp.Body.Close()
		br := bufio.NewReader(resp.Body)
		if _, err := br.ReadString('\n'); err == nil {
			close(firstByte)
		}
		io.Copy(io.Discard, resp.Body)
	}()
	select {
	case <-firstByte:
	case <-time.After(5 * time.Second):
		t.Fatal("stream did not start")
	}

	// Fire SIGTERM: the in-flight stream must converge within the 5s budget.
	t0 := time.Now()
	sigCh <- syscall.SIGTERM
	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("serve did not return after SIGTERM")
	}
	if d := time.Since(t0); d > 6*time.Second {
		t.Fatalf("shutdown took %v, want within ~5s drain budget", d)
	}
	<-clientDone

	// Exactly one usage record, attributable and marked estimated.
	data, err := os.ReadFile(jsonlPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 1 || lines[0] == "" {
		t.Fatalf("want exactly 1 usage record, got %d: %q", len(lines), data)
	}
	var ev struct {
		Status    string `json:"status"`
		Provider  string `json:"provider"`
		Model     string `json:"model"`
		Estimated bool   `json:"estimated"`
		Stream    bool   `json:"stream"`
		TokensOut int    `json:"tokens_out"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &ev); err != nil {
		t.Fatal(err)
	}
	if ev.Status != "shutdown" {
		t.Errorf("status = %q, want shutdown", ev.Status)
	}
	if ev.Provider != "up" || ev.Model == "" {
		t.Errorf("record not attributable: %+v", ev)
	}
	if !ev.Estimated || !ev.Stream {
		t.Errorf("cut stream must be estimated: %+v", ev)
	}
	if ev.TokensOut == 0 {
		t.Errorf("estimated record must carry non-zero tokens: %+v", ev)
	}
}
