package health

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// DefaultListenAddress is the default loopback address for the health HTTP server.
	DefaultListenAddress = "127.0.0.1:9459"
	// DefaultProbeTimeout bounds a single CLI health probe request.
	DefaultProbeTimeout = 3 * time.Second

	serverReadHeaderTimeout = 5 * time.Second
	serverReadTimeout       = 10 * time.Second
	serverIdleTimeout       = 60 * time.Second
	shutdownTimeout         = 5 * time.Second
)

// State is the process's health state as reported by /healthz. A new process
// starts healthy; shutdown marks it unhealthy so probes fail while in-flight
// scrapes drain. A nil *State reports healthy, which keeps the zero-value use
// in tests simple.
type State struct {
	healthy atomic.Bool
}

// NewState returns a State that starts healthy.
func NewState() *State {
	s := &State{}
	s.healthy.Store(true)
	return s
}

// SetHealthy records whether the process should report healthy.
func (s *State) SetHealthy(healthy bool) {
	if s == nil {
		return
	}
	s.healthy.Store(healthy)
}

// Healthy reports the current health state.
func (s *State) Healthy() bool {
	if s == nil {
		return true
	}
	return s.healthy.Load()
}

// Handler serves the loopback /healthz endpoint.
func Handler(state *State) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !state.Healthy() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"unavailable"}` + "\n"))
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok"}` + "\n"))
	})
	return mux
}

func validateLoopback(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid address %q: %w", addr, err)
	}
	if port == "" {
		return fmt.Errorf("invalid address %q: missing port", addr)
	}
	ip := net.ParseIP(host)
	if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("address %q must bind loopback", addr)
	}
	return nil
}

// Listen binds a TCP listener on addr, rejecting non-loopback addresses.
func Listen(addr string) (net.Listener, error) {
	if err := validateLoopback(addr); err != nil {
		return nil, fmt.Errorf("health listener: %w", err)
	}
	return net.Listen("tcp", addr)
}

// Serve runs the health HTTP server on l until ctx is cancelled.
func Serve(ctx context.Context, l net.Listener, state *State) error {
	srv := &http.Server{
		Handler:           Handler(state),
		ReadHeaderTimeout: serverReadHeaderTimeout,
		ReadTimeout:       serverReadTimeout,
		IdleTimeout:       serverIdleTimeout,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	err := srv.Serve(l)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Probe accepts an http base URL and checks that GET /healthz returns 200 OK.
func Probe(ctx context.Context, baseURL string) error {
	if strings.TrimRight(baseURL, "/") != baseURL || strings.Contains(baseURL, "/healthz") || !strings.HasPrefix(baseURL, "http://") {
		return fmt.Errorf("health probe requires an http base URL")
	}
	client := &http.Client{Timeout: DefaultProbeTimeout}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/healthz", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req) //nolint:gosec // Probe targets a validated loopback base URL.
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health probe returned %s", resp.Status)
	}
	return nil
}

// ProbeListen probes /healthz on a loopback host:port listen address.
func ProbeListen(ctx context.Context, listen string) error {
	if err := validateLoopback(listen); err != nil {
		return fmt.Errorf("health probe: %w", err)
	}
	return Probe(ctx, "http://"+listen)
}
