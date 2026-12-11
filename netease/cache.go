package netease

import (
	"strings"
	"sync"
	"time"

	"github.com/guohuiyuan/music-lib/model"
	"github.com/guohuiyuan/music-lib/utils"
)

const (
	// downloadURLCacheMaxEntries bounds the resolved-address cache.  Vulgar
	// demand (thousands of distinct songs) must not grow the process heap
	// without limit.
	downloadURLCacheMaxEntries = 1024
	// accountQualityCacheMaxEntries bounds the per-account entitlement cache.
	accountQualityCacheMaxEntries = 1024
)

// Kept as variables (not constants) so tests can shorten them.
var (
	downloadURLCacheTTL    = 10 * time.Minute
	accountQualityCacheTTL = 10 * time.Minute
)

// -----------------------------------------------------------------------------
// Resolved download address cache
// -----------------------------------------------------------------------------

type cachedDownloadURL struct {
	url       string
	ext       string
	expiresAt time.Time
	lastUsed  time.Time
}

var downloadURLCache = struct {
	sync.Mutex
	items map[string]cachedDownloadURL
}{items: make(map[string]cachedDownloadURL)}

func (n *Netease) downloadURLCacheKey(songID string, levels string) string {
	return songID + ":" + levels + ":" + utils.MD5(n.cookie)
}

func (n *Netease) getCachedDownloadURL(songID string, levels string) (cachedDownloadURL, bool) {
	return downloadCacheLookup(n.downloadURLCacheKey(songID, levels))
}

func (n *Netease) setCachedDownloadURL(songID string, levels string, url string, ext string) {
	downloadCacheStore(n.downloadURLCacheKey(songID, levels), url, ext)
}

func downloadCacheLookup(key string) (cachedDownloadURL, bool) {
	now := time.Now()

	downloadURLCache.Lock()
	defer downloadURLCache.Unlock()

	item, ok := downloadURLCache.items[key]
	if !ok {
		return cachedDownloadURL{}, false
	}
	if now.After(item.expiresAt) {
		delete(downloadURLCache.items, key)
		return cachedDownloadURL{}, false
	}
	item.lastUsed = now
	downloadURLCache.items[key] = item
	return item, true
}

func downloadCacheStore(key string, url string, ext string) {
	url = strings.TrimSpace(url)
	if url == "" {
		return
	}
	now := time.Now()

	downloadURLCache.Lock()
	defer downloadURLCache.Unlock()

	purgeExpiredDownloadCache(now)

	if _, exists := downloadURLCache.items[key]; !exists {
		for len(downloadURLCache.items) >= downloadURLCacheMaxEntries {
			if !evictOldestDownloadCache() {
				break
			}
		}
	}
	downloadURLCache.items[key] = cachedDownloadURL{
		url:       url,
		ext:       ext,
		expiresAt: now.Add(downloadURLCacheTTL),
		lastUsed:  now,
	}
}

func purgeExpiredDownloadCache(now time.Time) {
	for key, item := range downloadURLCache.items {
		if now.After(item.expiresAt) {
			delete(downloadURLCache.items, key)
		}
	}
}

func evictOldestDownloadCache() bool {
	oldestKey := ""
	var oldestTime time.Time
	for key, item := range downloadURLCache.items {
		if oldestKey == "" || item.lastUsed.Before(oldestTime) {
			oldestKey = key
			oldestTime = item.lastUsed
		}
	}
	if oldestKey == "" {
		return false
	}
	delete(downloadURLCache.items, oldestKey)
	return true
}

// downloadFlight coalesces concurrent resolutions of the same song/quality key
// so the upstream is hit once while the address is being fetched.
type downloadFlight struct {
	done chan struct{}
	url  string
	ext  string
	err  error
}

var downloadFlights = struct {
	sync.Mutex
	items map[string]*downloadFlight
}{items: make(map[string]*downloadFlight)}

type downloadFlightTicket struct {
	flight    *downloadFlight
	leader    bool
	cached    cachedDownloadURL
	hasCached bool
}

func acquireDownloadFlight(key string) downloadFlightTicket {
	downloadFlights.Lock()
	defer downloadFlights.Unlock()

	// Re-check the cache while holding the flight lock.  A leader that has
	// just finished stores the address before removing its flight, so this
	// closes the window where a late caller would start a duplicate resolve.
	if item, ok := downloadCacheLookup(key); ok {
		return downloadFlightTicket{hasCached: true, cached: item}
	}
	if flight, ok := downloadFlights.items[key]; ok {
		return downloadFlightTicket{flight: flight}
	}
	flight := &downloadFlight{done: make(chan struct{})}
	downloadFlights.items[key] = flight
	return downloadFlightTicket{flight: flight, leader: true}
}

func releaseDownloadFlight(key string, flight *downloadFlight, url string, ext string, err error) {
	downloadFlights.Lock()
	defer downloadFlights.Unlock()

	if err == nil && strings.TrimSpace(url) != "" {
		downloadCacheStore(key, url, ext)
	}
	flight.url = url
	flight.ext = ext
	flight.err = err
	delete(downloadFlights.items, key)
	close(flight.done)
}

// -----------------------------------------------------------------------------
// Per-account available quality cache
// -----------------------------------------------------------------------------

type cachedAccountQualityOptions struct {
	options   []model.AudioQualityOption
	expiresAt time.Time
	lastUsed  time.Time
}

var accountQualityCache = struct {
	sync.Mutex
	items map[string]cachedAccountQualityOptions
}{items: make(map[string]cachedAccountQualityOptions)}

// accountQualityCacheKey includes the account and the active probe endpoints.
// Different accounts obviously differ; including endpoints also keeps a
// stale result from one deployment (or test server) from leaking into another.
func (n *Netease) accountQualityCacheKey() string {
	return utils.MD5(n.cookie + "\x00" + neteasePublicDownloadURL + "\x00" + neteaseDownloadEAPIURL)
}

func accountQualityLookup(key string) ([]model.AudioQualityOption, bool) {
	now := time.Now()

	accountQualityCache.Lock()
	defer accountQualityCache.Unlock()

	item, ok := accountQualityCache.items[key]
	if !ok {
		return nil, false
	}
	if now.After(item.expiresAt) {
		delete(accountQualityCache.items, key)
		return nil, false
	}
	item.lastUsed = now
	accountQualityCache.items[key] = item
	return copyQualityOptions(item.options), true
}

func accountQualityStore(key string, options []model.AudioQualityOption) {
	// An empty result is not an entitlement.  Failures must stay uncached so
	// the next request can probe again.
	if len(options) == 0 {
		return
	}
	now := time.Now()

	accountQualityCache.Lock()
	defer accountQualityCache.Unlock()

	for cachedKey, item := range accountQualityCache.items {
		if now.After(item.expiresAt) {
			delete(accountQualityCache.items, cachedKey)
		}
	}
	if _, exists := accountQualityCache.items[key]; !exists {
		for len(accountQualityCache.items) >= accountQualityCacheMaxEntries {
			if !evictOldestAccountQuality() {
				break
			}
		}
	}
	accountQualityCache.items[key] = cachedAccountQualityOptions{
		options:   copyQualityOptions(options),
		expiresAt: now.Add(accountQualityCacheTTL),
		lastUsed:  now,
	}
}

func evictOldestAccountQuality() bool {
	oldestKey := ""
	var oldestTime time.Time
	for key, item := range accountQualityCache.items {
		if oldestKey == "" || item.lastUsed.Before(oldestTime) {
			oldestKey = key
			oldestTime = item.lastUsed
		}
	}
	if oldestKey == "" {
		return false
	}
	delete(accountQualityCache.items, oldestKey)
	return true
}

func copyQualityOptions(options []model.AudioQualityOption) []model.AudioQualityOption {
	if options == nil {
		return nil
	}
	return append([]model.AudioQualityOption(nil), options...)
}

// qualityFlight coalesces concurrent probes for the same account.  Failure
// results are shared with the current waiters but never stored, so a later
// request starts a fresh probe.
type qualityFlight struct {
	done    chan struct{}
	options []model.AudioQualityOption
	err     error
}

var qualityFlights = struct {
	sync.Mutex
	items map[string]*qualityFlight
}{items: make(map[string]*qualityFlight)}

type qualityFlightTicket struct {
	flight    *qualityFlight
	leader    bool
	cached    []model.AudioQualityOption
	hasCached bool
}

func acquireQualityFlight(key string) qualityFlightTicket {
	qualityFlights.Lock()
	defer qualityFlights.Unlock()

	if options, ok := accountQualityLookup(key); ok {
		return qualityFlightTicket{hasCached: true, cached: options}
	}
	if flight, ok := qualityFlights.items[key]; ok {
		return qualityFlightTicket{flight: flight}
	}
	flight := &qualityFlight{done: make(chan struct{})}
	qualityFlights.items[key] = flight
	return qualityFlightTicket{flight: flight, leader: true}
}

func releaseQualityFlight(key string, flight *qualityFlight, options []model.AudioQualityOption, err error) {
	qualityFlights.Lock()
	defer qualityFlights.Unlock()

	if err == nil && len(options) > 0 {
		accountQualityStore(key, options)
	}
	flight.options = copyQualityOptions(options)
	flight.err = err
	delete(qualityFlights.items, key)
	close(flight.done)
}

// resetNeteaseCaches clears package-level state.  Tests use it to isolate
// scenarios that share the anonymous account.
func resetNeteaseCaches() {
	downloadURLCache.Lock()
	downloadURLCache.items = make(map[string]cachedDownloadURL)
	downloadURLCache.Unlock()

	accountQualityCache.Lock()
	accountQualityCache.items = make(map[string]cachedAccountQualityOptions)
	accountQualityCache.Unlock()

	vipStatusCache.Lock()
	vipStatusCache.items = make(map[string]cachedVIPStatus)
	vipStatusCache.Unlock()
}
