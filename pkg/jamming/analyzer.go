package jamming

import (
	"fmt"
	"sort"

	"github.com/0xciph3r/lnaudit/pkg/scanner"
)

const defaultRemoteMaxHTLCs = 483

// streakState is the running state of one metric's consecutive-sample streak
// for one channel. Tracking streaks incrementally lets the analyzer process a
// timeline in a single pass and keep only per-channel state in memory, instead
// of materializing a per-sample series for every channel.
type streakState struct {
	currentLength int
	currentMax    float64
	lastIndex     int
	bestLength    int
	bestMax       float64
}

// observe folds one sample at snapshotIndex into the streak.
//
// A sample whose index is not exactly one past the previous sample starts a
// new streak. That is what makes a channel's absence from an intermediate
// sampling point interrupt the window: the missing index leaves a gap, so the
// segments before and after the gap are never joined.
func (s *streakState) observe(snapshotIndex int, matched bool, value float64) {
	if !matched {
		s.currentLength = 0
		s.currentMax = 0
		s.lastIndex = -1
		return
	}

	if s.currentLength == 0 || snapshotIndex != s.lastIndex+1 {
		s.currentLength = 1
		s.currentMax = value
	} else {
		s.currentLength++
		if value > s.currentMax {
			s.currentMax = value
		}
	}
	s.lastIndex = snapshotIndex

	if s.currentLength > s.bestLength {
		s.bestLength = s.currentLength
		s.bestMax = s.currentMax
	}
}

type channelState struct {
	lastRowIndex int // snapshot index of the most recent row for this channel
	slot         streakState
	liquidity    streakState
	corroborated streakState
}

// streakInfo is the strongest streak observed for one metric.
type streakInfo struct {
	length   int
	maxValue float64
}

// Analyze evaluates a channel timeline deterministically and returns findings.
func Analyze(t Timeline, opts Options) []Finding {
	normalized := normalizeOptions(opts)
	if len(t.Snapshots) == 0 {
		return []Finding{}
	}
	return analyzeCanonical(canonicalSnapshots(t.Snapshots), normalized)
}

// AnalyzeOrdered is Analyze for a timeline that is already sorted by timestamp
// and free of duplicate timestamps. Callers that load a timeline with
// LoadTimelineOrdered can skip the canonicalization sort this way.
func AnalyzeOrdered(snapshots []Snapshot, opts Options) []Finding {
	normalized := normalizeOptions(opts)
	if len(snapshots) == 0 {
		return []Finding{}
	}
	if !isCanonical(snapshots) {
		snapshots = canonicalSnapshots(snapshots)
	}
	return analyzeCanonical(snapshots, normalized)
}

// unfolding accumulates per-channel streak state as snapshots arrive. It is
// the streaming form of the analyzer: memory is O(distinct channels), not
// O(samples), so a large timeline can be analyzed without materializing it.
type unfolding struct {
	states            map[uint64]*channelState
	normalized        Options
	sampleIndex       int
	nonEmptySamples   int
	lastNonEmptyIndex int
	sawNonEmpty       bool
}

func newUnfolding(opts Options) *unfolding {
	return &unfolding{
		states:     make(map[uint64]*channelState),
		normalized: normalizeOptions(opts),
	}
}

// addAt folds the channels observed at an explicit sampling index. Calling it
// more than once with the same index merges the observations: rows for a
// channel already seen at that index are ignored (first row wins), and new
// channels are appended to the same window. Memory is touched only for the
// duration of the call, so callers may reuse the channel slice.
func (u *unfolding) addAt(snapshotIndex int, channels []ChannelSample) {
	if snapshotIndex >= u.sampleIndex {
		u.sampleIndex = snapshotIndex + 1
	}
	if len(channels) == 0 {
		return
	}
	// Several snapshots that share a timestamp are folded into the same
	// index, so the sampling point is counted once even though addAt is
	// called repeatedly for it.
	if snapshotIndex != u.lastNonEmptyIndex || !u.sawNonEmpty {
		u.nonEmptySamples++
		u.lastNonEmptyIndex = snapshotIndex
		u.sawNonEmpty = true
	}

	for _, channel := range channels {
		state, exists := u.states[channel.ChanID]
		if !exists {
			state = &channelState{lastRowIndex: -1}
			u.states[channel.ChanID] = state
		}
		if state.lastRowIndex == snapshotIndex {
			// Duplicate rows for a channel inside one snapshot count once;
			// the first row wins.
			continue
		}
		state.lastRowIndex = snapshotIndex

		slotSaturation, liquiditySaturation, hasLiquidity := sampleSaturations(channel)

		slotOK := slotSaturation >= u.normalized.SlotSaturationThreshold
		state.slot.observe(snapshotIndex, slotOK, slotSaturation)

		liquidityOK := hasLiquidity && liquiditySaturation >= u.normalized.LiquiditySaturationThreshold
		state.liquidity.observe(snapshotIndex, liquidityOK, liquiditySaturation)

		corroborated := slotOK && liquidityOK
		corroboratedValue := 0.0
		if corroborated {
			corroboratedValue = max(slotSaturation, liquiditySaturation)
		}
		state.corroborated.observe(snapshotIndex, corroborated, corroboratedValue)
	}
}

// markSamplingPoint records an empty sampling point (a snapshot with no
// channels). It advances the index so every channel's streak sees a gap.
func (u *unfolding) markSamplingPoint() {
	u.sampleIndex++
}

func (u *unfolding) findings() []Finding {
	return findingsFromStates(u.states, u.nonEmptySamples, u.normalized)
}

// analyzeCanonical analyzes snapshots that are already ordered and free of
// duplicate timestamps. It walks them once, in order, so the same per-channel
// state machine serves both the in-memory and streaming paths.
func analyzeCanonical(snapshots []Snapshot, normalized Options) []Finding {
	accumulator := &unfolding{
		states:     make(map[uint64]*channelState),
		normalized: normalized,
	}
	for _, snapshot := range snapshots {
		if len(snapshot.Channels) == 0 {
			accumulator.markSamplingPoint()
			continue
		}
		accumulator.addAt(accumulator.sampleIndex, snapshot.Channels)
	}
	return accumulator.findings()
}

func findingsFromStates(states map[uint64]*channelState, sampleCount int, normalized Options) []Finding {
	if sampleCount == 0 {
		return []Finding{}
	}

	channelIDs := make([]uint64, 0, len(states))
	for chanID := range states {
		channelIDs = append(channelIDs, chanID)
	}
	sort.Slice(channelIDs, func(i, j int) bool { return channelIDs[i] < channelIDs[j] })

	findings := make([]Finding, 0)
	for _, chanID := range channelIDs {
		state := states[chanID]

		slotStreak := streakInfo{length: state.slot.bestLength, maxValue: state.slot.bestMax}
		liqStreak := streakInfo{length: state.liquidity.bestLength, maxValue: state.liquidity.bestMax}
		corroboratedStreak := streakInfo{length: state.corroborated.bestLength, maxValue: state.corroborated.bestMax}

		slotSustained := slotStreak.length >= normalized.MinSustainedSamples
		liquiditySustained := liqStreak.length >= normalized.MinSustainedSamples
		corroborated := corroboratedStreak.length >= normalized.MinSustainedSamples

		if corroborated {
			findings = append(findings, Finding{
				ID:         "J-16-3",
				Class:      ClassCorroboratedJam,
				Severity:   scanner.High,
				Confidence: ConfidenceCorroborated,
				ChannelID:  chanID,
				Title:      fmt.Sprintf("Channel %d shows corroborated sustained jamming pressure", chanID),
				Description: "Slot and liquidity saturation remained elevated across the sampling window, " +
					"which is consistent with sustained jamming pressure.",
				Evidence: baseEvidence(
					"corroborated_saturation",
					corroboratedStreak.maxValue,
					max(normalized.SlotSaturationThreshold, normalized.LiquiditySaturationThreshold),
					sampleCount,
					corroboratedStreak.length,
					ConfidenceCorroborated,
				),
			})
			continue
		}

		if slotSustained {
			findings = append(findings, Finding{
				ID:         "J-16-1",
				Class:      ClassSlotPressure,
				Severity:   scanner.High,
				Confidence: ConfidenceSustained,
				ChannelID:  chanID,
				Title:      fmt.Sprintf("Channel %d has sustained slot saturation pressure", chanID),
				Description: "Pending HTLC slot occupancy stayed above the configured saturation threshold " +
					"for multiple consecutive samples.",
				Evidence: baseEvidence(
					"slot_saturation_ratio",
					slotStreak.maxValue,
					normalized.SlotSaturationThreshold,
					sampleCount,
					slotStreak.length,
					ConfidenceSustained,
				),
			})
		} else if slotStreak.length > 0 && normalized.EmitObserved {
			findings = append(findings, Finding{
				ID:         "J-16-1",
				Class:      ClassSlotPressure,
				Severity:   scanner.Medium,
				Confidence: ConfidenceObserved,
				ChannelID:  chanID,
				Title:      fmt.Sprintf("Channel %d shows observed slot saturation spike", chanID),
				Description: "A slot saturation anomaly was observed but did not persist long enough " +
					"to classify as sustained pressure.",
				Evidence: baseEvidence(
					"slot_saturation_ratio",
					slotStreak.maxValue,
					normalized.SlotSaturationThreshold,
					sampleCount,
					slotStreak.length,
					ConfidenceObserved,
				),
			})
		}

		if liquiditySustained {
			findings = append(findings, Finding{
				ID:         "J-16-2",
				Class:      ClassLiquidityPressure,
				Severity:   scanner.High,
				Confidence: ConfidenceSustained,
				ChannelID:  chanID,
				Title:      fmt.Sprintf("Channel %d has sustained liquidity saturation pressure", chanID),
				Description: "Pending HTLC value remained elevated relative to channel capacity across " +
					"multiple consecutive samples.",
				Evidence: baseEvidence(
					"liquidity_saturation_ratio",
					liqStreak.maxValue,
					normalized.LiquiditySaturationThreshold,
					sampleCount,
					liqStreak.length,
					ConfidenceSustained,
				),
			})
		} else if liqStreak.length > 0 && normalized.EmitObserved {
			findings = append(findings, Finding{
				ID:         "J-16-2",
				Class:      ClassLiquidityPressure,
				Severity:   scanner.Medium,
				Confidence: ConfidenceObserved,
				ChannelID:  chanID,
				Title:      fmt.Sprintf("Channel %d shows observed liquidity saturation spike", chanID),
				Description: "A liquidity saturation anomaly was observed but did not persist long enough " +
					"to classify as sustained pressure.",
				Evidence: baseEvidence(
					"liquidity_saturation_ratio",
					liqStreak.maxValue,
					normalized.LiquiditySaturationThreshold,
					sampleCount,
					liqStreak.length,
					ConfidenceObserved,
				),
			})
		}
	}

	sort.SliceStable(findings, func(i, j int) bool {
		if findings[i].Severity != findings[j].Severity {
			return findings[i].Severity > findings[j].Severity
		}
		if findings[i].Class != findings[j].Class {
			return findings[i].Class < findings[j].Class
		}
		if findings[i].ChannelID != findings[j].ChannelID {
			return findings[i].ChannelID < findings[j].ChannelID
		}
		return findings[i].Title < findings[j].Title
	})

	return findings
}

// sampleSaturations converts one channel row into its jamming ratios.
func sampleSaturations(channel ChannelSample) (slotSaturation, liquiditySaturation float64, hasLiquidity bool) {
	slotDenominator := float64(channel.RemoteMaxHTLCs)
	if slotDenominator < 1 {
		slotDenominator = defaultRemoteMaxHTLCs
	}
	slotCount := channel.PendingHTLCCount
	if slotCount < 0 {
		slotCount = 0
	}
	slotSaturation = float64(slotCount) / slotDenominator

	hasLiquidity = channel.CapacitySat > 0
	if hasLiquidity {
		liquidityValue := channel.PendingHTLCValueSat
		if liquidityValue < 0 {
			liquidityValue = 0
		}
		liquiditySaturation = float64(liquidityValue) / float64(channel.CapacitySat)
	}
	return slotSaturation, liquiditySaturation, hasLiquidity
}

// canonicalSnapshots orders snapshots by timestamp and collapses snapshots
// that share a timestamp into a single observation. Repeated collection at the
// same instant therefore counts once, and rows for different channels present
// in different duplicates are merged (first observation of a channel wins).
// Empty snapshots are preserved because they represent a sampling point at
// which no channel was observed; dropping them would let a channel's streak
// bridge a gap.
func canonicalSnapshots(snapshots []Snapshot) []Snapshot {
	if len(snapshots) == 0 {
		return nil
	}

	ordered := append([]Snapshot(nil), snapshots...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].Timestamp.Before(ordered[j].Timestamp)
	})

	merged := make([]Snapshot, 0, len(ordered))
	for start := 0; start < len(ordered); {
		end := start + 1
		for end < len(ordered) && ordered[end].Timestamp.Equal(ordered[start].Timestamp) {
			end++
		}

		if end-start == 1 {
			merged = append(merged, ordered[start])
			start = end
			continue
		}

		seen := make(map[uint64]struct{})
		channels := make([]ChannelSample, 0, len(ordered[start].Channels))
		for _, snapshot := range ordered[start:end] {
			for _, channel := range snapshot.Channels {
				if _, exists := seen[channel.ChanID]; exists {
					continue
				}
				seen[channel.ChanID] = struct{}{}
				channels = append(channels, channel)
			}
		}
		merged = append(merged, Snapshot{
			Timestamp: ordered[start].Timestamp,
			Channels:  channels,
		})
		start = end
	}
	return merged
}

// isCanonical reports whether snapshots are already strictly ordered by
// timestamp. It is a cheap check used to skip a redundant sort.
func isCanonical(snapshots []Snapshot) bool {
	for i := 1; i < len(snapshots); i++ {
		if !snapshots[i-1].Timestamp.Before(snapshots[i].Timestamp) {
			return false
		}
	}
	return true
}

func baseEvidence(metric string, measured, threshold float64, sampleCount, sustainedSamples int, confidence Confidence) map[string]interface{} {
	return map[string]interface{}{
		"metric":         metric,
		"measured_value": measured,
		"threshold":      threshold,
		"sample_count":   sampleCount,
		"window_samples": sustainedSamples,
		"confidence":     confidence,
	}
}
