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
	"net/netip"
	"sort"
	"time"

	"github.com/davidcoles/cue"
)

type servicemap map[netip.Addr][]serv

type serv struct {
	Name         string     `json:"name,omitempty"`
	Description  string     `json:"description"`
	Address      netip.Addr `json:"address"`
	Port         uint16     `json:"port"`
	Protocol     protocol   `json:"protocol"`
	Required     uint8      `json:"required"`
	Available    uint8      `json:"available"`
	Stats        Stats      `json:"stats"`
	Destinations []dest     `json:"destinations,omitempty"`
	Up           bool       `json:"up"`
	For          uint64     `json:"for"`
	Last         uint64     `json:"last"`
	Sticky       bool       `json:"sticky"`
	Scheduler    string     `json:"scheduler"`
}

type dest struct {
	Address    netip.Addr `json:"address"`
	Port       uint16     `json:"port"`
	Stats      Stats      `json:"stats"`
	Weight     uint8      `json:"weight"`
	Disabled   bool       `json:"disabled"`
	Up         bool       `json:"up"`
	For        uint64     `json:"for"`
	Took       uint64     `json:"took"`
	When       uint64     `json:"when"`
	Last       uint64     `json:"last"`
	Diagnostic string     `json:"diagnostic"`
	MAC        string     `json:"mac"`
}

// state is the (immutable once published) state of a VIP. There are
// two distinct notions which the console and Prometheus output must
// never conflate:
//
//   - available: every service sharing the VIP satisfies its
//     availability condition (available >= required) according to the
//     health checker. This is the condition which permits advertisement.
//
//   - up: the VIP is actually being advertised (present in the BGP
//     RIB). It can only be true when the VIP is available, the data
//     plane has accepted the corresponding configuration and the
//     advertisement maturity delay (if any) has elapsed. When the VIP
//     stops being available this is cleared immediately (there is no
//     down-maturity delay), so a withdrawn VIP can never be reported
//     as up.
type state struct {
	up      bool      // currently advertised in the BGP RIB
	avail   bool      // meets the service availability condition
	time    time.Time // when "up" last changed
	changed time.Time // when "avail" last changed
}

func (s *state) Up() bool        { return s.up }
func (s *state) Time() time.Time { return s.time }

func (s *state) Available() bool           { return s.avail }
func (s *state) AvailableSince() time.Time { return s.changed }
func (s *state) transition(up, avail bool, now time.Time) state {
	out := *s
	if out.avail != avail {
		out.changed = now
	}
	// If we have no record at all then both timers start now.
	if out.changed.IsZero() {
		out.changed = now
	}
	if out.up != up {
		out.time = now
	}
	if out.time.IsZero() {
		out.time = now
	}
	out.up = up
	out.avail = avail
	return out
}

type Stats struct {
	IngressOctets  uint64 `json:"ingress_octets"`
	IngressPackets uint64 `json:"ingress_packets"`
	EgressOctets   uint64 `json:"egress_octets"`
	EgressPackets  uint64 `json:"egress_packets"`
	Flows          uint64 `json:"flows"`
	Current        uint32 `json:"current"`

	IngressOctetsPerSecond  uint64 `json:"ingress_octets_per_second"`
	IngressPacketsPerSecond uint64 `json:"ingress_packets_per_second"`
	EgressOctetsPerSecond   uint64 `json:"egress_octets_per_second"`
	EgressPacketsPerSecond  uint64 `json:"egress_packets_per_second"`
	FlowsPerSecond          uint64 `json:"flows_per_second"`
	time                    time.Time
	MAC                     string `json:"mac,omitempty"`
}

type Summary struct {
	Uptime  uint64 `json:"uptime"`
	Latency uint64 `json:"latency_ns"`
	Current uint32 `json:"current"`

	Dropped            uint64 `json:"dropped"`
	DroppedPerSecond   uint64 `json:"dropped_per_second"`
	Blocked            uint64 `json:"blocked"`
	BlockedPerSecond   uint64 `json:"blocked_per_second"`
	NotQueued          uint64 `json:"notqueued"`
	NotQueuedPerSecond uint64 `json:"notqueued_per_second"`
	TooBig             uint64 `json:"toobig"`
	TooBigPerSecond    uint64 `json:"toobig_per_second"`

	IngressOctets           uint64 `json:"ingress_octets"`
	IngressOctetsPerSecond  uint64 `json:"ingress_octets_per_second"`
	IngressPackets          uint64 `json:"ingress_packets"`
	IngressPacketsPerSecond uint64 `json:"ingress_packets_per_second"`
	Flows                   uint64 `json:"flows"`
	FlowsPerSecond          uint64 `json:"flows_per_second"`
	EgressOctets            uint64 `json:"egress_octets"`
	EgressOctetsPerSecond   uint64 `json:"egress_octets_per_second"`
	EgressPackets           uint64 `json:"egress_packets"`
	EgressPacketsPerSecond  uint64 `json:"egress_packets_per_second"`

	DSR bool `json:"dsr"`
	VC5 bool `json:"vc5"`

	time time.Time
}

func (s *Stats) add(x Stats) {
	s.IngressOctets += x.IngressOctets
	s.IngressPackets += x.IngressPackets
	s.Flows += x.Flows
	s.Current += x.Current
	s.IngressOctetsPerSecond += x.IngressOctetsPerSecond
	s.IngressPacketsPerSecond += x.IngressPacketsPerSecond
	s.FlowsPerSecond += x.FlowsPerSecond

	s.EgressOctets += x.EgressOctets
	s.EgressPackets += x.EgressPackets
	s.EgressOctetsPerSecond += x.EgressOctetsPerSecond
	s.EgressPacketsPerSecond += x.EgressPacketsPerSecond

}

type vipstats struct {
	VIP          netip.Addr `json:"vip"`
	Up           bool       `json:"up"`
	Available    bool       `json:"available"`
	Stats        Stats      `json:"stats"`
	For          uint64     `json:"for"`
	AvailableFor uint64     `json:"available_for"`
}

func vipStatus(in servicemap, state map[netip.Addr]state, now time.Time) (out []vipstats) {
	if now.IsZero() {
		now = time.Now()
	}

	// Iterate over the union of VIPs known to the servicemap and the
	// VIP state machine so that a VIP which has just been removed (and
	// is therefore no longer advertised) is still rendered from the
	// same snapshot rather than vanishing mid-request.
	for vip, list := range in {
		var stats Stats
		for _, s := range list {
			stats.add(s.Stats)
		}

		r := state[vip]
		if r.changed.IsZero() {
			r.changed = now
		}
		if r.time.IsZero() {
			r.time = now
		}

		out = append(out, vipstats{
			VIP:          vip,
			Up:           r.up,
			Available:    r.avail,
			Stats:        stats,
			For:          durationSeconds(now, r.time),
			AvailableFor: durationSeconds(now, r.changed),
		})
	}

	for vip, r := range state {
		if _, ok := in[vip]; ok {
			continue
		}
		if r.time.IsZero() {
			r.time = now
		}
		out = append(out, vipstats{
			VIP:          vip,
			Up:           r.up,
			Available:    r.avail,
			For:          durationSeconds(now, r.time),
			AvailableFor: durationSeconds(now, r.changed),
		})
	}

	sort.SliceStable(out, func(i, j int) bool {
		return out[i].VIP.Compare(out[j].VIP) < 0
	})

	return
}

// durationSeconds converts a timestamp into whole seconds elapsed since
// it; it clamps negative or zero values to zero.
func durationSeconds(now, then time.Time) uint64 {
	if then.IsZero() || now.Before(then) {
		return 0
	}
	return uint64(now.Sub(then) / time.Second)
}

func upDown(b bool) string {
	if b {
		return "up"
	}
	return "down"
}

func priorityToSeverity(p priority) uint8 {
	switch p {
	case CRITICAL:
		return ERR
	case HIGH:
		return WARNING
	case MEDIUM:
		return NOTICE
	case LOW:
		return INFO
	}
	return ERR
}

func (s *Summary) Update(n Summary, start time.Time) {

	o := *s
	*s = n

	s.Uptime = uint64(time.Now().Sub(start) / time.Second)
	s.time = time.Now()

	if o.time.Unix() != 0 {
		diff := uint64(s.time.Sub(o.time) / time.Millisecond)

		if diff != 0 {
			s.DroppedPerSecond = (1000 * (s.Dropped - o.Dropped)) / diff
			s.BlockedPerSecond = (1000 * (s.Blocked - o.Blocked)) / diff
			s.NotQueuedPerSecond = (1000 * (s.NotQueued - o.NotQueued)) / diff
			s.TooBigPerSecond = (1000 * (s.TooBig - o.TooBig)) / diff

			s.IngressPacketsPerSecond = (1000 * (s.IngressPackets - o.IngressPackets)) / diff
			s.IngressOctetsPerSecond = (1000 * (s.IngressOctets - o.IngressOctets)) / diff
			s.EgressPacketsPerSecond = (1000 * (s.EgressPackets - o.EgressPackets)) / diff
			s.EgressOctetsPerSecond = (1000 * (s.EgressOctets - o.EgressOctets)) / diff
			s.FlowsPerSecond = (1000 * (s.Flows - o.Flows)) / diff
		}
	}
}

type Instance struct {
	Service     Service
	Destination Destination
}

type _Manifest cue.Service

type Manifest struct {
	Address      netip.Addr
	Port         uint16
	Protocol     Protocol
	Destinations []cue.Destination

	Sticky    bool
	Scheduler string
	Persist   uint32
	Reset     bool
	//Required     uint8
	//available    uint8
	//Up           bool
	//When         time.Time
	TunnelType            string
	TunnelPort            uint16
	TunnelEncapNoChecksum bool
}

func toManifest(s cue.Service, d ServiceDefinition) (m Manifest) {
	m.Address = s.Address
	m.Port = s.Port
	m.Protocol = Protocol(s.Protocol)
	m.Destinations = s.Destinations

	m.Sticky = s.Sticky
	m.Scheduler = d.Scheduler
	m.Persist = d.Persist
	m.Reset = d.Reset
	//m.Required = s.Required
	//m.Up = s.Up
	//m.When = s.When

	m.TunnelType = d.TunnelType
	m.TunnelPort = d.TunnelPort
	m.TunnelEncapNoChecksum = d.TunnelEncapNoChecksum
	return
}

func (s _Manifest) Service() Service   { return s.Instance().Service }
func (s _Manifest) Instance() Instance { return instance(cue.Service(s), cue.Destination{}) }

func (s Manifest) Service() Service {
	return Service{Address: s.Address, Port: s.Port, Protocol: Protocol(s.Protocol)}
}

type Balancer interface {
	Stats() (Summary, map[Instance]Stats)
	Configure([]Manifest) error
	Metrics() ([]string, []string)
}

func calculateRateAt(s Stats, o Stats, now time.Time) Stats {

	s.time = now

	if o.time.Unix() != 0 {
		diff := uint64(s.time.Sub(o.time) / time.Millisecond)

		if diff != 0 {
			s.EgressPacketsPerSecond = (1000 * (s.EgressPackets - o.EgressPackets)) / diff
			s.EgressOctetsPerSecond = (1000 * (s.EgressOctets - o.EgressOctets)) / diff
			s.IngressPacketsPerSecond = (1000 * (s.IngressPackets - o.IngressPackets)) / diff
			s.IngressOctetsPerSecond = (1000 * (s.IngressOctets - o.IngressOctets)) / diff
			s.FlowsPerSecond = (1000 * (s.Flows - o.Flows)) / diff
		}
	}

	return s
}

func destination(d cue.Destination) Destination { return Destination{Address: d.Address, Port: d.Port} }
func instance(s cue.Service, d cue.Destination) (i Instance) {
	i.Service = Service{Address: s.Address, Port: s.Port, Protocol: Protocol(s.Protocol)}
	i.Destination = Destination{Address: d.Address, Port: d.Port}
	return
}

//func manifests(c []cue.Service) (m []Manifest) {
//	for _, s := range x {
//		m = append(m, s)
//	}
//	return
//}
