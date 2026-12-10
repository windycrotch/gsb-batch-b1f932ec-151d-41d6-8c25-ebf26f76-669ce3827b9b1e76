package hscore

import (
	"testing"

	"github.com/hexis-revival/hbxml"
	"github.com/hexis-revival/hexagon/common"
)

func TestResolveBeatmapsExplicitVersionMatch(t *testing.T) {
	objects := map[string]*hbxml.Beatmap{
		"a.hbxml": {Meta: hbxml.Meta{MapVersionID: 7}},
		"b.hbxml": {Meta: hbxml.Meta{MapVersionID: 9}},
	}
	rows := []common.Beatmap{
		{Id: 7, Filename: ""},
		{Id: 9, Filename: ""},
	}

	mapping, err := ResolveBeatmaps(objects, rows)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if mapping["a.hbxml"].Id != 7 || mapping["b.hbxml"].Id != 9 {
		t.Fatalf("explicit mapping wrong: %+v", mapping)
	}
}

func TestResolveBeatmapsOrderFallbackForPlaceholderIds(t *testing.T) {
	// Fresh package: hbxml carries placeholder mapVersionId=0, rows are new.
	objects := map[string]*hbxml.Beatmap{
		"song/[Normal].hbxml": {Meta: hbxml.Meta{MapVersionID: 0}},
	}
	rows := []common.Beatmap{{Id: 42, Filename: ""}}

	mapping, err := ResolveBeatmaps(objects, rows)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if mapping["song/[Normal].hbxml"].Id != 42 {
		t.Fatalf("expected order fallback to beatmap 42, got %+v", mapping)
	}
}

func TestResolveBeatmapsFilenameMatch(t *testing.T) {
	objects := map[string]*hbxml.Beatmap{
		"beatmap.hbxml": {Meta: hbxml.Meta{MapVersionID: 0}},
	}
	rows := []common.Beatmap{{Id: 5, Filename: "beatmap.hbxml"}}

	mapping, err := ResolveBeatmaps(objects, rows)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if mapping["beatmap.hbxml"].Id != 5 {
		t.Fatalf("expected filename match to beatmap 5")
	}
}

func TestResolveBeatmapsCountMismatch(t *testing.T) {
	objects := map[string]*hbxml.Beatmap{
		"a.hbxml": {Meta: hbxml.Meta{}},
	}
	rows := []common.Beatmap{{Id: 1}, {Id: 2}}

	if _, err := ResolveBeatmaps(objects, rows); err == nil {
		t.Fatal("expected count mismatch error")
	}
}

func TestResolveBeatmapsIsBijection(t *testing.T) {
	objects := map[string]*hbxml.Beatmap{
		"z.hbxml": {Meta: hbxml.Meta{MapVersionID: 0}},
		"a.hbxml": {Meta: hbxml.Meta{MapVersionID: 0}},
		"m.hbxml": {Meta: hbxml.Meta{MapVersionID: 0}},
	}
	rows := []common.Beatmap{{Id: 10}, {Id: 20}, {Id: 30}}

	mapping, err := ResolveBeatmaps(objects, rows)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	seen := map[int]bool{}
	for file, row := range mapping {
		if seen[row.Id] {
			t.Fatalf("beatmap %d mapped twice", row.Id)
		}
		seen[row.Id] = true
		if row == nil {
			t.Fatalf("nil mapping for %s", file)
		}
	}
	if len(seen) != 3 {
		t.Fatalf("expected 3 distinct mappings, got %d", len(seen))
	}
}
