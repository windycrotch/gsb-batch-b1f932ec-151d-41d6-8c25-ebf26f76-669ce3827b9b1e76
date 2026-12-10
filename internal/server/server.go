// Package server exposes magellan's shared BMC service core (pkg/service) over a
// REST API, so other OpenCHAMI tools can delegate discovery, inventory, and
// power operations to a long-lived magellan daemon instead of each talking to
// BMCs directly (RFD #133). The CLI and this daemon drive the same in-process
// service.Service, so behavior stays identical across front-ends.
package server

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/openchami/magellan/internal/powerjob"
	"github.com/openchami/magellan/pkg/service"
	"github.com/rs/zerolog/log"
)

// DefaultRequestTimeout bounds how long a single API request may run before the
// server cancels its context. BMC operations can be slow, so it is generous.
const DefaultRequestTimeout = 120 * time.Second

// shutdownGrace bounds how long graceful shutdown waits for the HTTP server
// and the power-job manager to drain. The job manager's internal drain window
// is shorter so the whole process exits inside this budget even when a BMC
// call is hung.
const shutdownGrace = 15 * time.Second

// Config configures the daemon HTTP server.
type Config struct {
	// Addr is the listen address, e.g. ":8500".
	Addr string
	// TLSCert and TLSKey, when both set, enable HTTPS.
	TLSCert string
	TLSKey  string
	// AuthToken, when non-empty, requires a matching `Authorization: Bearer`
	// token on all /v1 routes. Empty disables auth (suitable behind a gateway).
	AuthToken string
	// RequestTimeout overrides DefaultRequestTimeout when > 0.
	RequestTimeout time.Duration

	// Jobs optionally supplies a preconfigured power-job manager (used by
	// tests to inject a fake executor or tight budgets). When nil, New builds
	// a manager backed by this server's service core.
	Jobs *powerjob.Manager
	// JobMaxCompleted overrides the 1000-record in-memory retention cap.
	JobMaxCompleted int
	// JobDrainTimeout overrides the manager's graceful drain window.
	JobDrainTimeout time.Duration
	// JobWinddown overrides the post-cancellation winddown window.
	JobWinddown time.Duration
	// JobDispatchTimeout bounds a single non-confirmed BMC dispatch.
	JobDispatchTimeout time.Duration
	// JobJournalPath enables the append-only job journal at this path for
	// restart recovery. Empty keeps the manager purely in-memory.
	JobJournalPath string
}

// Server is the magellan REST daemon. It is a thin HTTP front-end over a
// service.Service; power operations are executed by the serial, trackable
// Jobs manager.
type Server struct {
	svc     *service.Service
	cfg     Config
	handler http.Handler
	// Jobs is the power-job registry/scheduler. Exported so tests and the
	// process wiring can inspect job state and drive shutdown.
	Jobs *powerjob.Manager
}

// New builds a Server over the given service core.
func New(svc *service.Service, cfg Config) *Server {
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = DefaultRequestTimeout
	}
	s := &Server{svc: svc, cfg: cfg}
	if cfg.Jobs != nil {
		s.Jobs = cfg.Jobs
	} else {
		s.Jobs = powerjob.New(powerjob.Config{
			Executor:        &servicePowerExecutor{svc: svc},
			MaxCompleted:    cfg.JobMaxCompleted,
			DrainTimeout:    cfg.JobDrainTimeout,
			Winddown:        cfg.JobWinddown,
			DispatchTimeout: cfg.JobDispatchTimeout,
			JournalPath:     cfg.JobJournalPath,
		})
	}
	s.handler = s.routes()
	return s
}

// Handler returns the server's HTTP handler, primarily for testing.
func (s *Server) Handler() http.Handler { return s.handler }

// Close releases the job manager (drain + journal). It is idempotent with
// ListenAndServe's signal-driven shutdown and is mainly for tests and
// process-level cleanup.
func (s *Server) Close() error {
	if s.Jobs != nil {
		return s.Jobs.Close()
	}
	return nil
}

func (s *Server) routes() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(s.requestLogger)
	r.Use(middleware.Recoverer)
	r.Use(middleware.Timeout(s.cfg.RequestTimeout))

	// Liveness/readiness are unauthenticated so orchestrators can probe them.
	r.Get("/healthz", s.handleHealthz)
	r.Get("/readyz", s.handleReadyz)

	r.Route("/v1", func(r chi.Router) {
		if s.cfg.AuthToken != "" {
			r.Use(s.requireBearer)
		}
		r.Post("/inventory", s.handleInventory)
		r.Get("/power", s.handlePowerState)
		r.Get("/power/reset-types", s.handleResetTypes)

		// Power operations are accepted as serial, trackable jobs.
		r.Post("/power", s.handlePowerAction)
		r.Post("/power/jobs", s.handleCreatePowerJob)
		r.Get("/power/jobs", s.handleListPowerJobs)
		r.Get("/power/jobs/{id}", s.handleGetPowerJob)

		// Short aliases for the job resource.
		r.Post("/jobs", s.handleCreatePowerJob)
		r.Get("/jobs/{id}", s.handleGetPowerJob)
	})

	return r
}

// ListenAndServe runs the server until ctx is cancelled, then drains the HTTP
// server and the power-job manager concurrently within shutdownGrace. The job
// manager terminalizes every unfinished job as unconfirmed before returning,
// so no accepted job is left in a dangling state. It serves HTTPS when TLS
// cert/key are set.
func (s *Server) ListenAndServe(ctx context.Context) error {
	httpSrv := &http.Server{Addr: s.cfg.Addr, Handler: s.handler}

	errCh := make(chan error, 1)
	go func() {
		tls := s.cfg.TLSCert != "" && s.cfg.TLSKey != ""
		log.Info().Str("addr", s.cfg.Addr).Bool("tls", tls).Bool("auth", s.cfg.AuthToken != "").Msg("magellan daemon listening")
		var err error
		if tls {
			err = httpSrv.ListenAndServeTLS(s.cfg.TLSCert, s.cfg.TLSKey)
		} else {
			err = httpSrv.ListenAndServe()
		}
		if err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		log.Info().Msg("shutting down magellan daemon")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()

		// Drain HTTP in-flight requests and power jobs together against the
		// same 15s budget. Legacy synchronous POST handlers wait on their job
		// terminal channels, so job shutdown releasing those channels lets
		// HTTP shutdown complete promptly.
		var wg sync.WaitGroup
		var httpErr, jobErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			httpErr = httpSrv.Shutdown(shutdownCtx)
		}()
		go func() {
			defer wg.Done()
			jobErr = s.Jobs.Shutdown(shutdownCtx)
		}()
		wg.Wait()
		if jobErr != nil {
			log.Error().Err(jobErr).Msg("power job drain returned an error")
		}
		if httpErr != nil {
			return httpErr
		}
		log.Info().Msg("magellan daemon stopped")
		return nil
	}
}
