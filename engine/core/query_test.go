package core

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"rizzbase/engine/storage"
)

func TestComparisons(t *testing.T) {
	for _, tc := range []struct {
		a, op, b string
		want     bool
	}{
		{"2", "==", "2.0", true}, {"2", "!=", `"2"`, true},
		{"9007199254740993", ">", "9007199254740992", true},
		{"1e3", "==", "1000", true}, {"2", ">=", "2", true},
		{"2", "<", "3", true}, {"2", "<=", "2", true},
		{`"a"`, "<", `"b"`, true}, {`true`, ">", `false`, false},
		{`null`, "==", `null`, true}, {`false`, "==", `null`, false},
		{`{"x":[1,null]}`, "==", `{"x":[1.0,null]}`, true},
		{`{"x":null}`, "==", `{"y":null}`, false},
		{`null`, "==", `{}`, false},
	} {
		a, _ := decodeValue([]byte(tc.a))
		b, _ := decodeValue([]byte(tc.b))
		if got := compare(a, tc.op, b); got != tc.want {
			t.Errorf("%s %s %s: %v", tc.a, tc.op, tc.b, got)
		}
	}
}

func TestQueryYaps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "query.rizz")
	if _, err := CreateProject(path, "query", "test-only"); err != nil {
		t.Fatal(err)
	}
	lobby, err := CreateLobby(path, "test-only", "general")
	if err != nil {
		t.Fatal(err)
	}
	for id, data := range map[string]string{
		"a": `{"score":2,"user":{"active":true}}`,
		"b": `{"score":3,"user":{"active":true}}`,
		"c": `{"score":4,"user":{"active":false}}`,
		"d": `null`,
		"e": `{"score":2,"user":{"active":false}}`,
		"f": `{"other":true}`,
		"g": `{"score":"alpha"}`,
		"h": `{"score":"beta"}`,
	} {
		if err := CreateYap(path, "test-only", lobby.ID, id, json.RawMessage(data)); err != nil {
			t.Fatal(err)
		}
	}
	one, zero, negative := 1, 0, -1
	filters := []Filter{{"score", ">=", json.RawMessage(`2`)}, {"user.active", "==", json.RawMessage(`true`)}}
	for _, tc := range []struct {
		options QueryOptions
		count   int
		invalid bool
	}{
		{QueryOptions{}, 8, false},
		{QueryOptions{Where: filters}, 2, false},
		{QueryOptions{Where: filters, Limit: &one}, 1, false},
		{QueryOptions{Limit: &zero}, 0, false},
		{QueryOptions{Where: []Filter{{"missing", "!=", json.RawMessage(`null`)}}}, 0, false},
		{QueryOptions{Limit: &negative}, 0, true},
		{QueryOptions{Where: []Filter{{"score", "bad", json.RawMessage(`2`)}}}, 0, true},
		{QueryOptions{Where: []Filter{{"user..active", "==", json.RawMessage(`true`)}}}, 0, true},
		{QueryOptions{Where: []Filter{{"score", "==", nil}}}, 0, true},
		{QueryOptions{OrderBy: &OrderBy{Field: "score", Direction: "up"}}, 0, true},
		{QueryOptions{OrderBy: &OrderBy{Field: "user..score", Direction: "asc"}}, 0, true},
	} {
		result, err := QueryYaps(path, "test-only", lobby.ID, tc.options)
		if (err != nil) != tc.invalid {
			t.Fatalf("unexpected error: %v", err)
		}
		if !tc.invalid && len(result) != tc.count {
			t.Fatalf("wanted %d, got %v", tc.count, result)
		}
		if tc.count > 0 && result[0].ID != "a" {
			t.Fatal("unstable ordering")
		}
	}
	for _, tc := range []struct {
		direction string
		want      []string
	}{
		{"asc", []string{"a", "e", "b", "c", "g", "h", "d", "f"}},
		{"desc", []string{"c", "b", "a", "e", "h", "g", "d", "f"}},
	} {
		result, err := QueryYaps(path, "test-only", lobby.ID, QueryOptions{
			OrderBy: &OrderBy{Field: "score", Direction: tc.direction},
		})
		if err != nil {
			t.Fatal(err)
		}
		got := make([]string, len(result))
		for i, yap := range result {
			got[i] = yap.ID
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s order = %v, want %v", tc.direction, got, tc.want)
		}
	}
	limit := 1
	result, err := QueryYaps(path, "test-only", lobby.ID, QueryOptions{
		Where:   []Filter{{"score", ">=", json.RawMessage(`3`)}},
		OrderBy: &OrderBy{Field: "score", Direction: "desc"},
		Limit:   &limit,
	})
	if err != nil || len(result) != 1 || result[0].ID != "c" {
		t.Fatalf("ordered filter+limit = %v, %v", result, err)
	}
	page, err := QueryYapPage(path, "test-only", lobby.ID, QueryOptions{Limit: &one})
	if err != nil || len(page.Yaps) != 1 || page.Yaps[0].ID != "a" || page.NextCursor == "" {
		t.Fatalf("first page = %#v, %v", page, err)
	}
	pageOptions := QueryOptions{Limit: &one, Cursor: page.NextCursor}
	page, err = QueryYapPage(path, "test-only", lobby.ID, pageOptions)
	if err != nil || len(page.Yaps) != 1 || page.Yaps[0].ID != "b" || page.NextCursor == "" {
		t.Fatalf("second page = %#v, %v", page, err)
	}
	if _, err := QueryYapPage(path, "test-only", lobby.ID, QueryOptions{
		Where: []Filter{{"score", ">", json.RawMessage(`1`)}}, Limit: &one, Cursor: pageOptions.Cursor,
	}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("accepted cursor for a different query: %v", err)
	}
	if _, err := QueryYapPage(path, "test-only", "different-lobby", pageOptions); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("accepted cursor for a different Lobby: %v", err)
	}
	if _, err := QueryYapPage(filepath.Join(t.TempDir(), "different.rizz"), "test-only", lobby.ID, pageOptions); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("accepted cursor for a different project: %v", err)
	}
	if _, err := QueryYapPage(path, "test-only", lobby.ID, QueryOptions{Limit: &one, Cursor: "invalid"}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("accepted malformed cursor: %v", err)
	}
	if _, err := QueryYaps(path, "wrong", lobby.ID, QueryOptions{}); err == nil {
		t.Fatal("accepted wrong passphrase")
	}
	if _, err := QueryYaps(path, "test-only", "missing", QueryOptions{}); err != ErrLobbyNotFound {
		t.Fatal(err)
	}
}

func TestPagedQueryStreamsFilteredOrderedPages(t *testing.T) {
	path := filepath.Join(t.TempDir(), "paged-query.rizz")
	if _, err := CreateProjectPaged(path, "paged query", "test-only"); err != nil {
		t.Fatal(err)
	}
	lobby, err := CreateLobby(path, "test-only", "general")
	if err != nil {
		t.Fatal(err)
	}
	inputs := []YapInput{
		{ID: "one", Data: json.RawMessage(`{"score":2,"active":true}`)},
		{ID: "two", Data: json.RawMessage(`{"score":7,"active":true}`)},
		{ID: "three", Data: json.RawMessage(`{"score":5,"active":false}`)},
		{ID: "four", Data: json.RawMessage(`{"score":9,"active":true}`)},
		{ID: "five", Data: json.RawMessage(`{"score":4,"active":true}`)},
	}
	if _, err := CreateYaps(path, "test-only", lobby.ID, inputs); err != nil {
		t.Fatal(err)
	}
	limit := 2
	options := QueryOptions{
		Where:   []Filter{{Field: "active", Operator: "==", Value: json.RawMessage(`true`)}},
		OrderBy: &OrderBy{Field: "score", Direction: "desc"},
		Limit:   &limit,
	}
	first, err := QueryYapPage(path, "test-only", lobby.ID, options)
	if err != nil {
		t.Fatal(err)
	}
	if got := []string{first.Yaps[0].ID, first.Yaps[1].ID}; !reflect.DeepEqual(got, []string{"four", "two"}) {
		t.Fatalf("first page IDs = %v", got)
	}
	if first.NextCursor == "" {
		t.Fatal("first page did not return a continuation cursor")
	}
	options.Cursor = first.NextCursor
	second, err := QueryYapPage(path, "test-only", lobby.ID, options)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Yaps) != 2 || second.Yaps[0].ID != "five" || second.Yaps[1].ID != "one" || second.NextCursor != "" {
		t.Fatalf("second page = %#v", second)
	}
}

func TestPagedQueryPathExtractionMatchesJSONFieldLookup(t *testing.T) {
	tests := []string{
		`{"user":{"active":false,"active":true},"active":false,"act\u0069ve":true}`,
		`{"user":{"active":true},"user":{"rank":3}}`,
		`{"user":{"active":null,"rank":[1,{"score":2}]},"active":{"nested":true}}`,
		`null`,
	}
	options := QueryOptions{
		Where: []Filter{
			{Field: "active", Operator: "==", Value: json.RawMessage(`true`)},
			{Field: "user.active", Operator: "==", Value: json.RawMessage(`true`)},
			{Field: "user.rank", Operator: "==", Value: json.RawMessage(`[1,{"score":2}]`)},
		},
		OrderBy: &OrderBy{Field: "user", Direction: "asc"},
	}
	paths, values := makeQueryPathTree(options, nil)
	for _, input := range tests {
		document, err := decodeValue([]byte(input))
		if err != nil {
			t.Fatal(err)
		}
		for index := range values {
			values[index] = queryFieldValue{}
		}
		if err := extractQueryPaths([]byte(input), paths, values); err != nil {
			t.Fatalf("extract %s: %v", input, err)
		}
		for index, filter := range options.Where {
			want, exists := fieldValue(document, filter.Field)
			got := values[index]
			if got.present != exists || (exists && !equalJSON(got.value, want)) {
				t.Errorf("field %q in %s = %#v (present %v), want %#v (present %v)",
					filter.Field, input, got.value, got.present, want, exists)
			}
		}
		want, exists := fieldValue(document, options.OrderBy.Field)
		got := values[len(options.Where)]
		if got.present != exists || (exists && !equalJSON(got.value, want)) {
			t.Errorf("order field %q in %s = %#v (present %v), want %#v (present %v)",
				options.OrderBy.Field, input, got.value, got.present, want, exists)
		}
	}
}

func TestPagedQueryRejectsNonCanonicalMapOrder(t *testing.T) {
	const timestamp = "2026-01-01T00:00:00Z"
	tests := []struct {
		name    string
		lobbies string
		lobbyID string
	}{
		{
			name: "lobby keys",
			lobbies: `{"z":{"id":"z","name":"last","createdAt":"` + timestamp +
				`","yaps":{}},"a":{"id":"a","name":"first","createdAt":"` + timestamp + `","yaps":{}}}`,
			lobbyID: "a",
		},
		{
			name: "Yap keys",
			lobbies: `{"lobby":{"id":"lobby","name":"general","createdAt":"` + timestamp +
				`","yaps":{"b":{"score":2},"a":{"score":1}}}}`,
			lobbyID: "lobby",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "non-canonical.rizz")
			project := `{"version":1,"name":"query","createdAt":"` + timestamp + `","lobbies":` + test.lobbies + `}`
			if err := storage.CreatePaged(path, "test-only", []byte(project)); err != nil {
				t.Fatal(err)
			}
			if _, err := QueryYaps(path, "test-only", test.lobbyID, QueryOptions{}); err == nil {
				t.Fatal("query accepted a non-canonical map")
			}
		})
	}
}

func TestQueryOrdersLargeNumbersExactly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large-numbers.rizz")
	if _, err := CreateProject(path, "query", "test-only"); err != nil {
		t.Fatal(err)
	}
	lobby, err := CreateLobby(path, "test-only", "general")
	if err != nil {
		t.Fatal(err)
	}
	for id, data := range map[string]string{
		"larger":  `{"score":9007199254740993}`,
		"smaller": `{"score":9007199254740992}`,
	} {
		if err := CreateYap(path, "test-only", lobby.ID, id, json.RawMessage(data)); err != nil {
			t.Fatal(err)
		}
	}

	result, err := QueryYaps(path, "test-only", lobby.ID, QueryOptions{
		OrderBy: &OrderBy{Field: "score", Direction: "asc"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result) != 2 || result[0].ID != "smaller" || result[1].ID != "larger" {
		t.Fatalf("large-number order = %#v", result)
	}
}

func TestQueryYapCursorPagination(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pagination.rizz")
	if _, err := CreateProject(path, "query", "test-only"); err != nil {
		t.Fatal(err)
	}
	lobby, err := CreateLobby(path, "test-only", "general")
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"a", "b", "c"} {
		data := []string{`{"score":1}`, `{"score":2}`, `{"score":3}`}[i]
		if err := CreateYap(path, "test-only", lobby.ID, id, json.RawMessage(data)); err != nil {
			t.Fatal(err)
		}
	}

	limit := 1
	first, err := QueryYapPage(path, "test-only", lobby.ID, QueryOptions{
		OrderBy: &OrderBy{Field: "score", Direction: "asc"},
		Limit:   &limit,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Yaps) != 1 || first.Yaps[0].ID != "a" || first.NextCursor == "" {
		t.Fatalf("first page = %#v", first)
	}

	second, err := QueryYapPage(path, "test-only", lobby.ID, QueryOptions{
		OrderBy: &OrderBy{Field: "score", Direction: "asc"},
		Limit:   &limit,
		Cursor:  first.NextCursor,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Yaps) != 1 || second.Yaps[0].ID != "b" || second.NextCursor == "" {
		t.Fatalf("second page = %#v", second)
	}

	third, err := QueryYapPage(path, "test-only", lobby.ID, QueryOptions{
		OrderBy: &OrderBy{Field: "score", Direction: "asc"},
		Limit:   &limit,
		Cursor:  second.NextCursor,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(third.Yaps) != 1 || third.Yaps[0].ID != "c" || third.NextCursor != "" {
		t.Fatalf("third page = %#v", third)
	}

	if _, err := QueryYapPage(path, "test-only", lobby.ID, QueryOptions{Cursor: "not-a-valid-cursor"}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("invalid cursor error = %v", err)
	}
}
