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

package main

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/davidcoles/bgp"
	"github.com/davidcoles/cue"
	"github.com/davidcoles/cue/mon"
	"vc5"
)

/**********************************************************************/
// A deterministic, scriptable health director. It replaces cue.Director
// in acceptance tests so that health flaps can be driven at exactly the
// rate the scenario requires without waiting for real probes.
/**********************************************************************/

type fakeDirector struct {
	mutex   sync.Mutex
	cfg     map[serviceKey]cue.Service
	state   map[instanceKey]bool
	when    map[instanceKey]time.Time
	whenS   map[serviceKey]time.Time
	upState map[serviceKey]bool
	die     chan bool
	notif   chan bool
}

type serviceKey struct {
	addr  netip.Addr
	port  uint16
	proto uint8
}

type instanceKey struct {
	svc serviceKey
	dst netip.Addr
	prt uint16
}

func newFakeDirector() *fakeDirector {
	return &fakeDirector{
		cfg:     map[serviceKey]cue.Service{},
		state:   map[instanceKey]bool{},
		when:    map[instanceKey]time.Time{},
		whenS:   map[serviceKey]time.Time{},
		upState: map[serviceKey]bool{},
		die:     make(chan bool, 1),
		notif:   make(chan bool, 1),
	}
}

func skey(s cue.Service) serviceKey {
	return serviceKey{addr: s.Address, port: s.Port, proto: s.Protocol}
}

func ikey(i mon.Instance) instanceKey {
	return instanceKey{
		svc: serviceKey{addr: i.Service.Address, port: i.Service.Port, proto: i.Service.Protocol},
		dst: i.Destination.Address,
		prt: i.Destination.Port,
	}
}

func (d *fakeDirector) Notifications() <-chan bool { return d.notif }

func (d *fakeDirector) Configure(cfg []cue.Service) error {
	d.mutex.Lock()
	defer d.mutex.Unlock()

	wanted := map[serviceKey]cue.Service{}
	wantedInst := map[instanceKey]bool{}

	for _, s := range cfg {
		if s.Port == 0 {
			return errors.New("Service port cannot be 0")
		}
		if s.Protocol != cue.TCP && s.Protocol != cue.UDP {
			return errors.New("Only TCP and UDP protocols supported")
		}
		for _, dst := range s.Destinations {
			if dst.Port == 0 {
				return errors.New("Destination port cannot be 0")
			}
		}

		k := skey(s)

		// New reals start unavailable (the same conservatism as
		// cue.Director) so that a reload cannot cause a transient
		// advertisement of an unchecked backend.
		init := false

		s2 := s
		s2.Destinations = nil

		for _, dst := range s.Destinations {
			ik := instanceKey{svc: k, dst: dst.Address, prt: dst.Port}
			wantedInst[ik] = true
			if _, ok := d.state[ik]; !ok {
				d.state[ik] = init
				d.when[ik] = time.Now()
			}
			s2.Destinations = append(s2.Destinations, dst)
		}

		wanted[k] = s2
	}

	for ik := range d.state {
		if !wantedInst[ik] {
			delete(d.state, ik)
			delete(d.when, ik)
		}
	}

	d.cfg = wanted
	d.inform()
	return nil
}

func (d *fakeDirector) Status() []cue.Service {
	d.mutex.Lock()
	defer d.mutex.Unlock()

	var out []cue.Service

	for k, base := range d.cfg {
		var available uint8

		s := base
		s.Destinations = nil

		for _, dst := range base.Destinations {
			ik := instanceKey{svc: k, dst: dst.Address, prt: dst.Port}
			ok := d.state[ik]

			status := mon.Status{OK: ok, When: d.when[ik], Initialised: true}
			if ok {
				available++
				status.Diagnostic = "OK"
			} else {
				status.Diagnostic = "unhealthy"
			}

			d2 := dst
			d2.Status = status
			s.Destinations = append(s.Destinations, d2)
		}

		up := available >= s.Required

		if prev, ok := d.upState[k]; ok {
			if prev != up {
				d.whenS[k] = time.Now()
				d.upState[k] = up
			}
		} else {
			d.whenS[k] = time.Now()
			d.upState[k] = up
		}
		s.Up = up
		s.When = d.whenS[k]

		out = append(out, s)
	}

	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if c := a.Address.Compare(b.Address); c != 0 {
			return c < 0
		}
		if a.Port != b.Port {
			return a.Port < b.Port
		}
		return a.Protocol < b.Protocol
	})

	return out
}

// Flap changes the health of a single backend and notifies.
func (d *fakeDirector) Flip(svc cue.Service, dst netip.Addr, up bool) {
	d.mutex.Lock()
	k := skey(svc)
	ik := instanceKey{svc: k, dst: dst, prt: svc.Port}
	if was, ok := d.state[ik]; ok && was != up {
		d.state[ik] = up
		d.when[ik] = time.Now()
	}
	d.mutex.Unlock()
	d.inform()
}

// SetAll sets every backend health value in bulk and notifies once.
func (d *fakeDirector) SetAll(up bool) {
	d.mutex.Lock()
	now := time.Now()
	for ik, was := range d.state {
		if was != up {
			d.state[ik] = up
			d.when[ik] = now
		}
	}
	d.mutex.Unlock()
	d.inform()
}

func (d *fakeDirector) inform() {
	select {
	case d.notif <- true:
	default:
	}
}

/**********************************************************************/
// gateBalancer: wraps a Balancer, counts Configure calls and can be
// told to fail.
/**********************************************************************/

type gateBalancer struct {
	inner    vc5.Balancer
	mu       sync.Mutex
	fail     bool
	failNext bool
	calls    atomic.Uint64
	last     []vc5.Manifest
}

func (g *gateBalancer) Stats() (vc5.Summary, map[vc5.Instance]vc5.Stats) { return g.inner.Stats() }
func (g *gateBalancer) Metrics() ([]string, []string)                    { return g.inner.Metrics() }

func (g *gateBalancer) Configure(m []vc5.Manifest) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.calls.Add(1)

	if g.fail || g.failNext {
		g.failNext = false
		return errors.New("injected data-plane failure")
	}

	g.last = append([]vc5.Manifest(nil), m...)
	return g.inner.Configure(m)
}

func (g *gateBalancer) setFail(v bool) {
	g.mu.Lock()
	g.fail = v
	g.mu.Unlock()
}

// countingBalancer: a trivial Balancer that returns synthetic stats.
type countingBalancer struct {
	mu    sync.Mutex
	gen   uint64
	bytes atomic.Uint64
}

func (c *countingBalancer) Stats() (vc5.Summary, map[vc5.Instance]vc5.Stats) {
	var m vc5.Summary
	n := c.bytes.Add(1000)
	m.IngressOctets = n
	return m, map[vc5.Instance]vc5.Stats{}
}

func (c *countingBalancer) Metrics() ([]string, []string) {
	return []string{"probe_gauge"}, []string{`probe_gauge 1`}
}

func (c *countingBalancer) Configure(m []vc5.Manifest) error {
	c.mu.Lock()
	c.gen++
	c.mu.Unlock()
	return nil
}

/**********************************************************************/
// recordingAdvertiser: captures the sequence of RIB updates.
/**********************************************************************/

type recordingAdvertiser struct {
	mu    sync.Mutex
	last  []netip.Addr
	seq   [][]netip.Addr
	peakN atomic.Int64
}

func (r *recordingAdvertiser) RIB(rib []netip.Addr) {
	r.mu.Lock()
	cp := append([]netip.Addr{}, rib...)
	r.last = cp
	r.seq = append(r.seq, cp)
	if int64(len(cp)) > r.peakN.Load() {
		r.peakN.Store(int64(len(cp)))
	}
	r.mu.Unlock()
}

func (r *recordingAdvertiser) peak() int { return int(r.peakN.Load()) }

func (r *recordingAdvertiser) Status() map[string]bgp.Status       { return map[string]bgp.Status{} }
func (r *recordingAdvertiser) Configure(map[string]bgp.Parameters) {}
func (r *recordingAdvertiser) Close()                              {}

/**********************************************************************/
// config helpers
/**********************************************************************/

func mustConfig(path string) *vc5.Config {
	c, err := vc5.Load(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load %s: %v\n", path, err)
		os.Exit(2)
	}
	return c
}
