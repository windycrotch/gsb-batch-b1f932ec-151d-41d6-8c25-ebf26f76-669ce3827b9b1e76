package proxy

import (
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/cockroachdb/errors"
	"golang.org/x/sync/errgroup"
)

const (
	defaultDialTimeout      = 5 * time.Second
	defaultReadyTimeout     = 2 * time.Second
	defaultShutdownGrace    = 30 * time.Second
	healthReadHeaderTimeout = 5 * time.Second
	// forceCloseSettle bounds how long drainActive waits for connection
	// handlers to unwind after their conns were force-closed at the end of
	// the drain window. Closing both ends of a relay unblocks its io.Copy
	// immediately, so this is only a backstop against a wedged handler — it
	// keeps total shutdown time bounded at ShutdownGrace + forceCloseSettle.
	forceCloseSettle = 1 * time.Second
)

// Readiness-failure cause tokens. They surface both in the WARN log field and
// in the /readyz 503 body, so an operator sees the same classification from
// `kubectl logs` and from a manual `curl /readyz`.
const (
	causeDNSNotFound = "dns-nxdomain"
	causeDNSTimeout  = "dns-timeout"
	causeDNSOther    = "dns-error"
	causeRefused     = "connection-refused"
	causeTimeout     = "timeout"
	causeUnknown     = "unreachable"
)

// Config configures a proxy Server.
type Config struct {
	HTTPListen       string
	HTTPSListen      string
	HealthListen     string
	BackendHost      string
	BackendHTTPPort  int
	BackendHTTPSPort int
	DialTimeout      time.Duration
	ReadyTimeout     time.Duration
	ShutdownGrace    time.Duration
	Logger           *slog.Logger

	// Extra listeners relay to BackendHost on their own BackendPort, for
	// hostnames that are also served on ports other than 80/443.
	Extra []Forward
}

// Forward is one additional listener and the backend port it relays to.
type Forward struct {
	Listen      string
	BackendPort int
}

// Server is a TCP relay that injects a PROXY-protocol v1 header at the head
// of each forwarded stream.
type Server struct {
	cfg     Config
	httpL   net.Listener
	httpsL  net.Listener
	healthL net.Listener
	extraL  []net.Listener
	log     *slog.Logger
	active  sync.WaitGroup

	// Registry of live relays (client conn → backend conn, nil until the
	// dial completes), used to force-close stragglers once the drain window
	// expires. Established connections are never touched before that point,
	// so an in-flight response gets the full ShutdownGrace to finish.
	// drainClosed is set once the force close has run: a dial that completes
	// afterwards must not register (and leak) a fresh backend conn.
	connsMu     sync.Mutex
	conns       map[net.Conn]net.Conn
	drainClosed bool

	// healthStop is closed when the drain window has ended; only then may
	// the health server stop responding. Until then /healthz and /readyz
	// keep answering so the orchestrator can observe the draining pod.
	healthStop chan struct{}

	// Readiness-transition tracking. The /readyz handler runs in concurrent
	// net/http goroutines, so this is guarded by readyMu. The full
	// observation (health, probed address, resolved address, cause) is
	// compared, so a failure whose cause or backend address shifts mid-outage
	// is logged as a new transition instead of silently inheriting the
	// previous conclusion.
	readyMu  sync.Mutex
	ready    readyObservation
	readySet bool // false until the first /readyz probe records a state
}

// readyObservation is one probe outcome. healthy implies cause == "".
// addr is the configured host:port; resolved is the concrete ip:port the
// probe actually dialed ("" when name resolution failed). Logging and the
// /readyz body are both derived from a single observation, so the two can
// never describe different backends or causes.
type readyObservation struct {
	healthy  bool
	addr     string
	resolved string
	cause    string
}

// New opens any configured listeners and returns a Server. At least one of
// HTTPListen or HTTPSListen must be non-empty. If a later listener fails to
// bind, all previously-opened listeners are closed before the error is
// returned, so callers do not leak file descriptors.
//
//nolint:gocritic // ergonomic struct-literal call site for a public constructor
func New(ctx context.Context, cfg Config) (*Server, error) {
	if cfg.HTTPListen == "" && cfg.HTTPSListen == "" {
		return nil, errors.New("proxy: at least one of HTTPListen or HTTPSListen must be set")
	}

	applyDefaults(&cfg)

	srv := &Server{
		cfg:        cfg,
		log:        cfg.Logger,
		conns:      make(map[net.Conn]net.Conn),
		healthStop: make(chan struct{}),
	}
	if srv.log == nil {
		srv.log = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}

	openErr := srv.openListeners(ctx)
	if openErr != nil {
		srv.closeListeners()

		return nil, openErr
	}

	return srv, nil
}

// HTTPAddr returns the actual HTTP listener address, or an empty string when
// no HTTP listener is configured.
func (srv *Server) HTTPAddr() string { return addrOrEmpty(srv.httpL) }

// HTTPSAddr returns the actual HTTPS listener address, or an empty string
// when no HTTPS listener is configured.
func (srv *Server) HTTPSAddr() string { return addrOrEmpty(srv.httpsL) }

// HealthAddr returns the actual health listener address, or an empty string
// when no health listener is configured.
func (srv *Server) HealthAddr() string { return addrOrEmpty(srv.healthL) }

// ExtraAddrs returns the actual addresses of the Extra listeners, in
// Config.Extra order.
func (srv *Server) ExtraAddrs() []string {
	addrs := make([]string, 0, len(srv.extraL))
	for _, listener := range srv.extraL {
		addrs = append(addrs, listener.Addr().String())
	}

	return addrs
}

// Run blocks until ctx is canceled or a fatal listener error occurs. On
// shutdown it first closes all proxy listeners so no new connections are
// accepted, then waits up to cfg.ShutdownGrace for in-flight connections to
// drain, force-closing any that outlive the window. The health server keeps
// responding for the whole drain window and is stopped only after it ends.
// A clean shutdown returns nil even when the underlying error is
// context.Canceled or net.ErrClosed.
func (srv *Server) Run(ctx context.Context) error {
	group, gctx := errgroup.WithContext(ctx)

	if srv.httpL != nil {
		group.Go(func() error {
			return srv.acceptLoop(gctx, srv.httpL, srv.cfg.BackendHost, srv.cfg.BackendHTTPPort)
		})
	}

	if srv.httpsL != nil {
		group.Go(func() error {
			return srv.acceptLoop(gctx, srv.httpsL, srv.cfg.BackendHost, srv.cfg.BackendHTTPSPort)
		})
	}

	for index, listener := range srv.extraL {
		backendPort := srv.cfg.Extra[index].BackendPort

		group.Go(func() error {
			return srv.acceptLoop(gctx, listener, srv.cfg.BackendHost, backendPort)
		})
	}

	// The health server is deliberately NOT part of the errgroup: it must
	// outlive the accept loops and the drain window, so it is stopped
	// explicitly via healthStop after draining finishes.
	var healthErr chan error
	if srv.healthL != nil {
		healthErr = make(chan error, 1)

		go func() {
			healthErr <- srv.runHealth()
		}()
	}

	groupErr := group.Wait()

	// All listeners are closed here (ctx canceled or a fatal accept error):
	// no new connections arrive, and established ones get the full drain
	// window to finish.
	srv.drainActive()

	close(srv.healthStop)

	if healthErr != nil {
		if err := <-healthErr; err != nil && groupErr == nil {
			groupErr = err
		}
	}

	if groupErr == nil || stderrors.Is(groupErr, context.Canceled) || stderrors.Is(groupErr, net.ErrClosed) {
		return nil
	}

	return errors.Wrap(groupErr, "proxy run")
}

func (srv *Server) openListeners(ctx context.Context) error {
	var listenCfg net.ListenConfig

	if srv.cfg.HTTPListen != "" {
		listener, err := listenCfg.Listen(ctx, "tcp", srv.cfg.HTTPListen)
		if err != nil {
			return errors.Wrapf(err, "listen http %s", srv.cfg.HTTPListen)
		}

		srv.httpL = listener
	}

	if srv.cfg.HTTPSListen != "" {
		listener, err := listenCfg.Listen(ctx, "tcp", srv.cfg.HTTPSListen)
		if err != nil {
			return errors.Wrapf(err, "listen https %s", srv.cfg.HTTPSListen)
		}

		srv.httpsL = listener
	}

	if srv.cfg.HealthListen != "" {
		listener, err := listenCfg.Listen(ctx, "tcp", srv.cfg.HealthListen)
		if err != nil {
			return errors.Wrapf(err, "listen health %s", srv.cfg.HealthListen)
		}

		srv.healthL = listener
	}

	for _, extra := range srv.cfg.Extra {
		listener, err := listenCfg.Listen(ctx, "tcp", extra.Listen)
		if err != nil {
			return errors.Wrapf(err, "listen extra %s", extra.Listen)
		}

		srv.extraL = append(srv.extraL, listener)
	}

	return nil
}

func (srv *Server) closeListeners() {
	for _, listener := range append([]net.Listener{srv.httpL, srv.httpsL, srv.healthL}, srv.extraL...) {
		if listener != nil {
			_ = listener.Close()
		}
	}
}

// drainActive gives in-flight connections the full ShutdownGrace window to
// finish on their own. Connections still open when the window expires are
// force-closed — that is the only place established connections are torn
// down — and the forced teardown is always logged with the number of
// connections it hit, so an operator can observe every truncated stream.
func (srv *Server) drainActive() {
	drained := make(chan struct{})

	go func() {
		srv.active.Wait()
		close(drained)
	}()

	select {
	case <-drained:
		return
	case <-time.After(srv.cfg.ShutdownGrace):
	}

	remaining := srv.forceCloseActive()
	if remaining > 0 {
		srv.log.Warn("shutdown grace expired; forcing active connections closed",
			"remaining", remaining)
	}

	// Closing both ends of a relay unblocks its io.Copy at once, so handlers
	// unwind immediately; the settle bound only guards against a wedged
	// handler, keeping total shutdown time bounded.
	select {
	case <-drained:
	case <-time.After(forceCloseSettle):
		srv.log.Warn("connection handlers still unwinding after force close")
	}
}

// forceCloseActive closes every registered relay (both ends) and returns how
// many relays were open. It is the teardown of last resort at the end of the
// drain window. After it runs, setBackend refuses new registrations, so a
// dial that was still in flight cannot attach a backend conn that nothing
// would ever close.
func (srv *Server) forceCloseActive() int {
	srv.connsMu.Lock()
	defer srv.connsMu.Unlock()

	srv.drainClosed = true

	for client, backend := range srv.conns {
		_ = client.Close()

		if backend != nil {
			_ = backend.Close()
		}
	}

	return len(srv.conns)
}

// trackRelay registers an in-flight relay; the backend end is attached once
// the dial completes (setBackend). The client conn is the registry key.
func (srv *Server) trackRelay(client net.Conn) {
	srv.connsMu.Lock()
	defer srv.connsMu.Unlock()

	srv.conns[client] = nil
}

// setBackend attaches the freshly dialed backend to its relay. It reports
// false when the drain window has already ended — the caller must then drop
// the relay instead of starting it.
func (srv *Server) setBackend(client, backend net.Conn) bool {
	srv.connsMu.Lock()
	defer srv.connsMu.Unlock()

	if srv.drainClosed {
		return false
	}

	srv.conns[client] = backend

	return true
}

func (srv *Server) untrackRelay(client net.Conn) {
	srv.connsMu.Lock()
	defer srv.connsMu.Unlock()

	delete(srv.conns, client)
}

func (srv *Server) acceptLoop(ctx context.Context, listener net.Listener, backendHost string, backendPort int) error {
	go func() {
		<-ctx.Done()

		_ = listener.Close()
	}()

	for {
		conn, err := listener.Accept()
		if err != nil {
			if stderrors.Is(err, net.ErrClosed) {
				return nil
			}

			return errors.Wrap(err, "accept")
		}

		srv.active.Go(func() {
			srv.handleConn(ctx, conn, backendHost, backendPort)
		})
	}
}

func (srv *Server) handleConn(ctx context.Context, client net.Conn, backendHost string, backendPort int) {
	srv.trackRelay(client)

	defer srv.untrackRelay(client)
	defer func() { _ = client.Close() }()

	backend, err := srv.dialBackend(ctx, backendHost, backendPort)
	if err != nil {
		srv.log.Warn("backend dial failed",
			"host", backendHost, "port", backendPort, "error", err)

		return
	}

	defer func() { _ = backend.Close() }()

	if !srv.setBackend(client, backend) {
		// The drain window ended while this dial was in flight; the client
		// end is already force-closed, so the relay must not start.
		return
	}

	header := V1Header(client.RemoteAddr(), client.LocalAddr())

	writeErr := writeHeader(backend, header, srv.cfg.DialTimeout)
	if writeErr != nil {
		srv.log.Warn("write proxy header", "error", writeErr)

		return
	}

	relay(client, backend)
}

// writeHeader sends the PROXY-protocol v1 prefix to backend with a write
// deadline. The deadline guards against a hostile or hung backend that
// completed the TCP handshake but never reads — without it, the goroutine
// would block on Write indefinitely. The deadline is cleared after the
// header lands so that the bidi relay can run open-ended.
func writeHeader(backend net.Conn, header string, timeout time.Duration) error {
	setErr := backend.SetWriteDeadline(time.Now().Add(timeout))
	if setErr != nil {
		return errors.Wrap(setErr, "set write deadline")
	}

	_, writeErr := io.WriteString(backend, header)
	if writeErr != nil {
		return errors.Wrap(writeErr, "write proxy header")
	}

	clearErr := backend.SetWriteDeadline(time.Time{})
	if clearErr != nil {
		return errors.Wrap(clearErr, "clear write deadline")
	}

	return nil
}

// dialBackend connects to the backend with a DialTimeout bound. The timeout
// context is detached from the run context: a connection that was accepted
// before the listeners closed is an established connection from the client's
// point of view, so it gets its dial and the full drain window like any
// other in-flight relay instead of being aborted mid-handshake by the
// shutdown signal. Teardown of a dial that outlives the drain window is
// handled by forceCloseActive + setBackend refusing the late registration.
func (srv *Server) dialBackend(ctx context.Context, host string, port int) (net.Conn, error) {
	addr := net.JoinHostPort(host, strconv.Itoa(port))

	dialCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), srv.cfg.DialTimeout)
	defer cancel()

	var dialer net.Dialer

	conn, err := dialer.DialContext(dialCtx, "tcp", addr)
	if err != nil {
		return nil, errors.Wrapf(err, "dial backend %s", addr)
	}

	return conn, nil
}

// runHealth serves /healthz and /readyz until healthStop is closed (which
// Run does only after the drain window ends), then shuts the HTTP server
// down gracefully. Keeping the health port open during the drain lets the
// orchestrator keep probing a terminating pod and observe its readiness
// transitions instead of getting connection-refused mid-drain.
func (srv *Server) runHealth() error {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/readyz", srv.handleReady)

	httpSrv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: healthReadHeaderTimeout,
	}

	go func() {
		<-srv.healthStop

		shutCtx, cancel := context.WithTimeout(context.Background(), srv.cfg.ShutdownGrace)
		defer cancel()

		_ = httpSrv.Shutdown(shutCtx)
	}()

	serveErr := httpSrv.Serve(srv.healthL)
	if !stderrors.Is(serveErr, http.ErrServerClosed) {
		return errors.Wrap(serveErr, "health serve")
	}

	return nil
}

// handleReady probes the backend and answers 200/503 from the SAME
// observation that is logged, so the response body and the WARN log can
// never describe different backends or causes. The probe resolves the
// configured hostname first and then dials the resolved IP, so both outputs
// name the concrete address that was actually probed — when DNS flips the
// backend to a new IP mid-outage, the new address shows up in the body and
// in the log on the very next probe. Resolution and dial share a single
// ReadyTimeout budget, so a probe can never take longer than ReadyTimeout.
func (srv *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	port := strconv.Itoa(srv.cfg.BackendHTTPPort)
	addr := net.JoinHostPort(srv.cfg.BackendHost, port)

	probeCtx, cancel := context.WithTimeout(r.Context(), srv.cfg.ReadyTimeout)
	defer cancel()

	resolved, probeErr := srv.resolveBackend(probeCtx, srv.cfg.BackendHost)

	target := ""
	if probeErr == nil {
		target = net.JoinHostPort(resolved, port)

		var dialer net.Dialer

		conn, dialErr := dialer.DialContext(probeCtx, "tcp", target)
		if dialErr != nil {
			probeErr = dialErr
		} else {
			_ = conn.Close()
		}
	}

	// Classify once so the WARN log field and the 503 body always agree on
	// the cause. cause is "" when the probe succeeded.
	cause := classifyDialError(probeErr)

	srv.recordReady(readyObservation{
		healthy:  probeErr == nil,
		addr:     addr,
		resolved: target,
		cause:    cause,
	}, probeErr)

	if probeErr != nil {
		http.Error(w,
			fmt.Sprintf("backend %s unreachable (%s): %v", probedTarget(addr, target), cause, probeErr),
			http.StatusServiceUnavailable)

		return
	}

	w.WriteHeader(http.StatusOK)
}

// probedTarget renders the probed backend for humans: the configured
// host:port, plus the resolved ip:port when it differs, so an operator can
// tell exactly which address the probe dialed.
func probedTarget(addr, resolved string) string {
	if resolved == "" || resolved == addr {
		return addr
	}

	return addr + " (resolved " + resolved + ")"
}

// resolveBackend maps the configured backend host to a single IP. An IP
// literal short-circuits without touching DNS. A name that resolves to
// nothing usable yields a *net.DNSError with IsNotFound set, so the
// classifier reports dns-nxdomain rather than a generic failure.
func (srv *Server) resolveBackend(ctx context.Context, host string) (string, error) {
	if ip := net.ParseIP(host); ip != nil {
		return ip.String(), nil
	}

	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
	if err != nil {
		return "", err
	}

	if len(ips) == 0 {
		return "", &net.DNSError{
			Err:        "no addresses found for hostname",
			Name:       host,
			IsNotFound: true,
		}
	}

	return ips[0].String(), nil
}

// recordReady logs the readiness state only when the observation changes, so
// a backend that is down stays loud exactly once (one WARN) rather than on
// every probe — no matter how frequently or concurrently /readyz is polled.
// The comparison covers the full observation (health, probed address,
// resolved address, cause), so a failure whose cause shifts (for example
// dns-nxdomain → connection-refused) or whose backend address changes
// mid-outage is logged again with the new details instead of silently
// inheriting the stale conclusion. A recovery from a previously-failed state
// logs a single INFO; a clean start and steady health stay silent.
//
// probeErr is read only on the failure branch, where the caller passes the
// non-nil probe error. Logging happens under readyMu so log lines appear in
// the same order as the state transitions they describe.
func (srv *Server) recordReady(obs readyObservation, probeErr error) {
	srv.readyMu.Lock()
	defer srv.readyMu.Unlock()

	prev, hadPrev := srv.ready, srv.readySet
	srv.ready, srv.readySet = obs, true

	switch {
	case obs.healthy && hadPrev && !prev.healthy:
		srv.log.Info("backend readiness recovered",
			"backend", obs.addr,
			"resolved", obs.resolved)
	case !obs.healthy && (!hadPrev || prev.healthy ||
		prev.cause != obs.cause ||
		prev.addr != obs.addr ||
		prev.resolved != obs.resolved):
		srv.log.Warn("backend readiness check failed",
			"backend", obs.addr,
			"resolved", obs.resolved,
			"cause", obs.cause,
			"error", probeErr.Error())
	}
}

// classifyDialError maps a backend probe failure to a short, stable cause
// token. The probe error is a plain stdlib chain (not cockroachdb-wrapped),
// so stderrors As/Is traverse it to the concrete net types — a DNS failure
// arrives as a *net.DNSError, either bare from resolveBackend or nested
// inside the *net.OpError that DialContext returns. Order is most-specific
// first: a name that does not resolve (dns-nxdomain, typically a wrong
// Service/namespace) and a slow or unreachable cluster DNS (dns-timeout) are
// split out ahead of the generic connection failures, because they point an
// operator at different root causes. Any other *net.DNSError (SERVFAIL and
// the rest of the temporary-failure class) returns dns-error rather than
// falling through, so a DNS-layer problem never masquerades as a generic
// connection failure — preserving the DNS-vs-dial distinction this
// classification exists to surface.
//
// Connection-refused is matched by errno value (see refused_errno_*.go)
// rather than errors.Is(err, syscall.ECONNREFUSED): on Windows the dial
// returns WSAECONNREFUSED (10061), which errors.Is does not equate with the
// POSIX-flavored syscall.ECONNREFUSED, so the Is-based check silently
// misclassified every refused dial as "unreachable" on Windows.
func classifyDialError(err error) string {
	if err == nil {
		return ""
	}

	if dnsErr, ok := stderrors.AsType[*net.DNSError](err); ok {
		switch {
		case dnsErr.IsNotFound:
			return causeDNSNotFound
		case dnsErr.IsTimeout:
			return causeDNSTimeout
		default:
			return causeDNSOther
		}
	}

	var errno syscall.Errno
	if stderrors.As(err, &errno) && isConnRefusedErrno(errno) {
		return causeRefused
	}

	switch {
	case stderrors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err):
		return causeTimeout
	default:
		return causeUnknown
	}
}

func applyDefaults(cfg *Config) {
	if cfg.DialTimeout == 0 {
		cfg.DialTimeout = defaultDialTimeout
	}

	if cfg.ReadyTimeout == 0 {
		cfg.ReadyTimeout = defaultReadyTimeout
	}

	if cfg.ShutdownGrace == 0 {
		cfg.ShutdownGrace = defaultShutdownGrace
	}
}

func addrOrEmpty(listener net.Listener) string {
	if listener == nil {
		return ""
	}

	return listener.Addr().String()
}

// WriteHeaderForTest is a test-only export of writeHeader that lets the
// proxy_test package exercise the deadline path without standing up a real
// backend. It is intentionally not part of the documented API.
func WriteHeaderForTest(backend net.Conn, header string, timeout time.Duration) error {
	return writeHeader(backend, header, timeout)
}

// ClassifyDialErrorForTest is a test-only export of classifyDialError so the
// proxy_test package can table-test every classification branch against
// synthetic error chains, without provoking a real failing backend (or real
// DNS) for each case. It is intentionally not part of the documented API.
func ClassifyDialErrorForTest(err error) string {
	return classifyDialError(err)
}

// RecordReadyForTest is a test-only export of recordReady that lets the
// proxy_test package drive the readiness-transition logic with synthetic
// observations — in particular cause and backend-address changes mid-outage,
// which cannot be staged with real DNS on a loopback-only test host. It is
// intentionally not part of the documented API.
func (srv *Server) RecordReadyForTest(healthy bool, addr, resolved, cause string, probeErr error) {
	srv.recordReady(readyObservation{
		healthy:  healthy,
		addr:     addr,
		resolved: resolved,
		cause:    cause,
	}, probeErr)
}

// relay copies data bidirectionally between client and backend, propagating
// half-close (CloseWrite) so each side observes EOF on its read after the
// peer is done sending. Half-close — instead of full Close on one direction
// finishing — preserves any in-flight echo bytes that the backend was still
// writing when the client was done sending. Established relays are never
// torn down on shutdown: they get the full drain window, and only a
// connection that outlives ShutdownGrace is force-closed by drainActive via
// the conn registry, which unblocks both io.Copy loops here.
func relay(client, backend net.Conn) {
	var wg sync.WaitGroup

	wg.Add(2)

	go func() {
		defer wg.Done()

		_, _ = io.Copy(backend, client)

		if tcp, ok := backend.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
	}()

	go func() {
		defer wg.Done()

		_, _ = io.Copy(client, backend)

		if tcp, ok := client.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
	}()

	wg.Wait()
}
