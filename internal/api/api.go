// Package api implements the scanner's HTTP API: POST /v1/scans submits a
// target, GET /v1/scans/{id} polls its result, and /healthz, /readyz serve
// standard liveness/readiness checks. It is net/http only - no router
// dependency, using the method+wildcard patterns net/http.ServeMux has
// supported since Go 1.22.
package api

import (
	"context"
	"crypto/subtle"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/devlab-group/mcp-scanner/internal/config"
	"github.com/devlab-group/mcp-scanner/internal/policy"
	"github.com/devlab-group/mcp-scanner/pkg/model"
	"github.com/devlab-group/mcp-scanner/pkg/scanner"
)

const (
	// defaultMaxBodyBytes bounds a POST /v1/scans body: a submission is a
	// target description, not a place to upload arbitrary data
	defaultMaxBodyBytes = 1 << 20
	// defaultMaxConcurrentScans bounds scans actually running at once
	defaultMaxConcurrentScans = 4
	// defaultMaxInFlight bounds submissions accepted but not yet finished
	// (pending + running), so a burst of submissions cannot grow the
	// in-memory store without limit
	defaultMaxInFlight = 64
	// defaultRecordRetention bounds how long a finished record is kept
	// before it is evicted on the next put, regardless of maxStoredRecords.
	// Changing it changes how long a caller has to poll GET /v1/scans/{id}
	// before the result disappears.
	defaultRecordRetention = time.Hour
	// defaultMaxStoredRecords is the hard cap on records kept regardless of
	// age: once retention alone is not enough (a burst within the window),
	// the oldest records are evicted down to this count
	defaultMaxStoredRecords = 1000
	// defaultMaxStoredBytes bounds the store by the size of what it is actually holding, not
	// just how many records: a scanned target controls how large its own snapshot and findings
	// are (up to the generous per-list caps in internal/mcp/discovery), so maxRecords alone
	// does not bound total memory
	defaultMaxStoredBytes = 256 << 20
	// defaultCancelAwait is how long the cancel endpoint waits for the scan
	// goroutine to reach its terminal record. Well above the time a
	// context-aware analyzer needs to unwind; the endpoint returns 202 with
	// cancel_requested when a misbehaving analyzer outlives it.
	defaultCancelAwait = 10 * time.Second
)

// defaultAllowedTargetKinds is what a deployment gets with no explicit
// opt-in: a kind that only ever reaches out over the network the operator
// already exposed this server to, never one that starts a local process or
// reads a local path the operator did not choose
var defaultAllowedTargetKinds = []model.TargetKind{model.TargetRemote}

// sensitiveTargetKinds start a process or read a path on the host the API
// process can see. Enabling any of them requires a configured auth token -
// NewServer refuses to start otherwise - and TargetSource/TargetStatic
// additionally require Options.BaseDir: both take a caller-supplied path
// and read whatever it names.
var sensitiveTargetKinds = map[model.TargetKind]bool{
	model.TargetStdio:   true,
	model.TargetSource:  true,
	model.TargetStatic:  true,
	model.TargetPackage: true,
}

// localPathTargetKinds is the subset of sensitiveTargetKinds that reads a
// path the caller named, resolved against Options.BaseDir. It decides two
// things: which kinds need Options.BaseDir configured, and which submitted
// paths are resolved against it.
var localPathTargetKinds = map[model.TargetKind]bool{
	model.TargetSource: true,
	model.TargetStatic: true,
}

// redactedPathTargetKinds is every kind whose discovery errors can carry raw filesystem
// detail (permission denied, a parse error quoting the first bytes of the file, the
// server's own extraction directory) that the caller doesn't otherwise get to observe about
// the host - see redactLocalPathErrors
var redactedPathTargetKinds = map[model.TargetKind]bool{
	model.TargetSource:  true,
	model.TargetStatic:  true,
	model.TargetPackage: true,
}

// Options configures a Server. Zero values fall back to the defaults
// above.
type Options struct {
	Policy             policy.Policy
	MaxBodyBytes       int64
	MaxConcurrentScans int
	MaxInFlight        int
	ScanTimeout        time.Duration

	// ScanOptions is the base scanner.Options built from the server's configuration file
	// (app.ScanOptions(cfg)) - analyzers, timeouts, and per-analyzer settings. handleSubmit copies it,
	// applies request analyzers and blocking severity, then sets the policy baseline and resolved
	// source root.
	ScanOptions scanner.Options

	// AllowedTargetKinds restricts what POST /v1/scans will accept.
	// Defaults to remote only - anything that starts a process or reads a
	// local path is opt-in per deployment.
	AllowedTargetKinds []model.TargetKind

	// TokenEnv names the environment variable holding the bearer token required on every request
	// except /healthz and /readyz. Empty means no token; NewServer accepts that only when no
	// sensitive target kind is enabled. The secret is read once during construction.
	TokenEnv string

	// BaseDir bounds a submitted source/static-target path: it is resolved
	// against BaseDir with filepath.EvalSymlinks and a containment check.
	// For TargetSource, Options.Root for the scan is set from the result;
	// for TargetStatic, Target.Path is. Required whenever TargetSource or
	// TargetStatic is in AllowedTargetKinds.
	BaseDir string

	// AllowedHosts are the host names (without a port) the Host header of a /v1 request may
	// carry. A web page can reach a listener on loopback through DNS rebinding, and the request
	// then carries the page's own host name; only the names listed here are served. Empty means
	// no Host check: mcp-scanner-api fills it for a listener on a named or loopback address.
	AllowedHosts []string
	// AllowedOrigins are the browser origins (scheme://host[:port]) allowed to call /v1. A
	// request with any other Origin header comes from a web page and is refused. Empty allows
	// none: API clients such as curl and SDKs send no Origin header.
	AllowedOrigins []string

	// RecordRetention bounds how long a stored record survives before the
	// next put evicts it. Defaults to defaultRecordRetention.
	RecordRetention time.Duration
	// MaxStoredRecords caps the store regardless of age. Defaults to
	// defaultMaxStoredRecords.
	MaxStoredRecords int
	// MaxStoredBytes caps the store by the summed size of every stored
	// result, oldest evicted first, regardless of MaxStoredRecords: a
	// remote target the caller controls decides how large its own
	// discovery snapshot is, so a count cap alone does not bound memory.
	// Defaults to defaultMaxStoredBytes.
	MaxStoredBytes int64

	// CancelAwaitTimeout bounds how long POST /v1/scans/{id}/cancel waits
	// for the scan goroutine to persist its terminal CANCELLED record after
	// delivering the cancellation. Defaults to defaultCancelAwait. The
	// cancellation itself is delivered immediately regardless.
	CancelAwaitTimeout time.Duration

	// Logger receives detail that must not go back to an API caller - for
	// example the underlying filesystem error behind a redacted "target
	// could not be read" response. Defaults to a discard logger.
	Logger *slog.Logger
}

// Server is the HTTP API. Build one with NewServer and mount Handler()
type Server struct {
	scanner     *scanner.Scanner
	pol         policy.Policy
	store       *store
	baseOptions scanner.Options

	maxBodyBytes int64
	maxInFlight  int
	scanTimeout  time.Duration
	cancelAwait  time.Duration

	allowedTargetKinds map[model.TargetKind]bool
	allowedHosts       map[string]bool
	allowedOrigins     map[string]bool
	token              string
	baseDir            string
	logger             *slog.Logger

	sem      chan struct{}
	inFlight atomic.Int64
	shutdown atomic.Bool

	// rootCtx is cancelled by Shutdown, which cancels every in-flight scan
	// context derived from it. rootCancel releases its resources.
	rootCtx    context.Context
	rootCancel context.CancelFunc

	// scanWG tracks every run goroutine so Shutdown can wait for their
	// terminal records and cleanups.
	scanWG sync.WaitGroup

	// admit serializes submission admission against Shutdown: handleSubmit
	// holds admit.RLock while it registers the scan's WaitGroup entry and
	// cancel func; Shutdown takes admit.Lock before flipping the shutdown
	// flag and cancelling the root context, so it can never drain an empty
	// worker set while a submission is still being registered.
	admit sync.RWMutex

	// cancelMu guards cancels, which maps a record id to its per-scan
	// context cancel func. Entries are deleted when the run goroutine exits.
	cancelMu sync.Mutex
	cancels  map[string]context.CancelFunc
}

// NewServer builds a Server around an already-configured *scanner.Scanner; its Preparer and
// registry decide what scans can do. Startup fails when sensitive target kinds lack authentication
// or the filesystem boundary needed to prevent unauthenticated process execution or arbitrary
// file reads.
func NewServer(sc *scanner.Scanner, opts Options) (*Server, error) {
	maxBody := opts.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = defaultMaxBodyBytes
	}
	maxConcurrent := opts.MaxConcurrentScans
	if maxConcurrent <= 0 {
		maxConcurrent = defaultMaxConcurrentScans
	}
	maxInFlight := opts.MaxInFlight
	if maxInFlight <= 0 {
		maxInFlight = defaultMaxInFlight
	}
	scanTimeout := opts.ScanTimeout
	if scanTimeout <= 0 {
		scanTimeout = 10 * time.Minute
	}
	cancelAwait := opts.CancelAwaitTimeout
	if cancelAwait <= 0 {
		cancelAwait = defaultCancelAwait
	}
	retention := opts.RecordRetention
	if retention <= 0 {
		retention = defaultRecordRetention
	}
	maxRecords := opts.MaxStoredRecords
	if maxRecords <= 0 {
		maxRecords = defaultMaxStoredRecords
	}
	maxBytes := opts.MaxStoredBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxStoredBytes
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	allowed := opts.AllowedTargetKinds
	if len(allowed) == 0 {
		allowed = defaultAllowedTargetKinds
	}
	allowedSet := make(map[model.TargetKind]bool, len(allowed))
	var sensitive []model.TargetKind
	needsBaseDir := false
	for _, k := range allowed {
		allowedSet[k] = true
		if sensitiveTargetKinds[k] {
			sensitive = append(sensitive, k)
		}
		if localPathTargetKinds[k] {
			needsBaseDir = true
		}
	}

	token := config.Secret(opts.TokenEnv)
	if len(sensitive) > 0 && token == "" {
		return nil, fmt.Errorf("api: target kind(s) %v are enabled but no auth token is configured (set TokenEnv to an environment variable holding one)", sensitive)
	}
	if needsBaseDir && opts.BaseDir == "" {
		return nil, fmt.Errorf("api: a local-path target kind is enabled but Options.BaseDir is not set")
	}

	hosts := make(map[string]bool, len(opts.AllowedHosts))
	for _, h := range opts.AllowedHosts {
		hosts[hostName(h)] = true
	}
	origins := make(map[string]bool, len(opts.AllowedOrigins))
	for _, o := range opts.AllowedOrigins {
		origins[strings.TrimSuffix(o, "/")] = true
	}

	rootCtx, rootCancel := context.WithCancel(context.Background())
	return &Server{
		scanner:            sc,
		pol:                opts.Policy,
		store:              newStore(retention, maxRecords, maxBytes),
		baseOptions:        opts.ScanOptions,
		maxBodyBytes:       maxBody,
		maxInFlight:        maxInFlight,
		scanTimeout:        scanTimeout,
		cancelAwait:        cancelAwait,
		allowedTargetKinds: allowedSet,
		allowedHosts:       hosts,
		allowedOrigins:     origins,
		token:              token,
		baseDir:            opts.BaseDir,
		logger:             logger,
		sem:                make(chan struct{}, maxConcurrent),
		rootCtx:            rootCtx,
		rootCancel:         rootCancel,
		cancels:            map[string]context.CancelFunc{},
	}, nil
}

// Handler returns the API's http.Handler. Every route but the two health
// checks requires the configured bearer token, when one is configured.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("POST /v1/scans", s.refuseBrowsers(s.requireAuth(requireJSON(http.HandlerFunc(s.handleSubmit)))))
	mux.Handle("GET /v1/scans/{id}", s.refuseBrowsers(s.requireAuth(http.HandlerFunc(s.handleGet))))
	// The cancel action carries no body, so it is not wrapped in requireJSON;
	// authentication and the browser/Host/origin defenses still apply.
	mux.Handle("POST /v1/scans/{id}/cancel", s.refuseBrowsers(s.requireAuth(http.HandlerFunc(s.handleCancel))))
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /readyz", s.handleReadyz)
	return mux
}

// refuseBrowsers keeps web pages away from /v1. The default deployment has no token and listens
// on loopback, which other machines cannot reach but the user's own browser can: a page could
// start scans with a form-style POST, and through DNS rebinding read their results. Refused,
// before authentication:
//
//   - a Host header outside AllowedHosts, when that is set (a rebound name);
//   - any Origin header outside AllowedOrigins (only browsers send one).
//
// requireJSON adds the third check after it.
func (s *Server) refuseBrowsers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(s.allowedHosts) > 0 && !s.allowedHosts[hostName(r.Host)] {
			writeError(w, http.StatusForbidden, "host not allowed")
			return
		}
		if o := r.Header.Get("Origin"); o != "" && !s.allowedOrigins[strings.TrimSuffix(o, "/")] {
			writeError(w, http.StatusForbidden, "requests from web pages are not accepted")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireJSON refuses a body that is not application/json. The types a web page can send
// without a CORS preflight are text/plain, form and multipart; the documented call uses JSON.
func requireJSON(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mt != "application/json" {
			writeError(w, http.StatusUnsupportedMediaType, "content-type must be application/json")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// hostName is a Host header value or a configured name without its port, brackets or a
// trailing dot, in lower case: "[::1]:8080" -> "::1", "LocalHost.:80" -> "localhost"
func hostName(h string) string {
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.ToLower(strings.TrimSuffix(strings.Trim(h, "[]"), "."))
}

// requireAuth checks the Authorization header against the configured
// token with a constant-time comparison, so a wrong guess cannot be
// narrowed down byte by byte through timing. No token configured means no
// sensitive target kind is enabled (NewServer already enforced that), so
// the route is left open.
func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.token == "" {
			next.ServeHTTP(w, r)
			return
		}
		const prefix = "Bearer "
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, prefix) {
			writeError(w, http.StatusUnauthorized, "missing bearer token")
			return
		}
		supplied := strings.TrimPrefix(auth, prefix)
		if subtle.ConstantTimeCompare([]byte(supplied), []byte(s.token)) != 1 {
			writeError(w, http.StatusUnauthorized, "invalid bearer token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Shutdown marks the server not-ready, cancels every scan still pending or
// running (their per-scan contexts derive from rootCtx), and waits for the
// run goroutines to persist their terminal records and run their resource
// cleanups (scratch directories, preparer connections and subprocess trees).
// It returns nil once every scan has reached a terminal record, or ctx.Err()
// when the caller's deadline expires first; scans are context-aware and
// normally unwind within the analyzer timeout granularity.
//
// The HTTP listener itself is shut down separately by the caller via
// http.Server.Shutdown; this method owns the scan lifecycle.
func (s *Server) Shutdown(ctx context.Context) error {
	// Exclusive admission lock: wait for any submit handler that is still
	// registering its scan, then block new admissions from passing the
	// shutdown check below.
	s.admit.Lock()
	s.shutdown.Store(true)
	s.rootCancel()
	s.admit.Unlock()

	done := make(chan struct{})
	go func() {
		s.scanWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// CancelScan delivers cancellation to the scan record id. It returns the
// record's status at call time and false when no record with that id exists
// (including one already evicted). Cancelling an already-terminal scan is a
// safe no-op that reports its terminal status. The run goroutine persists a
// terminal CANCELLED record with whatever partial results it produced.
func (s *Server) CancelScan(id string) (recordStatus, bool) {
	rec, ok := s.store.get(id)
	if !ok {
		return "", false
	}
	s.cancelMu.Lock()
	cancel := s.cancels[id]
	s.cancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
	return rec.Status, true
}

// waitTerminal polls the store until id reaches a terminal lifecycle status
// or ctx expires. A missing record (evicted) yields ok=false.
func (s *Server) waitTerminal(ctx context.Context, id string) (record, bool) {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		rec, ok := s.store.get(id)
		if !ok {
			return record{}, false
		}
		if terminalStatus(rec.Status) {
			return rec, true
		}
		select {
		case <-ctx.Done():
			return record{}, false
		case <-ticker.C:
		}
	}
}
