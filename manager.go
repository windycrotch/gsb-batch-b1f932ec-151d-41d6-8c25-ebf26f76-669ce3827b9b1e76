/*
 * VC5 load balancer. Copyright (C) 2021-present David Coles
 *
 * This program is free software; you can redistribute it and/or modify
 * it under the terms of the GNU General Public License as published by
 * the Free Software Foundation; either version 2 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU General Public License for more details.
 *
 * You should have received a copy of the GNU General Public License along
 * with this program; if not, write to the Free Software Foundation, Inc.,
 * 51 Franklin Street, Fifth Floor, Boston, MA 02110-1301 USA.
 */

package vc5

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/davidcoles/bgp"
	"github.com/davidcoles/cue"
	"github.com/davidcoles/cue/mon"
)

type Manager struct {
	config      *Config
	Director    *cue.Director
	Balancer    Balancer
	Logs        *Sink
	WebRoot     string
	BGPLoopback uint16
	NAT         func(netip.Addr, netip.Addr) (netip.Addr, bool)
	Prober      func(netip.Addr, netip.Addr, mon.Check) (bool, string)
	RouterID    [4]byte
	WebListener net.Listener
	Interval    uint8
	Learn       uint

	Address netip.Addr
	SNI     bool

	HardFail bool

	// Maturity is the minimum time a VIP must have been continuously
	// available before it will be advertised. Withdrawal is never
	// delayed. A zero value means "advertise as soon as the service
	// availability condition and learn timer permit".
	Maturity time.Duration

	// Source provides the authoritative health/service state. If nil,
	// the Director (or a newly constructed cue.Director) is used.
	Source ServiceDirector

	// Advertiser receives the set of VIPs which should be present in
	// the BGP RIB. If nil a bgp.Pool is created.
	Advertiser Advertiser

	// view is the single, immutable snapshot which every reader
	// (console, Prometheus, /cue.json helpers) uses. Readers never take
	// a mutex and never observe a half-updated picture.
	view atomic.Pointer[View]

	prewarm chan *View

	// gen is a single monotonically increasing publication counter
	// shared by every code path which publishes a view, so that
	// generation numbers never regress even if two publishers are
	// active at once.
	gen atomic.Uint64

	// guarded by cfgMu; only the reconcile goroutine writes it.
	cfgMu sync.RWMutex

	reloadCh chan reloadReq
	statCh   chan struct{}
	healthCh <-chan bool

	ready     chan struct{}
	done      chan struct{}
	readyOnce sync.Once
	doneOnce  sync.Once

	// owned by the reconcile goroutine
	statMu   sync.Mutex
	statsPtr atomic.Pointer[statsSnapshot]

	start time.Time
}

type reloadReq struct {
	cfg   *Config
	reply chan error
}

type statsSnapshot struct {
	summary Summary
	rates   map[Instance]Stats
}

func (m *Manager) Probe(_ *mon.Mon, i mon.Instance, check mon.Check) (ok bool, diagnostic string) {

	vip := i.Service.Address
	rip := i.Destination.Address

	if m.NAT != nil {
		// if we're using NAT to reach the backend then map the VIP/RIP tuple to the NAT address
		rip, ok = m.NAT(vip, rip)
		if !ok {
			return false, "NAT lookup failed"
		}
	}

	return m.Prober(vip, rip, check)
}

/**********************************************************************/
// director adapter
/**********************************************************************/

type cueDirector struct{ *cue.Director }

func (d cueDirector) Notifications() <-chan bool { return d.C }

/**********************************************************************/
// lifecycle
/**********************************************************************/

func (m *Manager) Manage(ctx context.Context, cfg *Config) error {
	// mostly lifted from main.go - probably need a bit of rationalising

	m.start = time.Now()
	m.ready = make(chan struct{})
	m.done = make(chan struct{})
	m.reloadCh = make(chan reloadReq, 1)
	m.statCh = make(chan struct{}, 1)
	m.prewarm = make(chan *View, 1)

	if m.Logs == nil {
		m.Logs = NewLogger("", Logging{})
	}

	m.Logs.Configure(cfg.LoggingConfig())

	if err := ctx.Err(); err != nil {
		return err
	}

	// Build the health/service source. Production uses cue.Director;
	// tests may inject a deterministic fake via Manager.Source.
	if m.Source == nil {
		if m.Director == nil {
			m.Director = &cue.Director{
				Notifier: m,
				SNI:      m.SNI,
				Address:  m.Address,
			}
		}

		m.Director.Notifier = m
		m.Director.SNI = m.SNI
		m.Director.Address = m.Address

		if m.Prober != nil {
			m.Director.Prober = m
		}

		if err := m.Director.Start(m.configParse(cfg)); err != nil {
			return err
		}

		m.Source = cueDirector{m.Director}
		m.healthCh = m.Director.C
	} else {
		if err := m.Source.Configure(m.configParse(cfg)); err != nil {
			return err
		}
		m.healthCh = m.Source.Notifications()
	}

	// Build the RIB sink (a BGP pool in production).
	if m.Advertiser == nil {
		routerID := m.RouterID

		// If loopback BGP mode is enabled (m.BGPLoopback is the ASN that
		// should be used) then override the router ID.
		if m.BGPLoopback > 0 {
			routerID = [4]byte{127, 0, 0, 1} // no sensible BGP daemon would ever use this, surely!
		}

		pool := bgp.NewPool(routerID, cfg.Bgp(m.BGPLoopback, true), nil, m.Logs.Sub("bgp"))
		if pool == nil {
			return fmt.Errorf("BGP pool fail")
		}
		m.Advertiser = pool
	}

	m.cfgMu.Lock()
	m.config = cfg
	m.cfgMu.Unlock()

	// Publish an initial, empty-but-consistent view before returning so
	// that a request arriving immediately after startup never sees a
	// partially constructed Manager.
	m.publish(m.emptyView())

	// The reconcile goroutine owns all mutable manager state; readers
	// only ever load the atomic view pointer.
	go m.prewarmLoop(ctx)
	go m.reconcile(ctx)

	go m.collectStats(ctx)

	if m.WebListener != nil {
		m.registerHandlers()
	}

	return nil
}

func (m *Manager) configParse(cfg *Config) []cue.Service {
	return cfg.Parse()
}

func (m *Manager) emptyView() *View {
	m.cfgMu.RLock()
	cfg := m.config
	m.cfgMu.RUnlock()

	return &View{
		At:       time.Now(),
		Summary:  Summary{},
		Services: servicemap{},
		VIPs:     map[netip.Addr]state{},
		RIB:      []netip.Addr{},
		BGP:      map[string]bgp.Status{},
		Config:   cfg,
	}
}

func (m *Manager) publish(v *View) {
	v.Generation = m.gen.Add(1)
	m.view.Store(v)

	// Render the JSON and metrics documents for this snapshot in the
	// background. Whichever request arrives first would otherwise have
	// to do this work on the request goroutine; doing it here keeps
	// response latency largely independent of configuration size.
	if p := m.prewarm; p != nil {
		select {
		case p <- v:
		default:
		}
	}
}

/**********************************************************************/
// public accessors - lock free
/**********************************************************************/

// Snapshot returns the most recently published view. All fields of the
// returned value are read-only.
func (m *Manager) Snapshot() *View {
	if v := m.view.Load(); v != nil {
		return v
	}
	return m.emptyView()
}

// Ready is closed once the manager has published its initial view.
func (m *Manager) Ready() <-chan struct{} { return m.ready }

// Done is closed when the manager has withdrawn advertisements and
// published its final view during shutdown.
func (m *Manager) Done() <-chan struct{} { return m.done }

// Wait blocks until the manager has finished its shutdown sequence or
// the provided context expires.
func (m *Manager) Wait(ctx context.Context) error {
	select {
	case <-m.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Configure requests a configuration reload. It returns only once the
// new configuration has been validated, applied to the data plane and
// reflected in the published view - or after it has been rejected, in
// which case the previous known-good configuration remains in force.
func (m *Manager) Configure(cfg *Config) error {
	if cfg == nil {
		return errors.New("nil configuration")
	}

	req := reloadReq{cfg: cfg, reply: make(chan error, 1)}

	select {
	case m.reloadCh <- req:
	case <-m.done:
		return errors.New("manager is shutting down")
	}

	select {
	case err := <-req.reply:
		return err
	case <-m.done:
		return errors.New("manager is shutting down")
	}
}

func (m *Manager) Cue() ([]byte, error) {
	return json.MarshalIndent(m.Source.Status(), " ", " ")
}

func (m *Manager) JSONStatus() ([]byte, error) {
	return jsonStatus(m.Snapshot())
}

func (m *Manager) Prometheus(s string) []string {
	return Prometheus(s, m.Snapshot())
}

/**********************************************************************/
// reconcile loop
/**********************************************************************/

type reconcileState struct {
	vips          map[netip.Addr]state
	rib           []netip.Addr
	digest        uint64
	initialised   bool
	publishedStat *statsSnapshot
}

func (m *Manager) reconcile(ctx context.Context) {
	defer m.doneOnce.Do(func() { close(m.done) })

	learn := time.Duration(m.Learn) * time.Second

	learnTimer := time.NewTimer(learn)
	if learn <= 0 {
		learnTimer.Stop()
	}
	defer learnTimer.Stop()

	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()

	// health flips are coalesced into a single refresh so that a burst
	// of notifications cannot turn into one full recomputation per
	// event. The window bounds both CPU and the observable convergence
	// delay for withdrawals.
	coalesce := time.NewTimer(0)
	if !coalesce.Stop() {
		<-coalesce.C
	}
	defer coalesce.Stop()

	const healthWindow = 100 * time.Millisecond

	state := &reconcileState{vips: map[netip.Addr]state{}, initialised: learn <= 0}

	// initial pass so the view reflects the freshly loaded configuration
	m.refresh(state)
	m.readyOnce.Do(func() { close(m.ready) })

	healthPending := false

	for {
		// Give shutdown priority over pending reloads so that a reload
		// racing with an exit can never resurrect advertisements or
		// commit a configuration after the final view is published.
		select {
		case <-ctx.Done():
			m.finalise(state)
			return
		default:
		}

		select {
		case <-ctx.Done():
			m.finalise(state)
			return

		case req := <-m.reloadCh:
			if ctx.Err() != nil {
				m.rejectReload(req, errors.New("manager is shutting down"))
				continue
			}
			m.applyReload(ctx, state, req)

		case <-m.healthCh:
			if !healthPending {
				healthPending = true
				coalesce.Reset(healthWindow)
			}

		case <-coalesce.C:
			healthPending = false
			m.refresh(state)

		case <-m.statCh:
			m.refresh(state)

		case <-learnTimer.C:
			m.Logs.Alert(NOTICE, "vc5", "learn-timer-expired", KV{}, "Learn timer expired")
			state.initialised = true
			m.refresh(state)

		case <-tick.C:
			m.refresh(state)
		}
	}
}

// prewarmLoop renders the serialised forms of each published snapshot
// on a dedicated goroutine, discarding superseded snapshots. This turns
// per-request cost into a cached read for all but the newest view.
func (m *Manager) prewarmLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case v := <-m.prewarm:
			v.JSON()
			v.PrometheusBytes("vc5")
		}
	}
}

func (m *Manager) stats() *statsSnapshot {
	if s := m.statsPtr.Load(); s != nil {
		return s
	}
	return &statsSnapshot{rates: map[Instance]Stats{}}
}

// refresh recomputes the whole view from one director status snapshot
// and pushes the corresponding data-plane configuration. The manifest
// digest makes the latter a no-op when nothing relevant has changed.
func (m *Manager) refresh(state *reconcileState) {
	services := m.Source.Status()
	stats := m.stats()

	m.cfgMu.RLock()
	cfg := m.config
	m.cfgMu.RUnlock()

	now := time.Now()

	// Data plane. Apply first so that a VIP is never reported "up"
	// without the corresponding configuration having been accepted by
	// the balancer. If the balancer rejects the configuration we keep
	// the previously published view untouched rather than describing a
	// data plane which does not exist; the next cycle retries.
	applied, ok := m.applyManifests(cfg, services, state)
	if !ok {
		// Keep the previously published view untouched rather than
		// describing a data plane which does not exist; retry next cycle.
		return
	}

	priorities := cfg.Priorities()

	vips, rib := buildVipStates(services, state.vips, state.initialised, m.Maturity, now)

	ribChanged := !ribEqual(rib, state.rib)
	state.vips = vips

	servicesMap, current := buildServicemap(cfg, services, stats.rates, now)
	summary := stats.summary
	summary.Current = current

	prev := m.Snapshot()

	// Publish when anything a reader can act on changed. A pure stats
	// tick with identical service/VIP state does not warrant rebuilding
	// the document, but a genuinely new statistics sample does, so
	// embedded per-service counters stay fresh during quiet periods.
	statsChanged := state.publishedStat != stats
	if !ribChanged && !applied && !statsChanged && !viewChanged(prev, summary, servicesMap, vips) {
		return
	}
	state.publishedStat = stats

	// Advance the RIB before publishing the snapshot that contains it,
	// so that a VIP can never be reported up without having actually been
	// handed to the advertiser in the same step.
	if ribChanged {
		m.logVipTransitions(prev.VIPs, vips, priorities)
		state.rib = append([]netip.Addr{}, rib...)
		m.Advertiser.RIB(state.rib)
	}

	m.publish(&View{
		At:       now,
		Summary:  summary,
		Services: servicesMap,
		VIPs:     vips,
		RIB:      append([]netip.Addr{}, state.rib...),
		BGP:      m.bgpStatus(),
		LogStats: m.Logs.Stats(),
		Config:   cfg,
	})
}

// viewChanged reports whether the newly computed state differs from the
// previously published snapshot in any field that readers can observe.
// It is used to avoid publishing (and re-serialising) identical views on
// every stats tick.
func viewChanged(prev *View, summary Summary, services servicemap, vips map[netip.Addr]state) bool {
	if prev == nil {
		return true
	}
	// Compare the fields a reader can act on. Per-service statistics
	// are refreshed on each publication even without a state change, but
	// they do not warrant a new generation by themselves (the stats
	// collection path does that explicitly via publishOnStats).
	if !sameSummary(prev.Summary, summary) || len(prev.Services) != len(services) || len(prev.VIPs) != len(vips) {
		return true
	}
	for vip, s := range vips {
		p, ok := prev.VIPs[vip]
		if !ok || p.up != s.up || p.avail != s.avail {
			return true
		}
	}
	for vip := range prev.VIPs {
		if _, ok := vips[vip]; !ok {
			return true
		}
	}
	for vip, list := range services {
		pl, ok := prev.Services[vip]
		if !ok || len(pl) != len(list) {
			return true
		}
		for i := range list {
			if list[i].Up != pl[i].Up || list[i].Available != pl[i].Available {
				return true
			}
		}
	}
	for vip := range prev.Services {
		if _, ok := services[vip]; !ok {
			return true
		}
	}
	return false
}

func sameSummary(a, b Summary) bool {
	// Only the monotonically increasing counters and current session
	// count are compared; the per-second rates legitimately differ
	// between ticks and should not force a republication by themselves.
	return a.Uptime == b.Uptime && a.Current == b.Current &&
		a.IngressOctets == b.IngressOctets && a.IngressPackets == b.IngressPackets &&
		a.EgressOctets == b.EgressOctets && a.EgressPackets == b.EgressPackets &&
		a.Flows == b.Flows && a.Dropped == b.Dropped && a.Blocked == b.Blocked &&
		a.TooBig == b.TooBig && a.NotQueued == b.NotQueued
}

func (m *Manager) bgpStatus() map[string]bgp.Status {
	if m.Advertiser == nil {
		return map[string]bgp.Status{}
	}
	s := m.Advertiser.Status()
	if s == nil {
		return map[string]bgp.Status{}
	}
	return s
}

// applyBalancer pushes a manifest to the data plane, treating a nil
// balancer (used by lightweight test rigs) as a no-op success.
func (m *Manager) applyBalancer(manifests []Manifest) error {
	if m.Balancer == nil {
		return nil
	}
	return m.Balancer.Configure(manifests)
}

// applyManifests pushes the desired data-plane configuration to the
// balancer. The boolean result reports whether the effective manifest
// actually changed (and was accepted by the balancer); an unchanged
// manifest is a successful no-op but must not force a new snapshot.
func (m *Manager) applyManifests(cfg *Config, services []cue.Service, state *reconcileState) (changed, ok bool) {
	manifests := manifestsFor(services, cfg)
	digest := manifestDigest(manifests)

	if digest == state.digest {
		return false, true
	}

	if err := m.applyBalancer(manifests); err != nil {
		// if the configuration failed then the system is in a corrupt
		// state - the best thing to do is exit (set HardFail).
		text := "Couldn't apply config: " + err.Error()
		if m.HardFail {
			m.Logs.Fatal("vc5", "manager", KV{"error.message": text})
		}
		m.Logs.Alert(ERR, "vc5", "manager", KV{"error.message": text}, text)
		return false, false
	}

	state.digest = digest
	return true, true
}

func (m *Manager) logVipTransitions(prev, next map[netip.Addr]state, priorities map[netip.Addr]priority) {
	F := "vip"

	for vip, s := range next {
		p, ok := prev[vip]
		if !ok {
			m.Logs.Event(DEBUG, F, "added", KV{"service.ip": vip, "service.state": upDown(s.up)})
			continue
		}
		if p.up != s.up {
			text := fmt.Sprintf("VIP %s went %s", vip, upDown(s.up))
			m.Logs.Alert(priorityToSeverity(priorities[vip]), F, "state", KV{"service.ip": vip, "service.state": upDown(s.up)}, text)
		}
	}

	for vip := range prev {
		if _, ok := next[vip]; !ok {
			m.Logs.Event(DEBUG, F, "removed", KV{"service.ip": vip})
		}
	}
}

/**********************************************************************/
// reload
/**********************************************************************/

func (m *Manager) rejectReload(req reloadReq, err error) {
	select {
	case req.reply <- err:
	default:
	}
}

func (m *Manager) applyReload(ctx context.Context, state *reconcileState, req reloadReq) {
	fail := func(err error) {
		m.Logs.Alert(ALERT, "vc5", "config", KV{"error.message": err.Error()}, "Couldn't apply configuration: "+err.Error())
		select {
		case req.reply <- err:
		case <-ctx.Done():
		}
	}

	newCfg := req.cfg

	// Validate and install the candidate configuration in the director.
	// cue.Director validates fully before committing, so a rejected
	// configuration leaves the previous one in force.
	if err := m.Source.Configure(m.configParse(newCfg)); err != nil {
		fail(err)
		return
	}
	_ = ctx // ctx is used by the reply path below

	m.cfgMu.RLock()
	oldCfg := m.config
	m.cfgMu.RUnlock()

	// Push the corresponding data plane configuration. If that fails,
	// roll the control plane back to the previous known-good
	// configuration so the console and data plane cannot diverge.
	manifests := manifestsFor(m.Source.Status(), newCfg)
	if err := m.applyBalancer(manifests); err != nil {
		text := "Couldn't apply reloaded config: " + err.Error()
		m.Logs.Alert(ALERT, "vc5", "manager", KV{"error.message": text}, text)

		// Roll the control plane back to the previous known-good
		// configuration so the console and data plane cannot diverge.
		if oldCfg != nil {
			if rerr := m.Source.Configure(m.configParse(oldCfg)); rerr != nil {
				m.Logs.Alert(ERR, "vc5", "manager", KV{"error.message": rerr.Error()}, "Rollback failed: "+rerr.Error())
			}
			oldManifests := manifestsFor(m.Source.Status(), oldCfg)
			if rerr := m.applyBalancer(oldManifests); rerr != nil {
				if m.HardFail {
					m.Logs.Fatal("vc5", "manager", KV{"error.message": rerr.Error()})
				}
				m.Logs.Alert(ERR, "vc5", "manager", KV{"error.message": rerr.Error()}, "Rollback apply failed: "+rerr.Error())
			} else {
				state.digest = manifestDigest(oldManifests)
			}
			m.refresh(state)
		}

		fail(errors.New("rejected: " + err.Error()))
		return
	}

	state.digest = manifestDigest(manifests)

	m.cfgMu.Lock()
	m.config = newCfg
	m.cfgMu.Unlock()

	m.Logs.Configure(newCfg.LoggingConfig())
	m.Advertiser.Configure(newCfg.Bgp(m.BGPLoopback, false))

	// Recompute and publish the view before acknowledging, so a caller
	// that waits for Configure to return sees the stable, post-reload
	// picture.
	m.refresh(state)

	select {
	case req.reply <- nil:
	case <-ctx.Done():
	}
}

/**********************************************************************/
// shutdown
/**********************************************************************/

// finalise withdraws all advertisements and publishes a final view in
// which no VIP is marked up. It is called before Done is closed, so a
// reader that waits for Done and then fetches /status.json can never
// observe a withdrawn VIP as up.
func (m *Manager) finalise(rc *reconcileState) {
	now := time.Now()

	final := map[netip.Addr]state{}
	for vip, s := range rc.vips {
		s2 := s
		s2.up = false
		s2.time = now
		final[vip] = s2
	}
	rc.vips = final
	rc.rib = nil

	// Build and publish the final view *before* actually withdrawing the
	// routes. This ordering means an in-flight reader which observes the
	// final view can never see a VIP marked up after its advertisement
	// has been withdrawn; the worst case is a momentary under-report.
	services := m.Source.Status()
	m.cfgMu.RLock()
	cfg := m.config
	m.cfgMu.RUnlock()

	servicesMap, current := buildServicemap(cfg, services, m.stats().rates, now)
	summary := m.stats().summary
	summary.Current = current

	m.publish(&View{
		At:       now,
		Summary:  summary,
		Services: servicesMap,
		VIPs:     final,
		RIB:      []netip.Addr{},
		BGP:      m.bgpStatus(),
		LogStats: m.Logs.Stats(),
		Config:   cfg,
	})

	// Withdraw from the routing protocol only now that the observable
	// state has been published.
	m.Advertiser.RIB(nil)

	m.Logs.Alert(NOTICE, "vc5", "exiting", KV{}, "Advertisements withdrawn")

	// Give the BGP sessions a moment to flush withdrawals before
	// tearing the pool down. This happens after the final view has been
	// published so it never delays observability.
	go func() {
		time.Sleep(2 * time.Second)
		if m.Advertiser != nil {
			m.Advertiser.Close()
		}
	}()
}

/**********************************************************************/
// stats collection
/**********************************************************************/

func (m *Manager) collectStats(ctx context.Context) {
	interval := m.Interval
	if interval == 0 {
		interval = 2
	}

	ticker := time.NewTicker(time.Duration(interval) * time.Second)
	defer ticker.Stop()

	var old map[Instance]Stats
	var prev Summary

	for {
		var raw map[Instance]Stats
		var summary Summary

		if m.Balancer != nil {
			summary, raw = m.Balancer.Stats()
		}

		now := time.Now()
		rates := make(map[Instance]Stats, len(raw))
		for k, v := range raw {
			rates[k] = calculateRateAt(v, old[k], now)
		}

		prev.Update(summary, m.start)
		summary = prev

		m.statsPtr.Store(&statsSnapshot{summary: summary, rates: rates})
		old = raw

		select {
		case <-ctx.Done():
			return
		default:
		}

		if m.statCh != nil {
			select {
			case m.statCh <- struct{}{}:
			default:
			}
		}

		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

/**********************************************************************/
// web handlers
/**********************************************************************/

// Handler returns an http.Handler exposing the console, status and
// metrics endpoints. A single Handler instance should be registered on
// a ServeMux; the package-level http.HandleFunc registration is kept for
// compatibility with the existing binary.
func (m *Manager) Handler() http.Handler {
	mux := http.NewServeMux()
	m.registerHandlersOn(mux)
	return mux
}

func (m *Manager) registerHandlers() {
	m.registerHandlersOn(http.DefaultServeMux)
}

func (m *Manager) registerHandlersOn(mux *http.ServeMux) {

	static := http.FS(STATIC)
	var fs http.FileSystem

	webroot := m.WebRoot

	if webroot != "" {
		fs = http.FileSystem(http.Dir(webroot))
	}

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {

		if fs != nil {
			file := r.URL.Path
			if file == "/" {
				file = "/index.html"
			}

			if f, err := fs.Open(file); err == nil {
				f.Close()
				http.FileServer(fs).ServeHTTP(w, r)
				return
			}
		}

		r.URL.Path = "static/" + r.URL.Path
		http.FileServer(static).ServeHTTP(w, r)
	})

	mux.HandleFunc("/log/", func(w http.ResponseWriter, r *http.Request) {

		start, _ := strconv.ParseUint(r.URL.Path[5:], 10, 64)
		logs := m.Logs.Get(start)
		js, err := json.MarshalIndent(&logs, " ", " ")
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(js)
		w.Write([]byte("\n"))
	})

	mux.HandleFunc("/build.json", func(w http.ResponseWriter, r *http.Request) {
		info, ok := debug.ReadBuildInfo()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}

		js, err := json.MarshalIndent(info, " ", " ")
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(js)
		w.Write([]byte("\n"))
	})

	mux.HandleFunc("/cue.json", func(w http.ResponseWriter, r *http.Request) {
		js, err := m.Cue()
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(js)
		w.Write([]byte("\n"))
	})

	mux.HandleFunc("/status.json", func(w http.ResponseWriter, r *http.Request) {
		// One snapshot for the entire response.
		js, err := jsonStatus(m.Snapshot())

		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		js = append(js, 0x0a) // add a newline
		w.Write(js)
	})

	mux.HandleFunc("/status.json.gz", func(w http.ResponseWriter, r *http.Request) {
		js, err := jsonStatus(m.Snapshot())

		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")

		var b bytes.Buffer
		gz := gzip.NewWriter(&b)
		gz.Write(js)
		gz.Close()

		w.Write(b.Bytes())
	})

	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		// Take exactly one view: the vc5_* service/VIP lines below and
		// the xvs_* data-plane lines are rendered from a single point in
		// time as far as vc5 state is concerned.
		view := m.Snapshot()
		w.Header().Set("X-VC5-Generation", strconv.FormatUint(view.Generation, 10))
		w.Header().Set("Content-Type", "text/plain")

		if m.Balancer != nil {
			types, metrics := m.Balancer.Metrics()
			for _, n := range types {
				w.Write([]byte(fmt.Sprintf("# TYPE xvs_%s\n", n)))
			}
			for _, x := range metrics {
				w.Write([]byte(fmt.Sprintln("xvs_" + x)))
			}
		}

		w.Write([]byte(strings.Join(Prometheus("vc5", view), "\n") + "\n"))
	})

	mux.HandleFunc("/config.json", func(w http.ResponseWriter, r *http.Request) {
		m.cfgMu.RLock()
		js, err := json.MarshalIndent(m.config, " ", " ")
		m.cfgMu.RUnlock()

		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(js)
		w.Write([]byte("\n"))
	})

	listener := m.WebListener
	if listener != nil {
		go func() {
			for {
				server := http.Server{}
				err := server.Serve(listener)
				m.Logs.Alert(ALERT, "vc5", "webserver", KV{"error.message": err.Error()}, "Webserver exited: "+err.Error())
				time.Sleep(10 * time.Second)
			}
		}()
	}
}

func jsonStatus(view *View) ([]byte, error) {
	if view == nil {
		view = &View{Services: servicemap{}, VIPs: map[netip.Addr]state{}, BGP: map[string]bgp.Status{}}
	}

	return json.Marshal(struct {
		At         time.Time             `json:"at"`
		Generation uint64                `json:"generation"`
		Summary    Summary               `json:"summary"`
		Services   servicemap            `json:"services"`
		BGP        map[string]bgp.Status `json:"bgp"`
		VIP        []vipstats            `json:"vip"`
		RIB        []netip.Addr          `json:"rib"`
		Logging    LogStats              `json:"logging"`
	}{
		At:         view.At,
		Generation: view.Generation,
		Summary:    view.Summary,
		Services:   view.Services,
		BGP:        view.BGP,
		VIP:        vipStatus(view.Services, view.VIPs, view.At),
		RIB:        view.RIB,
		Logging:    view.LogStats,
	})
}

/**********************************************************************/
// notifications
/**********************************************************************/

func ms(s mon.Service) Service {
	return Service{Address: s.Address, Port: s.Port, Protocol: Protocol(s.Protocol)}
}

func md(d mon.Destination) Destination {
	return Destination{Address: d.Address, Port: d.Port}
}

// interface method called by mon when a destination's health status transitions up or down
func (m *Manager) Notify(instance mon.Instance, state bool) {
	text := fmt.Sprintf("Backend %s for service %s went %s", md(instance.Destination), ms(instance.Service), upDown(state))
	m.Logs.Alert(5, "healthcheck", "state", notifyLog(instance, state), text)
}

// interface method called by mon every time a round of checks for a service on a destination is completed
func (m *Manager) Result(instance mon.Instance, state bool, diagnostic string) {
	//m.Logs.Event(7, "healthcheck", "state", resultLog(instance, state, diagnostic))
	m.Logs.State("healthcheck", "state", resultLog(instance, state, diagnostic))
}

func (m *Manager) Check(instance mon.Instance, check string, round uint64, state bool, diagnostic string) {
	entry := checkLog(instance, state, diagnostic, check, round)
	if m.NAT != nil {
		nat, _ := m.NAT(instance.Service.Address, instance.Destination.Address)
		entry["destination.nat.ip"] = nat
	}
	m.Logs.Event(7, "healthcheck", "check", entry)
}

func notifyLog(instance mon.Instance, state bool) map[string]any {
	// https://www.elastic.co/guide/en/ecs/current/ecs-base.html
	// https://github.com/elastic/ecs/blob/main/generated/csv/fields.csv

	s := Service{Address: instance.Service.Address, Port: instance.Service.Port, Protocol: Protocol(instance.Service.Protocol)}
	d := Destination{Address: instance.Destination.Address, Port: instance.Destination.Port}

	return map[string]any{
		"service.state":       upDown(state),
		"service.ip":          s.Address.String(),
		"service.port":        instance.Service.Port,
		"service.protocol":    s.Protocol.String(),
		"service.address":     s.String(),
		"destination.ip":      d.Address.String(),
		"destination.port":    d.Port,
		"destination.address": d.String(),
	}
}

func resultLog(instance mon.Instance, status bool, diagnostic string) map[string]any {
	r := notifyLog(instance, status)
	r["diagnostic"] = diagnostic
	return r
}

func checkLog(instance mon.Instance, status bool, diagnostic string, check string, round uint64) map[string]any {
	r := resultLog(instance, status, diagnostic)
	r["check"] = check
	r["round"] = round
	return r
}
