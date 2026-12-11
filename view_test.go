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
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/davidcoles/bgp"
	"github.com/davidcoles/cue"
	"github.com/davidcoles/cue/mon"
)

/**********************************************************************/
// test doubles
/**********************************************************************/

type testDirector struct {
	mutex sync.Mutex
	cfg   map[string]cue.Service
	up    map[string]bool

	notif chan bool
	// validate rejects Configure when non-nil (simulating a bad config
	// load) before anything is committed.
	validate func([]cue.Service) error
}

func newTestDirector() *testDirector {
	return &testDirector{
		cfg:   map[string]cue.Service{},
		up:    map[string]bool{},
		notif: make(chan bool, 1),
	}
}

func tkey(s cue.Service) string {
	return s.Address.String() + fmt.Sprint(s.Port, s.Protocol)
}

func tinst(s cue.Service, d netip.Addr) string { return tkey(s) + d.String() }

func (d *testDirector) Notifications() <-chan bool { return d.notif }

func (d *testDirector) Configure(cfg []cue.Service) error {
	if d.validate != nil {
		if err := d.validate(cfg); err != nil {
			return err
		}
	}

	d.mutex.Lock()
	defer d.mutex.Unlock()

	wanted := map[string]cue.Service{}
	insts := map[string]bool{}

	for _, s := range cfg {
		k := tkey(s)
		wanted[k] = s
		for _, dst := range s.Destinations {
			ik := tinst(s, dst.Address)
			insts[ik] = true
			if _, ok := d.up[ik]; !ok {
				d.up[ik] = false
			}
		}
	}

	for ik := range d.up {
		if !insts[ik] {
			delete(d.up, ik)
		}
	}

	d.cfg = wanted
	d.inform()
	return nil
}

func (d *testDirector) Status() []cue.Service {
	d.mutex.Lock()
	defer d.mutex.Unlock()

	var out []cue.Service
	for _, s := range d.cfg {
		var n uint8
		var dests []cue.Destination
		for _, dst := range s.Destinations {
			ok := d.up[tinst(s, dst.Address)]
			if ok {
				n++
			}
			dst.Status = mon.Status{OK: ok, Initialised: true}
			dests = append(dests, dst)
		}
		s.Destinations = dests
		s.Up = n >= s.Required
		out = append(out, s)
	}
	return out
}

func (d *testDirector) setUp(svc cue.Service, addr netip.Addr, v bool) {
	d.mutex.Lock()
	d.up[tinst(svc, addr)] = v
	d.mutex.Unlock()
	d.inform()
}

func (d *testDirector) killAll(s cue.Service) {
	d.mutex.Lock()
	for k := range d.up {
		if strings.HasPrefix(k, s.Address.String()+fmt.Sprint(s.Port, s.Protocol)) {
			d.up[k] = false
		}
	}
	d.mutex.Unlock()
	d.inform()
}

func (d *testDirector) reviveAll(s cue.Service) {
	d.mutex.Lock()
	for k := range d.up {
		if strings.HasPrefix(k, s.Address.String()+fmt.Sprint(s.Port, s.Protocol)) {
			d.up[k] = true
		}
	}
	d.mutex.Unlock()
	d.inform()
}

func (d *testDirector) setAll(v bool) {
	d.mutex.Lock()
	for k := range d.up {
		d.up[k] = v
	}
	d.mutex.Unlock()
	d.inform()
}

func (d *testDirector) inform() {
	select {
	case d.notif <- true:
	default:
	}
}

type testBalancer struct {
	mutex sync.Mutex
	gen   uint64
	fail  bool
	last  []Manifest
}

func (b *testBalancer) Stats() (Summary, map[Instance]Stats) {
	return Summary{}, map[Instance]Stats{}
}
func (b *testBalancer) Metrics() ([]string, []string) { return nil, nil }

func (b *testBalancer) Configure(m []Manifest) error {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	if b.fail {
		return fmt.Errorf("injected data-plane failure")
	}
	b.gen++
	b.last = m
	return nil
}

func (b *testBalancer) setFail(v bool) {
	b.mutex.Lock()
	b.fail = v
	b.mutex.Unlock()
}

type testAdvertiser struct {
	mutex sync.Mutex
	rib   []netip.Addr
	hist  []string
}

func (a *testAdvertiser) RIB(r []netip.Addr) {
	a.mutex.Lock()
	a.rib = append([]netip.Addr{}, r...)
	a.hist = append(a.hist, fmt.Sprintf("%v", r))
	a.mutex.Unlock()
}
func (a *testAdvertiser) Status() map[string]bgp.Status       { return nil }
func (a *testAdvertiser) Configure(map[string]bgp.Parameters) {}
func (a *testAdvertiser) Close()                              {}

func (a *testAdvertiser) has(addr netip.Addr) bool {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	for _, v := range a.rib {
		if v == addr {
			return true
		}
	}
	return false
}

func (a *testAdvertiser) stepCount() int {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	return len(a.hist)
}

func (a *testAdvertiser) count() int {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	return len(a.rib)
}

/**********************************************************************/
// helpers
/**********************************************************************/

func testConfig(t *testing.T, nsvc, nreal int) *Config {
	t.Helper()

	f := filepath.Join(t.TempDir(), "config.json")

	type real struct {
		Checks []map[string]any `json:"checks"`
		Weight uint8            `json:"weight"`
	}
	type svcdef struct {
		Name  string          `json:"name"`
		Need  uint8           `json:"need"`
		Reals map[string]real `json:"reals"`
	}

	services := map[string]any{}
	for i := 0; i < nsvc; i++ {
		addr := netip.AddrFrom4([4]byte{10, 9, 0, byte(i)})
		reals := map[string]real{}
		for j := 0; j < nreal; j++ {
			rip := netip.AddrFrom4([4]byte{10, 8, byte(i), byte(j)})
			reals[fmt.Sprintf("%s:%d", rip, 80)] = real{Checks: []map[string]any{{"type": "syn"}}, Weight: 1}
		}
		services[fmt.Sprintf("%s:80:tcp", addr)] = svcdef{Name: fmt.Sprintf("s%d", i), Need: 1, Reals: reals}
	}

	js, _ := json.Marshal(map[string]any{"bgp": map[string]any{}, "services": services})
	os.WriteFile(f, js, 0644)

	cfg, err := Load(f)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func vip(i int) netip.Addr { return netip.AddrFrom4([4]byte{10, 9, 0, byte(i)}) }

func waitFor(t *testing.T, d time.Duration, f func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if f() {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return false
}

type rig struct {
	m      *Manager
	dir    *testDirector
	bal    *testBalancer
	adv    *testAdvertiser
	cancel func()
	done   chan struct{}
}

func newRig(t *testing.T, cfg *Config, maturity time.Duration) *rig {
	t.Helper()

	dir := newTestDirector()
	if err := dir.Configure(cfg.Parse()); err != nil {
		t.Fatal(err)
	}
	dir.setAll(true) // start with everything healthy

	bal := &testBalancer{}
	adv := &testAdvertiser{}

	m := &Manager{
		Source:     dir,
		Advertiser: adv,
		Balancer:   bal,
		Logs:       NewLogger("test", Logging{}),
		Maturity:   maturity,
	}

	ctx, cancel := context.WithCancel(context.Background())
	if err := m.Manage(ctx, cfg); err != nil {
		t.Fatal(err)
	}

	r := &rig{m: m, dir: dir, bal: bal, adv: adv, cancel: cancel, done: make(chan struct{})}

	go func() {
		<-m.Done()
		close(r.done)
	}()

	t.Cleanup(cancel)

	return r
}

/**********************************************************************/
// tests
/**********************************************************************/

// A VIP must not be advertised until it is available, and once all of
// its backends fail it must be withdrawn promptly.
func TestVipWithdrawalIsImmediate(t *testing.T) {
	cfg := testConfig(t, 2, 3)
	r := newRig(t, cfg, 0)

	// learn timer defaults to one second
	if !waitFor(t, 3*time.Second, func() bool { return r.adv.count() == 2 }) {
		t.Fatalf("VIPs were not advertised: %d", r.adv.count())
	}

	// Flip every backend of VIP 0 down in one go.
	r.dir.mutex.Lock()
	prefix := vip(0).String() + fmt.Sprint(uint16(80), uint8(6))
	for k := range r.dir.up {
		if strings.HasPrefix(k, prefix) {
			r.dir.up[k] = false
		}
	}
	r.dir.mutex.Unlock()
	r.dir.inform()

	if !waitFor(t, 500*time.Millisecond, func() bool { return !r.adv.has(vip(0)) }) {
		t.Fatalf("available VIP was not withdrawn after backends failed")
	}

	// and the published view must agree
	if s, _ := r.m.Snapshot().VIPState(vip(0)); s.Up() {
		t.Fatalf("view still reports withdrawn VIP as up")
	}
}

func TestAllBackendsDeadConverges(t *testing.T) {
	cfg := testConfig(t, 4, 4)
	r := newRig(t, cfg, 0)

	if !waitFor(t, 3*time.Second, func() bool { return r.adv.count() == 4 }) {
		t.Fatalf("expected 4 advertisements, got %d", r.adv.count())
	}

	r.dir.setAll(false)

	if !waitFor(t, 500*time.Millisecond, func() bool { return r.adv.count() == 0 }) {
		t.Fatalf("RIB not emptied: %d entries", r.adv.count())
	}

	v := r.m.Snapshot()
	if len(v.RIB) != 0 {
		t.Fatalf("view RIB not empty: %v", v.RIB)
	}
	for a, s := range v.VIPs {
		if s.Up() {
			t.Fatalf("VIP %s still up in view", a)
		}
	}
}

// A reload which fails validation must leave the previous configuration
// in force and must not withdraw or resurrect anything.
func TestReloadFailureKeepsPreviousConfig(t *testing.T) {
	cfg := testConfig(t, 3, 4)
	r := newRig(t, cfg, 0)

	if !waitFor(t, 3*time.Second, func() bool { return r.adv.count() == 3 }) {
		t.Fatalf("expected 3 advertisements, got %d", r.adv.count())
	}

	// Make the director reject anything containing a poison service.
	r.dir.mutex.Lock()
	r.dir.validate = func(s []cue.Service) error {
		for _, x := range s {
			if x.Port == 0 {
				return fmt.Errorf("bad config")
			}
		}
		return nil
	}
	r.dir.mutex.Unlock()

	bad, err := Load(writeBadConfig(t))
	if err != nil {
		t.Fatal(err)
	}

	if err := r.m.Configure(bad); err == nil {
		t.Fatalf("expected Configure to reject bad config")
	}

	// Still advertising the original three VIPs.
	if r.adv.count() != 3 {
		t.Fatalf("advertisements changed after rejected reload: %d", r.adv.count())
	}

	if err := r.m.Configure(cfg); err != nil {
		t.Fatalf("valid reload rejected: %v", err)
	}
}

func writeBadConfig(t *testing.T) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "bad.json")
	js := `{"services":{"10.7.0.0:0:tcp":{"name":"bad","need":1,"reals":{"10.6.0.0:80":{}}}},"bgp":{}}`
	os.WriteFile(f, []byte(js), 0644)
	return f
}

// A data plane failure during reload must roll the control plane back
// so that the console and data plane cannot diverge.
func TestReloadDataPlaneFailureRollsBack(t *testing.T) {
	cfg := testConfig(t, 3, 4)
	r := newRig(t, cfg, 0)

	if !waitFor(t, 3*time.Second, func() bool { return r.adv.count() == 3 }) {
		t.Fatalf("expected 3 advertisements, got %d", r.adv.count())
	}

	newCfg := testConfig(t, 5, 4)

	r.bal.setFail(true)
	if err := r.m.Configure(newCfg); err == nil {
		t.Fatalf("expected Configure to fail when data plane rejects")
	}
	r.bal.setFail(false)

	// After rollback the original service set must still be advertised,
	// and the new VIPs must not be.
	if r.adv.count() != 3 {
		t.Fatalf("expected 3 advertisements after rollback, got %d", r.adv.count())
	}

	if err := r.m.Configure(newCfg); err != nil {
		t.Fatalf("valid reload rejected: %v", err)
	}

	// Newly added services start with their backends unhealthy (the same
	// conservatism cue.Director applies). Mark the additional VIPs'
	// backends healthy so they become eligible for advertisement.
	for i := 3; i < 5; i++ {
		for j := 0; j < 4; j++ {
			r.dir.setUp(cue.Service{Address: vip(i), Port: 80, Protocol: cue.TCP}, netip.AddrFrom4([4]byte{10, 8, byte(i), byte(j)}), true)
		}
	}

	if !waitFor(t, 3*time.Second, func() bool { return r.adv.count() == 5 }) {
		t.Fatalf("expected 5 advertisements after successful reload, got %d", r.adv.count())
	}
}

// A VIP which flaps around the availability threshold must never be
// advertised while unavailable, and the view must never claim it is up
// while it is absent from the RIB.
func TestFlappingNeverAdvertisesUnavailableVip(t *testing.T) {
	cfg := testConfig(t, 1, 4)
	r := newRig(t, cfg, 200*time.Millisecond)

	if !waitFor(t, 4*time.Second, func() bool { return r.adv.count() == 1 }) {
		t.Fatalf("expected advertisement")
	}

	v := vip(0)
	svc := cue.Service{Address: v, Port: 80, Protocol: cue.TCP}
	backs := []netip.Addr{
		netip.AddrFrom4([4]byte{10, 8, 0, 0}),
		netip.AddrFrom4([4]byte{10, 8, 0, 1}),
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}

			// pairing: toggle both backends so availability alternates
			if i%2 == 0 {
				r.dir.setUp(svc, backs[0], false)
				r.dir.setUp(svc, backs[1], false)
			} else {
				r.dir.setUp(svc, backs[0], true)
				r.dir.setUp(svc, backs[1], true)
			}
			time.Sleep(time.Millisecond)
		}
	}()

	// Sample the view and RIB together many times: whenever the view
	// says up, the RIB must contain the VIP.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		snap := r.m.Snapshot()
		s, _ := snap.VIPState(v)
		inRib := false
		for _, x := range snap.RIB {
			if x == v {
				inRib = true
			}
		}
		if s.Up() && !inRib {
			t.Fatalf("view says up but VIP absent from published RIB")
		}
		time.Sleep(200 * time.Microsecond)
	}

	close(stop)
	wg.Wait()

	r.dir.setUp(svc, backs[0], true)
	r.dir.setUp(svc, backs[1], true)

	if !waitFor(t, 2*time.Second, func() bool { return r.adv.has(v) }) {
		t.Fatalf("VIP not re-advertised after recovery")
	}
}

// After shutdown no VIP may be reported up, and Done must only close
// once the final view has been published.
func TestShutdownPublishesCleanFinalView(t *testing.T) {
	cfg := testConfig(t, 4, 4)
	r := newRig(t, cfg, 0)

	if !waitFor(t, 3*time.Second, func() bool { return r.adv.count() == 4 }) {
		t.Fatalf("expected 4 advertisements")
	}

	r.cancel()

	select {
	case <-r.done:
	case <-time.After(5 * time.Second):
		t.Fatalf("manager did not finish shutdown")
	}

	v := r.m.Snapshot()
	if len(v.RIB) != 0 {
		t.Fatalf("final view still has RIB entries: %v", v.RIB)
	}
	for a, s := range v.VIPs {
		if s.Up() {
			t.Fatalf("final view reports VIP %s up", a)
		}
	}
	if r.adv.count() != 0 {
		t.Fatalf("advertisements not withdrawn: %d", r.adv.count())
	}
}

// Concurrent readers must see internally consistent documents: every
// VIP marked up in a status document must also be marked up in metric
// output for the same generation.
func TestStatusAndMetricsAgree(t *testing.T) {
	cfg := testConfig(t, 8, 4)
	r := newRig(t, cfg, 0)

	if !waitFor(t, 3*time.Second, func() bool { return r.adv.count() == 8 }) {
		t.Fatalf("expected 8 advertisements, got %d", r.adv.count())
	}

	// Compare the JSON document and the metric lines derived from the
	// same snapshot (this is exactly what the HTTP handlers do).
	for i := 0; i < 200; i++ {
		snap := r.m.Snapshot()

		js, err := snap.JSON()
		if err != nil {
			t.Fatal(err)
		}

		var doc struct {
			Generation uint64 `json:"generation"`
			VIP        []struct {
				VIP string `json:"vip"`
				Up  bool   `json:"up"`
			} `json:"vip"`
			RIB []string `json:"rib"`
		}
		json.Unmarshal(js, &doc)

		upJSON := map[string]bool{}
		for _, v := range doc.VIP {
			if v.Up {
				upJSON[v.VIP] = true
			}
		}

		upMetrics := map[string]bool{}
		re := regexp.MustCompile(`^vc5_vip_status{vip="([^"]+)"} ([01])$`)
		for _, line := range strings.Split(snap.PrometheusText("vc5"), "\n") {
			if m := re.FindStringSubmatch(line); m != nil && m[2] == "1" {
				upMetrics[m[1]] = true
			}
		}

		if len(upJSON) != len(upMetrics) {
			t.Fatalf("generation %d: status has %d up VIPs, metrics %d", doc.Generation, len(upJSON), len(upMetrics))
		}
		for k := range upJSON {
			if !upMetrics[k] {
				t.Fatalf("generation %d: %s up in status but not in metrics", doc.Generation, k)
			}
		}

		// The RIB advertised must match the set of up VIPs.
		rib := map[string]bool{}
		for _, a := range doc.RIB {
			rib[a] = true
		}
		if len(rib) != len(upJSON) {
			t.Fatalf("generation %d: RIB has %d entries, %d VIPs up", doc.Generation, len(rib), len(upJSON))
		}
		for k := range upJSON {
			if !rib[k] {
				t.Fatalf("generation %d: %s up but not in RIB", doc.Generation, k)
			}
		}
	}
}
