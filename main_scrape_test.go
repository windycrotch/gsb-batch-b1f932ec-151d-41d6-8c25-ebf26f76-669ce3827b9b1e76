package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rknightion/transceiver-exporter/internal/health"
	transceivercollector "github.com/rknightion/transceiver-exporter/transceiver-collector"
	"github.com/wobcom/go-ethtool/eeprom"
	"github.com/wobcom/go-ethtool/eeprom/sff8024"
)

// simulateSource is the acceptance harness's stand-in for the kernel. It builds
// a configurable set of virtual interfaces: some healthy, some that error, and
// some that are slow.
type simulateSource struct {
	ifaces    []transceivercollector.InterfaceInfo
	delay     time.Duration
	failNames map[string]bool
	slowNames map[string]time.Duration

	active int32
	reads  int32
}

func (s *simulateSource) Interfaces(ctx context.Context) ([]transceivercollector.InterfaceInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.ifaces, nil
}

func (s *simulateSource) ReadInterface(ctx context.Context, name string) (*transceivercollector.InterfaceData, error) {
	atomic.AddInt32(&s.active, 1)
	defer atomic.AddInt32(&s.active, -1)
	atomic.AddInt32(&s.reads, 1)

	if s.failNames[name] {
		return nil, errors.New("simulated read failure for " + name)
	}
	d := s.delay
	if slow, ok := s.slowNames[name]; ok {
		d = slow
	}
	if d > 0 {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &transceivercollector.InterfaceData{
		Name:       name,
		DriverInfo: &transceivercollector.DriverInfo{DriverName: "sim", DriverVersion: "1"},
		Eeprom:     simEEPROM{},
	}, nil
}

func (s *simulateSource) activeReads() int { return int(atomic.LoadInt32(&s.active)) }

type simEEPROM struct{}

func (simEEPROM) GetIdentifier() sff8024.Identifier       { return sff8024.IdentifierSfp }
func (simEEPROM) GetConnectorType() sff8024.ConnectorType { return sff8024.ConnectorLc }
func (simEEPROM) GetEncoding() string                     { return "8B/10B" }
func (simEEPROM) GetPowerClass() eeprom.PowerClass        { return eeprom.PowerClass1 }
func (simEEPROM) GetSignalingRate() float64               { return 10e9 }
func (simEEPROM) GetSupportedLinkLengths() map[string]float64 {
	return map[string]float64{"SMF": 10000}
}
func (simEEPROM) GetVendorName() string    { return "Sim" }
func (simEEPROM) GetVendorPN() string      { return "SIM-1" }
func (simEEPROM) GetVendorRev() string     { return "A" }
func (simEEPROM) GetVendorSN() string      { return "SN" }
func (simEEPROM) GetVendorOUI() eeprom.OUI { return 1 }
func (simEEPROM) GetDateCode() time.Time   { return time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC) }
func (simEEPROM) GetWavelength() float64   { return 1310 }
func (simEEPROM) SupportsMonitoring() bool { return true }
func (simEEPROM) GetModuleTemperature() (eeprom.Measurement, error) {
	return simMeasurement{41}, nil
}
func (simEEPROM) GetModuleVoltage() (eeprom.Measurement, error) {
	return simMeasurement{3.3}, nil
}
func (simEEPROM) GetLasers() []eeprom.Laser { return []eeprom.Laser{simLaser{}} }

type simLaser struct{}

func (simLaser) SupportsMonitoring() bool { return true }
func (simLaser) GetBias() (eeprom.Measurement, error) {
	return simMeasurement{6}, nil
}
func (simLaser) GetTxPower() (eeprom.Measurement, error) {
	return simMeasurement{0.5}, nil
}
func (simLaser) GetRxPower() (eeprom.Measurement, error) {
	return simMeasurement{0.4}, nil
}

type simMeasurement struct{ v float64 }

func (m simMeasurement) GetValue() float64      { return m.v }
func (simMeasurement) GetUnit() string          { return "1" }
func (simMeasurement) SupportsThresholds() bool { return true }
func (m simMeasurement) GetAlarmThresholds() (eeprom.AlarmThresholds, error) {
	return simThresholds{}, nil
}

type simThresholds struct{}

func (simThresholds) GetHighAlarm() float64   { return 90 }
func (simThresholds) GetHighWarning() float64 { return 80 }
func (simThresholds) GetLowAlarm() float64    { return 0 }
func (simThresholds) GetLowWarning() float64  { return 1 }

func makeInterfaces(n int) []transceivercollector.InterfaceInfo {
	out := make([]transceivercollector.InterfaceInfo, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, transceivercollector.InterfaceInfo{Name: "eth" + strconv.Itoa(i), Flags: net.FlagUp})
	}
	return out
}

// startMetricsServer brings up the metrics handler with the simulated source on
// a loopback listener, returning its base URL and a stop function.
func startMetricsServer(t *testing.T, source *simulateSource) (string, func()) {
	t.Helper()
	opts := cliOptions{
		listenAddress:            "127.0.0.1:0",
		metricsPath:              "/metrics",
		collectInterfaceFeatures: false,
	}
	excludeRe := regexp.MustCompile("")
	includeRe := regexp.MustCompile("")

	mux := http.NewServeMux()
	mux.HandleFunc(opts.metricsPath, newMetricsHandler(opts, excludeRe, includeRe, context.Background(), func(bool) transceivercollector.Source {
		return source
	}))

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(l) }()
	stop := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}
	return "http://" + l.Addr().String(), stop
}

type scrapeResult struct {
	status int
	body   string
	took   time.Duration
}

func scrape(ctx context.Context, client *http.Client, url string) (scrapeResult, error) {
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/metrics", nil)
	if err != nil {
		return scrapeResult{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return scrapeResult{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return scrapeResult{}, err
	}
	return scrapeResult{status: resp.StatusCode, body: string(body), took: time.Since(start)}, nil
}

func percentile(durations []time.Duration, p float64) time.Duration {
	if len(durations) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), durations...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}

// TestScrapePartialFailureStillReturns200 covers the acceptance rule that one
// failing NIC neither fails the response nor drops the healthy NICs' metrics.
func TestScrapePartialFailureStillReturns200(t *testing.T) {
	source := &simulateSource{
		ifaces:    makeInterfaces(6),
		failNames: map[string]bool{"eth1": true, "eth4": true},
	}
	url, stop := startMetricsServer(t, source)
	defer stop()

	res, err := scrape(context.Background(), http.DefaultClient, url)
	if err != nil {
		t.Fatalf("scrape: %v", err)
	}
	if res.status != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.status)
	}
	for _, name := range []string{"eth0", "eth2", "eth3", "eth5"} {
		if !strings.Contains(res.body, `interface="`+name+`"`) {
			t.Errorf("healthy interface %s missing from response", name)
		}
	}
	for _, name := range []string{"eth1", "eth4"} {
		if strings.Contains(res.body, `interface="`+name+`"`) {
			t.Errorf("failed interface %s should not appear", name)
		}
	}
	// Full metric families, not a truncated set, for a healthy interface.
	for _, metric := range []string{
		"transceiver_exporter_identifier_info",
		"transceiver_exporter_module_temperature_degrees_celsius",
		"transceiver_exporter_module_voltage_volts",
		"transceiver_exporter_laser_tx_power_milliwatts",
	} {
		if !strings.Contains(res.body, metric) {
			t.Errorf("metric %s missing from a partially failed scrape", metric)
		}
	}
}

// TestScrapeAllInterfacesFailStillReturns200 guards the "no 5xx" rule even when
// every read fails: the request succeeds with the HTTP-level metrics only.
func TestScrapeAllInterfacesFailStillReturns200(t *testing.T) {
	source := &simulateSource{ifaces: makeInterfaces(4)}
	source.failNames = map[string]bool{}
	for _, iface := range source.ifaces {
		source.failNames[iface.Name] = true
	}
	url, stop := startMetricsServer(t, source)
	defer stop()

	res, err := scrape(context.Background(), http.DefaultClient, url)
	if err != nil {
		t.Fatalf("scrape: %v", err)
	}
	if res.status != http.StatusOK {
		t.Fatalf("status = %d, want 200 even when every interface fails", res.status)
	}
}

// TestScrapeLatencyBudget runs 8 concurrent scrapers against a realistic
// 24-NIC host and checks the P95/P99 budgets from the acceptance criteria.
func TestScrapeLatencyBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("latency budget test skipped in -short mode")
	}
	const (
		nicCount    = 24
		concurrency = 8
		perScrape   = 10
	)
	source := &simulateSource{ifaces: makeInterfaces(nicCount), delay: 15 * time.Millisecond}
	url, stop := startMetricsServer(t, source)
	defer stop()

	client := &http.Client{Timeout: 10 * time.Second}
	var (
		mu        sync.Mutex
		durations []time.Duration
		failures  []string
		wg        sync.WaitGroup
	)
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perScrape; i++ {
				res, err := scrape(context.Background(), client, url)
				mu.Lock()
				if err != nil {
					failures = append(failures, err.Error())
				} else if res.status != http.StatusOK {
					failures = append(failures, "status "+strconv.Itoa(res.status))
				} else {
					durations = append(durations, res.took)
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	for _, f := range failures {
		t.Errorf("scrape failed: %s", f)
	}
	if len(durations) != concurrency*perScrape {
		t.Fatalf("collected %d durations, want %d", len(durations), concurrency*perScrape)
	}
	p95 := percentile(durations, 0.95)
	p99 := percentile(durations, 0.99)
	t.Logf("n=%d p50=%s p95=%s p99=%s max=%s", len(durations),
		percentile(durations, 0.50), p95, p99, percentile(durations, 1.0))
	if p95 > 800*time.Millisecond {
		t.Errorf("P95 = %s, want <= 800ms", p95)
	}
	if p99 > 1500*time.Millisecond {
		t.Errorf("P99 = %s, want <= 1500ms", p99)
	}
	if got := source.activeReads(); got != 0 {
		t.Errorf("%d reads still running after all scrapes returned", got)
	}
}

// TestScrapeThroughputBeatsSerialBaseline measures throughput at concurrency 8
// against the same work done serially, and requires at least 3x.
func TestScrapeThroughputBeatsSerialBaseline(t *testing.T) {
	if testing.Short() {
		t.Skip("throughput test skipped in -short mode")
	}
	source := &simulateSource{ifaces: makeInterfaces(16), delay: 10 * time.Millisecond}
	url, stop := startMetricsServer(t, source)
	defer stop()

	measure := func(concurrency, perWorker int) float64 {
		client := &http.Client{Timeout: 10 * time.Second}
		var wg sync.WaitGroup
		start := time.Now()
		for w := 0; w < concurrency; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < perWorker; i++ {
					if _, err := scrape(context.Background(), client, url); err != nil {
						t.Errorf("scrape: %v", err)
					}
				}
			}()
		}
		wg.Wait()
		return float64(concurrency*perWorker) / time.Since(start).Seconds()
	}

	serial := measure(1, 12)
	concurrent := measure(8, 12)
	t.Logf("serial=%.1f scrapes/s concurrent(8)=%.1f scrapes/s ratio=%.2fx", serial, concurrent, concurrent/serial)
	if concurrent < 3*serial {
		t.Errorf("throughput at concurrency 8 = %.1f/s, want >= 3x serial %.1f/s", concurrent, serial)
	}
}

// TestScrapeCancellationReleasesReads verifies that abandoning a request stops
// the underlying reads promptly rather than leaving them running.
func TestScrapeCancellationReleasesReads(t *testing.T) {
	source := &simulateSource{ifaces: makeInterfaces(32), delay: 5 * time.Second}
	url, stop := startMetricsServer(t, source)
	defer stop()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := scrape(ctx, &http.Client{}, url); err == nil {
		t.Fatal("scrape with a 100ms deadline succeeded, expected cancellation")
	}

	deadline := time.Now().Add(2 * time.Second)
	for source.activeReads() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := source.activeReads(); got != 0 {
		t.Errorf("%d reads still running 2s after the request was cancelled", got)
	}
}

// TestShutdownOrderAndPortRelease drives runServers through a real shutdown and
// checks the ordering and rebindability the acceptance criteria require.
func TestShutdownOrderAndPortRelease(t *testing.T) {
	healthListener, err := health.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	metricsListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	healthAddr := healthListener.Addr().String()
	metricsAddr := metricsListener.Addr().String()

	opts := cliOptions{
		listenAddress:            metricsAddr,
		healthListenAddress:      healthAddr,
		metricsPath:              "/metrics",
		collectInterfaceFeatures: false,
	}
	source := &simulateSource{ifaces: makeInterfaces(4), delay: 20 * time.Millisecond}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServers(ctx, opts, regexp.MustCompile(""), regexp.MustCompile(""), func(bool) transceivercollector.Source {
			return source
		}, healthListener, metricsListener)
	}()

	// Both endpoints answer while running.
	waitFor(t, func() bool {
		return health.ProbeListen(context.Background(), healthAddr) == nil
	})
	res, err := scrape(context.Background(), http.DefaultClient, "http://"+metricsAddr)
	if err != nil || res.status != http.StatusOK {
		t.Fatalf("initial scrape: status=%d err=%v", res.status, err)
	}

	// Nothing is in flight here, so shutdown completes promptly.
	cancel()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("runServers returned error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runServers did not return within 10s of shutdown")
	}

	// After shutdown no read may still be running, and both ports rebind.
	deadline := time.Now().Add(2 * time.Second)
	for source.activeReads() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := source.activeReads(); got != 0 {
		t.Errorf("%d reads still running after shutdown", got)
	}
	rebindMetrics, err := net.Listen("tcp", metricsAddr)
	if err != nil {
		t.Errorf("metrics port %s not rebindable after shutdown: %v", metricsAddr, err)
	} else {
		_ = rebindMetrics.Close()
	}
	rebindHealth, err := net.Listen("tcp", healthAddr)
	if err != nil {
		t.Errorf("health port %s not rebindable after shutdown: %v", healthAddr, err)
	} else {
		_ = rebindHealth.Close()
	}
}

// TestShutdownDrainOrder checks the drain window itself: while an in-flight
// scrape finishes, the health endpoint stays reachable but answers 503, and the
// metrics endpoint has already stopped accepting new scrapes.
func TestShutdownDrainOrder(t *testing.T) {
	healthListener, err := health.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	metricsListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	healthAddr := healthListener.Addr().String()
	metricsAddr := metricsListener.Addr().String()
	opts := cliOptions{
		listenAddress:            metricsAddr,
		healthListenAddress:      healthAddr,
		metricsPath:              "/metrics",
		collectInterfaceFeatures: false,
	}
	// One slow interface holds the scrape open so the drain window is wide.
	source := &simulateSource{ifaces: makeInterfaces(1), delay: 1500 * time.Millisecond}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServers(ctx, opts, regexp.MustCompile(""), regexp.MustCompile(""), func(bool) transceivercollector.Source {
			return source
		}, healthListener, metricsListener)
	}()
	waitFor(t, func() bool { return health.ProbeListen(context.Background(), healthAddr) == nil })

	scrapeDone := make(chan scrapeResult, 1)
	go func() {
		res, err := scrape(context.Background(), &http.Client{Timeout: 10 * time.Second}, "http://"+metricsAddr)
		if err != nil {
			scrapeDone <- scrapeResult{status: -1}
			return
		}
		scrapeDone <- res
	}()
	waitFor(t, func() bool { return source.activeReads() > 0 })

	cancel()

	// Health must answer with 503, not vanish: the drain window keeps the port
	// open so an orchestrator can observe the unhealthy state.
	waitFor(t, func() bool {
		resp, err := http.Get("http://" + healthAddr + "/healthz")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		return resp.StatusCode == http.StatusServiceUnavailable
	})

	// A new scrape is refused while the old one drains.
	if res, err := scrape(context.Background(), &http.Client{Timeout: time.Second}, "http://"+metricsAddr); err == nil && res.status == http.StatusOK {
		t.Error("metrics endpoint still served a new scrape during shutdown")
	}

	// The in-flight scrape was allowed to complete inside the grace period.
	select {
	case res := <-scrapeDone:
		if res.status != http.StatusOK {
			t.Errorf("in-flight scrape status = %d, want 200 (drained, not aborted)", res.status)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("in-flight scrape did not finish within the grace period")
	}

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("runServers returned error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runServers did not return")
	}

	// Health closes after metrics: both are gone now and both ports rebind.
	for _, addr := range []string{metricsAddr, healthAddr} {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			t.Errorf("port %s not rebindable after shutdown: %v", addr, err)
			continue
		}
		_ = l.Close()
	}
}

// TestRepeatedRestartRebindsPorts runs several start, concurrent-scrape, stop
// cycles on the same two addresses. A cycle can only bind them if the previous
// shutdown released both ports.
func TestRepeatedRestartRebindsPorts(t *testing.T) {
	firstHealth, err := health.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	healthAddr := firstHealth.Addr().String()
	_ = firstHealth.Close()
	firstMetrics, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	metricsAddr := firstMetrics.Addr().String()
	_ = firstMetrics.Close()

	opts := cliOptions{
		listenAddress:            metricsAddr,
		healthListenAddress:      healthAddr,
		metricsPath:              "/metrics",
		collectInterfaceFeatures: false,
	}

	for cycle := 0; cycle < 5; cycle++ {
		healthListener, err := health.Listen(healthAddr)
		if err != nil {
			t.Fatalf("cycle %d: rebind health port: %v", cycle, err)
		}
		metricsListener, err := net.Listen("tcp", metricsAddr)
		if err != nil {
			_ = healthListener.Close()
			t.Fatalf("cycle %d: rebind metrics port: %v", cycle, err)
		}
		source := &simulateSource{ifaces: makeInterfaces(8), delay: 5 * time.Millisecond}

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- runServers(ctx, opts, regexp.MustCompile(""), regexp.MustCompile(""), func(bool) transceivercollector.Source {
				return source
			}, healthListener, metricsListener)
		}()
		waitFor(t, func() bool { return health.ProbeListen(context.Background(), healthAddr) == nil })

		// Eight concurrent scrapes per cycle exercise independent ownership of
		// the per-request collectors.
		var wg sync.WaitGroup
		for w := 0; w < 8; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, err := scrape(context.Background(), &http.Client{Timeout: 5 * time.Second}, "http://"+metricsAddr)
				if err != nil {
					t.Errorf("cycle %d scrape: %v", cycle, err)
					return
				}
				if res.status != http.StatusOK {
					t.Errorf("cycle %d scrape status = %d", cycle, res.status)
				}
			}()
		}
		wg.Wait()

		cancel()
		select {
		case err := <-errCh:
			if err != nil {
				t.Fatalf("cycle %d: runServers: %v", cycle, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("cycle %d: runServers did not return", cycle)
		}
	}
}

// TestShutdownMarksUnhealthy checks /healthz reports unhealthy during the drain
// and healthy again on a fresh start.
func TestShutdownMarksUnhealthy(t *testing.T) {
	healthListener, err := health.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	metricsListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	healthAddr := healthListener.Addr().String()
	opts := cliOptions{
		listenAddress:            metricsListener.Addr().String(),
		healthListenAddress:      healthAddr,
		metricsPath:              "/metrics",
		collectInterfaceFeatures: false,
	}
	// A long slow read keeps the scrape in flight so the drain window is wide.
	source := &simulateSource{ifaces: makeInterfaces(1), delay: 2 * time.Second}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServers(ctx, opts, regexp.MustCompile(""), regexp.MustCompile(""), func(bool) transceivercollector.Source {
			return source
		}, healthListener, metricsListener)
	}()
	waitFor(t, func() bool {
		return health.ProbeListen(context.Background(), healthAddr) == nil
	})

	// Kick off a scrape that will still be running when shutdown starts.
	go func() { _, _ = scrape(context.Background(), &http.Client{}, "http://"+opts.listenAddress) }()
	time.Sleep(100 * time.Millisecond)

	cancel()
	// While draining, health must report unavailable.
	waitFor(t, func() bool {
		return health.ProbeListen(context.Background(), healthAddr) != nil
	})

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("runServers returned error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runServers did not return")
	}

	// Fresh start on the same health port reports healthy again.
	l, err := health.Listen(healthAddr)
	if err != nil {
		t.Fatalf("re-listen health: %v", err)
	}
	serveCtx, cancelServe := context.WithCancel(context.Background())
	serveErr := make(chan error, 1)
	go func() { serveErr <- health.Serve(serveCtx, l, health.NewState()) }()
	if err := health.ProbeListen(context.Background(), healthAddr); err != nil {
		t.Errorf("health after restart: %v", err)
	}
	cancelServe()
	if err := <-serveErr; err != nil {
		t.Errorf("health.Serve() after restart: %v", err)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met within 5s")
}

// TestServeWithSourceRejectsSecondBind documents that a port already held by a
// live listener is reported as an error rather than silently shared.
func TestServeWithSourceRejectsSecondBind(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	opts := cliOptions{
		listenAddress:            l.Addr().String(),
		healthListenAddress:      "127.0.0.1:0",
		metricsPath:              "/metrics",
		collectInterfaceFeatures: false,
	}
	err = serveWithSource(context.Background(), opts, regexp.MustCompile(""), regexp.MustCompile(""), func(bool) transceivercollector.Source {
		return &simulateSource{}
	})
	if err == nil {
		t.Fatal("serveWithSource succeeded while the metrics port was held, want error")
	}
	if !strings.Contains(err.Error(), "listen metrics endpoint") {
		t.Errorf("error = %v, want mention of the metrics endpoint", err)
	}
}
