package netease

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/guohuiyuan/music-lib/model"
)

const neteaseQualityProbeSongID = "496869422"

// neteaseQualityProbeUpstreamBudget caps how many upstream requests a single
// account-probe run may issue.  Concurrent callers share one run, so a burst of
// fifty requests still costs at most this many calls.
const neteaseQualityProbeUpstreamBudget = 12

type neteaseQualityCandidate struct {
	option model.AudioQualityOption
	levels []string
}

var neteaseQualityCandidates = []neteaseQualityCandidate{
	{option: model.AudioQualityOption{Value: model.AudioQualityMaster, Label: "超清母带", Format: "wav", VIP: true}, levels: []string{"jymaster"}},
	{option: model.AudioQualityOption{Value: model.AudioQualitySpatial, Label: "沉浸环绕声", Format: "flac", VIP: true}, levels: []string{"sky", "jyeffect"}},
	{option: model.AudioQualityOption{Value: model.AudioQualityVivid, Label: "臻音全景声", Format: "mp3", VIP: true}, levels: []string{"vivid"}},
	{option: model.AudioQualityOption{Value: model.AudioQualityAtmos, Label: "杜比全景声", Format: "flac", VIP: true}, levels: []string{"dolby"}},
	{option: model.AudioQualityOption{Value: model.AudioQualityHiRes, Label: "Hi-Res 无损", Format: "flac", VIP: true}, levels: []string{"hires"}},
	{option: model.AudioQualityOption{Value: model.AudioQualityLossless, Label: "无损音质", Format: "flac", VIP: true}, levels: []string{"lossless"}},
	{option: model.AudioQualityOption{Value: model.AudioQualityHigh, Label: "高品质 320k", Format: "mp3", Bitrate: 320}, levels: []string{"exhigh"}},
	{option: model.AudioQualityOption{Value: model.AudioQualityHigher, Label: "较高品质 192k", Format: "mp3", Bitrate: 192}, levels: []string{"higher"}},
	{option: model.AudioQualityOption{Value: model.AudioQualityStandard, Label: "标准音质 128k", Format: "mp3", Bitrate: 128}, levels: []string{"standard"}},
}

// ListQualityOptions 返回网易云支持的全部音质档位。
func ListQualityOptions() []model.AudioQualityOption {
	options := make([]model.AudioQualityOption, 0, len(neteaseQualityCandidates))
	for _, candidate := range neteaseQualityCandidates {
		options = append(options, candidate.option)
	}
	return options
}

// AvailableQualityOptions 用当前账号探测网易云的播放接口。实际权益以返回的
// 音频流为准，而不是只看单独的 VIP 标记。
//
// 同一个账号（Cookie + 当前接口地址）的并发探测会被合并成一次上游探测：所有
// 调用方拿到同一份结果，不会出现有的请求看到高档位、有的看不到的情况。探测
// 结果带有效期，过期后重新探测；失败结果和空结果都绝不写入缓存，因此取消或
// 上游报错之后的下一次请求可以重新探测。
func (n *Netease) AvailableQualityOptions() ([]model.AudioQualityOption, error) {
	key := n.accountQualityCacheKey()

	// Fast path: cache hits should not pay for the flight lock.  The acquire
	// call re-checks under its lock, so a concurrent leader cannot be missed.
	if options, ok := accountQualityLookup(key); ok {
		return options, nil
	}

	ticket := acquireQualityFlight(key)
	if ticket.hasCached {
		return copyQualityOptions(ticket.cached), nil
	}
	if !ticket.leader {
		<-ticket.flight.done
		if options, ok := accountQualityLookup(key); ok {
			return options, nil
		}
		if ticket.flight.err != nil {
			return nil, ticket.flight.err
		}
		return copyQualityOptions(ticket.flight.options), nil
	}

	options, err := n.probeAccountQuality()
	releaseQualityFlight(key, ticket.flight, options, err)
	if err != nil {
		return nil, err
	}
	return copyQualityOptions(options), nil
}

// probeAccountQuality performs one bounded probe of the account's entitlement
// ladder.  The tier order in neteaseQualityCandidates is a capability ladder:
// a success at a tier implies the lower tiers are usable, so the highest tier
// that genuinely resolves determines the whole list.
//
// The probe runs in two bounded rounds:
//
//  1. every tier is probed concurrently against the unencrypted public
//     endpoint (one request per tier), which keeps latency at one upstream
//     round-trip;
//  2. the remaining budget is spent on EAPI retries for the tiers public could
//     not resolve.  EAPI is the endpoint that resolves the client-gated top
//     tiers, so retries target the very top tier plus the tiers just below
//     the best public result; when nothing resolved on public they target the
//     representative tier of each family so a public outage cannot hide a
//     basic entitlement.
//
// Both rounds are issued concurrently, so the probe costs at most two upstream
// round-trips.  The shared budget caps the total upstream traffic at
// neteaseQualityProbeUpstreamBudget calls per probe run.  Because ladder
// inference only adds lower tiers below a tier that actually resolved, an
// incomplete probe can only under-report entitlement, never over-report it.
func (n *Netease) probeAccountQuality() ([]model.AudioQualityOption, error) {
	songID := neteaseQualityProbeSongID
	budget := &neteaseProbeBudget{remaining: neteaseQualityProbeUpstreamBudget}

	results := n.probeLadderWithResolver(songID, n.getPublicDownloadURL, budget)
	topIndex := -1
	for index, result := range results {
		if result.ok {
			topIndex = index
			break
		}
	}

	// Spend the remaining budget on EAPI retries, issued concurrently so the
	// whole probe stays at two upstream round-trips.
	retryOrder := make([]int, 0, len(neteaseQualityCandidates))
	if topIndex < 0 {
		// Nothing resolved on public.  Retry the representative tiers of the
		// distinct families (standard, high, lossless) so a broken public
		// endpoint cannot hide a basic entitlement, while the ladder
		// inference still fills in every lower tier below whatever resolves.
		retryOrder = append(retryOrder, 8, 6, 5)
	} else {
		// EAPI is what resolves the client-gated top tiers.  Probe the true
		// highest tier first (unless public already proved it), then walk down
		// from just below the public result: that covers both "account has the
		// very top tier" and the common VIP tiers (lossless / Hi-Res) within a
		// bounded budget.  A failed probe only under-reports, never
		// over-reports.
		if topIndex > 0 {
			retryOrder = append(retryOrder, 0)
		}
		for index := topIndex - 1; index >= 1; index-- {
			retryOrder = append(retryOrder, index)
		}
	}
	if allowed := budget.left(); allowed < len(retryOrder) {
		retryOrder = retryOrder[:allowed]
	}
	retryResults := n.probeTiersWithResolver(songID, retryOrder, n.getEAPIDownloadURL, budget)
	for offset, index := range retryOrder {
		result := retryResults[offset]
		results[index].responded = results[index].responded || result.responded
		if result.err != nil && results[index].err == nil {
			results[index].err = result.err
		}
		if result.ok && (topIndex < 0 || index < topIndex) {
			results[index].ok = true
			topIndex = index
		}
	}

	if topIndex >= 0 {
		return neteaseQualityLadderFrom(topIndex), nil
	}

	var firstErr error
	responded := false
	for _, result := range results {
		if result.responded {
			responded = true
		}
		if result.err != nil && firstErr == nil {
			firstErr = result.err
		}
	}
	if firstErr != nil && !responded {
		// Every resolver failed at the transport level: the upstream is
		// unreachable rather than the account lacking entitlement.  Surface
		// the error so it is never mistaken for an empty entitlement set.
		return nil, fmt.Errorf("netease quality probe failed: %w", firstErr)
	}
	// The upstream answered but nothing on the ladder is usable for this
	// account.  This is a legitimate empty result; it is NOT cached, so the
	// account is probed again on the next request.
	return []model.AudioQualityOption{}, nil
}

type neteaseProbeBudget struct {
	mu        sync.Mutex
	remaining int
}

func (b *neteaseProbeBudget) take() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.remaining <= 0 {
		return false
	}
	b.remaining--
	return true
}

func (b *neteaseProbeBudget) left() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.remaining
}

type neteaseQualityResolver func(string, string) (string, string, int, string, error)

type neteaseQualityProbeResult struct {
	ok        bool
	responded bool
	err       error
}

// probeLadderWithResolver probes every tier concurrently against a single
// resolver.
func (n *Netease) probeLadderWithResolver(
	songID string,
	resolver neteaseQualityResolver,
	budget *neteaseProbeBudget,
) []neteaseQualityProbeResult {
	indices := make([]int, 0, len(neteaseQualityCandidates))
	for index := range neteaseQualityCandidates {
		indices = append(indices, index)
	}
	return n.probeTiersWithResolver(songID, indices, resolver, budget)
}

// probeTiersWithResolver probes the given ladder indices concurrently against
// a single resolver.
func (n *Netease) probeTiersWithResolver(
	songID string,
	indices []int,
	resolver neteaseQualityResolver,
	budget *neteaseProbeBudget,
) []neteaseQualityProbeResult {
	results := make([]neteaseQualityProbeResult, len(indices))
	var wg sync.WaitGroup
	for offset, index := range indices {
		wg.Add(1)
		go func(offset int, index int) {
			defer wg.Done()
			results[offset] = n.probeQualityLevel(
				songID,
				neteaseQualityCandidates[index].levels[0],
				[]neteaseQualityResolver{resolver},
				budget,
			)
		}(offset, index)
	}
	wg.Wait()
	return results
}

// probeQualityLevel resolves one tier with the given resolvers in order and
// returns success only when a produced stream really meets that tier.  The
// responded flag separates "the upstream answered no" from "the upstream is
// down": a no-stream answer still counts as responded, an error does not.
// Successful resolutions warm the shared download cache so a later user
// request for the same probe song does not hit the upstream again.
func (n *Netease) probeQualityLevel(
	songID string,
	level string,
	resolvers []neteaseQualityResolver,
	budget *neteaseProbeBudget,
) neteaseQualityProbeResult {
	result := neteaseQualityProbeResult{}
	requested, valid := neteaseQualityForLevel(level)
	if !valid {
		return result
	}
	for _, resolve := range resolvers {
		if !budget.take() {
			return result
		}
		url, ext, bitrate, reportedLevel, resolveErr := resolve(songID, level)
		if resolveErr != nil {
			if errors.Is(resolveErr, errNeteaseNoStream) {
				// The endpoint answered; the song simply has no stream at
				// this tier.  That is an entitlement answer, not an outage.
				result.responded = true
			}
			if result.err == nil {
				result.err = resolveErr
			}
			continue
		}
		result.responded = true
		if strings.TrimSpace(url) == "" {
			continue
		}
		if !neteaseStreamSatisfies(bitrate, ext, reportedLevel, requested) {
			if result.err == nil {
				result.err = fmt.Errorf("netease returned a stream below %s", requested)
			}
			continue
		}
		n.setCachedDownloadURL(songID, level, url, ext)
		result.ok = true
		return result
	}
	return result
}

// neteaseQualityLadderFrom 返回探测成功的档位及其全部更低档位。账号权益是一个
// 能力区间：能拿到 320 kbps 就说明 192 kbps 和 128 kbps 也可用，即使某首歌的
// 低档位接口暂时拒绝探测。
func neteaseQualityLadderFrom(highestAvailableIndex int) []model.AudioQualityOption {
	if highestAvailableIndex < 0 || highestAvailableIndex >= len(neteaseQualityCandidates) {
		return nil
	}
	options := make([]model.AudioQualityOption, 0, len(neteaseQualityCandidates)-highestAvailableIndex)
	for _, candidate := range neteaseQualityCandidates[highestAvailableIndex:] {
		options = append(options, candidate.option)
	}
	return options
}

func neteaseCandidateForQuality(quality model.AudioQuality) (neteaseQualityCandidate, bool) {
	switch quality {
	case model.AudioQualityMaster:
		return neteaseQualityCandidates[0], true
	case model.AudioQualitySpatial:
		return neteaseQualityCandidates[1], true
	case model.AudioQualityVivid:
		return neteaseQualityCandidates[2], true
	case model.AudioQualityAtmos:
		return neteaseQualityCandidates[3], true
	case model.AudioQualityStandard:
		return neteaseQualityCandidates[8], true
	case model.AudioQualityHigher:
		return neteaseQualityCandidates[7], true
	case model.AudioQualityHigh:
		return neteaseQualityCandidates[6], true
	case model.AudioQualityLossless:
		return neteaseQualityCandidates[5], true
	case model.AudioQualityHiRes:
		return neteaseQualityCandidates[4], true
	default:
		return neteaseQualityCandidate{}, false
	}
}

func neteaseLevelsForQuality(quality string) ([]string, bool) {
	normalized, ok := model.NormalizeAudioQuality(quality)
	if !ok {
		return nil, false
	}
	candidate, ok := neteaseCandidateForQuality(normalized)
	if !ok {
		return nil, false
	}
	return append([]string(nil), candidate.levels...), true
}

func neteaseLevelForQuality(quality string) (string, bool) {
	levels, ok := neteaseLevelsForQuality(quality)
	if !ok || len(levels) == 0 {
		return "", false
	}
	return levels[0], true
}

func neteaseQualityForLevel(level string) (model.AudioQuality, bool) {
	level = strings.ToLower(strings.TrimSpace(level))
	for _, candidate := range neteaseQualityCandidates {
		for _, candidateLevel := range candidate.levels {
			if level == candidateLevel {
				return candidate.option.Value, true
			}
		}
	}
	return "", false
}

func neteaseAudioQuality(bitrate int, ext string, level string) model.AudioQuality {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "jymaster":
		return model.AudioQualityMaster
	case "sky", "jyeffect":
		return model.AudioQualitySpatial
	case "vivid":
		return model.AudioQualityVivid
	case "dolby":
		return model.AudioQualityAtmos
	case "hires":
		return model.AudioQualityHiRes
	case "lossless":
		return model.AudioQualityLossless
	case "exhigh":
		return model.AudioQualityHigh
	case "higher":
		return model.AudioQualityHigher
	case "standard":
		return model.AudioQualityStandard
	}

	ext = strings.ToLower(strings.TrimSpace(ext))
	switch {
	case ext == "wav" && bitrate >= 2_000_000:
		return model.AudioQualityMaster
	case (ext == "flac" || ext == "wav") && bitrate >= 1_000_000:
		return model.AudioQualityHiRes
	case ext == "flac" || ext == "wav" || bitrate >= 700_000:
		return model.AudioQualityLossless
	case bitrate >= 280_000:
		return model.AudioQualityHigh
	case bitrate >= 160_000:
		return model.AudioQualityHigher
	case bitrate >= 96_000:
		return model.AudioQualityStandard
	default:
		return model.AudioQualityLow
	}
}

// neteaseMeasuredQuality derives the tier purely from what the stream reports
// about itself, ignoring any level label the upstream echoes back.  The bool is
// false when there is nothing to measure.
func neteaseMeasuredQuality(bitrate int, ext string) (model.AudioQuality, bool) {
	ext = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(ext, ".")))
	if bitrate <= 0 {
		return "", false
	}
	if bitrate < 1000 {
		// Some endpoints report kbps instead of bps.
		bitrate *= 1000
	}
	switch ext {
	case "flac", "wav":
		switch {
		case bitrate >= 2_000_000:
			return model.AudioQualityMaster, true
		case bitrate >= 1_000_000:
			return model.AudioQualityHiRes, true
		default:
			return model.AudioQualityLossless, true
		}
	case "mp3", "m4a", "aac", "ogg":
		switch {
		case bitrate >= 280_000:
			return model.AudioQualityHigh, true
		case bitrate >= 160_000:
			return model.AudioQualityHigher, true
		case bitrate >= 96_000:
			return model.AudioQualityStandard, true
		default:
			return model.AudioQualityLow, true
		}
	}
	switch {
	case bitrate >= 700_000:
		return model.AudioQualityLossless, true
	case bitrate >= 280_000:
		return model.AudioQualityHigh, true
	case bitrate >= 160_000:
		return model.AudioQualityHigher, true
	case bitrate >= 96_000:
		return model.AudioQualityStandard, true
	default:
		return model.AudioQualityLow, true
	}
}

// neteaseStreamSatisfies reports whether a resolved stream really reaches the
// requested tier.  Measured bitrate/format is authoritative: a 128 kbps mp3
// labelled "exhigh" is still a 128 kbps stream.  The upstream level label can
// only vouch for the lossless family, where bitrate alone cannot tell a
// lossless stream apart from a Hi-Res or immersive one; even then the stream
// must clear a sanity floor for the requested tier.
func neteaseStreamSatisfies(
	bitrate int,
	ext string,
	reportedLevel string,
	requested model.AudioQuality,
) bool {
	requestedRank := neteaseQualityRank(requested)
	if requestedRank <= 0 {
		return false
	}

	measured, hasMeasured := neteaseMeasuredQuality(bitrate, ext)
	measuredRank := neteaseQualityRank(measured)

	claimed, hasClaimed := neteaseQualityForLevel(reportedLevel)
	claimedRank := 0
	if hasClaimed {
		claimedRank = neteaseQualityRank(claimed)
	}

	if hasMeasured && measuredRank >= requestedRank {
		return true
	}
	if !hasMeasured {
		// Nothing to measure; the reported level is the only signal.
		return hasClaimed && claimedRank >= requestedRank
	}
	if !hasClaimed || claimedRank < requestedRank {
		return false
	}
	return measuredRank >= neteaseQualitySanityFloorRank(requested)
}

func neteaseQualitySanityFloorRank(quality model.AudioQuality) int {
	switch quality {
	case model.AudioQualityMaster,
		model.AudioQualitySpatial,
		model.AudioQualityAtmos,
		model.AudioQualityHiRes,
		model.AudioQualityLossless:
		// Bitrate cannot separate the lossless family from one another, so
		// require the stream to at least measure as lossless (flac/wav).
		return neteaseQualityRank(model.AudioQualityLossless)
	case model.AudioQualityVivid:
		// Vivid is an mp3 320k encoding.
		return neteaseQualityRank(model.AudioQualityHigh)
	default:
		return neteaseQualityRank(quality)
	}
}

func neteaseQualityRank(quality model.AudioQuality) int {
	switch quality {
	case model.AudioQualityMaster:
		return 9
	case model.AudioQualitySpatial:
		return 8
	case model.AudioQualityVivid:
		return 7
	case model.AudioQualityAtmos:
		return 6
	case model.AudioQualityHiRes:
		return 5
	case model.AudioQualityLossless:
		return 4
	case model.AudioQualityHigh:
		return 3
	case model.AudioQualityHigher:
		return 2
	case model.AudioQualityStandard:
		return 1
	default:
		return 0
	}
}

func neteaseQualityAtLeast(actual model.AudioQuality, requested model.AudioQuality) bool {
	requestedRank := neteaseQualityRank(requested)
	return neteaseQualityRank(actual) >= requestedRank && requestedRank > 0
}

func neteaseQualityError(quality string) error {
	return fmt.Errorf("netease audio quality %s is unavailable for this song or account", quality)
}
