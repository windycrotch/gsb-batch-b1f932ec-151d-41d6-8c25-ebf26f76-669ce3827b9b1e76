package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	restate "github.com/restatedev/sdk-go"
	"github.com/stretchr/testify/require"
)

func TestSelectServiceDiscoveryProtocolVersion(t *testing.T) {
	require.Equal(t, ServiceDiscoveryProtocolVersion_V6, selectSupportedServiceDiscoveryProtocolVersion(
		"application/vnd.restate.endpointmanifest.v4+json, application/vnd.restate.endpointmanifest.v5+json, application/vnd.restate.endpointmanifest.v6+json"))
	require.Equal(t, ServiceDiscoveryProtocolVersion_V5, selectSupportedServiceDiscoveryProtocolVersion(
		"application/vnd.restate.endpointmanifest.v4+json, application/vnd.restate.endpointmanifest.v5+json"))
	require.Equal(t, ServiceDiscoveryProtocolVersion_UNKNOWN, selectSupportedServiceDiscoveryProtocolVersion(
		"application/vnd.restate.endpointmanifest.v7+json"))
}

func noop(restate.Context, restate.Void) (restate.Void, error) { return restate.Void{}, nil }

func TestDiscoveryPreemptable(t *testing.T) {
	var logs bytes.Buffer
	r := NewRestate().
		WithLogger(slog.NewTextHandler(&logs, nil), true).
		Bind(restate.NewService("NonPreemptable", restate.WithPreemptable(false)).
			Handler("overridden", restate.NewServiceHandler(noop, restate.WithPreemptable(true))).
			Handler("inherited", restate.NewServiceHandler(noop))).
		Bind(restate.NewService("Default").
			Handler("greet", restate.NewServiceHandler(noop)))

	discover := func(version ServiceDiscoveryProtocolVersion) map[string]any {
		req := httptest.NewRequest(http.MethodGet, "/discover", nil)
		req.Header.Set("accept", serviceDiscoveryProtocolVersionToHeaderValue(version))
		rec := httptest.NewRecorder()
		r.handleDiscoveryRequest(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, serviceDiscoveryProtocolVersionToHeaderValue(version), rec.Header().Get("Content-Type"))
		var manifest map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &manifest))
		return manifest
	}
	byName := func(arr any, name string) map[string]any {
		for _, e := range arr.([]any) {
			if m := e.(map[string]any); m["name"] == name {
				return m
			}
		}
		t.Fatalf("%s not found", name)
		return nil
	}

	// V6: emitted only where explicitly set
	v6 := discover(ServiceDiscoveryProtocolVersion_V6)
	nonPreemptable := byName(v6["services"], "NonPreemptable")
	require.Equal(t, false, nonPreemptable["preemptable"])
	require.Equal(t, true, byName(nonPreemptable["handlers"], "overridden")["preemptable"])
	require.NotContains(t, byName(nonPreemptable["handlers"], "inherited"), "preemptable")
	defaultService := byName(v6["services"], "Default")
	require.NotContains(t, defaultService, "preemptable")
	require.NotContains(t, byName(defaultService["handlers"], "greet"), "preemptable")
	require.NotContains(t, logs.String(), "preemptable")

	// Below V6: dropped with a warning, discovery doesn't fail
	for _, version := range []ServiceDiscoveryProtocolVersion{ServiceDiscoveryProtocolVersion_V4, ServiceDiscoveryProtocolVersion_V5} {
		logs.Reset()
		manifest := discover(version)
		svc := byName(manifest["services"], "NonPreemptable")
		require.NotContains(t, svc, "preemptable")
		require.Len(t, svc["handlers"], 2)
		for _, h := range svc["handlers"].([]any) {
			require.NotContains(t, h, "preemptable")
		}
		require.Contains(t, logs.String(), "The 'preemptable' option is set")
		require.Contains(t, logs.String(), "NonPreemptable/overridden")
	}
}

func discoverRequest(t *testing.T, r *Restate, version ServiceDiscoveryProtocolVersion) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/discover", nil)
	req.Header.Set("accept", serviceDiscoveryProtocolVersionToHeaderValue(version))
	rec := httptest.NewRecorder()
	r.handleDiscoveryRequest(rec, req)
	return rec
}

func manifestServices(t *testing.T, rec *httptest.ResponseRecorder) map[string]map[string]any {
	t.Helper()
	var manifest struct {
		Services []map[string]any `json:"services"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &manifest))
	services := map[string]map[string]any{}
	for _, svc := range manifest.Services {
		services[svc["name"].(string)] = svc
	}
	return services
}

func handlerByName(t *testing.T, svc map[string]any, name string) map[string]any {
	t.Helper()
	for _, h := range svc["handlers"].([]any) {
		if h.(map[string]any)["name"] == name {
			return h.(map[string]any)
		}
	}
	t.Fatalf("handler %s not found", name)
	return nil
}

// Safely ignorable options (enableLazyState) must be dropped - not rejected - when the
// negotiated version cannot express them, and must not appear in the manifest.
func TestDiscoverySafelyIgnorableOptionsDropped(t *testing.T) {
	var logs bytes.Buffer
	r := NewRestate().
		WithLogger(slog.NewTextHandler(&logs, nil), true).
		Bind(restate.NewService("Lazy", restate.WithEnableLazyState(true)).
			Handler("eager", restate.NewServiceHandler(noop, restate.WithEnableLazyState(false))).
			Handler("plain", restate.NewServiceHandler(noop)))

	// V2 cannot express enableLazyState: it is dropped, discovery still succeeds
	logs.Reset()
	rec := discoverRequest(t, r, ServiceDiscoveryProtocolVersion_V2)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, serviceDiscoveryProtocolVersionToHeaderValue(ServiceDiscoveryProtocolVersion_V2), rec.Header().Get("Content-Type"))
	services := manifestServices(t, rec)
	svc := services["Lazy"]
	require.NotContains(t, svc, "enableLazyState")
	require.NotContains(t, handlerByName(t, svc, "eager"), "enableLazyState")
	require.NotContains(t, handlerByName(t, svc, "plain"), "enableLazyState")
	require.Contains(t, logs.String(), "The 'enableLazyState' option is set")
	require.Contains(t, logs.String(), "Lazy/eager")

	// V3 expresses it
	logs.Reset()
	rec = discoverRequest(t, r, ServiceDiscoveryProtocolVersion_V3)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	svc = manifestServices(t, rec)["Lazy"]
	require.Equal(t, true, svc["enableLazyState"])
	require.Equal(t, false, handlerByName(t, svc, "eager")["enableLazyState"])
	require.NotContains(t, handlerByName(t, svc, "plain"), "enableLazyState")
	require.NotContains(t, logs.String(), "enableLazyState")
}

// Options that are not safe to ignore must fail discovery with a structured response
// locating the exact service/handler and option name.
func TestDiscoveryIncompatibleOptionsRejected(t *testing.T) {
	r := NewRestate().
		Bind(restate.NewService("Private", restate.WithIngressPrivate(true)).
			Handler("slow", restate.NewServiceHandler(noop, restate.WithAbortTimeout(time.Minute))).
			Handler("fast", restate.NewServiceHandler(noop))).
		Bind(restate.NewService("Retried").
			Handler("call", restate.NewServiceHandler(noop, restate.WithInvocationRetryPolicy(restate.WithMaxRetryAttempts(3)))))

	rec := discoverRequest(t, r, ServiceDiscoveryProtocolVersion_V2)
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))

	var errBody struct {
		Message                            string `json:"message"`
		NegotiatedDiscoveryProtocolVersion int    `json:"negotiatedDiscoveryProtocolVersion"`
		IncompatibleOptions                []struct {
			Service                          string `json:"service"`
			Handler                          string `json:"handler"`
			Option                           string `json:"option"`
			RequiredDiscoveryProtocolVersion int    `json:"requiredDiscoveryProtocolVersion"`
		} `json:"incompatibleOptions"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errBody))
	require.Equal(t, int(ServiceDiscoveryProtocolVersion_V2), errBody.NegotiatedDiscoveryProtocolVersion)

	type loc struct{ service, handler, option string }
	found := map[loc]int{}
	for _, o := range errBody.IncompatibleOptions {
		found[loc{o.Service, o.Handler, o.Option}] = o.RequiredDiscoveryProtocolVersion
	}
	require.Equal(t, map[loc]int{
		{"Private", "", "ingressPrivate"}:            3,
		{"Private", "slow", "abortTimeout"}:          3,
		{"Retried", "call", "invocationRetryPolicy"}: 4,
	}, found)

	// the human-readable message names the same locations
	require.Contains(t, errBody.Message, "Private")
	require.Contains(t, errBody.Message, "slow")
	require.Contains(t, errBody.Message, "ingressPrivate")
	require.Contains(t, errBody.Message, "abortTimeout")

	// V3 still rejects the retry policy (requires V4)...
	rec = discoverRequest(t, r, ServiceDiscoveryProtocolVersion_V3)
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Contains(t, rec.Body.String(), "invocationRetryPolicy")
	require.NotContains(t, rec.Body.String(), "ingressPrivate")

	// ...and V4 accepts everything
	rec = discoverRequest(t, r, ServiceDiscoveryProtocolVersion_V4)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	services := manifestServices(t, rec)
	require.Equal(t, true, services["Private"]["ingressPrivate"])
	require.Equal(t, float64(60000), handlerByName(t, services["Private"], "slow")["abortTimeout"])
	require.Equal(t, float64(3), handlerByName(t, services["Retried"], "call")["retryPolicyMaxAttempts"])
}

// Concurrent discovery requests negotiating different versions must each get a manifest
// reflecting only their own version.
func TestDiscoveryConcurrentMixedVersions(t *testing.T) {
	r := NewRestate()
	for i := 0; i < 20; i++ {
		svc := restate.NewService(fmt.Sprintf("svc-%d", i),
			restate.WithEnableLazyState(true),
			restate.WithPreemptable(false))
		for j := 0; j < 5; j++ {
			svc.Handler(fmt.Sprintf("h-%d", j), restate.NewServiceHandler(noop, restate.WithPreemptable(false)))
		}
		r.Bind(svc)
	}

	versions := []ServiceDiscoveryProtocolVersion{
		ServiceDiscoveryProtocolVersion_V2,
		ServiceDiscoveryProtocolVersion_V3,
		ServiceDiscoveryProtocolVersion_V4,
		ServiceDiscoveryProtocolVersion_V5,
		ServiceDiscoveryProtocolVersion_V6,
	}

	var wg sync.WaitGroup
	errs := make(chan error, 200)
	for i := 0; i < 200; i++ {
		version := versions[i%len(versions)]
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/discover", nil)
			req.Header.Set("accept", serviceDiscoveryProtocolVersionToHeaderValue(version))
			rec := httptest.NewRecorder()
			r.handleDiscoveryRequest(rec, req)
			if rec.Code != http.StatusOK {
				errs <- fmt.Errorf("version %d: status %d: %s", version, rec.Code, rec.Body.String())
				return
			}
			if ct := rec.Header().Get("Content-Type"); ct != serviceDiscoveryProtocolVersionToHeaderValue(version) {
				errs <- fmt.Errorf("version %d: content-type %q", version, ct)
				return
			}
			var manifest struct {
				Services []struct {
					Name            string           `json:"name"`
					EnableLazyState *bool            `json:"enableLazyState"`
					Preemptable     *bool            `json:"preemptable"`
					Handlers        []map[string]any `json:"handlers"`
				} `json:"services"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &manifest); err != nil {
				errs <- fmt.Errorf("version %d: %w", version, err)
				return
			}
			if len(manifest.Services) != 20 {
				errs <- fmt.Errorf("version %d: got %d services", version, len(manifest.Services))
				return
			}
			for _, svc := range manifest.Services {
				if (svc.EnableLazyState != nil) != (version >= ServiceDiscoveryProtocolVersion_V3) {
					errs <- fmt.Errorf("version %d: service %s enableLazyState present=%v", version, svc.Name, svc.EnableLazyState != nil)
					return
				}
				if (svc.Preemptable != nil) != (version >= ServiceDiscoveryProtocolVersion_V6) {
					errs <- fmt.Errorf("version %d: service %s preemptable present=%v", version, svc.Name, svc.Preemptable != nil)
					return
				}
				for _, h := range svc.Handlers {
					_, hasPreemptable := h["preemptable"]
					if hasPreemptable != (version >= ServiceDiscoveryProtocolVersion_V6) {
						errs <- fmt.Errorf("version %d: service %s handler preemptable present=%v", version, svc.Name, hasPreemptable)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}

// BenchmarkDiscovery measures a single discovery request over a manifest of
// 200 services x 20 handlers.
func BenchmarkDiscovery(b *testing.B) {
	r := NewRestate()
	for i := 0; i < 200; i++ {
		svc := restate.NewService(fmt.Sprintf("svc-%d", i),
			restate.WithEnableLazyState(true),
			restate.WithPreemptable(false),
			restate.WithDocumentation("benchmark service"))
		for j := 0; j < 20; j++ {
			svc.Handler(fmt.Sprintf("handler-%d", j), restate.NewServiceHandler(noop,
				restate.WithPreemptable(false),
				restate.WithAbortTimeout(time.Minute)))
		}
		r.Bind(svc)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodGet, "/discover", nil)
		req.Header.Set("accept", serviceDiscoveryProtocolVersionToHeaderValue(ServiceDiscoveryProtocolVersion_V6))
		rec := httptest.NewRecorder()
		r.handleDiscoveryRequest(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("unexpected status %d: %s", rec.Code, rec.Body.String())
		}
	}
}
