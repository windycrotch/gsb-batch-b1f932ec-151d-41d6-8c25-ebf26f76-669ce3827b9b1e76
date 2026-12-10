// Copyright 2026 Staffbase GmbH.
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
// SPDX-License-Identifier: Apache-2.0

package grafana

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// sharedServer records Authorization headers per instance: the first path
// segment names the instance, and one token every instance accepts.
type sharedServer struct {
	*httptest.Server
	wantToken string

	mu   sync.Mutex
	seen map[string][]string
}

func newSharedServer(t *testing.T, wantToken string) *sharedServer {
	t.Helper()
	s := &sharedServer{wantToken: wantToken, seen: map[string][]string{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inst := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")[0]
		auth := r.Header.Get("Authorization")
		s.mu.Lock()
		s.seen[inst] = append(s.seen[inst], auth)
		s.mu.Unlock()
		if auth != "Bearer "+s.wantToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`[{"fingerprint":"fp","status":{"state":"active"},"labels":{"alertname":"X"}}]`))
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *sharedServer) requests(inst string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.seen[inst]...)
}

// counterCommand is a token_command that appends one byte per run to a file in
// dir and prints token. Quoted: t.TempDir() derives from the test name.
func counterCommand(dir, token string) string {
	return fmt.Sprintf("printf x >> '%s'; echo %s", filepath.Join(dir, "runs"), token)
}

func runCount(t *testing.T, dir string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "runs"))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(b)
}

// registryWithSharedCommand builds a registry of n instances that all inherit
// one token_command and start on the same expired token.
func registryWithSharedCommand(t *testing.T, srv *sharedServer, command string, tokens ...string) *Registry {
	t.Helper()
	var b strings.Builder
	b.WriteString(fmt.Sprintf(`{"token_command":%q,"instances":{`, command))
	names := []string{"prod", "dev", "stage", "qa", "eu", "us", "ap", "sandbox"}
	for i, token := range tokens {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `%q:{"url":%q,"token":%q,"logs_datasource_uid":"l","metrics_datasource_uid":"m"}`,
			names[i], srv.URL+"/"+names[i], token)
	}
	b.WriteString("}}")
	reg, err := LoadRegistry(writeConfig(t, b.String()))
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

// A registry whose instances share a token_command must run it once for the
// whole batch: every instance 401s on the same expired token, and the first
// refresh serves all of them.
func TestRegistryInstances_SharedRefreshRunsCommandOnce(t *testing.T) {
	srv := newSharedServer(t, "fresh-token")
	dir := t.TempDir()
	reg := registryWithSharedCommand(t, srv, counterCommand(dir, "fresh-token"), "expired", "expired")
	in := RegistryInstances(reg, DefaultUserAgent)

	var wg sync.WaitGroup
	for _, name := range reg.InstanceNames() {
		wg.Go(func() {
			q, err := in.Get(name)
			if err != nil {
				t.Errorf("%s: %v", name, err)
				return
			}
			if _, err := q.ListAlerts(AlertFilter{}); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		})
	}
	wg.Wait()

	if n := runCount(t, dir); n != 1 {
		t.Errorf("expected one refresh for the whole batch, ran %d times", n)
	}
	for _, name := range reg.InstanceNames() {
		reqs := srv.requests(name)
		if len(reqs) < 2 || reqs[len(reqs)-1] != "Bearer fresh-token" {
			t.Errorf("%s: expected a retry carrying the fresh token, saw %v", name, reqs)
		}
	}
	// The refreshed token is shared, so a later request skips the 401 entirely.
	q, _ := in.Get("dev")
	if _, err := q.ListAlerts(AlertFilter{}); err != nil {
		t.Fatal(err)
	}
	if reqs := srv.requests("dev"); reqs[len(reqs)-1] != "Bearer fresh-token" {
		t.Errorf("a later request should use the refreshed token, got %q", reqs[len(reqs)-1])
	}
	if n := runCount(t, dir); n != 1 {
		t.Errorf("a later request should reuse the token, ran the command %d times", n)
	}
}

// A refresh failure belongs to the instances that needed it: an instance whose
// own token still works answers normally, instead of inheriting the error.
func TestRegistryInstances_RefreshFailureIsScopedToAffectedInstances(t *testing.T) {
	// The server accepts expired-token, so "dev" never sends a 401 and never
	// refreshes; "prod" sends a rejected token and lands on the failing command.
	srv := newSharedServer(t, "expired-token")
	reg := registryWithSharedCommand(t, srv, "echo 'no credentials' >&2; exit 3", "expired", "expired-token")
	in := RegistryInstances(reg, DefaultUserAgent)

	prod, err := in.Get("prod")
	if err != nil {
		t.Fatal(err)
	}
	_, err = prod.ListAlerts(AlertFilter{})
	if err == nil || !strings.Contains(err.Error(), "token refresh failed") {
		t.Fatalf("prod should report the failed refresh, got %v", err)
	}
	if strings.Contains(err.Error(), "no credentials") {
		t.Errorf("the helper's stderr leaked into the error: %v", err)
	}

	unaffected, err := in.Get("dev")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unaffected.ListAlerts(AlertFilter{}); err != nil {
		t.Errorf("an instance whose token still works should answer, got %v", err)
	}
}

// Callers that hit the expired token at the same instant share one refresh: the
// command count stays flat rather than growing with the number of callers.
func TestTokenRefresher_ConcurrentCallersShareOneRefresh(t *testing.T) {
	dir := t.TempDir()
	// Slow enough that every caller is waiting when the command runs.
	command := fmt.Sprintf("sleep 0.05; %s", counterCommand(dir, "fresh-token"))
	r := NewTokenRefresher(command)

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if _, err := r.Refresh("expired", ""); err != nil {
				t.Errorf("refresh: %v", err)
			}
		})
	}
	wg.Wait()
	if got, ok := r.Token(); !ok || got != "fresh-token" {
		t.Errorf("want the refreshed token shared, got %q (refreshed=%v)", got, ok)
	}
	if n := runCount(t, dir); n != 1 {
		t.Errorf("expected one command run for 16 concurrent callers, ran %d times", n)
	}
}

// A failed refresh is not remembered: a later request tries again, so a helper
// that was briefly unavailable does not pin every future call to its error.
func TestTokenRefresher_FailedRefreshCanBeRetried(t *testing.T) {
	r := NewTokenRefresher("exit 1")
	if _, err := r.Refresh("expired", ""); err == nil {
		t.Fatal("want an error")
	}
	r.command = "echo fresh" // the helper recovered
	if _, err := r.Refresh("expired", ""); err != nil {
		t.Fatalf("a retry after the helper recovered should succeed, got %v", err)
	}
}

// Before any refresh succeeds, an instance whose own token already works is
// left alone: a sibling's 401 must not make it send a different token, and its
// answer must not depend on the shared helper at all.
func TestRegistryInstances_UnaffectedInstanceUsesItsOwnTokenUntilRefresh(t *testing.T) {
	srv := newSharedServer(t, "expired-token")
	differing := newSharedServer(t, "expired") // only prod's own token works here
	dir := t.TempDir()
	reg := registryWithSharedCommand(t, srv, counterCommand(dir, "fresh-token"), "expired", "expired-token")
	// Point dev at a server that only accepts dev's own token, to prove dev
	// never needs the refresh.
	reg.Instances["dev"] = InstanceConfig{
		URL: differing.URL + "/dev", Token: "expired",
		LogsDatasourceUID: "l", MetricsDatasourceUID: "m",
	}
	in := RegistryInstances(reg, DefaultUserAgent)

	dev, err := in.Get("dev")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dev.ListAlerts(AlertFilter{}); err != nil {
		t.Fatalf("dev's own token should suffice before a refresh: %v", err)
	}
	if n := runCount(t, dir); n != 0 {
		t.Errorf("dev should not have triggered a refresh, ran %d times", n)
	}
}
