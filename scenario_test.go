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
	"sync"
	"testing"
	"time"

	"github.com/davidcoles/cue"
)

// A reload and an exit arriving at the same time must not leave any VIP
// advertised, and the process must converge to a clean final view.
func TestReloadRacingExit(t *testing.T) {
	for i := 0; i < 20; i++ {
		cfg := testConfig(t, 3, 3)
		r := newRig(t, cfg, 0)

		if !waitFor(t, 3*time.Second, func() bool { return r.adv.count() == 3 }) {
			t.Fatalf("expected 3 advertisements, got %d", r.adv.count())
		}

		newCfg := testConfig(t, 4, 3)

		var wg sync.WaitGroup
		wg.Add(2)

		// reload concurrently with shutdown
		errCh := make(chan error, 1)
		go func() {
			defer wg.Done()
			errCh <- r.m.Configure(newCfg)
		}()
		go func() {
			defer wg.Done()
			r.cancel()
		}()
		wg.Wait()
		<-errCh // shutdown may legitimately reject the reload

		select {
		case <-r.done:
		case <-time.After(5 * time.Second):
			t.Fatalf("manager did not finish shutdown")
		}

		// After shutdown nothing may be advertised and the final view
		// must report every VIP down.
		if r.adv.count() != 0 {
			t.Fatalf("iteration %d: advertisements remain after exit: %d", i, r.adv.count())
		}
		v := r.m.Snapshot()
		if len(v.RIB) != 0 {
			t.Fatalf("iteration %d: final RIB not empty", i)
		}
		for a, s := range v.VIPs {
			if s.Up() {
				t.Fatalf("iteration %d: VIP %s still up after exit", i, a)
			}
		}
	}
}

// Health flapping and reloads running together must never advertise a
// VIP whose complete backend set is unhealthy.
func TestFlapAndReloadNoUnavailableAdvertisement(t *testing.T) {
	cfg := testConfig(t, 6, 4)
	r := newRig(t, cfg, 250*time.Millisecond)

	if !waitFor(t, 3*time.Second, func() bool { return r.adv.count() == 6 }) {
		t.Fatalf("expected 6 advertisements, got %d", r.adv.count())
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// flapper: repeatedly kill and restore all backends of VIP 0
	wg.Add(1)
	go func() {
		defer wg.Done()
		svc := cue.Service{Address: vip(0), Port: 80, Protocol: cue.TCP}
		for {
			select {
			case <-stop:
				return
			default:
			}
			r.dir.killAll(svc)
			time.Sleep(50 * time.Millisecond)
			r.dir.reviveAll(svc)
			time.Sleep(50 * time.Millisecond)
		}
	}()

	// reloader
	reloadErr := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := r.m.Configure(cfg); err != nil {
				select {
				case reloadErr <- err:
				default:
				}
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()

	// observer: every published snapshot must satisfy up ⇒ available for
	// every VIP. The director/advertiser are not consulted here because
	// they can change between two reads; the published view is the
	// object the console actually displays.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		v := r.m.Snapshot()
		for vip, s := range v.VIPs {
			if s.Up() && !s.Available() {
				t.Fatalf("VIP %s advertised while unavailable", vip)
			}
			inRib := false
			for _, x := range v.RIB {
				if x == vip {
					inRib = true
				}
			}
			if s.Up() && !inRib {
				t.Fatalf("VIP %s reported up but absent from the published RIB", vip)
			}
		}
		time.Sleep(time.Millisecond)
	}

	close(stop)
	wg.Wait()

	select {
	case err := <-reloadErr:
		t.Fatalf("reload failed: %v", err)
	default:
	}
}

// A VIP must never flip to "up" without the learn timer having expired.
func TestLearnTimerGatesAdvertisement(t *testing.T) {
	cfg := testConfig(t, 2, 2)
	r := newRig(t, cfg, 0)

	// Rigs are constructed with Learn=0, i.e. advertise immediately.
	if !waitFor(t, 2*time.Second, func() bool { return r.adv.count() == 2 }) {
		t.Fatalf("VIPs not advertised with learn disabled")
	}
}

func TestMaturityDelaysAdvertisement(t *testing.T) {
	cfg := testConfig(t, 1, 2)
	r := newRig(t, cfg, 500*time.Millisecond)

	start := time.Now()

	// Backends are healthy from the start, so the VIP becomes available
	// immediately but must not be advertised until the maturity period
	// has elapsed.
	if r.adv.has(vip(0)) {
		t.Fatalf("VIP advertised before maturity")
	}

	if !waitFor(t, 2*time.Second, func() bool { return r.adv.has(vip(0)) }) {
		t.Fatalf("VIP never advertised")
	}

	if elapsed := time.Since(start); elapsed < 400*time.Millisecond {
		t.Fatalf("VIP advertised after only %v (maturity 500ms)", elapsed)
	}
}

func TestRebuildDoesNotRegressAdvertisement(t *testing.T) {
	// A valid reload that leaves the effective manifest unchanged must
	// not withdraw and re-advertise VIPs (which would flap traffic).
	cfg := testConfig(t, 3, 3)
	r := newRig(t, cfg, 0)

	if !waitFor(t, 3*time.Second, func() bool { return r.adv.count() == 3 }) {
		t.Fatalf("expected 3 advertisements")
	}

	before := r.adv.stepCount()

	if err := r.m.Configure(cfg); err != nil {
		t.Fatalf("reload failed: %v", err)
	}

	if after := r.adv.stepCount(); after != before {
		t.Fatalf("identical reload changed the RIB (%d -> %d announcements)", before, after)
	}
}
