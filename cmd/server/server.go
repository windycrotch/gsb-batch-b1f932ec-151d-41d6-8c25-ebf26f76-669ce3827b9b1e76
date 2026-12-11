package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	_ "net/http/pprof" // nolint:gosec
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/otelconnect"
	compress "github.com/klauspost/connect-compress/v2"
	goipam "github.com/metal-stack/go-ipam"
	"github.com/metal-stack/go-ipam/api/v1/apiv1connect"
	"github.com/metal-stack/go-ipam/pkg/service"
	"github.com/metal-stack/v"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/exemplar"

	"connectrpc.com/grpchealth"
	"connectrpc.com/grpcreflect"
)

const (
	// defaultShutdownTimeout bounds the whole graceful shutdown: draining
	// in-flight requests and closing the storage must finish within it.
	defaultShutdownTimeout = 10 * time.Second
)

type config struct {
	GrpcServerEndpoint string
	MetricsEndpoint    string
	Log                *slog.Logger
	Storage            goipam.Storage

	// ShutdownTimeout is the maximum time to wait for in-flight requests
	// during graceful shutdown. Zero means defaultShutdownTimeout.
	ShutdownTimeout time.Duration
	// GrpcListener may be provided to take over an already bound listener,
	// e.g. to obtain the real address when listening on port 0.
	GrpcListener net.Listener
	// MetricsListener may be provided to take over an already bound listener.
	MetricsListener net.Listener
	// DisablePprof disables the pprof endpoint.
	DisablePprof bool
	// PprofEndpoint is the address of the pprof endpoint, defaults to :2113.
	PprofEndpoint string
	// ExitFunc is called when the shutdown budget is exhausted. It defaults
	// to os.Exit and exists so tests can observe the forced exit.
	ExitFunc func(code int)
}

type server struct {
	c       config
	ipamer  goipam.Ipamer
	storage goipam.Storage
	log     *slog.Logger

	// draining is set as soon as shutdown begins. New requests are rejected
	// with an explicit unavailable error while in-flight requests drain.
	draining atomic.Bool
	// exitFunc terminates the process when the shutdown budget is exhausted.
	exitFunc func(int)
	// tracker counts in-flight requests and coordinates draining.
	tracker *requestTracker
}

func newServer(c config) *server {
	if c.ShutdownTimeout <= 0 {
		c.ShutdownTimeout = defaultShutdownTimeout
	}
	if c.PprofEndpoint == "" {
		c.PprofEndpoint = ":2113"
	}
	exitFunc := c.ExitFunc
	if exitFunc == nil {
		exitFunc = os.Exit
	}
	return &server{
		c:        c,
		ipamer:   goipam.NewWithStorage(c.Storage),
		storage:  c.Storage,
		log:      c.Log,
		tracker:  newRequestTracker(),
		exitFunc: exitFunc,
	}
}

// Run starts the server and blocks until the given context is canceled or a
// SIGTERM/SIGINT is received. It then drains in-flight requests, closes the
// storage and returns.
func (s *server) Run(ctx context.Context) error {
	signalCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	s.log.Info("starting go-ipam", "version", v.V.String(), "backend", s.storage.Name())

	// The exporter embeds a default OpenTelemetry Reader and
	// implements prometheus.Collector, allowing it to be used as
	// both a Reader and Collector.
	exporter, err := prometheus.New()
	if err != nil {
		return err
	}
	provider := metric.NewMeterProvider(
		metric.WithReader(exporter),
		metric.WithExemplarFilter(exemplar.AlwaysOffFilter), // see https://github.com/open-telemetry/opentelemetry-go/issues/8337
	)

	healthChecker := grpchealth.NewStaticChecker(apiv1connect.IpamServiceName)
	healthPath, healthHandler := grpchealth.NewHandler(
		healthChecker,
		compress.WithAll(compress.LevelBalanced),
	)

	var closers []func(context.Context) error

	if s.c.MetricsEndpoint != "" || s.c.MetricsListener != nil {
		metrics := s.startMetrics(exporter, healthChecker)
		closers = append(closers, func(ctx context.Context) error {
			return metrics.Shutdown(ctx)
		})
	}
	if !s.c.DisablePprof {
		pprof := s.startPprof()
		closers = append(closers, func(ctx context.Context) error {
			return pprof.Shutdown(ctx)
		})
	}

	otelInterceptor, err := otelconnect.NewInterceptor(otelconnect.WithMeterProvider(provider))
	if err != nil {
		return err
	}

	loggingInterceptor := newLoggingInterceptor(s.log)

	mux := http.NewServeMux()
	// The generated constructors return a path and a plain net/http
	// handler.
	ipamPath, ipamHandler := apiv1connect.NewIpamServiceHandler(
		service.New(s.log, s.ipamer),
		connect.WithInterceptors(
			loggingInterceptor,
			otelInterceptor,
		),
	)
	mux.Handle(ipamPath, s.guard(ipamHandler))
	mux.Handle(healthPath, healthHandler)
	mux.Handle(grpcreflect.NewHandlerV1(
		grpcreflect.NewStaticReflector(apiv1connect.IpamServiceName),
		compress.WithAll(compress.LevelBalanced),
	))
	mux.Handle(grpcreflect.NewHandlerV1Alpha(
		grpcreflect.NewStaticReflector(apiv1connect.IpamServiceName),
		compress.WithAll(compress.LevelBalanced),
	))

	server := http.Server{
		ReadHeaderTimeout: time.Minute,
		Handler:           mux,

		Protocols: new(http.Protocols)}
	server.Protocols.SetHTTP1(true)
	// For gRPC clients, it's convenient to support HTTP/2 without TLS
	server.Protocols.SetUnencryptedHTTP2(true)

	listener := s.c.GrpcListener
	if listener == nil {
		listener, err = net.Listen("tcp", s.c.GrpcServerEndpoint)
		if err != nil {
			return fmt.Errorf("unable to listen on %s: %w", s.c.GrpcServerEndpoint, err)
		}
	}

	serveErr := make(chan error, 1)
	go func() {
		s.log.Info("started grpc server", "at", listener.Addr().String())
		err := server.Serve(listener)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
			return
		}
		serveErr <- nil
	}()

	var runErr error
	select {
	case err := <-serveErr:
		runErr = err
		s.log.Error("grpc server terminated unexpectedly", "error", err)
		// Ensure drain bookkeeping still runs, but do not wait long for
		// requests that can never arrive anymore.
	case <-signalCtx.Done():
		s.log.Info("shutdown signal received, draining")
	}

	if err := s.shutdown(&server, healthChecker, closers); err != nil {
		var timeoutErr *drainTimeoutError
		if errors.As(err, &timeoutErr) {
			s.log.Error("graceful shutdown timed out, forcing exit",
				"unfinished_requests", timeoutErr.remaining,
			)
			// Bypass deferred cleanup: the process must not wait any longer.
			s.exitFunc(1)
			return err
		}
		if runErr != nil {
			return errors.Join(runErr, err)
		}
		return err
	}
	return runErr
}

// guard rejects new requests as soon as shutdown started and otherwise tracks
// them so shutdown can wait for their completion.
func (s *server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.tracker.enter() {
			writeUnavailable(w, "server is shutting down")
			return
		}
		defer s.tracker.leave()
		next.ServeHTTP(w, r)
	})
}

func writeUnavailable(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", "1")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = fmt.Fprintf(w, `{"code":"unavailable","message":%q}`, msg)
}

// errDrainTimeout is returned by shutdown when in-flight requests did not
// finish within the shutdown budget.
var errDrainTimeout = errors.New("graceful shutdown timed out")

// drainTimeoutError reports how many requests were still in flight when the
// shutdown budget was exhausted. The process is expected to exit with a
// non-zero status in this case.
type drainTimeoutError struct {
	remaining int
}

func (e *drainTimeoutError) Error() string {
	return fmt.Sprintf("%s: %d request(s) still in flight", errDrainTimeout, e.remaining)
}

func (e *drainTimeoutError) Unwrap() error { return errDrainTimeout }

// shutdown drains in-flight requests within the configured timeout, stops
// accepting new connections, closes the storage and auxiliary servers.
//
// New requests are rejected with an unavailable error as soon as it starts and
// the health status flips to not-serving immediately, so a load balancer can
// take this instance out of rotation.
func (s *server) shutdown(server *http.Server, healthChecker *grpchealth.StaticChecker, closers []func(context.Context) error) error {
	started := time.Now()
	deadline := started.Add(s.c.ShutdownTimeout)

	// 1. Report unhealthy immediately so load balancers remove this instance.
	s.draining.Store(true)
	s.tracker.beginDrain()
	healthChecker.SetStatus("", grpchealth.StatusNotServing)
	healthChecker.SetStatus(apiv1connect.IpamServiceName, grpchealth.StatusNotServing)
	s.log.Info("health status set to not serving", "in_flight", s.tracker.inflight())

	// 2. Wait for in-flight requests to finish, but never longer than the
	// shutdown budget minus a small reserve for closing resources.
	reserve := min(500*time.Millisecond, s.c.ShutdownTimeout/10)
	drainCtx, cancel := context.WithDeadline(context.Background(), deadline.Add(-reserve))
	defer cancel()
	remaining := s.tracker.awaitDrain(drainCtx)
	if remaining > 0 {
		_ = server.Close()
		// Best effort: the process is about to exit, so do not let a slow
		// flush extend the shutdown beyond the budget.
		closed := make(chan struct{})
		go func() {
			defer close(closed)
			_ = s.closeStorage()
		}()
		select {
		case <-closed:
		case <-time.After(reserve):
			s.log.Warn("storage did not close in time, exiting anyway")
		}
		return &drainTimeoutError{remaining: remaining}
	}

	// 3. Stop accepting new connections and wait for the remaining handlers.
	shutdownCtx, cancelShutdown := context.WithDeadline(context.Background(), deadline)
	defer cancelShutdown()
	if err := server.Shutdown(shutdownCtx); err != nil {
		s.log.Error("http server shutdown did not complete cleanly", "error", err)
		_ = server.Close()
	}

	// 4. Close auxiliary servers and the storage. Closing the storage is the
	// critical step: it flushes any buffered writes, which is what makes a
	// successful allocation survive a restart.
	for _, closer := range closers {
		if err := closer(shutdownCtx); err != nil {
			s.log.Warn("failed to stop auxiliary server", "error", err)
		}
	}
	if err := s.closeStorage(); err != nil {
		return fmt.Errorf("failed to close storage: %w", err)
	}

	s.log.Info("shutdown complete", "elapsed", time.Since(started))
	return nil
}

func (s *server) closeStorage() error {
	if closer, ok := s.storage.(goipam.Closer); ok {
		return closer.Close()
	}
	return nil
}

func (s *server) startMetrics(exporter *prometheus.Exporter, healthChecker *grpchealth.StaticChecker) *http.Server {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	// Plain HTTP health endpoint, usable by load balancers which do not
	// speak the gRPC health protocol.
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if s.draining.Load() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"not_serving"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"serving"}`))
	})

	listener := s.c.MetricsListener
	if listener == nil {
		var err error
		listener, err = net.Listen("tcp", s.c.MetricsEndpoint)
		if err != nil {
			s.log.Error("unable to start metric endpoint", "error", err)
			return &http.Server{Handler: mux}
		}
	}
	ms := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: time.Minute,
	}
	go func() {
		s.log.Info("serving metrics", "at", fmt.Sprintf("%s/metrics", listener.Addr().String()))
		if err := ms.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Error("metric endpoint terminated", "error", err)
		}
	}()
	return ms
}

func (s *server) startPprof() *http.Server {
	server := &http.Server{
		Addr:              s.c.PprofEndpoint,
		ReadHeaderTimeout: time.Minute,
	}
	go func() {
		s.log.Info("starting pprof endpoint", "at", s.c.PprofEndpoint)
		// inspect via
		// go tool pprof -http :8080 localhost:2113/debug/pprof/heap
		// go tool pprof -http :8080 localhost:2113/debug/pprof/goroutine
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Error("failed to start pprof endpoint", "error", err)
		}
	}()
	return server
}

func newLoggingInterceptor(log *slog.Logger) connect.UnaryInterceptorFunc {
	interceptor := func(next connect.UnaryFunc) connect.UnaryFunc {
		return connect.UnaryFunc(func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			var (
				log     = log.With("procedure", req.Spec().Procedure)
				request = req.Any()
				start   = time.Now()
			)

			if req.Spec().Procedure == apiv1connect.IpamServiceVersionProcedure {
				return next(ctx, req)
			}

			response, err := next(ctx, req)

			log = log.With("duration", time.Since(start).String())

			if err != nil {
				log.Error("call", "error", err)
			} else {
				log.Debug("call", "req", request, "resp", response.Any())
			}

			return response, err
		})
	}
	return connect.UnaryInterceptorFunc(interceptor)
}

// requestTracker counts in-flight requests and coordinates draining.
type requestTracker struct {
	mu        sync.Mutex
	cond      *sync.Cond
	inflightN int
	drainingN bool
}

func newRequestTracker() *requestTracker {
	t := &requestTracker{}
	t.cond = sync.NewCond(&t.mu)
	return t
}

// enter registers an in-flight request. It returns false if draining already
// started, in which case the request must be rejected.
func (t *requestTracker) enter() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.drainingN {
		return false
	}
	t.inflightN++
	return true
}

func (t *requestTracker) leave() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.inflightN--
	if t.inflightN <= 0 {
		t.cond.Broadcast()
	}
}

func (t *requestTracker) beginDrain() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.drainingN = true
	t.cond.Broadcast()
}

func (t *requestTracker) inflight() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.inflightN
}

// awaitDrain waits until no requests are in flight or the context is done and
// returns the number of requests still in flight.
func (t *requestTracker) awaitDrain(ctx context.Context) int {
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			t.mu.Lock()
			t.cond.Broadcast()
			t.mu.Unlock()
		case <-done:
		}
	}()
	defer close(done)

	t.mu.Lock()
	defer t.mu.Unlock()
	for t.inflightN > 0 && ctx.Err() == nil {
		t.cond.Wait()
	}
	return t.inflightN
}
