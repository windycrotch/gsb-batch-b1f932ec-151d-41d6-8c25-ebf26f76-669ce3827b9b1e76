// Copyright 2026 The Casdoor Authors. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/casdoor/casdoor-cli/internal/config"
)

// rotatingCasdoor is a local mock that rotates access/refresh tokens on every
// refresh call and answers get-account. It records how many refresh requests
// arrived and the Authorization headers of API calls.
type rotatingCasdoor struct {
	mu            sync.Mutex
	refreshCalls  int
	expiresIn     int64
	failRefresh   bool
	authHeaders   []string
	lastAccess    string
	lastRefresh   string
	refreshTokens map[string]bool // refresh tokens accepted by the mock
}

func (m *rotatingCasdoor) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/api/login/oauth/access_token":
		_ = r.ParseForm()
		m.mu.Lock()
		m.refreshCalls++
		n := m.refreshCalls
		fail := m.failRefresh
		expiresIn := m.expiresIn
		rt := r.PostForm.Get("refresh_token")
		validRT := m.refreshTokens[rt]
		m.mu.Unlock()

		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "server_error", "error_description": "mock token endpoint down"})
			return
		}
		if !validRT {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant", "error_description": "refresh token was already rotated"})
			return
		}

		access := fmt.Sprintf("access-%d", n)
		refresh := fmt.Sprintf("refresh-%d", n)
		m.mu.Lock()
		m.lastAccess = access
		m.lastRefresh = refresh
		if m.refreshTokens == nil {
			m.refreshTokens = map[string]bool{}
		}
		// The mock rotates refresh tokens: the presented one is consumed and
		// only the newly issued one remains valid.
		delete(m.refreshTokens, rt)
		m.refreshTokens[refresh] = true
		m.mu.Unlock()

		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  access,
			"refresh_token": refresh,
			"token_type":    "Bearer",
			"expires_in":    expiresIn,
		})
	case "/api/get-account":
		m.mu.Lock()
		m.authHeaders = append(m.authHeaders, r.Header.Get("Authorization"))
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "data": map[string]any{"owner": "org", "name": "admin"}})
	default:
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "error", "msg": "unknown path " + r.URL.Path})
	}
}

func (m *rotatingCasdoor) snapshot() (int, string, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.refreshCalls, m.lastAccess, m.lastRefresh
}

// seedConcurrentConfig writes a plaintext config with one expired user login
// pointing at the mock and returns its path. Writing the document directly (as
// an external acceptance harness would) also proves plaintext seeds are read.
func seedConcurrentConfig(t *testing.T, serverURL string, refreshToken string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	c := &config.Config{
		Current: "default",
		Profiles: map[string]*config.Profile{
			"default": {
				Endpoint:     serverURL,
				ClientId:     "client",
				ClientSecret: "secret",
				Organization: "org",
				Application:  "app",
				AccessToken:  "old-access",
				RefreshToken: refreshToken,
				Expiry:       time.Now().Add(-time.Hour),
			},
		},
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func runCLIOnce(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	a := &app{stdin: strings.NewReader(""), stdout: &out, stderr: io.Discard}
	root := newRootCommand(a)
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), err
}

// useTestConfigEnv points the CLI at the given config for the whole test. It
// must be called from the test goroutine before worker goroutines start.
func useTestConfigEnv(t *testing.T, configPath string) {
	t.Helper()
	t.Setenv("CASDOOR_CONFIG", configPath)
	t.Setenv("CASDOOR_PROFILE", "")
	t.Setenv("CASDOOR_ENDPOINT", "")
	t.Setenv("CASDOOR_CLIENT_ID", "")
	t.Setenv("CASDOOR_CLIENT_SECRET", "")
	t.Setenv("CASDOOR_ORGANIZATION", "")
	t.Setenv("CASDOOR_APPLICATION", "")
	t.Setenv("CASDOOR_ACCESS_TOKEN", "")
}

// TestConcurrentRefreshSingleFlight simulates many processes (goroutines in the
// test process, same file lock semantics) refreshing one expired profile at the
// same time. With a long-lived new token exactly one refresh request happens and
// every command ends up using the persisted newest token.
func TestConcurrentRefreshSingleFlight(t *testing.T) {
	mock := &rotatingCasdoor{expiresIn: 3600, refreshTokens: map[string]bool{"old-refresh": true}}
	server := httptest.NewServer(mock)
	defer server.Close()

	configPath := seedConcurrentConfig(t, server.URL, "old-refresh")
	useTestConfigEnv(t, configPath)

	const n = 12
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := runCLIOnce(t, "whoami", "-o", "json")
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent whoami failed: %v", err)
	}

	calls, lastAccess, lastRefresh := mock.snapshot()
	if calls != 1 {
		t.Errorf("expected exactly one refresh under the lock+recheck single-flight, got %d", calls)
	}
	if lastAccess != "access-1" || lastRefresh != "refresh-1" {
		t.Fatalf("mock issued %s/%s", lastAccess, lastRefresh)
	}

	loaded, err := config.LoadFile(configPath)
	if err != nil {
		t.Fatalf("the config after the concurrent run is unreadable: %v", err)
	}
	p := loaded.Profiles["default"]
	if p == nil {
		t.Fatal("the default profile disappeared")
	}
	if p.AccessToken != lastAccess || p.RefreshToken != lastRefresh {
		t.Errorf("persisted tokens %q/%q are not the latest successful refresh %q/%q",
			p.AccessToken, p.RefreshToken, lastAccess, lastRefresh)
	}
	if time.Until(p.Expiry) < 50*time.Minute {
		t.Errorf("the persisted expiry was not refreshed: %v", p.Expiry)
	}

	mock.mu.Lock()
	authCount := len(mock.authHeaders)
	hasNewBearer := false
	for _, h := range mock.authHeaders {
		if h == "Bearer access-1" {
			hasNewBearer = true
		}
	}
	mock.mu.Unlock()
	if authCount != n || !hasNewBearer {
		t.Errorf("expected %d API calls authenticated with the new token (count=%d, saw-new=%v)", n, authCount, hasNewBearer)
	}
}

// TestConcurrentRefreshShortLivedChain exercises the serialized chain where the
// refreshed token is already inside the one-minute margin: every waiter refreshes
// in turn using the latest rotated refresh token, and the final file holds the
// last successful result without any rollback.
func TestConcurrentRefreshShortLivedChain(t *testing.T) {
	mock := &rotatingCasdoor{expiresIn: 1, refreshTokens: map[string]bool{"old-refresh": true}}
	server := httptest.NewServer(mock)
	defer server.Close()

	configPath := seedConcurrentConfig(t, server.URL, "old-refresh")
	useTestConfigEnv(t, configPath)

	const n = 8
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := runCLIOnce(t, "whoami", "-o", "json")
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent short-lived refresh failed: %v", err)
	}

	calls, _, _ := mock.snapshot()
	if calls != n {
		t.Errorf("expected %d serialized refreshes, got %d", n, calls)
	}
	loaded, err := config.LoadFile(configPath)
	if err != nil {
		t.Fatalf("config unreadable after chain: %v", err)
	}
	p := loaded.Profiles["default"]
	if p.AccessToken != fmt.Sprintf("access-%d", n) || p.RefreshToken != fmt.Sprintf("refresh-%d", n) {
		t.Errorf("final token must be the last successful refresh: got %q/%q, want access-%d/refresh-%d",
			p.AccessToken, p.RefreshToken, n, n)
	}
	if p.AccessToken == "old-access" {
		t.Error("the expired token was never replaced")
	}
}

// TestRefreshFailureKeepsPreviousLogin verifies a failed refresh gives a readable
// error and leaves the saved profile and its tokens untouched.
func TestRefreshFailureKeepsPreviousLogin(t *testing.T) {
	mock := &rotatingCasdoor{failRefresh: true}
	server := httptest.NewServer(mock)
	defer server.Close()

	configPath := seedConcurrentConfig(t, server.URL, "old-refresh")
	useTestConfigEnv(t, configPath)
	_, err := runCLIOnce(t, "whoami")
	if err == nil {
		t.Fatal("a failing refresh must make the command fail")
	}
	if !strings.Contains(err.Error(), "failed to refresh the login") || !strings.Contains(err.Error(), "casdoor login") {
		t.Fatalf("the error must explain the refresh failure and the remedy, got: %v", err)
	}

	loaded, loadErr := config.LoadFile(configPath)
	if loadErr != nil {
		t.Fatalf("the config must stay complete and parseable after a refresh failure: %v", loadErr)
	}
	p := loaded.Profiles["default"]
	if p == nil || p.AccessToken != "old-access" || p.RefreshToken != "old-refresh" {
		t.Fatalf("the previous login must be preserved unchanged, got %+v", p)
	}

	entries, _ := filepath.Glob(filepath.Join(filepath.Dir(configPath), ".config.json-*.tmp"))
	if len(entries) != 0 {
		t.Errorf("temporary config files left after failed refresh: %v", entries)
	}
}
