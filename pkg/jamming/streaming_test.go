package jamming

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func writeTimelineFile(t *testing.T, timeline Timeline) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "timeline.json")
	if err := SaveTimeline(path, timeline); err != nil {
		t.Fatalf("SaveTimeline: %v", err)
	}
	return path
}

func TestAnalyzeFile_MatchesAnalyzeOnFixtures(t *testing.T) {
	fixtures := []string{
		"sustained_slot_jam.json",
		"sustained_liquidity_jam.json",
		"sustained_corroborated_jam.json",
		"threshold_squatting.json",
		"benign_burst.json",
		"scan_window_poisoning.json",
	}
	options := []Options{
		DefaultOptions(),
		{MinSustainedSamples: 2, EmitObserved: true},
		{SlotSaturationThreshold: 0.5, LiquiditySaturationThreshold: 0.5, MinSustainedSamples: 4},
	}

	for _, fixture := range fixtures {
		t.Run(fixture, func(t *testing.T) {
			path := filepath.Join("..", "..", "testdata", "timelines", fixture)
			inMemory := loadFixtureTimeline(t, fixture)

			for _, opts := range options {
				want := Analyze(inMemory, opts)
				got, count, err := AnalyzeFile(path, opts)
				if err != nil {
					t.Fatalf("AnalyzeFile: %v", err)
				}
				if count != len(inMemory.Snapshots) {
					t.Fatalf("sample count = %d, want %d", count, len(inMemory.Snapshots))
				}
				if !reflect.DeepEqual(want, got) {
					t.Fatalf("streaming analysis diverged\nAnalyze=%+v\nAnalyzeFile=%+v", want, got)
				}
			}
		})
	}
}

func TestAnalyzeFile_MatchesAnalyzeOnDuplicateTimestamps(t *testing.T) {
	one := Snapshot{
		Timestamp: mustTime(t, "2026-03-01T00:00:00Z"),
		Channels: []ChannelSample{
			{ChanID: 1, CapacitySat: 1_000_000, PendingHTLCCount: 24, PendingHTLCValueSat: 20_000, RemoteMaxHTLCs: 30},
		},
	}
	other := Snapshot{
		Timestamp: mustTime(t, "2026-03-01T00:00:00Z"),
		Channels: []ChannelSample{
			{ChanID: 2, CapacitySat: 1_000_000, PendingHTLCCount: 24, PendingHTLCValueSat: 20_000, RemoteMaxHTLCs: 30},
		},
	}
	later := Snapshot{
		Timestamp: mustTime(t, "2026-03-01T00:01:00Z"),
		Channels: []ChannelSample{
			{ChanID: 1, CapacitySat: 1_000_000, PendingHTLCCount: 24, PendingHTLCValueSat: 20_000, RemoteMaxHTLCs: 30},
			{ChanID: 2, CapacitySat: 1_000_000, PendingHTLCCount: 24, PendingHTLCValueSat: 20_000, RemoteMaxHTLCs: 30},
		},
	}
	timeline := Timeline{Snapshots: []Snapshot{one, one, other, later, one}}
	path := writeTimelineFile(t, timeline)

	opts := Options{MinSustainedSamples: 2, EmitObserved: true}
	want := Analyze(timeline, opts)
	got, count, err := AnalyzeFile(path, opts)
	if err != nil {
		t.Fatalf("AnalyzeFile: %v", err)
	}
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("duplicate timestamps diverged\nAnalyze=%+v\nAnalyzeFile=%+v", want, got)
	}
	if count != 2 {
		t.Fatalf("distinct sample count = %d, want 2", count)
	}
}

func TestAnalyzeFile_UnsortedTimelineMatchesAnalyze(t *testing.T) {
	later := Snapshot{
		Timestamp: mustTime(t, "2026-03-02T00:02:00Z"),
		Channels:  []ChannelSample{{ChanID: 7, CapacitySat: 1_000_000, PendingHTLCCount: 24, PendingHTLCValueSat: 20_000, RemoteMaxHTLCs: 30}},
	}
	middle := Snapshot{
		Timestamp: mustTime(t, "2026-03-02T00:01:00Z"),
		Channels:  []ChannelSample{{ChanID: 7, CapacitySat: 1_000_000, PendingHTLCCount: 24, PendingHTLCValueSat: 20_000, RemoteMaxHTLCs: 30}},
	}
	first := Snapshot{
		Timestamp: mustTime(t, "2026-03-02T00:00:00Z"),
		Channels:  []ChannelSample{{ChanID: 7, CapacitySat: 1_000_000, PendingHTLCCount: 24, PendingHTLCValueSat: 20_000, RemoteMaxHTLCs: 30}},
	}
	timeline := Timeline{Snapshots: []Snapshot{later, first, middle}}
	path := writeTimelineFile(t, timeline)

	opts := DefaultOptions()
	want := Analyze(timeline, opts)
	got, _, err := AnalyzeFile(path, opts)
	if err != nil {
		t.Fatalf("AnalyzeFile: %v", err)
	}
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("out-of-order timeline diverged\nAnalyze=%+v\nAnalyzeFile=%+v", want, got)
	}
}

func TestAnalyzeFile_ChannelAbsenceBreaksStreak(t *testing.T) {
	timeline := Timeline{Snapshots: []Snapshot{
		{Timestamp: mustTime(t, "2026-03-03T00:00:00Z"), Channels: []ChannelSample{
			{ChanID: 11, CapacitySat: 1_000_000, PendingHTLCCount: 24, PendingHTLCValueSat: 20_000, RemoteMaxHTLCs: 30},
			{ChanID: 12, CapacitySat: 1_000_000, PendingHTLCCount: 1, PendingHTLCValueSat: 1_000, RemoteMaxHTLCs: 30},
		}},
		{Timestamp: mustTime(t, "2026-03-03T00:01:00Z"), Channels: []ChannelSample{
			{ChanID: 12, CapacitySat: 1_000_000, PendingHTLCCount: 1, PendingHTLCValueSat: 1_000, RemoteMaxHTLCs: 30},
		}},
		{Timestamp: mustTime(t, "2026-03-03T00:02:00Z"), Channels: []ChannelSample{
			{ChanID: 11, CapacitySat: 1_000_000, PendingHTLCCount: 24, PendingHTLCValueSat: 20_000, RemoteMaxHTLCs: 30},
			{ChanID: 12, CapacitySat: 1_000_000, PendingHTLCCount: 1, PendingHTLCValueSat: 1_000, RemoteMaxHTLCs: 30},
		}},
	}}
	path := writeTimelineFile(t, timeline)

	got, _, err := AnalyzeFile(path, Options{MinSustainedSamples: 3})
	if err != nil {
		t.Fatalf("AnalyzeFile: %v", err)
	}
	if hasHighOrAbove(got) {
		t.Fatalf("channel absence must break the streak: %+v", got)
	}
}

func TestAnalyzeFile_TruncatedFileAnalyzesCompletePrefix(t *testing.T) {
	timeline := Timeline{Snapshots: []Snapshot{
		sampleSnapshotWithHTLC(0, 24), sampleSnapshotWithHTLC(60, 24), sampleSnapshotWithHTLC(120, 24),
	}}
	path := writeTimelineFile(t, timeline)

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	// Cut inside the final snapshot's channel object.
	truncated := raw[:len(raw)-60]
	if err := os.WriteFile(path, truncated, 0o600); err != nil {
		t.Fatalf("write truncated: %v", err)
	}

	got, count, err := AnalyzeFile(path, DefaultOptions())
	if err != nil {
		t.Fatalf("AnalyzeFile of truncated timeline: %v", err)
	}
	if count != 2 {
		t.Fatalf("recovered samples = %d, want 2", count)
	}
	if hasHighOrAbove(got) {
		t.Fatalf("two samples cannot satisfy a three-sample window: %+v", got)
	}
}

func TestAnalyzeFile_RejectsUnrecoverableFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.json")
	if err := os.WriteFile(path, []byte("<<<not json>>>"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, _, err := AnalyzeFile(path, DefaultOptions()); err == nil {
		t.Fatal("expected error for unrecoverable timeline")
	}
}

func TestAnalyzeFile_EmptyFileHasNoSnapshots(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.json")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	findings, count, err := AnalyzeFile(path, DefaultOptions())
	if err != nil {
		t.Fatalf("AnalyzeFile: %v", err)
	}
	if count != 0 || len(findings) != 0 {
		t.Fatalf("empty timeline produced %d findings over %d samples", len(findings), count)
	}
}

func TestAnalyzeFile_EmptyMiddleSnapshotBreaksStreak(t *testing.T) {
	channels := []ChannelSample{
		{ChanID: 31, CapacitySat: 1_000_000, PendingHTLCCount: 24, PendingHTLCValueSat: 20_000, RemoteMaxHTLCs: 30},
	}
	timeline := Timeline{Snapshots: []Snapshot{
		{Timestamp: mustTime(t, "2026-03-05T00:00:00Z"), Channels: channels},
		{Timestamp: mustTime(t, "2026-03-05T00:01:00Z"), Channels: []ChannelSample{}},
		{Timestamp: mustTime(t, "2026-03-05T00:02:00Z"), Channels: channels},
		{Timestamp: mustTime(t, "2026-03-05T00:03:00Z"), Channels: channels},
	}}
	path := writeTimelineFile(t, timeline)

	opts := Options{MinSustainedSamples: 3, EmitObserved: true}
	got, count, err := AnalyzeFile(path, opts)
	if err != nil {
		t.Fatalf("AnalyzeFile: %v", err)
	}
	if count != 4 {
		t.Fatalf("sampling points = %d, want 4", count)
	}
	want := Analyze(timeline, opts)
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("streaming diverged on empty snapshot\nAnalyze=%+v\nAnalyzeFile=%+v", want, got)
	}
	if hasHighOrAbove(got) {
		t.Fatalf("an empty snapshot must break the streak: %+v", got)
	}
}

func TestKeyMatcher_EveryLiteralRoundTrips(t *testing.T) {
	matcher := newKeyMatcher()
	cases := map[string]keyID{
		"snapshots":              keySnapshots,
		"timestamp":              keyTimestamp,
		"channels":               keyChannels,
		"chan_id":                keyChanID,
		"remote_pubkey":          keyRemotePubkey,
		"capacity_sat":           keyCapacitySat,
		"local_balance_sat":      keyLocalBalanceSat,
		"remote_balance_sat":     keyRemoteBalanceSat,
		"pending_htlc_count":     keyPendingHTLCCount,
		"pending_htlc_value_sat": keyPendingHTLCValueSat,
		"remote_max_htlcs":       keyRemoteMaxHTLCs,
	}
	for literal, want := range cases {
		if got := matcher.match([]byte(literal)); got != want {
			t.Fatalf("match(%q) = %v, want %v", literal, got, want)
		}
	}

	for _, unknown := range []string{"", "snapshot", "channel", "capacity_sats", "TIMESTAMP", "remote_max_htlc"} {
		if got := matcher.match([]byte(unknown)); got != keyUnknown {
			t.Fatalf("match(%q) = %v, want keyUnknown", unknown, got)
		}
	}
}

func sampleSnapshotWithHTLC(seconds int64, htlcCount int) Snapshot {
	return Snapshot{
		Timestamp: time.Unix(seconds, 0).UTC(),
		Channels: []ChannelSample{{
			ChanID:           1,
			RemotePubkey:     "02stream",
			CapacitySat:      1_000_000,
			PendingHTLCCount: htlcCount,
			RemoteMaxHTLCs:   30,
		}},
	}
}

func TestAnalyzeFile_SampleCountCountsDuplicateTimestampsOnce(t *testing.T) {
	one := Snapshot{
		Timestamp: mustTime(t, "2026-03-04T00:00:00Z"),
		Channels: []ChannelSample{
			{ChanID: 21, CapacitySat: 1_000_000, PendingHTLCCount: 24, PendingHTLCValueSat: 20_000, RemoteMaxHTLCs: 30},
		},
	}
	second := Snapshot{
		Timestamp: mustTime(t, "2026-03-04T00:01:00Z"),
		Channels: []ChannelSample{
			{ChanID: 21, CapacitySat: 1_000_000, PendingHTLCCount: 24, PendingHTLCValueSat: 20_000, RemoteMaxHTLCs: 30},
		},
	}
	timeline := Timeline{Snapshots: []Snapshot{one, one, one, second}}
	path := writeTimelineFile(t, timeline)

	// Three copies of the same timestamp plus one later sample are two
	// distinct sampling points. With a three-sample window that is an
	// observed spike, not a sustained finding.
	opts := Options{MinSustainedSamples: 3, EmitObserved: true}
	got, count, err := AnalyzeFile(path, opts)
	if err != nil {
		t.Fatalf("AnalyzeFile: %v", err)
	}
	if count != 2 {
		t.Fatalf("sample count = %d, want 2", count)
	}
	if len(got) != 1 {
		t.Fatalf("findings = %d, want 1: %+v", len(got), got)
	}
	if sampleCount, _ := got[0].Evidence["sample_count"].(int); sampleCount != 2 {
		t.Fatalf("evidence sample_count = %d, want 2", sampleCount)
	}
	if got[0].Confidence != ConfidenceObserved {
		t.Fatalf("confidence = %q, want observed (two samples < three)", got[0].Confidence)
	}
	if want := Analyze(timeline, opts); !reflect.DeepEqual(want, got) {
		t.Fatalf("streaming diverged\nAnalyze=%+v\nAnalyzeFile=%+v", want, got)
	}
}
