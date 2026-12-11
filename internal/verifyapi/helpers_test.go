package verifyapi_test

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/sgaunet/jwt-cli/internal/verifyapi"
)

// newTestServer starts an httptest server backed by the real handler.
func newTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	verifyapi.NewHandler().Register(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

// signHS256 signs payload with a raw HMAC secret and returns the token.
func signHS256(t *testing.T, secret, payload string) string {
	t.Helper()
	var claims jwt.MapClaims
	if err := json.Unmarshal([]byte(payload), &claims); err != nil {
		t.Fatalf("Failed to decode payload: %v", err)
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
	if err != nil {
		t.Fatalf("Failed to sign token: %v", err)
	}
	return token
}

// pastUnix returns a Unix timestamp an hour in the past.
func pastUnix() int64 {
	return time.Now().Add(-time.Hour).Unix()
}

// futureUnix returns a Unix timestamp an hour in the future.
func futureUnix() int64 {
	return time.Now().Add(time.Hour).Unix()
}

// hexEncode renders s as hex.
func hexEncode(s string) string {
	return hex.EncodeToString([]byte(s))
}

// base64Encode renders s as standard base64.
func base64Encode(s string) string {
	return base64.StdEncoding.EncodeToString([]byte(s))
}

// newHTTPTestServer wraps a handler in an httptest server for the load tests.
//
// It uses an explicitly-sized listener rather than httptest.NewServer's default:
// the default backlog is small enough that 200 near-simultaneous connections can
// overflow it on Windows, producing connection refusals that look like handler
// failures but are really the test client outrunning the kernel's accept queue.
func newHTTPTestServer(handler http.Handler) *httptest.Server {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	server := &httptest.Server{
		Listener: listener,
		Config:   &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second},
	}
	server.Start()
	return server
}
