package core

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"rizzbase/engine/storage"
)

func TestProjectIndexesPersistUpdateAndQuery(t *testing.T) {
	for _, paged := range []bool{false, true} {
		t.Run(map[bool]string{false: "v1", true: "v2"}[paged], func(t *testing.T) {
			path, passphrase, lobbyID := createIndexedTestProject(t, paged)
			if err := CreateProjectIndex(path, passphrase, "status", "meta.status"); err != nil {
				t.Fatal(err)
			}
			indexes, err := ListProjectIndexes(path, passphrase)
			if err != nil || len(indexes) != 1 || indexes[0] != (IndexDefinition{Name: "status", FieldPath: "meta.status"}) {
				t.Fatalf("ListProjectIndexes() = %+v, %v", indexes, err)
			}

			page, err := QueryYapPage(path, passphrase, lobbyID, QueryOptions{
				Where:   []Filter{{Field: "meta.status", Operator: "==", Value: json.RawMessage(`"open"`)}},
				OrderBy: &OrderBy{Field: "meta.rank", Direction: "asc"},
			})
			if err != nil || len(page.Yaps) != 3 ||
				page.Yaps[0].ID != "second" || page.Yaps[1].ID != "third" || page.Yaps[2].ID != "first" {
				t.Fatalf("indexed query = %+v, %v", page, err)
			}

			if err := ApplyProjectBatch(path, passphrase, []BatchMutation{
				{Operation: "yap.update", LobbyID: lobbyID, YapID: "first", Data: json.RawMessage(`{"meta":{"status":"closed","rank":9}}`)},
				{Operation: "yap.delete", LobbyID: lobbyID, YapID: "third"},
			}); err != nil {
				t.Fatal(err)
			}
			page, err = QueryYapPage(path, passphrase, lobbyID, QueryOptions{
				Where: []Filter{{Field: "meta.status", Operator: "==", Value: json.RawMessage(`"open"`)}},
			})
			if err != nil || len(page.Yaps) != 1 || page.Yaps[0].ID != "second" {
				t.Fatalf("post-batch indexed query = %+v, %v", page, err)
			}

			project, err := OpenProject(path, passphrase)
			if err != nil || len(project.Lobbies[lobbyID].Yaps) != 2 {
				t.Fatalf("index metadata changed Project payload: project=%+v err=%v", project, err)
			}
			sidecar := indexSidecarPath(path)
			encoded, err := os.ReadFile(sidecar)
			if err != nil {
				t.Fatal(err)
			}
			if string(encoded) == "" || containsBytes(encoded, []byte("open")) || containsBytes(encoded, []byte(passphrase)) {
				t.Fatal("index sidecar is empty or exposes plaintext")
			}
		})
	}
}

func TestIndexCatalogRebuildsAfterLegacyWriterAndRejectsCorruption(t *testing.T) {
	path, passphrase, lobbyID := createIndexedTestProject(t, false)
	if err := CreateProjectIndex(path, passphrase, "status", "meta.status"); err != nil {
		t.Fatal(err)
	}
	before, err := storage.SnapshotFingerprint(path)
	if err != nil {
		t.Fatal(err)
	}

	err = storage.Modify(path, passphrase, func(data []byte) ([]byte, error) {
		project, err := decodeProject(data)
		if err != nil {
			return nil, err
		}
		lobby := project.Lobbies[lobbyID]
		lobby.Yaps["first"] = json.RawMessage(`{"meta":{"status":"legacy","rank":1}}`)
		project.Lobbies[lobbyID] = lobby
		return marshalProject(project)
	})
	if err != nil {
		t.Fatal(err)
	}
	page, err := QueryYapPage(path, passphrase, lobbyID, QueryOptions{
		Where: []Filter{{Field: "meta.status", Operator: "==", Value: json.RawMessage(`"legacy"`)}},
	})
	if err != nil || len(page.Yaps) != 1 || page.Yaps[0].ID != "first" {
		t.Fatalf("query after legacy write = %+v, %v", page, err)
	}
	after, err := storage.SnapshotFingerprint(path)
	if err != nil || before == after {
		t.Fatalf("snapshot fingerprint did not change: %q %q %v", before, after, err)
	}
	catalog, found, err := readIndexCatalog(path, passphrase)
	if err != nil || !found || catalog.Snapshot != after {
		t.Fatalf("legacy write did not rebuild the sidecar: found=%v catalog=%+v err=%v", found, catalog, err)
	}

	if err := os.WriteFile(indexSidecarPath(path), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ListProjectIndexes(path, passphrase); err == nil {
		t.Fatal("corrupt index sidecar was silently ignored")
	}
	if _, err := QueryYapPage(path, passphrase, lobbyID, QueryOptions{}); err == nil {
		t.Fatal("query silently ignored a corrupt index sidecar")
	}
	if err := CreateYap(path, passphrase, lobbyID, "new", map[string]any{"meta": map[string]any{"status": "open"}}); err == nil {
		t.Fatal("write silently ignored a corrupt index sidecar")
	}
}

// A stale sidecar rebuild on the read path must not write its temporary
// file outside the project lock, where cleanup under the lock could remove
// it mid write. While the lock is held it serves the rebuilt catalog from
// memory and leaves the stale sidecar untouched.
func TestIndexRebuildDoesNotWriteSidecarWhileProjectLocked(t *testing.T) {
	path, passphrase, lobbyID := createIndexedTestProject(t, false)
	if err := CreateProjectIndex(path, passphrase, "status", "meta.status"); err != nil {
		t.Fatal(err)
	}
	if err := storage.Modify(path, passphrase, func(data []byte) ([]byte, error) {
		project, err := decodeProject(data)
		if err != nil {
			return nil, err
		}
		lobby := project.Lobbies[lobbyID]
		lobby.Yaps["first"] = json.RawMessage(`{"meta":{"status":"legacy","rank":1}}`)
		project.Lobbies[lobbyID] = lobby
		return marshalProject(project)
	}); err != nil {
		t.Fatal(err)
	}
	stale, err := os.ReadFile(indexSidecarPath(path))
	if err != nil {
		t.Fatal(err)
	}
	release, err := storage.AcquireProjectLock(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	page, err := QueryYapPage(path, passphrase, lobbyID, QueryOptions{
		Where: []Filter{{Field: "meta.status", Operator: "==", Value: json.RawMessage(`"legacy"`)}},
	})
	if err != nil || len(page.Yaps) != 1 || page.Yaps[0].ID != "first" {
		t.Fatalf("query while locked = %+v, %v", page, err)
	}
	current, err := os.ReadFile(indexSidecarPath(path))
	if err != nil {
		t.Fatal(err)
	}
	if string(current) != string(stale) {
		t.Fatal("sidecar was rewritten while the project lock was held")
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if _, err := ListProjectIndexes(path, passphrase); err != nil {
		t.Fatal(err)
	}
	fingerprint, err := storage.SnapshotFingerprint(path)
	if err != nil {
		t.Fatal(err)
	}
	catalog, found, err := readIndexCatalog(path, passphrase)
	if err != nil || !found || catalog.Snapshot != fingerprint {
		t.Fatalf("sidecar was not persisted after lock release: found=%v catalog=%+v err=%v", found, catalog, err)
	}
}

func TestIndexValidationAndDrop(t *testing.T) {
	path, passphrase, _ := createIndexedTestProject(t, false)
	for _, definition := range []IndexDefinition{
		{Name: "", FieldPath: "x"},
		{Name: "two words", FieldPath: "x"},
		{Name: "valid", FieldPath: "a..b"},
		{Name: "valid", FieldPath: "a.b.c.d.e.f.g.h.i"},
	} {
		if err := CreateProjectIndex(path, passphrase, definition.Name, definition.FieldPath); err == nil {
			t.Fatalf("accepted invalid index definition %+v", definition)
		}
	}
	if err := CreateProjectIndex(path, passphrase, "status", "meta.status"); err != nil {
		t.Fatal(err)
	}
	if err := DropProjectIndex(path, passphrase, "missing"); !errors.Is(err, ErrIndexNotFound) {
		t.Fatalf("DropProjectIndex(missing) = %v", err)
	}
	if err := DropProjectIndex(path, passphrase, "status"); err != nil {
		t.Fatal(err)
	}
	indexes, err := ListProjectIndexes(path, passphrase)
	if err != nil || len(indexes) != 0 {
		t.Fatalf("indexes after drop = %+v, %v", indexes, err)
	}
}

func createIndexedTestProject(t *testing.T, paged bool) (string, string, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "indexed.rizz")
	passphrase := "index-test-passphrase"
	var err error
	if paged {
		_, err = CreateProjectPaged(path, "index test", passphrase)
	} else {
		_, err = CreateProject(path, "index test", passphrase)
	}
	if err != nil {
		t.Fatal(err)
	}
	lobby, err := CreateLobby(path, passphrase, "general")
	if err != nil {
		t.Fatal(err)
	}
	for _, yap := range []YapInput{
		{ID: "first", Data: json.RawMessage(`{"meta":{"status":"open","rank":3}}`)},
		{ID: "second", Data: json.RawMessage(`{"meta":{"status":"open","rank":1}}`)},
		{ID: "third", Data: json.RawMessage(`{"meta":{"status":"open","rank":2}}`)},
	} {
		if err := CreateYap(path, passphrase, lobby.ID, yap.ID, yap.Data); err != nil {
			t.Fatal(err)
		}
	}
	return path, passphrase, lobby.ID
}

func containsBytes(haystack, needle []byte) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		match := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}
