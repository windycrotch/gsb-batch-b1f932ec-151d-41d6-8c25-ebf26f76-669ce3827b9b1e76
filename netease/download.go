package netease

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/guohuiyuan/music-lib/model"
	"github.com/guohuiyuan/music-lib/utils"
)

var (
	// errNeteaseNoStream marks an upstream that answered successfully but had
	// no playable stream for the song/tier.  It means "not entitled / not
	// playable", as opposed to a transport failure, and is what lets the
	// account probe tell an empty entitlement set apart from an outage.
	errNeteaseNoStream = errors.New("netease download url not found")
)

func GetDownloadURL(s *model.Song) (string, error) { return defaultNetease.GetDownloadURL(s) }

// GetDownloadURL 返回下载地址。
func (n *Netease) GetDownloadURL(s *model.Song) (string, error) {
	return n.getDownloadURL(s, preferredDownloadLevels(s), true)
}

// GetDownloadURLWithQuality 解析指定的音质档位。选择器不会静默降级会员档位，
// 只有 auto 才会选择更低档位。
func (n *Netease) GetDownloadURLWithQuality(s *model.Song, quality string) (string, error) {
	normalized, ok := model.NormalizeAudioQuality(quality)
	if !ok {
		return "", fmt.Errorf("unsupported netease audio quality: %s", quality)
	}
	if normalized == model.AudioQualityAuto {
		levels := preferredDownloadLevels(s)
		return n.getDownloadURL(s, levels, true)
	}
	levels, ok := neteaseLevelsForQuality(string(normalized))
	if !ok {
		return "", fmt.Errorf("unsupported netease audio quality: %s", quality)
	}
	return n.getDownloadURL(s, levels, false)
}

// getDownloadURL resolves the requested level list.  Concurrent callers asking
// for the same song/level share a single upstream resolution; the first one to
// finish stores the address, and everyone else reads it from the cache.
func (n *Netease) getDownloadURL(s *model.Song, levels []string, allowFallback bool) (string, error) {
	if s == nil {
		return "", errors.New("song is nil")
	}
	if s.Source != "netease" {
		return "", errors.New("source mismatch")
	}
	if len(levels) == 0 {
		return "", errors.New("no netease quality levels requested")
	}

	songID := s.ID
	if s.Extra != nil && s.Extra["song_id"] != "" {
		songID = s.Extra["song_id"]
	}
	levelsKey := strings.Join(levels, ",")
	key := n.downloadURLCacheKey(songID, levelsKey)

	// Fast path: the common case is a cache hit, so check it before taking
	// the flight lock.  acquireDownloadFlight re-checks under its lock, so a
	// leader finishing in between still cannot cause a duplicate resolve.
	if cached, ok := downloadCacheLookup(key); ok {
		return applyCachedDownloadURL(s, cached), nil
	}

	ticket := acquireDownloadFlight(key)
	if ticket.hasCached {
		return applyCachedDownloadURL(s, ticket.cached), nil
	}

	if !ticket.leader {
		<-ticket.flight.done
		if cached, ok := downloadCacheLookup(key); ok {
			return applyCachedDownloadURL(s, cached), nil
		}
		if ticket.flight.err != nil {
			return "", ticket.flight.err
		}
		if strings.TrimSpace(ticket.flight.url) == "" {
			return "", errors.New("netease download url not found")
		}
		if ticket.flight.ext != "" {
			s.Ext = ticket.flight.ext
		}
		return ticket.flight.url, nil
	}

	resolvedURL, resolvedExt, err := n.resolveDownloadURL(songID, levels, allowFallback)
	if err != nil {
		releaseDownloadFlight(key, ticket.flight, "", "", err)
		return "", err
	}
	releaseDownloadFlight(key, ticket.flight, resolvedURL, resolvedExt, nil)
	if resolvedExt != "" {
		s.Ext = resolvedExt
	}
	return resolvedURL, nil
}

func applyCachedDownloadURL(s *model.Song, cached cachedDownloadURL) string {
	if cached.ext != "" {
		s.Ext = cached.ext
	}
	return cached.url
}

// resolveDownloadURL performs the actual upstream work.  A returned stream must
// actually satisfy the requested level; otherwise it is discarded so it can
// neither be cached nor handed to the caller.  Only the auto path
// (allowFallback=true) may walk down to lower tiers.
func (n *Netease) resolveDownloadURL(songID string, levels []string, allowFallback bool) (string, string, error) {
	requestedLevel, requestedOK := neteaseQualityForLevel(levels[0])

	for _, level := range levels {
		requested, ok := neteaseQualityForLevel(level)
		if !ok {
			continue
		}
		// The unencrypted public endpoint has been more stable for ordinary
		// tracks; keep EAPI as the fallback for qualities it resolves better.
		resolvers := []func(string, string) (string, string, int, string, error){
			n.getPublicDownloadURL,
			n.getEAPIDownloadURL,
		}
		for _, resolve := range resolvers {
			url, ext, bitrate, actualLevel, err := resolve(songID, level)
			if err != nil || strings.TrimSpace(url) == "" {
				continue
			}
			if !neteaseStreamSatisfies(bitrate, ext, actualLevel, requested) {
				continue
			}
			// Also remember the stream under the concrete tier it satisfied,
			// so a later explicit request for that tier is a cache hit even
			// when this resolution started from auto.
			n.setCachedDownloadURL(songID, level, url, ext)
			return url, ext, nil
		}
	}

	if !allowFallback {
		if requestedOK {
			return "", "", neteaseQualityError(string(requestedLevel))
		}
		return "", "", neteaseQualityError(strings.Join(levels, ","))
	}

	// Auto may fall back to the legacy weapi endpoint, but the returned stream
	// still has to be at least the lowest advertised tier.
	br := 320000
	expectedBr := 0
	if len(levels) == 1 {
		switch levels[0] {
		case "standard":
			br = 128000
			expectedBr = br
		case "higher":
			br = 192000
			expectedBr = br
		case "exhigh":
			br = 320000
			expectedBr = br
		}
	}

	// 回退到原来的 weapi 接口。
	reqData := map[string]interface{}{
		"ids": []string{songID},
		"br":  br,
	}
	reqJSON, _ := json.Marshal(reqData)
	params, encSecKey := EncryptWeApi(string(reqJSON))
	form := url.Values{}
	form.Set("params", params)
	form.Set("encSecKey", encSecKey)

	headers := []utils.RequestOption{
		utils.WithHeader("Referer", Referer),
		utils.WithHeader("Content-Type", "application/x-www-form-urlencoded"),
		utils.WithHeader("Cookie", n.cookie),
		utils.WithRandomIPHeader(),
	}

	body, err := utils.Post(DownloadAPI, strings.NewReader(form.Encode()), headers...)
	if err != nil {
		return "", "", err
	}

	var resp struct {
		Data []struct {
			URL  string `json:"url"`
			Code int    `json:"code"`
			Br   int    `json:"br"`
			Type string `json:"type"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", "", fmt.Errorf("json parse error: %w", err)
	}
	if len(resp.Data) == 0 || strings.TrimSpace(resp.Data[0].URL) == "" {
		return "", "", errors.New("download url not found (might be vip or copyright restricted)")
	}
	item := resp.Data[0]
	ext := normalizeNeteaseAudioType(item.Type, "")
	if ext == "" {
		ext = "mp3"
	}
	if expectedBr > 0 && item.Br > 0 && item.Br != expectedBr {
		return "", "", fmt.Errorf(
			"netease returned %d bps instead of requested %d bps",
			item.Br,
			expectedBr,
		)
	}
	// Auto has no fixed target tier; the best tier the account can reach may
	// legitimately be a preview or low-quality stream, so no floor is applied
	// here.  An explicit request never reaches this fallback.
	return item.URL, ext, nil
}

// getPublicDownloadURL uses the unencrypted player/url/v1 endpoint.  It is
// tried before EAPI because it is stable for ordinary tracks even when EAPI
// returns an empty URL; EAPI remains the fallback for higher client-gated
// qualities.  The result still goes through the same quality validation.
func (n *Netease) getPublicDownloadURL(songID string, quality string) (string, string, int, string, error) {
	params := url.Values{}
	params.Set("ids", "["+songID+"]")
	params.Set("level", quality)
	params.Set("encodeType", neteasePublicEncodeType(quality))

	body, err := utils.Get(neteasePublicDownloadURL+"?"+params.Encode(),
		utils.WithHeader("Referer", Referer),
		utils.WithHeader("Cookie", n.cookie),
		utils.WithHeader("User-Agent", "Mozilla/5.0"),
	)
	if err != nil {
		return "", "", 0, "", err
	}

	var resp struct {
		Data []struct {
			URL        string `json:"url"`
			Code       int    `json:"code"`
			Type       string `json:"type"`
			Bitrate    int    `json:"br"`
			Level      string `json:"level"`
			EncodeType string `json:"encodeType"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", "", 0, "", fmt.Errorf("public download json parse error: %w", err)
	}
	if len(resp.Data) == 0 || resp.Data[0].URL == "" {
		return "", "", 0, "", errNeteaseNoStream
	}

	item := resp.Data[0]
	actualLevel := strings.ToLower(strings.TrimSpace(item.Level))
	if actualLevel == "" {
		actualLevel = strings.ToLower(strings.TrimSpace(quality))
	}
	ext := normalizeNeteaseAudioType(
		firstNeteaseNonEmpty(item.Type, item.EncodeType),
		actualLevel,
	)
	return item.URL, ext, item.Bitrate, actualLevel, nil
}

func neteasePublicEncodeType(level string) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "lossless", "hires", "dolby", "sky", "jymaster", "jyeffect":
		return "flac"
	default:
		return "mp3"
	}
}
