package transceivercollector

import (
	"context"
	"errors"
	"net"
	"strconv"

	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/wobcom/go-ethtool/eeprom"
	"github.com/wobcom/go-ethtool/eeprom/sff8024"
)

// fakeSource simulates the kernel for scrape tests: a fixed interface list,
// per-interface delays and errors, and a count of live reads.
type fakeSource struct {
	ifaces []InterfaceInfo

	delay     time.Duration
	failNames map[string]bool
	slowNames map[string]time.Duration
	// nilNames makes ReadInterface return (nil, nil) for those interfaces, as a
	// source with no data for them would.
	nilNames map[string]bool

	mu         sync.Mutex
	inFlight   int
	maxInFligh int
	reads      map[string]int
	active     int32
}

func (f *fakeSource) Interfaces(ctx context.Context) ([]InterfaceInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f.ifaces, nil
}

func (f *fakeSource) ReadInterface(ctx context.Context, name string) (*InterfaceData, error) {
	atomic.AddInt32(&f.active, 1)
	defer atomic.AddInt32(&f.active, -1)

	f.mu.Lock()
	f.inFlight++
	if f.inFlight > f.maxInFligh {
		f.maxInFligh = f.inFlight
	}
	if f.reads == nil {
		f.reads = make(map[string]int)
	}
	f.reads[name]++
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.inFlight--
		f.mu.Unlock()
	}()

	if f.failNames[name] {
		return nil, errors.New("simulated read failure: " + name)
	}
	d := f.delay
	if slow, ok := f.slowNames[name]; ok {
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
	if f.nilNames[name] {
		return nil, nil
	}
	return &InterfaceData{
		Name:       name,
		DriverInfo: &DriverInfo{DriverName: "fake", DriverVersion: "1.0"},
		Eeprom:     fakeEEPROM{},
	}, nil
}

func (f *fakeSource) maxConcurrent() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.maxInFligh
}

func (f *fakeSource) readCount(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads[name]
}

type fakeEEPROM struct{}

// panickingEEPROM panics on the first read, standing in for a driver that
// returns a malformed structure.
type panickingEEPROM struct{ fakeEEPROM }

func (panickingEEPROM) GetIdentifier() sff8024.Identifier { panic("malformed EEPROM") }

var fakeDate = time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)

func (fakeEEPROM) GetIdentifier() sff8024.Identifier       { return sff8024.IdentifierSfp }
func (fakeEEPROM) GetConnectorType() sff8024.ConnectorType { return sff8024.ConnectorLc }
func (fakeEEPROM) GetEncoding() string                     { return "8B/10B" }
func (fakeEEPROM) GetPowerClass() eeprom.PowerClass        { return eeprom.PowerClass1 }
func (fakeEEPROM) GetSignalingRate() float64               { return 10e9 }
func (fakeEEPROM) GetSupportedLinkLengths() map[string]float64 {
	return map[string]float64{"SMF": 10000}
}
func (fakeEEPROM) GetVendorName() string    { return "Fake" }
func (fakeEEPROM) GetVendorPN() string      { return "FAKE-1" }
func (fakeEEPROM) GetVendorRev() string     { return "A" }
func (fakeEEPROM) GetVendorSN() string      { return "SN1" }
func (fakeEEPROM) GetVendorOUI() eeprom.OUI { return 0x000001 }
func (fakeEEPROM) GetDateCode() time.Time   { return fakeDate }
func (fakeEEPROM) GetWavelength() float64   { return 1310 }
func (fakeEEPROM) SupportsMonitoring() bool { return true }
func (fakeEEPROM) GetModuleTemperature() (eeprom.Measurement, error) {
	return fakeMeasurement{value: 41}, nil
}
func (fakeEEPROM) GetModuleVoltage() (eeprom.Measurement, error) {
	return fakeMeasurement{value: 3.3}, nil
}
func (fakeEEPROM) GetLasers() []eeprom.Laser {
	return []eeprom.Laser{fakeLaser{}}
}

type fakeLaser struct{}

func (fakeLaser) SupportsMonitoring() bool { return true }
func (fakeLaser) GetBias() (eeprom.Measurement, error) {
	return fakeMeasurement{value: 6.5}, nil
}
func (fakeLaser) GetTxPower() (eeprom.Measurement, error) {
	return fakeMeasurement{value: 0.5}, nil
}
func (fakeLaser) GetRxPower() (eeprom.Measurement, error) {
	return fakeMeasurement{value: 0.4}, nil
}

type fakeMeasurement struct{ value float64 }

func (m fakeMeasurement) GetValue() float64      { return m.value }
func (fakeMeasurement) GetUnit() string          { return "1" }
func (fakeMeasurement) SupportsThresholds() bool { return true }
func (m fakeMeasurement) GetAlarmThresholds() (eeprom.AlarmThresholds, error) {
	return fakeThresholds{}, nil
}

type fakeThresholds struct{}

func (fakeThresholds) GetHighAlarm() float64   { return 90 }
func (fakeThresholds) GetHighWarning() float64 { return 80 }
func (fakeThresholds) GetLowAlarm() float64    { return 0 }
func (fakeThresholds) GetLowWarning() float64  { return 1 }

// gather runs one scrape through the collector and returns the metric families.
func gather(t *testing.T, c *TransceiverCollector) map[string]*dto.MetricFamily {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather() error: %v", err)
	}
	out := make(map[string]*dto.MetricFamily, len(families))
	for _, mf := range families {
		out[mf.GetName()] = mf
	}
	return out
}

// interfaceLabels returns the interface label values present in a family.
func interfaceLabels(mf *dto.MetricFamily) []string {
	var out []string
	for _, m := range mf.GetMetric() {
		for _, lp := range m.GetLabel() {
			if lp.GetName() == "interface" {
				out = append(out, lp.GetValue())
			}
		}
	}
	return out
}

func newTestInterfaces(n int) []InterfaceInfo {
	ifaces := make([]InterfaceInfo, 0, n)
	for i := 0; i < n; i++ {
		ifaces = append(ifaces, InterfaceInfo{Name: "eth" + strconv.Itoa(i), Flags: net.FlagUp})
	}
	return ifaces
}

func newTestCollector(source Source, opts ...CollectorOption) *TransceiverCollector {
	base := []CollectorOption{WithSource(source)}
	return NewCollector(nil, nil, nil, nil, false, true, false, append(base, opts...)...)
}

func TestCollectReadsEveryInterface(t *testing.T) {
	source := &fakeSource{ifaces: newTestInterfaces(4)}
	families := gather(t, newTestCollector(source))

	got := interfaceLabels(families["transceiver_exporter_identifier_info"])
	if len(got) != 4 {
		t.Fatalf("identifier_info has %d interface series, want 4 (%v)", len(got), got)
	}
	for _, name := range []string{"eth0", "eth1", "eth2", "eth3"} {
		if source.readCount(name) != 1 {
			t.Errorf("interface %s read %d times, want 1", name, source.readCount(name))
		}
	}
}

func TestCollectFailureIsolatedPerInterface(t *testing.T) {
	source := &fakeSource{
		ifaces:    newTestInterfaces(5),
		failNames: map[string]bool{"eth2": true},
	}
	families := gather(t, newTestCollector(source))

	mf := families["transceiver_exporter_identifier_info"]
	if mf == nil {
		t.Fatal("identifier_info missing entirely after one interface failed")
	}
	got := interfaceLabels(mf)
	if len(got) != 4 {
		t.Fatalf("identifier_info has %d series, want 4 from the healthy interfaces (%v)", len(got), got)
	}
	for _, name := range got {
		if name == "eth2" {
			t.Error("failed interface eth2 still produced identifier_info")
		}
	}
	// A failed interface must not suppress the others' DOM metrics.
	if len(interfaceLabels(families["transceiver_exporter_module_temperature_degrees_celsius"])) != 4 {
		t.Error("DOM metrics missing for healthy interfaces after one read failed")
	}
}

func TestCollectCancellationStopsReads(t *testing.T) {
	source := &fakeSource{
		ifaces: newTestInterfaces(16),
		delay:  5 * time.Second,
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := newTestCollector(source, WithContext(ctx), WithMaxConcurrentReads(1))
	done := make(chan struct{})
	go func() {
		defer close(done)
		reg := prometheus.NewRegistry()
		reg.MustRegister(c)
		// The error and result are asserted below from the test goroutine.
		_, _ = reg.Gather()
	}()

	// Let the first read start, then cancel.
	deadline := time.Now().Add(2 * time.Second)
	for atomic.LoadInt32(&source.active) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Collect did not return within 2s of cancellation")
	}

	// Only the reads that had already started may appear; the remaining
	// interfaces must not be started after cancellation.
	total := 0
	for i := 0; i < 16; i++ {
		total += source.readCount("eth" + strconv.Itoa(i))
	}
	if total > 2 {
		t.Errorf("%d interface reads started after cancellation, want at most 2", total)
	}
	if got := atomic.LoadInt32(&source.active); got != 0 {
		t.Errorf("%d reads still active after Collect returned", got)
	}
}

func TestCollectBoundsConcurrentReads(t *testing.T) {
	source := &fakeSource{ifaces: newTestInterfaces(24), delay: 20 * time.Millisecond}
	families := gather(t, newTestCollector(source, WithMaxConcurrentReads(4)))

	if max := source.maxConcurrent(); max > 4 {
		t.Errorf("observed %d concurrent reads, want at most 4", max)
	}
	if len(interfaceLabels(families["transceiver_exporter_identifier_info"])) != 24 {
		t.Error("bounded concurrency dropped interfaces")
	}
}

func TestCollectConcurrentScrapesAreIndependent(t *testing.T) {
	// Each scrape gets its own collector and source result set; run many at
	// once and check that every scrape returned all its own metrics.
	const scrapes = 8
	var wg sync.WaitGroup
	errs := make(chan string, scrapes)
	for i := 0; i < scrapes; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			source := &fakeSource{ifaces: newTestInterfaces(6), delay: 5 * time.Millisecond}
			defer func() {
				if r := recover(); r != nil {
					errs <- "panic: " + errString(r)
				}
			}()
			c := newTestCollector(source)
			reg := prometheus.NewRegistry()
			reg.MustRegister(c)
			families, err := reg.Gather()
			if err != nil {
				errs <- "gather: " + err.Error()
				return
			}
			for _, mf := range families {
				if mf.GetName() == "transceiver_exporter_identifier_info" && len(interfaceLabels(mf)) != 6 {
					errs <- "short scrape: " + strconv.Itoa(len(interfaceLabels(mf)))
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Error(msg)
	}
}

func errString(v any) string {
	switch value := v.(type) {
	case error:
		return value.Error()
	case string:
		return value
	default:
		return "unexpected panic value"
	}
}

func TestCollectPrefiltersInterfaces(t *testing.T) {
	source := &fakeSource{ifaces: []InterfaceInfo{
		{Name: "lo", Flags: net.FlagUp | net.FlagLoopback},
		{Name: "eth0", Flags: net.FlagUp},
		{Name: "eth1", Flags: 0},
	}}
	c := NewCollector(nil, nil, nil, nil, true, false, false, WithSource(source))
	families := gather(t, c)

	got := interfaceLabels(families["transceiver_exporter_identifier_info"])
	if len(got) != 1 || got[0] != "eth0" {
		t.Fatalf("collected interfaces = %v, want only eth0", got)
	}
	if source.readCount("lo") != 0 {
		t.Error("loopback interface was read")
	}
	if source.readCount("eth1") != 0 {
		t.Error("administratively down interface was read")
	}
}

func TestCollectCancelledContextReturnsNoMetrics(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	source := &fakeSource{ifaces: newTestInterfaces(3)}
	families := gather(t, newTestCollector(source, WithContext(ctx)))
	if _, ok := families["transceiver_exporter_identifier_info"]; ok {
		t.Error("cancelled scrape still produced metrics")
	}
	if source.maxConcurrent() != 0 {
		t.Error("cancelled scrape started interface reads")
	}
}

func TestCollectSourcesNilSafe(t *testing.T) {
	// A source that returns nil data for an interface must not panic and must
	// not suppress other interfaces.
	source := &fakeSource{
		ifaces:   newTestInterfaces(3),
		nilNames: map[string]bool{"eth1": true},
	}
	families := gather(t, newTestCollector(source))

	got := interfaceLabels(families["transceiver_exporter_identifier_info"])
	if len(got) != 2 {
		t.Fatalf("identifier_info has %d series, want 2 (%v)", len(got), got)
	}
	for _, name := range got {
		if name == "eth1" {
			t.Error("interface with nil data produced metrics")
		}
	}
}

func TestNewCollectorDefaults(t *testing.T) {
	c := NewCollector(nil, nil, nil, nil, false, false, false)
	if c.maxReads != DefaultMaxConcurrentReads {
		t.Errorf("maxReads = %d, want %d", c.maxReads, DefaultMaxConcurrentReads)
	}
	if c.source == nil {
		t.Error("default source is nil")
	}
	if c.ctx == nil {
		t.Error("default context is nil")
	}
}

func TestCollectPanickingInterfaceIsIsolated(t *testing.T) {
	// eth0 panics during export, the rest are healthy. Gather must succeed and
	// still contain the healthy interfaces' metrics.
	source := &fakeSource{ifaces: newTestInterfaces(4)}
	c := NewCollector(nil, nil, nil, nil, false, true, false,
		WithSource(panicSource{base: source, panicName: "eth0"}))
	families := gather(t, c)

	got := interfaceLabels(families["transceiver_exporter_identifier_info"])
	if len(got) != 3 {
		t.Fatalf("identifier_info has %d series, want 3 healthy (%v)", len(got), got)
	}
	for _, name := range got {
		if name == "eth0" {
			t.Error("panicking interface eth0 produced metrics")
		}
	}
}

// panicSource returns a panicking EEPROM for one interface.
type panicSource struct {
	base      *fakeSource
	panicName string
}

func (p panicSource) Interfaces(ctx context.Context) ([]InterfaceInfo, error) {
	return p.base.Interfaces(ctx)
}

func (p panicSource) ReadInterface(ctx context.Context, name string) (*InterfaceData, error) {
	data, err := p.base.ReadInterface(ctx, name)
	if err != nil {
		return nil, err
	}
	if name == p.panicName {
		data.Eeprom = panickingEEPROM{}
	}
	return data, nil
}

func TestWithMaxConcurrentReadsIgnoresNonPositive(t *testing.T) {
	if c := newTestCollector(&fakeSource{}, WithMaxConcurrentReads(0)); c.maxReads != DefaultMaxConcurrentReads {
		t.Errorf("maxReads = %d, want default %d", c.maxReads, DefaultMaxConcurrentReads)
	}
	if c := newTestCollector(&fakeSource{}, WithMaxConcurrentReads(-1)); c.maxReads != DefaultMaxConcurrentReads {
		t.Errorf("maxReads = %d, want default %d", c.maxReads, DefaultMaxConcurrentReads)
	}
}
