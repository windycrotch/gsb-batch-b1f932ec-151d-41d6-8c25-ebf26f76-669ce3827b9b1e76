package service

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alcounit/selenosis/v2/pkg/ipuuid"
)

func sessionUUIDForIP(t *testing.T, ip string) string {
	t.Helper()
	u, err := ipuuid.IPToUUID(net.ParseIP(ip))
	if err != nil {
		t.Fatalf("failed to build session id for %s: %v", ip, err)
	}
	return u.String()
}

func TestDevToolsDiscoveryResponseRewritesSessionURLs(t *testing.T) {
	setTestTransport(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp := response(http.StatusOK, `{"webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/0f3c"}`)
		resp.Header.Set("Content-Type", "application/json")
		return resp, nil
	}))

	client := &lifecycleClient{stream: runningStream("127.0.0.1")}
	svc := NewService(client, ServiceConfig{
		Namespace:            "ns",
		SidecarPort:          "4445",
		BrowserStartTimeout:  time.Second,
		SessionCreateTimeout: time.Second,
	})

	req := newRequestWithParams(
		http.MethodGet,
		"/devtools/chrome/140.0/json/version",
		nil,
		map[string]string{"name": "chrome", "version": "140.0", "*": "json/version"},
	)
	rw := httptest.NewRecorder()

	svc.DevToolsConnect(rw, req)

	if rw.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", rw.Code, rw.Body.String())
	}
	wantURL := "/devtools/session/" + sessionUUIDForIP(t, "127.0.0.1") + "/devtools/browser/0f3c"
	if body := rw.Body.String(); !strings.Contains(body, wantURL) {
		t.Fatalf("expected %q in the rewritten body, got %s", wantURL, body)
	}
}

func TestMcpInitResponseRewritesSessionHeader(t *testing.T) {
	var gotReq *http.Request
	setTestTransport(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotReq = req
		resp := response(http.StatusOK, "{}")
		resp.Header.Set("Mcp-Session-Id", "upstream-shared")
		return resp, nil
	}))

	client := &lifecycleClient{stream: runningStream("127.0.0.1")}
	svc := NewService(client, ServiceConfig{
		Namespace:            "ns",
		SidecarPort:          "4445",
		BrowserStartTimeout:  time.Second,
		SessionCreateTimeout: time.Second,
	})

	req := httptest.NewRequest(http.MethodPost, "/mcp?browser=chromium&version=123", nil)
	rw := httptest.NewRecorder()

	svc.MCPServe(rw, req)

	if rw.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", rw.Code, rw.Body.String())
	}

	want := sessionUUIDForIP(t, "127.0.0.1")
	if got := rw.Header().Get("Mcp-Session-Id"); got != want {
		t.Fatalf("Mcp-Session-Id = %q, want pod-derived %q", got, want)
	}
	if gotReq == nil {
		t.Fatal("expected the sidecar to be called")
	}
	if got := gotReq.Header.Get("Mcp-Session-Id"); got != want {
		t.Fatalf("sidecar received Mcp-Session-Id %q, want pod-derived %q", got, want)
	}
}
