package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestApplyProjectBatchIsOrderedAndAtomic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "batch.rizz")
	const passphrase = "batch-test-passphrase"
	if _, err := CreateProject(path, "batch", passphrase); err != nil {
		t.Fatal(err)
	}

	mutations := []BatchMutation{
		{Operation: "lobby.create", LobbyID: "batch-lobby", Name: "first"},
		{Operation: "yap.create", LobbyID: "batch-lobby", YapID: "one", Data: json.RawMessage(`{"value":1}`)},
		{Operation: "yap.update", LobbyID: "batch-lobby", YapID: "one", Data: json.RawMessage(`{"value":2}`)},
		{Operation: "yap.create", LobbyID: "batch-lobby", YapID: "temporary", Data: json.RawMessage(`null`)},
		{Operation: "yap.delete", LobbyID: "batch-lobby", YapID: "temporary"},
		{Operation: "lobby.create", LobbyID: "doomed-lobby", Name: "temporary"},
		{Operation: "yap.create", LobbyID: "doomed-lobby", YapID: "gone", Data: json.RawMessage(`true`)},
		{Operation: "lobby.delete", LobbyID: "doomed-lobby"},
		{Operation: "lobby.update", LobbyID: "batch-lobby", Name: "renamed"},
	}
	if err := ApplyProjectBatch(path, passphrase, mutations); err != nil {
		t.Fatalf("apply ordered batch: %v", err)
	}
	project, err := OpenProject(path, passphrase)
	if err != nil {
		t.Fatal(err)
	}
	lobby := project.Lobbies["batch-lobby"]
	if len(project.Lobbies) != 1 || lobby.Name != "renamed" || len(lobby.Yaps) != 1 || string(lobby.Yaps["one"]) != `{"value":2}` {
		t.Fatalf("batch result = %+v", lobby)
	}

	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	failed := []BatchMutation{
		{Operation: "lobby.update", LobbyID: "batch-lobby", Name: "must roll back"},
		{Operation: "yap.create", LobbyID: "batch-lobby", YapID: "two", Data: json.RawMessage(`true`)},
		{Operation: "yap.create", LobbyID: "batch-lobby", YapID: "one", Data: json.RawMessage(`false`)},
	}
	if err := ApplyProjectBatch(path, passphrase, failed); !errors.Is(err, ErrYapExists) {
		t.Fatalf("failed batch error = %v, want YAP_EXISTS", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("failed batch changed the project file")
	}
	project, err = OpenProject(path, passphrase)
	if err != nil {
		t.Fatal(err)
	}
	lobby = project.Lobbies["batch-lobby"]
	if lobby.Name != "renamed" || len(lobby.Yaps) != 1 {
		t.Fatalf("failed batch partially changed project: %+v", lobby)
	}
}

func TestApplyProjectBatchJournalsEachMutationAtomically(t *testing.T) {
	path := filepath.Join(t.TempDir(), "synced-batch.rizz")
	const passphrase = "synced-batch-test-passphrase"
	if _, err := CreateProject(path, "synced batch", passphrase); err != nil {
		t.Fatal(err)
	}
	if _, err := InitializeProjectSync(path, passphrase); err != nil {
		t.Fatal(err)
	}
	mutations := []BatchMutation{
		{Operation: "lobby.create", LobbyID: "sync-lobby", Name: "before"},
		{Operation: "yap.create", LobbyID: "sync-lobby", YapID: "entry", Data: json.RawMessage(`"first"`)},
		{Operation: "yap.update", LobbyID: "sync-lobby", YapID: "entry", Data: json.RawMessage(`"second"`)},
		{Operation: "lobby.update", LobbyID: "sync-lobby", Name: "after"},
	}
	if err := ApplyProjectBatch(path, passphrase, mutations); err != nil {
		t.Fatal(err)
	}
	project, err := OpenProject(path, passphrase)
	if err != nil {
		t.Fatal(err)
	}
	if project.Sync == nil {
		t.Fatal("sync journal is missing")
	}
	if len(project.Sync.Operations) != len(mutations) {
		t.Fatalf("sync journal has %d operations, want %d", len(project.Sync.Operations), len(mutations))
	}
	for i, operation := range project.Sync.Operations {
		if operation.ID.Sequence != uint64(i+1) {
			t.Fatalf("journal sequence at %d = %d, want %d", i, operation.ID.Sequence, i+1)
		}
	}

	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	err = ApplyProjectBatch(path, passphrase, []BatchMutation{
		{Operation: "yap.create", LobbyID: "sync-lobby", YapID: "uncommitted", Data: json.RawMessage(`true`)},
		{Operation: "yap.delete", LobbyID: "sync-lobby", YapID: "missing"},
	})
	if !errors.Is(err, ErrYapNotFound) {
		t.Fatalf("failed sync batch error = %v, want YAP_NOT_FOUND", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("failed synced batch changed project data or journal")
	}
}

func TestApplyProjectBatchOnPagedProject(t *testing.T) {
	path := filepath.Join(t.TempDir(), "paged-batch.rizz")
	const passphrase = "paged-batch-test-passphrase"
	if _, err := CreateProjectPaged(path, "paged batch", passphrase); err != nil {
		t.Fatal(err)
	}
	if err := ApplyProjectBatch(path, passphrase, []BatchMutation{
		{Operation: "lobby.create", LobbyID: "paged-lobby", Name: "before"},
		{Operation: "yap.create", LobbyID: "paged-lobby", YapID: "entry", Data: json.RawMessage(`"value"`)},
		{Operation: "lobby.update", LobbyID: "paged-lobby", Name: "after"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := ApplyProjectBatch(path, passphrase, []BatchMutation{
		{Operation: "yap.update", LobbyID: "paged-lobby", YapID: "entry", Data: json.RawMessage(`"not committed"`)},
		{Operation: "yap.delete", LobbyID: "paged-lobby", YapID: "missing"},
	}); !errors.Is(err, ErrYapNotFound) {
		t.Fatalf("failed paged batch error = %v, want YAP_NOT_FOUND", err)
	}
	project, err := OpenProject(path, passphrase)
	if err != nil {
		t.Fatal(err)
	}
	lobby := project.Lobbies["paged-lobby"]
	if lobby.Name != "after" || string(lobby.Yaps["entry"]) != `"value"` {
		t.Fatalf("failed paged batch was partially committed: %+v", lobby)
	}
}

func TestApplyProjectBatchRejectsInvalidShapeBeforeCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "invalid-batch.rizz")
	if _, err := CreateProject(path, "invalid batch", "passphrase"); err != nil {
		t.Fatal(err)
	}
	for _, mutations := range [][]BatchMutation{
		nil,
		make([]BatchMutation, MaxProjectBatchMutations+1),
		{{Operation: "yap.create", LobbyID: "lobby", YapID: "yap", Data: json.RawMessage(`{`)}},
		{{Operation: "unknown", LobbyID: "lobby"}},
	} {
		if err := ApplyProjectBatch(path, "passphrase", mutations); !errors.Is(err, ErrInvalidProjectMutation) {
			t.Errorf("ApplyProjectBatch(%d mutations) error = %v, want invalid mutation", len(mutations), err)
		}
	}
}
