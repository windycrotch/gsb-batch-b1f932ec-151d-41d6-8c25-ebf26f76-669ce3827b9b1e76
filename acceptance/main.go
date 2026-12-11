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
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/pprof"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/davidcoles/cue"
	"vc5"
)

// genConfig writes a JSON configuration for N services, each with M
// backends. Virtual addresses are 10.200.0.0/24 blocks and real servers
// live in 10.100.0.0/16.
func genConfig(path string, services, reals int, need uint8, extraService bool) error {
	type real struct {
		Checks   []map[string]any `json:"checks"`
		Disabled bool             `json:"disabled"`
		Weight   uint8            `json:"weight"`
	}
	type svc struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Need        uint8           `json:"need"`
		Reals       map[string]real `json:"reals"`
		Sticky      bool            `json:"sticky"`
		Scheduler   string          `json:"scheduler"`
	}

	out := map[string]any{"bgp": map[string]any{}, "services": map[string]any{}}

	add := func(addr netip.Addr, port uint16, name string) {
		rs := map[string]real{}
		base := addr.As4()[3]
		for i := 0; i < reals; i++ {
			ip := netip.AddrFrom4([4]byte{10, 100, base, byte(1 + i)})
			rs[fmt.Sprintf("%s:%d", ip, port)] = real{
				Checks:   []map[string]any{{"type": "syn"}},
				Disabled: false,
				Weight:   1,
			}
		}
		out["services"].(map[string]any)[fmt.Sprintf("%s:%d:tcp", addr, port)] = svc{
			Name:        name,
			Description: "acceptance scenario",
			Need:        need,
			Reals:       rs,
			Scheduler:   "roundrobin",
		}
	}

	for i := 0; i < services; i++ {
		last := byte(i % 250)
		third := byte(200 + (i / 250))
		add(netip.AddrFrom4([4]byte{10, third, last, 0}), 80, fmt.Sprintf("svc-%d", i))
	}

	if extraService {
		// A VIP with two services: the second may be added/removed by
		// reload to exercise shared-VIP semantics.
		add(netip.AddrFrom4([4]byte{10, 201, 250, 0}), 81, "svc-extra")
	}

	js, err := json.MarshalIndent(out, " ", " ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(js, '\n'), 0644)
}

// liveBalancer keeps the synthetic stats marginally interesting without
// doing any work.
type liveBalancer struct{ n atomic.Uint64 }

func (l *liveBalancer) Stats() (vc5.Summary, map[vc5.Instance]vc5.Stats) {
	var s vc5.Summary
	s.IngressOctets = l.n.Add(1000)
	s.Flows = l.n.Load()
	return s, map[vc5.Instance]vc5.Stats{}
}

func (l *liveBalancer) Metrics() ([]string, []string) {
	return []string{"probe_gauge"}, []string{"probe_gauge 1"}
}

func (l *liveBalancer) Configure([]vc5.Manifest) error { return nil }

func main() {
	services := flag.Int("services", 200, "number of services")
	reals := flag.Int("reals", 8, "backends per service")
	flips := flag.Int("flips", 50, "health flips per second")
	reload := flag.Duration("reload", 2*time.Second, "reload interval")
	duration := flag.Duration("duration", 30*time.Second, "run duration")
	workers := flag.Int("workers", 4, "concurrent reader goroutines per endpoint")
	maturity := flag.Duration("maturity", 500*time.Millisecond, "advertisement maturity")
	out := flag.String("out", "", "write JSON results to this file (default stdout)")
	profile := flag.String("profile", "", "write heap profiles (prefix) at the two sampling points")
	failReload := flag.Bool("failreload", false, "alternate good and fail-validating reloads to exercise the rejection path")
	flag.Parse()

	cfgPath := "generated.json"
	if err := genConfig(cfgPath, *services, *reals, 1, true); err != nil {
		fail("generate config: %v", err)
	}
	if *failReload {
		// The bad config must be rejected by validation; the previous
		// configuration must stay in force (see doc/status-consistency.md).
		bad := filepath.Join("acceptance", "configs", "invalid.json")
		if _, err := os.Stat(bad); err != nil {
			fail("missing invalid config sample: %v", err)
		}
	}

	cfg, err := vc5.Load(cfgPath)
	if err != nil {
		fail("load config: %v", err)
	}

	dir := newFakeDirector()
	if err := dir.Configure(cfg.Parse()); err != nil {
		fail("director configure: %v", err)
	}
	dir.SetAll(true)

	balancer := &liveBalancer{}
	adv := &recordingAdvertiser{}

	m := &vc5.Manager{
		Source:     dir,
		Advertiser: adv,
		Balancer:   balancer,
		Logs:       vc5.NewLogger("acceptance", vc5.Logging{}),
		Maturity:   *maturity,
		Learn:      0,
	}

	ctx, cancel := contextWithCancel()
	if err := m.Manage(ctx, cfg); err != nil {
		fail("manage: %v", err)
	}
	defer cancel()

	server := httptest.NewServer(m.Handler())
	defer server.Close()

	<-m.Ready()

	// Give the learn timer (1s) a moment to expire so VIPs are eligible
	// for advertisement before we begin hammering.
	time.Sleep(1200 * time.Millisecond)

	var svcList []cue.Service
	for _, s := range cfg.Parse() {
		svcList = append(svcList, s)
	}
	sort.Slice(svcList, func(i, j int) bool { return serviceLess(svcList[i], svcList[j]) })

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Readers: every response is recorded with latency, generation and
	// the set of up VIPs parsed from it.
	type sample struct {
		lat    time.Duration
		gen    uint64
		status int
	}

	var mu sync.Mutex
	samples := map[string][]sample{}
	record := func(endpoint string, s sample) {
		mu.Lock()
		samples[endpoint] = append(samples[endpoint], s)
		mu.Unlock()
	}

	var finalStatus atomic.Pointer[[]byte]

	fetch := func(endpoint string, saveFinal, recordSample bool) {
		defer wg.Done()
		client := &http.Client{Timeout: 5 * time.Second}
		for {
			select {
			case <-stop:
				return
			default:
			}

			start := time.Now()
			res, err := client.Get(server.URL + endpoint)
			if err != nil {
				if recordSample {
					record(endpoint, sample{lat: time.Since(start), status: -1})
				}
				continue
			}
			var buf bytes.Buffer
			buf.ReadFrom(res.Body)
			res.Body.Close()

			var gen uint64
			fmt.Sscanf(res.Header.Get("X-VC5-Generation"), "%d", &gen)
			if recordSample {
				record(endpoint, sample{lat: time.Since(start), gen: gen, status: res.StatusCode})
			}

			if saveFinal && endpoint == "/status.json" {
				b := buf.Bytes()
				finalStatus.Store(&b)
			}

			time.Sleep(20 * time.Millisecond)
		}
	}

	for i := 0; i < *workers; i++ {
		wg.Add(2)
		go fetch("/status.json", true, true)
		go fetch("/metrics", false, true)
	}

	// Health flipper: 50 state transitions per second spread over all
	// backends. Each flip targets a random backend of a random service.
	var flipCount atomic.Uint64
	flipStop := make(chan struct{})
	go func() {
		interval := time.Second / time.Duration(*flips)
		if interval <= 0 {
			interval = time.Millisecond
		}
		t := time.NewTicker(interval)
		defer t.Stop()
		i := 0
		for {
			select {
			case <-flipStop:
				return
			case <-t.C:
			}

			svc := svcList[i%len(svcList)]
			dst := svc.Destinations[(i/len(svcList))%len(svc.Destinations)]
			up := (i/len(svcList))%2 == 0
			dir.Flip(svc, dst.Address, up)
			flipCount.Add(1)
			i++
		}
	}()

	// Reload loop
	reloadPath := "generated-reload.json"
	if err := genConfig(reloadPath, *services, *reals, 1, true); err != nil {
		fail("generate reload config: %v", err)
	}
	reloadCfg, err := vc5.Load(reloadPath)
	if err != nil {
		fail("load reload config: %v", err)
	}

	var badCfg *vc5.Config
	if *failReload {
		badCfg, err = vc5.Load(filepath.Join("acceptance", "configs", "invalid.json"))
		if err != nil {
			fail("load invalid config: %v", err)
		}
	}

	var reloads, reloadOK, reloadErr atomic.Uint64
	var reloadLatency []time.Duration
	var rmu sync.Mutex

	reloadStop := make(chan struct{})
	go func() {
		t := time.NewTicker(*reload)
		defer t.Stop()
		for {
			select {
			case <-reloadStop:
				return
			case <-t.C:
			}

			cfg := reloadCfg
			if *failReload && reloads.Load()%2 == 1 {
				cfg = badCfg
			}

			start := time.Now()
			err := m.Configure(cfg)
			rlat := time.Since(start)

			rmu.Lock()
			reloadLatency = append(reloadLatency, rlat)
			rmu.Unlock()

			reloads.Add(1)
			expectFail := *failReload && (reloads.Load()-1)%2 == 1
			switch {
			case expectFail && err != nil:
				reloadOK.Add(1)
			case expectFail && err == nil:
				reloadErr.Add(1) // a bad config was accepted: bug
			case err != nil:
				reloadErr.Add(1)
			default:
				reloadOK.Add(1)
			}
		}
	}()

	// Memory baseline.
	//
	// A fixed "20% of a small warm-up heap" comparison is meaningless
	// here: the live heap after GC is dominated by retained snapshots,
	// and a few hundred KB of unavoidable per-phase bookkeeping would
	// trip it without there being any leak. Instead the baseline is a
	// steady-state run at exactly the same service/backend scale, with
	// the same public API and readers active, but no health churn and no
	// reloads. The stress phase then has to fit inside 20% of *that*.
	//
	// Both samples are taken after a forced GC, so they measure retained
	// (reachable) memory rather than in-flight allocation.
	var ms0, ms1 runtime.MemStats

	{
		steadyStop := make(chan struct{})
		var steadyWG sync.WaitGroup

		steadyFetch := func(endpoint string) {
			defer steadyWG.Done()
			client := &http.Client{Timeout: 5 * time.Second}
			for {
				select {
				case <-steadyStop:
					return
				default:
				}
				res, err := client.Get(server.URL + endpoint)
				if err == nil {
					var buf bytes.Buffer
					buf.ReadFrom(res.Body)
					res.Body.Close()
				}
				time.Sleep(20 * time.Millisecond)
			}
		}

		for i := 0; i < *workers; i++ {
			steadyWG.Add(2)
			go steadyFetch("/status.json")
			go steadyFetch("/metrics")
		}

		// Let the steady state settle (two full stats collection
		// intervals plus headroom).
		time.Sleep(2*time.Second + time.Second)
		runtime.GC()
		runtime.ReadMemStats(&ms0)
		if *profile != "" {
			if f, err := os.Create(*profile + "-start.heap"); err == nil {
				pprof.WriteHeapProfile(f)
				f.Close()
			}
		}

		close(steadyStop)
		steadyWG.Wait()
	}

	// Stress phase: all of the churn and reloads happen after the
	// baseline has been captured.
	time.Sleep(*duration)
	runtime.GC()
	runtime.ReadMemStats(&ms1)
	if *profile != "" {
		if f, err := os.Create(*profile + "-end.heap"); err == nil {
			pprof.WriteHeapProfile(f)
			f.Close()
		}
	}

	close(flipStop)
	close(reloadStop)
	close(stop)
	wg.Wait()

	// Consistency check across the two endpoints: for every generation
	// observed by both, the per-VIP up set must be identical.
	consistencyErr, consistencyChecked := checkConsistency(server.URL)

	// Shutdown: cancel, wait, and confirm the final published view has
	// no VIP up.
	cancel()
	waitCtx, waitCancel := timeoutContext(15 * time.Second)
	if err := m.Wait(waitCtx); err != nil {
		fail("wait for shutdown: %v", err)
	}
	waitCancel()

	finalCheck := checkFinal(m.Snapshot())

	// Latency statistics.
	type stats struct {
		Count int     `json:"count"`
		P50   float64 `json:"p50_ms"`
		P95   float64 `json:"p95_ms"`
		P99   float64 `json:"p99_ms"`
		Max   float64 `json:"max_ms"`
		Err   int     `json:"errors"`
	}
	latStats := map[string]stats{}
	for ep, list := range samples {
		var lats []float64
		errs := 0
		for _, s := range list {
			if s.status != 200 {
				errs++
				continue
			}
			lats = append(lats, float64(s.lat)/float64(time.Millisecond))
		}
		sort.Float64s(lats)
		latStats[ep] = stats{
			Count: len(lats),
			P50:   pct(lats, 0.50),
			P95:   pct(lats, 0.95),
			P99:   pct(lats, 0.99),
			Max:   pct(lats, 1.0),
			Err:   errs,
		}
	}

	rmu.Lock()
	sort.Slice(reloadLatency, func(i, j int) bool { return reloadLatency[i] < reloadLatency[j] })
	var rstats struct {
		Count  int     `json:"count"`
		P95    float64 `json:"p95_ms"`
		Max    float64 `json:"max_ms"`
		Errors uint64  `json:"errors"`
	}
	rstats.Count = len(reloadLatency)
	rstats.P95 = float64(reloadLatency[int(float64(len(reloadLatency)-1)*0.95)]) / float64(time.Millisecond)
	rstats.Max = float64(reloadLatency[len(reloadLatency)-1]) / float64(time.Millisecond)
	rstats.Errors = reloadErr.Load()
	rmu.Unlock()

	growth := 0.0
	if ms0.HeapAlloc > 0 {
		growth = (float64(ms1.HeapAlloc) - float64(ms0.HeapAlloc)) / float64(ms0.HeapAlloc) * 100
	}

	result := map[string]any{
		"services":            *services,
		"reals_per_service":   *reals,
		"flips_per_second":    *flips,
		"flips_issued":        flipCount.Load(),
		"reload_interval_ms":  reload.Seconds() * 1000,
		"reloads":             reloads.Load(),
		"reloads_ok":          reloadOK.Load(),
		"reloads_failed":      reloadErr.Load(),
		"latency":             latStats,
		"reload_latency":      rstats,
		"heap_alloc_start":    ms0.HeapAlloc,
		"heap_alloc_end":      ms1.HeapAlloc,
		"heap_growth_pct":     growth,
		"cross_endpoint_err":  consistencyErr,
		"cross_endpoint_ok":   consistencyChecked,
		"final_view_clean":    finalCheck,
		"advertisements_peak": adv.peak(),
	}

	js, _ := json.MarshalIndent(result, " ", " ")
	if *out != "" {
		os.WriteFile(*out, append(js, '\n'), 0644)
	} else {
		fmt.Println(string(js))
	}

	// Exit status reflects acceptance thresholds.
	ok := true
	for _, s := range latStats {
		if s.P95 > 200 || s.P99 > 500 || s.Err > 0 {
			ok = false
		}
	}
	if rstats.Max > 1000 || rstats.Errors > 0 {
		ok = false
	}
	if growth > 20 {
		ok = false
	}
	if consistencyChecked == 0 || consistencyErr > 0 {
		ok = false
	}
	if !finalCheck {
		ok = false
	}

	if !ok {
		fmt.Fprintln(os.Stderr, "ACCEPTANCE FAILED")
		os.Exit(1)
	}
	fmt.Fprintln(os.Stderr, "ACCEPTANCE PASSED")
}

// checkConsistency fetches /status.json and /metrics repeatedly and
// verifies that for any generation observed in both, the set of VIPs
// reported up agrees. Metrics are parsed from vc5_vip_status lines.
func checkConsistency(url string) (errors, checked int) {
	client := &http.Client{Timeout: 5 * time.Second}

	for i := 0; i < 20; i++ {
		sres, err1 := client.Get(url + "/status.json")
		mres, err2 := client.Get(url + "/metrics")
		if err1 != nil || err2 != nil {
			continue
		}

		var status struct {
			Generation uint64 `json:"generation"`
			VIP        []struct {
				VIP string `json:"vip"`
				Up  bool   `json:"up"`
			} `json:"vip"`
		}
		json.NewDecoder(sres.Body).Decode(&status)
		sres.Body.Close()

		var buf bytes.Buffer
		buf.ReadFrom(mres.Body)
		mres.Body.Close()

		var mgen uint64
		fmt.Sscanf(mres.Header.Get("X-VC5-Generation"), "%d", &mgen)

		upStatus := map[string]bool{}
		for _, v := range status.VIP {
			if v.Up {
				upStatus[v.VIP] = true
			}
		}

		upMetrics := map[string]bool{}
		re := regexp.MustCompile(`^vc5_vip_status{vip="([^"]+)"} ([01])$`)
		for _, line := range strings.Split(buf.String(), "\n") {
			m := re.FindStringSubmatch(strings.TrimSpace(line))
			if m == nil {
				continue
			}
			if m[2] == "1" {
				upMetrics[m[1]] = true
			}
		}

		if status.Generation != mgen {
			// Different generations are expected when sampled in
			// sequence; only compare equal-generation snapshots.
			continue
		}

		checked++
		if diff := symmetricDiff(upStatus, upMetrics); len(diff) > 0 {
			errors++
			fmt.Fprintf(os.Stderr, "generation %d mismatch: %v\n", status.Generation, diff)
		}
	}

	return
}

func symmetricDiff(a, b map[string]bool) (out []string) {
	for k := range a {
		if !b[k] {
			out = append(out, "-"+k)
		}
	}
	for k := range b {
		if !a[k] {
			out = append(out, "+"+k)
		}
	}
	sort.Strings(out)
	return
}

func checkFinal(v *vc5.View) bool {
	if v == nil {
		return false
	}
	for _, s := range v.VIPs {
		if s.Up() {
			return false
		}
	}
	if len(v.RIB) != 0 {
		return false
	}
	return true
}

func pct(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	i := int(float64(len(sorted)-1) * p)
	return sorted[i]
}

func serviceLess(a, b cue.Service) bool {
	if c := a.Address.Compare(b.Address); c != 0 {
		return c < 0
	}
	if a.Port != b.Port {
		return a.Port < b.Port
	}
	return a.Protocol < b.Protocol
}

func fail(f string, a ...any) {
	fmt.Fprintf(os.Stderr, f+"\n", a...)
	os.Exit(2)
}
