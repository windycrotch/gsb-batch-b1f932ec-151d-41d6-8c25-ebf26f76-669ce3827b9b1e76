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
	"fmt"
	"hash/fnv"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/davidcoles/bgp"
	"github.com/davidcoles/cue"
)

// ServiceDirector is the source of truth for service/destination health
// state. In production this wraps a *cue.Director; tests can supply a
// deterministic fake.
type ServiceDirector interface {
	Status() []cue.Service
	Configure([]cue.Service) error
	Notifications() <-chan bool
}

// Advertiser is the sink for the set of VIPs which should be advertised
// (the BGP RIB). In production this wraps a *bgp.Pool; tests can supply
// a fake which records what has been announced.
type Advertiser interface {
	RIB([]netip.Addr)
	Status() map[string]bgp.Status
	Configure(map[string]bgp.Parameters)
	Close()
}

// View is an immutable snapshot of everything the console and the
// Prometheus endpoint need in order to render a single, internally
// consistent picture of the load balancer. A View is never modified
// after it has been published; readers take one pointer and use it for
// the whole of a request.
//
// The same View is used by both endpoints, so they cannot disagree
// about which services are up or which VIPs are advertised.
type View struct {
	At         time.Time             `json:"at"`
	Generation uint64                `json:"generation"`
	Summary    Summary               `json:"summary"`
	Services   servicemap            `json:"services"`
	VIPs       map[netip.Addr]state  `json:"-"`
	RIB        []netip.Addr          `json:"rib"`
	BGP        map[string]bgp.Status `json:"bgp"`
	LogStats   LogStats              `json:"logging"`
	Config     *Config               `json:"-"`

	// JSON/rendered representations are derived purely from the
	// immutable fields above, so they can be computed once and reused by
	// every concurrent reader of the same snapshot. This keeps the cost
	// of a status request independent of how large the configuration is
	// once a view has been published.
	jsonOnce  sync.Once
	jsonBytes []byte
	jsonErr   error

	promOnce  sync.Once
	promText  string
	promBytes []byte
	promName  string
}

// JSON returns the serialised status document for this view (with a
// trailing newline). The result is cached; concurrent callers wait for
// the first marshaller and then share the same immutable byte slice.
func (v *View) JSON() ([]byte, error) {
	v.jsonOnce.Do(func() {
		v.jsonBytes, v.jsonErr = jsonStatus(v)
		if v.jsonErr == nil {
			v.jsonBytes = append(v.jsonBytes, 0x0a)
		}
	})
	return v.jsonBytes, v.jsonErr
}

// PrometheusText returns the complete vc5_* metric block for this view
// (including the trailing newline), cached. Building it once per
// published snapshot keeps per-request cost to a slice copy.
func (v *View) PrometheusText(prefix string) string {
	v.initProm(prefix)
	return v.promText
}

// PrometheusBytes returns the same content as PrometheusText but as a
// byte slice shared between requests, avoiding a per-request allocation
// and copy of a potentially large metrics document.
func (v *View) PrometheusBytes(prefix string) []byte {
	v.initProm(prefix)
	return v.promBytes
}

func (v *View) initProm(prefix string) {
	v.promOnce.Do(func() {
		v.promName = prefix
		v.promText = strings.Join(Prometheus(prefix, v), "\n") + "\n"
		v.promBytes = []byte(v.promText)
	})
}

func (v *View) VIPState(a netip.Addr) (state, bool) {
	if v == nil {
		return state{}, false
	}
	s, ok := v.VIPs[a]
	return s, ok
}

/**********************************************************************/
// VIP state computation
/**********************************************************************/

// serviceHealth derives a service's availability from its backends.
// Both the console rows and the advertisement decision are derived from
// this single function, so they cannot disagree.
func serviceHealth(s cue.Service) (available uint8, up bool) {
	for _, d := range s.Destinations {
		if d.HealthyWeight() > 0 {
			available++
		}
	}
	return available, available >= s.Required
}

// vipAvailability returns, for every VIP mentioned in the director
// status, whether *all* services sharing that address satisfy the
// availability condition (available >= required). This is the single
// condition which permits a VIP to be advertised.
func vipAvailability(services []cue.Service) map[netip.Addr]bool {
	out := map[netip.Addr]bool{}
	seen := map[netip.Addr]bool{}

	for _, s := range services {
		_, up := serviceHealth(s)
		if seen[s.Address] {
			out[s.Address] = out[s.Address] && up
		} else {
			seen[s.Address] = true
			out[s.Address] = up
		}
	}

	return out
}

// buildVipStates advances the advertised/available state machine for
// every VIP. The rules are deliberately asymmetric:
//
//   - a VIP is only advertised ("up") once it is available, the
//     advertisement delay (maturity) has elapsed since it became
//     available, and the learn timer has expired;
//   - an advertised VIP is withdrawn immediately when it stops being
//     available - there is no down-maturity delay, so a withdrawn VIP
//     can never be observed as up.
func buildVipStates(services []cue.Service, prev map[netip.Addr]state, initialised bool, maturity time.Duration, now time.Time) (map[netip.Addr]state, []netip.Addr) {
	avail := vipAvailability(services)
	out := make(map[netip.Addr]state, len(avail))

	for vip, a := range avail {
		p, seen := prev[vip]

		s := p
		if !seen || s.changed.IsZero() {
			s.changed = now
		}

		// Record the moment availability changed; this starts the
		// maturity clock for advertisements.
		if !seen || p.avail != a {
			s.changed = now
		}

		if a {
			s.avail = true
			if !s.up && initialised && now.Sub(s.changed) >= maturity {
				s.up = true
				s.time = now
			}
		} else {
			s.avail = false
			if s.up {
				s.up = false
				s.time = now
			}
		}

		out[vip] = s
	}

	rib := make([]netip.Addr, 0, len(out))
	for v, s := range out {
		if s.up {
			rib = append(rib, v)
		}
	}
	sort.Slice(rib, func(i, j int) bool { return rib[i].Compare(rib[j]) < 0 })

	return out, rib
}

func ribEqual(a, b []netip.Addr) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

/**********************************************************************/
// service map construction
/**********************************************************************/

// buildServicemap renders the console/Prometheus view of services from
// a single director status snapshot plus the most recently collected
// statistics. It never consults the data plane itself, so it can be
// called on every health change without incurring an RPC per service.
func buildServicemap(config *Config, services []cue.Service, rates map[Instance]Stats, now time.Time) (servicemap, uint32) {

	var current uint32
	status := servicemap{}

	for _, svc := range services {
		cnf, _ := config.Services[Service{Address: svc.Address, Port: svc.Port, Protocol: Protocol(svc.Protocol)}]

		var sum Stats
		available, up := serviceHealth(svc)

		serv := serv{
			Name:        cnf.Name,
			Description: cnf.Description,
			Address:     svc.Address,
			Port:        svc.Port,
			Protocol:    protocol(svc.Protocol),
			Required:    svc.Required,
			Available:   available,
			Up:          up,
			For:         forSeconds(now, svc.When),
			Sticky:      svc.Sticky,
			Scheduler:   svc.Scheduler,
		}

		for _, dst := range svc.Destinations {
			key := instance(svc, dst)
			stat := rates[key]

			sum.add(stat)

			serv.Destinations = append(serv.Destinations, dest{
				Address:    dst.Address,
				Port:       dst.Port,
				Disabled:   dst.Disabled,
				Up:         dst.Status.OK,
				For:        forSeconds(now, dst.Status.When),
				Took:       uint64(dst.Status.Took / time.Millisecond),
				Diagnostic: dst.Status.Diagnostic,
				Weight:     dst.Weight,
				Stats:      stat,
				MAC:        stat.MAC,
			})

			current += stat.Current
		}

		serv.Stats = sum

		sort.SliceStable(serv.Destinations, func(i, j int) bool {
			return serv.Destinations[i].Address.Compare(serv.Destinations[j].Address) < 0
		})

		status[svc.Address] = append(status[svc.Address], serv)
	}

	return status, current
}

func forSeconds(now, then time.Time) uint64 {
	if then.IsZero() || now.Before(then) {
		return 0
	}
	return uint64(now.Sub(then) / time.Second)
}

/**********************************************************************/
// manifests and change detection
/**********************************************************************/

func manifestsFor(services []cue.Service, config *Config) []Manifest {
	out := make([]Manifest, 0, len(services))

	for _, s := range services {
		key := Service{Address: s.Address, Port: s.Port, Protocol: Protocol(s.Protocol)}
		if service, ok := config.Services[key]; ok {
			out = append(out, toManifest(s, service))
		}
	}

	sort.SliceStable(out, func(i, j int) bool {
		a := Service{Address: out[i].Address, Port: out[i].Port, Protocol: out[i].Protocol}
		b := Service{Address: out[j].Address, Port: out[j].Port, Protocol: out[j].Protocol}
		return a.String() < b.String()
	})

	return out
}

// manifestDigest produces a stable fingerprint of the desired data
// plane configuration so that health flips which do not alter the
// manifest do not cause needless reconfiguration.
func manifestDigest(manifests []Manifest) uint64 {
	h := fnv.New64a()

	for _, m := range manifests {
		fmt.Fprintf(h, "%s|%d|%d|%t|%s|%d|%t|%s|%d|%t\n",
			m.Address, m.Port, m.Protocol, m.Sticky, m.Scheduler, m.Persist, m.Reset,
			m.TunnelType, m.TunnelPort, m.TunnelEncapNoChecksum)

		dst := make([]cue.Destination, len(m.Destinations))
		copy(dst, m.Destinations)
		sort.SliceStable(dst, func(i, j int) bool {
			if c := dst[i].Address.Compare(dst[j].Address); c != 0 {
				return c < 0
			}
			return dst[i].Port < dst[j].Port
		})

		for _, d := range dst {
			fmt.Fprintf(h, " %s:%d:%d:%d:%t\n", d.Address, d.Port, d.Weight, d.HealthyWeight(), d.Disabled)
		}
	}

	return h.Sum64()
}

/**********************************************************************/
// no-op advertiser
/**********************************************************************/

type noAdvertising struct{}

func (noAdvertising) RIB([]netip.Addr)                    {}
func (noAdvertising) Status() map[string]bgp.Status       { return nil }
func (noAdvertising) Configure(map[string]bgp.Parameters) {}
func (noAdvertising) Close()                              {}
