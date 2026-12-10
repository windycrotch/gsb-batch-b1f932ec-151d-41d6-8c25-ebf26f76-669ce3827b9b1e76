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

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Staffbase/gq/internal/alerts"
	"github.com/Staffbase/gq/internal/grafana"
)

// batchServer is one Grafana per instance, all behind one handler: a 401 for
// anything not carrying wantToken, and one alert otherwise. It counts requests
// per instance and across the batch, and records which instances answered.
type batchServer struct {
	*httptest.Server
	wantToken string

	mu       sync.Mutex
	requests map[string]int
}

func newBatchServer(t *testing.T, wantToken string) *batchServer {
	t.Helper()
	s := &batchServer{wantToken: wantToken, requests: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inst := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")[0]
		s.mu.Lock()
		s.requests[inst]++
		s.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+s.wantToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var a grafana.Alert
		a.Fingerprint = inst + "-fp"
		a.Labels = map[string]string{"alertname": "HighErrorRate", "namespace": inst}
		_, _ = fmt.Fprintf(w, `[{"fingerprint":%q,"status":{"state":"active"},"startsAt":"2026-01-02T10:00:00Z","labels":{"alertname":"HighErrorRate","namespace":%q}}]`, a.Fingerprint, inst)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *batchServer) counts() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return mapsClone(s.requests)
}

func mapsClone(m map[string]int) map[string]int {
	out := make(map[string]int, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// instanceNames are the 8 instance names the batch tests use.
func instanceNames(n int) []string {
	return []string{"eu-prod", "us-prod", "ap-prod", "eu-stage", "us-stage", "eu-dev", "us-dev", "sandbox"}[:n]
}

// batchRegistry writes a registry of n instances, all sharing tokenCommand and
// starting on expiredToken, and returns the names and the config path.
func batchRegistry(t *testing.T, srv *batchServer, tokenCommand, expiredToken string, n int) ([]string, *grafana.Registry) {
	t.Helper()
	names := instanceNames(n)
	var b strings.Builder
	fmt.Fprintf(&b, `{"token_command":%q,"instances":{`, tokenCommand)
	for i, name := range names {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `%q:{"url":%q,"token":%q,"logs_datasource_uid":"l","metrics_datasource_uid":"m"}`,
			name, srv.URL+"/"+name, expiredToken)
	}
	b.WriteString("}}")
	cfg := setConfig(t, b.String())
	reg, err := grafana.LoadRegistry(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return names, reg
}

// sleepCommand is a token_command that appends a run to dir and sleeps 50ms
// before printing token: the cost the batch must amortise, not multiply.
func sleepCommand(dir, token string) string {
	return fmt.Sprintf("sleep 0.05; printf x >> '%s'; echo %s", filepath.Join(dir, "runs"), token)
}

func commandRuns(t *testing.T, dir string) int {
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

// A batch query over 8 instances whose token expires on the first request
// must refresh once, finish inside the latency budget, and stay there across
// repeated runs.
func TestAlertsBatch_OneRefreshAndLatencyBudget(t *testing.T) {
	const n = 8
	const rounds = 20
	const budget = 400 * time.Millisecond

	srv := newBatchServer(t, "fresh-token")
	dir := t.TempDir()
	_, reg := batchRegistry(t, srv, sleepCommand(dir, "fresh-token"), "expired", n)
	in := grafana.RegistryInstances(reg, grafana.DefaultUserAgent)

	var slowest time.Duration
	for range rounds {
		start := time.Now()
		list, err := alerts.List(in, "", grafana.AlertFilter{}, alerts.DefaultLimit)
		if err != nil {
			t.Fatalf("batch should succeed when the refresh works: %v", err)
		}
		if took := time.Since(start); took > slowest {
			slowest = took
		}
		if len(list.Alerts) != n || len(list.Errors) != 0 {
			t.Fatalf("want one alert from each of %d instances, got %d alerts, errors %v", n, len(list.Alerts), list.Errors)
		}
	}
	if slowest > budget {
		t.Errorf("slowest batch took %v, budget is %v", slowest, budget)
	}
	// Every round after the first reuses the token, so the command runs once
	// for the whole 20 rounds.
	if runs := commandRuns(t, dir); runs != 1 {
		t.Errorf("expected the refresh command to run once across %d rounds, ran %d times", rounds, runs)
	}
}

// The refreshed token serves all requests without a second 401: each instance
// sees at most one rejected request and one accepted one, and the accepted
// request carries the fresh token.
func TestAlertsBatch_RefreshOnceServesEveryInstance(t *testing.T) {
	const n = 8
	srv := newBatchServer(t, "fresh-token")
	dir := t.TempDir()
	_, reg := batchRegistry(t, srv, sleepCommand(dir, "fresh-token"), "expired", n)
	in := grafana.RegistryInstances(reg, grafana.DefaultUserAgent)

	start := time.Now()
	if _, err := alerts.List(in, "", grafana.AlertFilter{}, alerts.DefaultLimit); err != nil {
		t.Fatal(err)
	}
	t.Logf("single 8-instance batch took %v", time.Since(start))
	if runs := commandRuns(t, dir); runs != 1 {
		t.Errorf("want exactly one refresh, ran %d times", runs)
	}
	for _, name := range instanceNames(n) {
		if got := srv.counts()[name]; got > 2 {
			t.Errorf("%s saw %d requests; the fresh token should serve the retry", name, got)
		}
	}
}

// A broken helper fails only the instances that needed it. The batch still
// returns the others' alerts and names the failures with a readable reason,
// without the helper's stderr.
func TestAlertsBatch_RefreshFailureIsPerInstance(t *testing.T) {
	srv := newBatchServer(t, "expired-token")
	// "eu-stage" pins a token the server accepts, so it never refreshes;
	// the other two share a failing command.
	body := fmt.Sprintf(`{
	  "token_command": "echo 'secret warning' >&2; exit 3",
	  "instances": {
	    "eu-prod":  {"url":%q,"token":"expired","logs_datasource_uid":"l","metrics_datasource_uid":"m"},
	    "us-prod":  {"url":%q,"token":"expired","logs_datasource_uid":"l","metrics_datasource_uid":"m"},
	    "eu-stage": {"url":%q,"token":"expired-token","logs_datasource_uid":"l","metrics_datasource_uid":"m"}
	  }
	}`, srv.URL+"/eu-prod", srv.URL+"/us-prod", srv.URL+"/eu-stage")
	setConfig(t, body)
	reg, err := grafana.LoadRegistry(os.Getenv("GRAFANA_CONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	in := grafana.RegistryInstances(reg, grafana.DefaultUserAgent)

	list, err := alerts.List(in, "", grafana.AlertFilter{}, alerts.DefaultLimit)
	if err != nil {
		t.Fatalf("one refresh failure must not fail the batch: %v", err)
	}
	if len(list.Alerts) != 1 || list.Alerts[0].Instance != "eu-stage" {
		t.Errorf("want eu-stage's alert, got %+v", list.Alerts)
	}
	if len(list.Errors) != 2 {
		t.Fatalf("want the two failing instances named, got %v", list.Errors)
	}
	for _, name := range []string{"eu-prod", "us-prod"} {
		msg, ok := list.Errors[name]
		if !ok || !strings.Contains(msg, "token refresh failed") || !strings.Contains(msg, "exited 3") {
			t.Errorf("%s: want a readable refresh failure, got %q", name, msg)
		}
		if strings.Contains(msg, "secret warning") {
			t.Errorf("%s: the helper's stderr leaked into the error: %q", name, msg)
		}
	}
}

// When every instance fails for different reasons, the batch returns one
// aggregated error that groups each reason with the instances it hit.
func TestAlertsBatch_AllFailingAggregatesByReason(t *testing.T) {
	// Two instances share a failing helper; one uses a different, failing one.
	live := newBatchServer(t, "nobody-has-this")

	body := fmt.Sprintf(`{
	  "token_command": "echo 'secret warning' >&2; exit 3",
	  "instances": {
	    "eu-prod": {"url":%q,"token":"expired","logs_datasource_uid":"l","metrics_datasource_uid":"m"},
	    "us-prod": {"url":%q,"token":"expired","logs_datasource_uid":"l","metrics_datasource_uid":"m"},
	    "ap-prod": {"url":%q,"token":"expired","logs_datasource_uid":"l","metrics_datasource_uid":"m","token_command":"echo 'down' >&2; exit 9"}
	  }
	}`, live.URL+"/eu-prod", live.URL+"/us-prod", live.URL+"/ap-prod")
	setConfig(t, body)
	reg, err := grafana.LoadRegistry(os.Getenv("GRAFANA_CONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	in := grafana.RegistryInstances(reg, grafana.DefaultUserAgent)

	_, err = alerts.List(in, "", grafana.AlertFilter{}, alerts.DefaultLimit)
	if err == nil {
		t.Fatal("want an error when no instance answers")
	}
	for _, want := range []string{"eu-prod, us-prod", "exited 3", "ap-prod"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("want %q grouped into the summary error, got %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "secret warning") || strings.Contains(err.Error(), "down") {
		t.Errorf("helper stderr leaked into the summary error: %v", err)
	}
}

// The CLI prints the errors map next to the alerts of the instances that
// answered, so an operator sees both in one run.
func TestAlertsCmd_UnreachableInstanceStillListsOthers(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	dead.Close()
	live := newBatchServer(t, "token")
	body := fmt.Sprintf(`{
	  "instances": {
	    "eu-prod": {"url":%q,"token":"token","logs_datasource_uid":"l","metrics_datasource_uid":"m"},
	    "us-prod": {"url":%q,"token":"token","logs_datasource_uid":"l","metrics_datasource_uid":"m"}
	  }
	}`, live.URL+"/eu-prod", dead.URL+"/us-prod")
	setConfig(t, body)

	var out strings.Builder
	cmd := buildRootCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"alerts"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("one unreachable instance must not fail the command: %v", err)
	}
	var list alerts.Result
	if err := json.Unmarshal([]byte(out.String()), &list); err != nil {
		t.Fatalf("want JSON, got %q: %v", out.String(), err)
	}
	if len(list.Alerts) != 1 || list.Alerts[0].Instance != "eu-prod" {
		t.Errorf("want eu-prod's alert, got %+v", list.Alerts)
	}
	if _, ok := list.Errors["us-prod"]; !ok {
		t.Errorf("want us-prod named in errors, got %v", list.Errors)
	}
}
