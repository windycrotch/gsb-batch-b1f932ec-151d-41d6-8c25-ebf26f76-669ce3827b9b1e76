package netease

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guohuiyuan/music-lib/model"
)

// fakeUpstream models the player/url/v1 endpoint well enough to exercise the
// probe and download caches.  It records every call so tests can assert on
// upstream request counts.
type fakeUpstream struct {
	mu            sync.Mutex
	calls         int64
	perLevelCalls map[string]int
	// capability maps a requested level to the stream actually served.
	capability func(level string) (url string, ext string, br int, ok bool)
	// publicCapability / eapiCapability override capability per endpoint.
	publicCapability func(level string) (url string, ext string, br int, ok bool)
	eapiCapability   func(level string) (url string, ext string, br int, ok bool)
	// fail, when non-nil, decides per-call whether the public endpoint
	// returns HTTP 500.
	fail func(call int64, level string) bool
	// failEAPI does the same for the EAPI endpoint.
	failEAPI func(call int64, level string) bool
}

func newFakeUpstream() *fakeUpstream {
	return &fakeUpstream{perLevelCalls: make(map[string]int)}
}

func (f *fakeUpstream) setCapability(capability func(string) (string, string, int, bool)) {
	f.mu.Lock()
	f.capability = capability
	f.mu.Unlock()
}

func (f *fakeUpstream) setPublicCapability(capability func(string) (string, string, int, bool)) {
	f.mu.Lock()
	f.publicCapability = capability
	f.mu.Unlock()
}

func (f *fakeUpstream) setEAPICapability(capability func(string) (string, string, int, bool)) {
	f.mu.Lock()
	f.eapiCapability = capability
	f.mu.Unlock()
}

func (f *fakeUpstream) setFail(fail func(call int64, level string) bool) {
	f.mu.Lock()
	f.fail = fail
	f.mu.Unlock()
}

func (f *fakeUpstream) setEAPIFail(fail func(call int64, level string) bool) {
	f.mu.Lock()
	f.failEAPI = fail
	f.mu.Unlock()
}

func (f *fakeUpstream) totalCalls() int64 {
	return atomic.LoadInt64(&f.calls)
}

func (f *fakeUpstream) resetCalls() {
	atomic.StoreInt64(&f.calls, 0)
	f.mu.Lock()
	f.perLevelCalls = make(map[string]int)
	f.mu.Unlock()
}

func (f *fakeUpstream) levelCalls(level string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.perLevelCalls[level]
}

func (f *fakeUpstream) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := atomic.AddInt64(&f.calls, 1)
		level := r.URL.Query().Get("level")
		isPublic := strings.HasPrefix(r.URL.Path, "/api/")

		if !isPublic {
			// EAPI sends everything in an encrypted form field.
			level = decodeFakeEAPILevel(r)
		}

		f.mu.Lock()
		f.perLevelCalls[level]++
		fail := f.fail
		failEAPI := f.failEAPI
		capability := f.capability
		publicCapability := f.publicCapability
		eapiCapability := f.eapiCapability
		f.mu.Unlock()

		if !isPublic {
			if failEAPI != nil && failEAPI(call, level) {
				http.Error(w, "eapi unavailable", http.StatusInternalServerError)
				return
			}
			if eapiCapability != nil {
				capability = eapiCapability
			}
		} else if publicCapability != nil {
			capability = publicCapability
		}
		if isPublic && fail != nil && fail(call, level) {
			http.Error(w, "upstream unavailable", http.StatusInternalServerError)
			return
		}
		if capability == nil {
			http.Error(w, "no capability", http.StatusInternalServerError)
			return
		}
		url, ext, br, ok := capability(level)
		if !ok || url == "" {
			_, _ = w.Write([]byte(`{"data":[{"url":"","code":200}]}`))
			return
		}
		_, _ = fmt.Fprintf(w,
			`{"data":[{"url":%q,"code":200,"type":%q,"br":%d,"level":%q,"encodeType":%q}]}`,
			url, ext, br, level, ext,
		)
	})
}

// decodeFakeEAPILevel decrypts the EAPI request body used by
// getEAPIDownloadURL and extracts the requested level.
func decodeFakeEAPILevel(r *http.Request) string {
	if err := r.ParseForm(); err != nil {
		return ""
	}
	cipherBytes, err := hex.DecodeString(r.FormValue("params"))
	if err != nil {
		return ""
	}
	plain, err := aesECBDecrypt([]byte("e82ckenh8dichen8"), cipherBytes)
	if err != nil {
		return ""
	}
	parts := strings.Split(string(pkcs7Unpad(plain)), "-36cd479b6b5-")
	if len(parts) < 2 {
		return ""
	}
	var payload struct {
		Level string `json:"level"`
	}
	if err := json.Unmarshal([]byte(parts[1]), &payload); err != nil {
		return ""
	}
	return payload.Level
}

// installFakeUpstream points the package at the fake server and restores the
// previous endpoints and caches when the test completes.
func installFakeUpstream(t *testing.T, upstream *fakeUpstream) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(upstream.handler())

	oldPublic := neteasePublicDownloadURL
	oldEAPI := neteaseDownloadEAPIURL
	neteasePublicDownloadURL = server.URL + "/api/song/enhance/player/url/v1"
	neteaseDownloadEAPIURL = server.URL + "/eapi/song/enhance/player/url/v1"

	resetNeteaseCaches()
	t.Cleanup(func() {
		resetNeteaseCaches()
		neteasePublicDownloadURL = oldPublic
		neteaseDownloadEAPIURL = oldEAPI
		server.Close()
	})
	return server
}

func losslessOrLower(level string) (string, string, int, bool) {
	switch level {
	case "jymaster", "sky", "jyeffect", "vivid", "dolby", "hires":
		return "", "", 0, false
	case "lossless":
		return "https://cdn.example/" + level + ".flac", "flac", 900000, true
	case "exhigh":
		return "https://cdn.example/" + level + ".mp3", "mp3", 320004, true
	case "higher":
		return "https://cdn.example/" + level + ".mp3", "mp3", 192004, true
	case "standard":
		return "https://cdn.example/" + level + ".mp3", "mp3", 128004, true
	}
	return "", "", 0, false
}

func percentile95(samples []time.Duration) time.Duration {
	if len(samples) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), samples...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	index := (len(sorted)*95 + 99) / 100
	if index > 0 {
		index--
	}
	return sorted[index]
}

// Same account, fifty concurrent probes: one shared probe, identical results,
// bounded upstream traffic and a sane latency budget.
func TestAvailableQualityConcurrentProbesShareOneResult(t *testing.T) {
	upstream := newFakeUpstream()
	upstream.setCapability(losslessOrLower)
	installFakeUpstream(t, upstream)

	client := New("MUSIC_U=concurrent-account")
	const callers = 50

	type outcome struct {
		options []model.AudioQualityOption
		err     error
		took    time.Duration
	}
	results := make([]outcome, callers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			begin := time.Now()
			options, err := client.AvailableQualityOptions()
			results[i] = outcome{options: options, err: err, took: time.Since(begin)}
		}(i)
	}
	// Jitter the start so callers really overlap instead of serialising.
	go func() { close(start) }()
	wg.Wait()

	var latencies []time.Duration
	var reference []model.AudioQuality
	for i, result := range results {
		if result.err != nil {
			t.Fatalf("caller %d failed: %v", i, result.err)
		}
		latencies = append(latencies, result.took)
		values := make([]model.AudioQuality, 0, len(result.options))
		for _, option := range result.options {
			values = append(values, option.Value)
		}
		if reference == nil {
			reference = values
			continue
		}
		if len(values) != len(reference) {
			t.Fatalf("caller %d saw %d qualities, another caller saw %d", i, len(values), len(reference))
		}
		for j := range values {
			if values[j] != reference[j] {
				t.Fatalf("caller %d saw %v, another caller saw %v", i, values, reference)
			}
		}
	}

	if got := upstream.totalCalls(); got > neteaseQualityProbeUpstreamBudget {
		t.Fatalf("upstream probe calls = %d, want <= %d", got, neteaseQualityProbeUpstreamBudget)
	}
	if p95 := percentile95(latencies); p95 > 800*time.Millisecond {
		t.Fatalf("probe P95 = %v, want <= 800ms", p95)
	}
	if len(reference) != 4 ||
		reference[0] != model.AudioQualityLossless ||
		reference[1] != model.AudioQualityHigh ||
		reference[2] != model.AudioQualityHigher ||
		reference[3] != model.AudioQualityStandard {
		t.Fatalf("quality ladder = %v, want [lossless high higher standard]", reference)
	}
}

// A cached account keeps answering from memory and stays far below the
// cache-hit latency budget.
func TestAvailableQualityCacheHitLatency(t *testing.T) {
	upstream := newFakeUpstream()
	upstream.setCapability(losslessOrLower)
	installFakeUpstream(t, upstream)

	client := New("MUSIC_U=cache-hit-account")
	if _, err := client.AvailableQualityOptions(); err != nil {
		t.Fatalf("initial probe: %v", err)
	}
	probeCalls := upstream.totalCalls()

	const rounds = 200
	var latencies []time.Duration
	for i := 0; i < rounds; i++ {
		begin := time.Now()
		if _, err := client.AvailableQualityOptions(); err != nil {
			t.Fatalf("cached probe: %v", err)
		}
		latencies = append(latencies, time.Since(begin))
	}
	if got := upstream.totalCalls(); got != probeCalls {
		t.Fatalf("cached reads issued %d extra upstream calls", got-probeCalls)
	}
	if p95 := percentile95(latencies); p95 > 5*time.Millisecond {
		t.Fatalf("cache-hit P95 = %v, want <= 5ms", p95)
	}
}

// The account quality cache expires: after the TTL the account is probed again
// and entitlement changes are picked up.
func TestAccountQualityCacheExpiresAndReprobes(t *testing.T) {
	upstream := newFakeUpstream()
	upstream.setCapability(func(level string) (string, string, int, bool) {
		if level == "standard" {
			return "https://cdn.example/standard.mp3", "mp3", 128004, true
		}
		return "", "", 0, false
	})
	installFakeUpstream(t, upstream)

	oldTTL := accountQualityCacheTTL
	accountQualityCacheTTL = 25 * time.Millisecond
	t.Cleanup(func() { accountQualityCacheTTL = oldTTL })

	client := New("MUSIC_U=ttl-account")
	options, err := client.AvailableQualityOptions()
	if err != nil {
		t.Fatalf("first probe: %v", err)
	}
	if len(options) != 1 || options[0].Value != model.AudioQualityStandard {
		t.Fatalf("options = %v, want only standard", options)
	}
	// Cache still warm.
	upstream.resetCalls()
	if _, err := client.AvailableQualityOptions(); err != nil {
		t.Fatalf("cached probe: %v", err)
	}
	if got := upstream.totalCalls(); got != 0 {
		t.Fatalf("warm cache issued %d upstream calls, want 0", got)
	}

	// Account gains a better tier; after expiry the probe must see it.
	upstream.setCapability(losslessOrLower)
	time.Sleep(60 * time.Millisecond)
	options, err = client.AvailableQualityOptions()
	if err != nil {
		t.Fatalf("probe after expiry: %v", err)
	}
	if len(options) == 0 || options[0].Value != model.AudioQualityLossless {
		t.Fatalf("options after expiry = %v, want lossless first", options)
	}
	if got := upstream.totalCalls(); got == 0 {
		t.Fatal("expired cache was served without re-probing")
	}
}

// A failed probe must never be remembered as an empty entitlement set; once the
// upstream recovers the same account probes successfully again.
func TestAvailableQualityProbeFailureDoesNotPoisonAccount(t *testing.T) {
	upstream := newFakeUpstream()
	upstream.setCapability(losslessOrLower)
	installFakeUpstream(t, upstream)

	var failing int32 = 1
	upstream.setFail(func(_ int64, _ string) bool { return atomic.LoadInt32(&failing) == 1 })
	upstream.setEAPIFail(func(_ int64, _ string) bool { return atomic.LoadInt32(&failing) == 1 })

	client := New("MUSIC_U=failure-account")
	if _, err := client.AvailableQualityOptions(); err == nil {
		t.Fatal("expected the unreachable upstream to surface an error")
	}
	if _, ok := accountQualityLookup(client.accountQualityCacheKey()); ok {
		t.Fatal("failed probe must not be cached")
	}

	atomic.StoreInt32(&failing, 0)
	options, err := client.AvailableQualityOptions()
	if err != nil {
		t.Fatalf("retry after recovery: %v", err)
	}
	if len(options) == 0 {
		t.Fatal("recovered account returned an empty quality list")
	}
}

// An account that can only reach the standard tier must still be discovered.
// EAPI happily resolves it while the public endpoint is broken.
func TestAvailableQualityProbeFindsStandardTierViaEAPI(t *testing.T) {
	upstream := newFakeUpstream()
	installFakeUpstream(t, upstream)
	upstream.setPublicCapability(func(string) (string, string, int, bool) {
		return "", "", 0, false
	})
	upstream.setEAPICapability(func(level string) (string, string, int, bool) {
		if level == "standard" {
			return "https://cdn.example/eapi-standard.mp3", "mp3", 128004, true
		}
		return "", "", 0, false
	})

	client := New("MUSIC_U=standard-only-account")
	options, err := client.AvailableQualityOptions()
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if len(options) != 1 || options[0].Value != model.AudioQualityStandard {
		t.Fatalf("options = %v, want only standard", options)
	}
}

// A high-tier account is probed through EAPI when the public endpoint cannot
// resolve the gated tiers.
func TestAvailableQualityProbeFindsHighTierViaEAPI(t *testing.T) {
	upstream := newFakeUpstream()
	installFakeUpstream(t, upstream)
	upstream.setPublicCapability(func(level string) (string, string, int, bool) {
		switch level {
		case "exhigh":
			return "https://cdn.example/public-exhigh.mp3", "mp3", 320004, true
		case "higher":
			return "https://cdn.example/public-higher.mp3", "mp3", 192004, true
		case "standard":
			return "https://cdn.example/public-standard.mp3", "mp3", 128004, true
		}
		return "", "", 0, false
	})
	upstream.setEAPICapability(func(level string) (string, string, int, bool) {
		if level == "lossless" {
			return "https://cdn.example/eapi-lossless.flac", "flac", 900000, true
		}
		return "", "", 0, false
	})

	client := New("MUSIC_U=high-tier-account")
	options, err := client.AvailableQualityOptions()
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if len(options) != 4 || options[0].Value != model.AudioQualityLossless {
		t.Fatalf("options = %v, want lossless..standard", options)
	}
}

// An account with no usable entitlement gets an empty list, but that verdict is
// not cached: the next request probes again and can find the recovered tier.
func TestAvailableQualityEmptyResultIsNotCached(t *testing.T) {
	upstream := newFakeUpstream()
	upstream.setCapability(func(string) (string, string, int, bool) { return "", "", 0, false })
	installFakeUpstream(t, upstream)

	client := New("MUSIC_U=empty-account")
	options, err := client.AvailableQualityOptions()
	if err != nil {
		t.Fatalf("empty entitlement should not be a hard error: %v", err)
	}
	if len(options) != 0 {
		t.Fatalf("options = %v, want empty", options)
	}
	if _, ok := accountQualityLookup(client.accountQualityCacheKey()); ok {
		t.Fatal("empty entitlement result must not be cached")
	}

	// The account gains entitlement; a fresh probe must pick it up.
	upstream.setCapability(losslessOrLower)
	options, err = client.AvailableQualityOptions()
	if err != nil {
		t.Fatalf("probe after entitlement recovery: %v", err)
	}
	if len(options) == 0 {
		t.Fatal("account stayed stuck on the cached empty result")
	}
}

// A cancelled/aborted probe releases waiters and lets the next caller retry.
func TestAvailableQualityProbeWaiterRecoversAfterAbort(t *testing.T) {
	upstream := newFakeUpstream()
	upstream.setCapability(losslessOrLower)
	installFakeUpstream(t, upstream)

	var failFirstProbe int32 = 1
	release := make(chan struct{})
	failing := func(_ int64, _ string) bool {
		if atomic.LoadInt32(&failFirstProbe) == 0 {
			return false
		}
		// Block the first probe until the test releases it, then fail: this
		// models a probe cancelled mid-flight.
		select {
		case <-release:
			return true
		case <-time.After(2 * time.Second):
			return true
		}
	}
	upstream.setFail(failing)
	upstream.setEAPIFail(failing)

	client := New("MUSIC_U=abort-account")
	errCh := make(chan error, 1)
	go func() {
		_, err := client.AvailableQualityOptions()
		errCh <- err
	}()

	// A second caller joins the in-flight probe and must not hang forever.
	joined := make(chan struct{})
	go func() {
		_, _ = client.AvailableQualityOptions()
		close(joined)
	}()

	time.Sleep(50 * time.Millisecond)
	close(release)

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("aborted probe should report an error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("aborted probe did not return")
	}
	select {
	case <-joined:
	case <-time.After(5 * time.Second):
		t.Fatal("joined caller hung after the probe aborted")
	}

	atomic.StoreInt32(&failFirstProbe, 0)
	options, err := client.AvailableQualityOptions()
	if err != nil {
		t.Fatalf("probe after abort recovery: %v", err)
	}
	if len(options) == 0 {
		t.Fatal("account stayed stuck on the aborted probe result")
	}
}

// A resolved stream that is below the requested tier must neither be returned
// nor cached.  Auto is the only mode allowed to walk down the ladder.
func TestDownloadURLRejectsStreamBelowRequestedQuality(t *testing.T) {
	upstream := newFakeUpstream()
	upstream.setCapability(func(level string) (string, string, int, bool) {
		// The upstream claims lossless but serves a 128 kbps mp3 for it.
		if level == "lossless" {
			return "https://cdn.example/downgraded.mp3", "mp3", 128004, true
		}
		return losslessOrLower(level)
	})
	installFakeUpstream(t, upstream)

	client := New("MUSIC_U=downgrade-account")
	song := &model.Song{Source: "netease", ID: "900000001"}

	if _, err := client.GetDownloadURLWithQuality(song, "lossless"); err == nil {
		t.Fatal("a 128 kbps stream must not satisfy a lossless request")
	}
	if entry, ok := downloadCacheLookup(client.downloadURLCacheKey(song.ID, "lossless")); ok {
		t.Fatalf("invalid stream was cached: %+v", entry)
	}

	// Auto may downgrade and should end up at the best genuinely available tier.
	autoURL, err := client.GetDownloadURLWithQuality(song, "auto")
	if err != nil {
		t.Fatalf("auto download: %v", err)
	}
	if !strings.Contains(autoURL, "exhigh") {
		t.Fatalf("auto picked %q, want the 320k tier", autoURL)
	}
}

// Concurrent callers for one song/level share a single upstream resolution.
func TestDownloadURLConcurrentRequestsResolveOnce(t *testing.T) {
	upstream := newFakeUpstream()
	upstream.setCapability(losslessOrLower)
	installFakeUpstream(t, upstream)

	client := New("MUSIC_U=dedupe-account")
	song := &model.Song{Source: "netease", ID: "900000002"}

	const callers = 40
	var wg sync.WaitGroup
	start := make(chan struct{})
	errCh := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			got := &model.Song{Source: "netease", ID: song.ID}
			url, err := client.GetDownloadURLWithQuality(got, "lossless")
			if err != nil {
				errCh <- err
				return
			}
			if !strings.Contains(url, "lossless") {
				errCh <- fmt.Errorf("unexpected url %q", url)
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent download: %v", err)
	}

	if got := upstream.levelCalls("lossless"); got != 1 {
		t.Fatalf("lossless upstream calls = %d, want exactly 1", got)
	}
}

// After the TTL expires the same song/level is resolved again instead of being
// served from a stale cache entry.
func TestDownloadURLCacheExpiryReResolves(t *testing.T) {
	upstream := newFakeUpstream()
	upstream.setCapability(losslessOrLower)
	installFakeUpstream(t, upstream)

	oldTTL := downloadURLCacheTTL
	downloadURLCacheTTL = 25 * time.Millisecond
	t.Cleanup(func() { downloadURLCacheTTL = oldTTL })

	client := New("MUSIC_U=expiry-account")
	song := &model.Song{Source: "netease", ID: "900000003"}

	if _, err := client.GetDownloadURLWithQuality(song, "standard"); err != nil {
		t.Fatalf("first resolve: %v", err)
	}
	if got := upstream.levelCalls("standard"); got != 1 {
		t.Fatalf("standard upstream calls = %d, want 1", got)
	}

	time.Sleep(60 * time.Millisecond)

	if _, err := client.GetDownloadURLWithQuality(song, "standard"); err != nil {
		t.Fatalf("resolve after expiry: %v", err)
	}
	if got := upstream.levelCalls("standard"); got != 2 {
		t.Fatalf("standard upstream calls after expiry = %d, want 2", got)
	}
}

// The resolved-address cache is bounded even under thousands of distinct songs.
func TestDownloadURLCacheIsBounded(t *testing.T) {
	upstream := newFakeUpstream()
	upstream.setCapability(losslessOrLower)
	installFakeUpstream(t, upstream)

	client := New("MUSIC_U=bounded-account")
	const songs = 2000
	for i := 0; i < songs; i++ {
		song := &model.Song{Source: "netease", ID: fmt.Sprintf("9100%05d", i)}
		if _, err := client.GetDownloadURLWithQuality(song, "standard"); err != nil {
			t.Fatalf("song %d: %v", i, err)
		}
	}

	downloadURLCache.Lock()
	size := len(downloadURLCache.items)
	downloadURLCache.Unlock()
	if size > 1024 {
		t.Fatalf("download cache holds %d entries, want <= 1024", size)
	}
}

// Expired entries are purged instead of lingering in the cache.
func TestDownloadURLCachePurgesExpiredEntries(t *testing.T) {
	upstream := newFakeUpstream()
	upstream.setCapability(losslessOrLower)
	installFakeUpstream(t, upstream)

	oldTTL := downloadURLCacheTTL
	downloadURLCacheTTL = 10 * time.Millisecond
	t.Cleanup(func() { downloadURLCacheTTL = oldTTL })

	client := New("MUSIC_U=purge-account")
	for i := 0; i < 20; i++ {
		song := &model.Song{Source: "netease", ID: fmt.Sprintf("9300%05d", i)}
		if _, err := client.GetDownloadURLWithQuality(song, "standard"); err != nil {
			t.Fatalf("song %d: %v", i, err)
		}
	}
	time.Sleep(40 * time.Millisecond)

	fresh := &model.Song{Source: "netease", ID: "940000001"}
	if _, err := client.GetDownloadURLWithQuality(fresh, "standard"); err != nil {
		t.Fatalf("fresh resolve: %v", err)
	}
	downloadURLCache.Lock()
	size := len(downloadURLCache.items)
	downloadURLCache.Unlock()
	if size != 1 {
		t.Fatalf("download cache after expiry purge holds %d entries, want 1", size)
	}
}

// Account quality cache entries are bounded and stale entries are dropped.
func TestAccountQualityCacheIsBoundedAndPurgesExpired(t *testing.T) {
	upstream := newFakeUpstream()
	upstream.setCapability(losslessOrLower)
	installFakeUpstream(t, upstream)

	oldTTL := accountQualityCacheTTL
	accountQualityCacheTTL = 25 * time.Millisecond
	t.Cleanup(func() { accountQualityCacheTTL = oldTTL })

	const accounts = 2000
	for i := 0; i < accounts; i++ {
		client := New(fmt.Sprintf("MUSIC_U=account-%d", i))
		key := client.accountQualityCacheKey()
		accountQualityStore(key, []model.AudioQualityOption{
			{Value: model.AudioQualityLossless},
		})
	}
	accountQualityCache.Lock()
	size := len(accountQualityCache.items)
	accountQualityCache.Unlock()
	if size > accountQualityCacheMaxEntries {
		t.Fatalf("account quality cache holds %d entries, want <= %d", size, accountQualityCacheMaxEntries)
	}

	time.Sleep(60 * time.Millisecond)
	client := New("MUSIC_U=purge-account")
	key := client.accountQualityCacheKey()
	accountQualityStore(key, []model.AudioQualityOption{{Value: model.AudioQualityStandard}})
	accountQualityCache.Lock()
	size = len(accountQualityCache.items)
	accountQualityCache.Unlock()
	if size != 1 {
		t.Fatalf("account quality cache after expiry purge holds %d entries, want 1", size)
	}
}
