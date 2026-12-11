// Package tests holds end-to-end tests that exercise the built binary over a real
// network socket, complementing the package-level tests that call the handler
// through httptest.
package tests

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// buildBinary compiles jwt-cli once per test binary run and returns its path.
func buildBinary(t *testing.T) string {
	t.Helper()

	goBin := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(goBin); err != nil {
		goBin = "go"
	}

	binaryName := "jwt-cli-e2e"
	if runtime.GOOS == "windows" {
		binaryName += ".exe"
	}
	out := filepath.Join(t.TempDir(), binaryName)

	cmd := exec.Command(goBin, "build", "-o", out, ".")
	cmd.Dir = ".." // the module root, one level above tests/
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Failed to build jwt-cli: %v\n%s", err, output)
	}
	return out
}

// e2eServer is a running `jwt-cli serve` child process.
type e2eServer struct {
	cmd  *exec.Cmd
	base string
}

// startServe starts `jwt-cli serve` on an OS-assigned port and waits until it
// answers.
func startServe(t *testing.T, binary string, extraArgs ...string) *e2eServer {
	t.Helper()

	// Reserve a port, close it, and hand it to the child. There is a small race
	// with another process, but it is the only way to learn the port without
	// parsing the child's output.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Failed to reserve a port: %v", err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()

	args := append([]string{"serve", "--addr", addr}, extraArgs...)
	cmd := exec.Command(binary, args...)
	configureProcessGroup(cmd)

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		t.Fatalf("Failed to start serve: %v", err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})

	server := &e2eServer{cmd: cmd, base: "http://" + addr}
	server.waitReady(t, &stderr)
	return server
}

// waitReady polls the health endpoint until the server answers or the child
// exits.
func (s *e2eServer) waitReady(t *testing.T, stderr *bytes.Buffer) {
	t.Helper()

	deadline := time.Now().Add(15 * time.Second)
	client := &http.Client{Timeout: time.Second}
	for time.Now().Before(deadline) {
		if s.cmd.ProcessState != nil {
			t.Fatalf("serve exited before it was ready: %s", stderr.String())
		}
		resp, err := client.Get(s.base + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("serve did not become ready within 15s; stderr:\n%s", stderr.String())
}

// post sends a body to path and returns the status and decoded envelope.
func (s *e2eServer) post(t *testing.T, path, body string) (int, map[string]any) {
	t.Helper()

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Post(s.base+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s failed: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("Failed to read the response: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Response is not JSON (%q): %v", data, err)
	}
	return resp.StatusCode, decoded
}

// mintToken runs `jwt-cli encode` so the e2e fixture is produced by the same
// signing code an operator would use.
func mintToken(t *testing.T, binary, algorithm, secret, payload string) string {
	t.Helper()
	args := []string{"encode", algorithm, "--secret", secret, "--payload", payload}
	out, err := exec.Command(binary, args...).Output()
	if err != nil {
		t.Fatalf("Failed to mint a token: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// mintPasetoLocal runs `jwt-cli paseto encode local`.
func mintPasetoLocal(t *testing.T, binary, key, payload string) string {
	t.Helper()
	out, err := exec.Command(binary, "paseto", "encode", "local", "--key", key, "--payload", payload).Output()
	if err != nil {
		t.Fatalf("Failed to mint a PASETO token: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// TestEndToEndVerifiesTokensAndShutsDown is the acceptance test: it builds the
// real binary, verifies real tokens over a real socket, then sends a termination
// signal and checks the process exits 0.
func TestEndToEndVerifiesTokensAndShutsDown(t *testing.T) {
	binary := buildBinary(t)
	server := startServe(t, binary)

	secret := "0123456789abcdef0123456789abcdef"
	token := mintToken(t, binary, "hs256", secret, `{"email":"user@example.com","sub":"u1"}`)
	// Expired a minute ago, so a one-hour tolerance covers it and a zero
	// tolerance does not.
	expired := mintToken(t, binary, "hs256", secret,
		fmt.Sprintf(`{"email":"user@example.com","exp":%d}`, time.Now().Add(-time.Minute).Unix()))

	pasetoKey := strings.Repeat("a", 64)
	pasetoToken := mintPasetoLocal(t, binary, pasetoKey, `{"email":"user@example.com"}`)

	cases := []struct {
		name   string
		path   string
		body   string
		status int
		code   string // empty means success
	}{
		{
			name:   "valid JWT",
			path:   "/verify",
			body:   fmt.Sprintf(`{"token":%q,"algorithm":"hs256","key":%q}`, token, secret),
			status: http.StatusOK,
		},
		{
			name:   "valid JWT via alias",
			path:   "/validate",
			body:   fmt.Sprintf(`{"token":%q,"algorithm":"hs256","key":%q}`, token, secret),
			status: http.StatusOK,
		},
		{
			name:   "wrong secret",
			path:   "/verify",
			body:   fmt.Sprintf(`{"token":%q,"algorithm":"hs256","key":%q}`, token, strings.Repeat("f", 32)),
			status: http.StatusUnprocessableEntity,
			code:   "signature_invalid",
		},
		{
			name:   "expired with validation",
			path:   "/verify",
			body:   fmt.Sprintf(`{"token":%q,"algorithm":"hs256","key":%q,"validate_claims":true}`, expired, secret),
			status: http.StatusUnprocessableEntity,
			code:   "claim_expired",
		},
		{
			name: "expired within tolerance",
			path: "/verify",
			body: fmt.Sprintf(
				`{"token":%q,"algorithm":"hs256","key":%q,"validate_claims":true,"clock_tolerance_seconds":3600}`,
				expired, secret),
			status: http.StatusOK,
		},
		{
			name: "negative tolerance",
			path: "/verify",
			body: fmt.Sprintf(
				`{"token":%q,"algorithm":"hs256","key":%q,"validate_claims":true,"clock_tolerance_seconds":-1}`,
				token, secret),
			status: http.StatusBadRequest,
			code:   "invalid_request",
		},
		{
			name:   "unusable key",
			path:   "/verify",
			body:   `{"token":"a.b.c","algorithm":"rs256","key":"not a key"}`,
			status: http.StatusUnprocessableEntity,
			code:   "key_unusable",
		},
		{
			name:   "malformed token",
			path:   "/verify",
			body:   fmt.Sprintf(`{"token":"hello","algorithm":"hs256","key":%q}`, secret),
			status: http.StatusBadRequest,
			code:   "token_malformed",
		},
		{
			name:   "valid PASETO local",
			path:   "/verify",
			body:   fmt.Sprintf(`{"token":%q,"version":"v4","purpose":"local","key":%q}`, pasetoToken, pasetoKey),
			status: http.StatusOK,
		},
		{
			name: "wrong PASETO key",
			path: "/verify",
			body: fmt.Sprintf(`{"token":%q,"version":"v4","purpose":"local","key":%q}`,
				pasetoToken, strings.Repeat("b", 64)),
			status: http.StatusUnprocessableEntity,
			code:   "signature_invalid",
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			status, body := server.post(t, tt.path, tt.body)
			if status != tt.status {
				t.Fatalf("Expected HTTP %d, got %d: %v", tt.status, status, body)
			}
			if tt.code == "" {
				if success, _ := body["success"].(bool); !success {
					t.Fatalf("Expected success, got: %v", body)
				}
				return
			}
			detail, ok := body["error"].(map[string]any)
			if !ok {
				t.Fatalf("Expected an error object, got: %v", body)
			}
			if detail["code"] != tt.code {
				t.Errorf("Expected code %q, got %v", tt.code, detail["code"])
			}
		})
	}

	// Graceful shutdown: send a termination request and check the exit code.
	if err := sendTermination(server.cmd); err != nil {
		t.Fatalf("Failed to send the termination signal: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- server.cmd.Wait() }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Expected the service to exit 0 after a termination signal, got: %v", err)
		}
	case <-time.After(20 * time.Second):
		_ = server.cmd.Process.Kill()
		t.Fatal("The service did not exit within 20s of the termination signal")
	}

	// The port must be released.
	conn, err := net.DialTimeout("tcp", strings.TrimPrefix(server.base, "http://"), time.Second)
	if err == nil {
		_ = conn.Close()
		t.Error("The service is still accepting connections after shutdown")
	}
}
