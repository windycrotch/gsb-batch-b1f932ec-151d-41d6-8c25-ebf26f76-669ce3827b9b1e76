package core

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const MaxProjectBatchMutations = 100

var ErrInvalidProjectMutation = errors.New("invalid project mutation")

// BatchMutation describes one ordered Lobby or Yap mutation.
type BatchMutation struct {
	Operation string          `json:"operation"`
	LobbyID   string          `json:"lobbyId,omitempty"`
	YapID     string          `json:"yapId,omitempty"`
	Name      string          `json:"name,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
}

// ApplyProjectBatch validates and applies a bounded sequence of Lobby and Yap
// mutations as one atomic transaction.
//
// The batch runs under the project lock and is published with a single project
// snapshot commit plus the matching index catalog rebuild. If any mutation is
// invalid or conflicts, or the index commit fails, the project file, the sync
// journal, the batch receipt and the index sidecar are restored to their
// pre-batch state and the returned error describes the failure. A caller may
// retry the exact same batch: a committed batch is recognized by its
// content-addressed receipt and replayed as a no-op, so retries never create
// duplicate lobbies, yaps, events or journal operations.
//
// When lockWait is omitted the call fails immediately with storage.ErrBusy if
// another writer holds the project lock. Passing a positive duration bounds
// the wait for a concurrent batch; on timeout the call returns a typed
// storage.BusyError without touching the project.
func ApplyProjectBatch(path, passphrase string, mutations []BatchMutation, lockWait ...time.Duration) error {
	if len(mutations) == 0 || len(mutations) > MaxProjectBatchMutations {
		return fmt.Errorf("%w: batch must contain 1 to %d mutations", ErrInvalidProjectMutation, MaxProjectBatchMutations)
	}
	for _, mutation := range mutations {
		if err := validateBatchMutation(mutation); err != nil {
			return err
		}
	}
	batchKey, err := batchCommitKey(mutations)
	if err != nil {
		return err
	}
	return modifyProject(path, passphrase, func(project *Project) error {
		// Idempotent replay of a batch whose commit already landed (for
		// example the caller timed out waiting on the engine response). The
		// receipt is part of the same encrypted snapshot, so a rolled-back
		// failed attempt never reaches this branch.
		if findBatchCommitReceipt(project, batchKey) != nil {
			return nil
		}
		if err := applyBatchMutations(project, mutations); err != nil {
			return err
		}
		project.BatchCommits = appendBatchCommitReceipt(project.BatchCommits, BatchCommitReceipt{
			Key:         batchKey,
			CommittedAt: time.Now().UTC(),
			Mutations:   len(mutations),
		})
		return nil
	}, lockWait...)
}

// applyBatchMutations applies the ordered mutations to an already decoded
// project. It only mutates the in-memory snapshot; persistence and rollback
// are owned by modifyProject/storage.
func applyBatchMutations(project *Project, mutations []BatchMutation) error {
	for _, mutation := range mutations {
		switch mutation.Operation {
		case "lobby.create":
			if _, exists := project.Lobbies[mutation.LobbyID]; exists {
				return ErrLobbyExists
			}
			lobby := Lobby{
				ID: mutation.LobbyID, Name: strings.TrimSpace(mutation.Name),
				CreatedAt: time.Now().UTC(), Yaps: map[string]json.RawMessage{},
			}
			project.Lobbies[lobby.ID] = lobby
			if err := recordProjectSyncMutation(project, lobbyOperationKey(lobby.ID), lobbyMetadata(lobby), false); err != nil {
				return err
			}
		case "lobby.update":
			lobby, exists := project.Lobbies[mutation.LobbyID]
			if !exists {
				return ErrLobbyNotFound
			}
			lobby.Name = strings.TrimSpace(mutation.Name)
			project.Lobbies[lobby.ID] = lobby
			if err := recordProjectSyncMutation(project, lobbyOperationKey(lobby.ID), lobbyMetadata(lobby), false); err != nil {
				return err
			}
		case "lobby.delete":
			if _, exists := project.Lobbies[mutation.LobbyID]; !exists {
				return ErrLobbyNotFound
			}
			delete(project.Lobbies, mutation.LobbyID)
			if err := recordProjectSyncMutation(project, lobbyOperationKey(mutation.LobbyID), nil, true); err != nil {
				return err
			}
		case "yap.create", "yap.update", "yap.delete":
			lobby, exists := project.Lobbies[mutation.LobbyID]
			if !exists {
				return ErrLobbyNotFound
			}
			_, yapExists := lobby.Yaps[mutation.YapID]
			switch mutation.Operation {
			case "yap.create":
				if yapExists {
					return ErrYapExists
				}
				lobby.Yaps[mutation.YapID] = append(json.RawMessage(nil), mutation.Data...)
				if err := recordProjectSyncMutation(project, yapOperationKey(mutation.LobbyID, mutation.YapID), mutation.Data, false); err != nil {
					return err
				}
			case "yap.update":
				if !yapExists {
					return ErrYapNotFound
				}
				lobby.Yaps[mutation.YapID] = append(json.RawMessage(nil), mutation.Data...)
				if err := recordProjectSyncMutation(project, yapOperationKey(mutation.LobbyID, mutation.YapID), mutation.Data, false); err != nil {
					return err
				}
			case "yap.delete":
				if !yapExists {
					return ErrYapNotFound
				}
				delete(lobby.Yaps, mutation.YapID)
				if err := recordProjectSyncMutation(project, yapOperationKey(mutation.LobbyID, mutation.YapID), nil, true); err != nil {
					return err
				}
			}
			project.Lobbies[mutation.LobbyID] = lobby
		}
	}
	return nil
}

// batchCommitKey returns a stable content identity for an exact batch sequence.
// JSON values inside mutations are canonicalized (object keys sorted by the
// encoder, insignificant whitespace removed) so retries built from the same
// logical payload derive the same receipt key.
func batchCommitKey(mutations []BatchMutation) (string, error) {
	canonical := make([]BatchMutation, len(mutations))
	for i, mutation := range mutations {
		if len(mutation.Data) > 0 {
			var value any
			decoder := json.NewDecoder(bytes.NewReader(mutation.Data))
			decoder.UseNumber()
			if err := decoder.Decode(&value); err != nil {
				return "", fmt.Errorf("%w: batch data is not valid JSON: %v", ErrInvalidProjectMutation, err)
			}
			normalized, err := json.Marshal(value)
			if err != nil {
				return "", fmt.Errorf("%w: canonicalize batch data: %v", ErrInvalidProjectMutation, err)
			}
			mutation.Data = normalized
		}
		canonical[i] = mutation
	}
	encoded, err := json.Marshal(canonical)
	if err != nil {
		return "", fmt.Errorf("%w: encode batch identity: %v", ErrInvalidProjectMutation, err)
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

func findBatchCommitReceipt(project *Project, key string) *BatchCommitReceipt {
	for i := range project.BatchCommits {
		if project.BatchCommits[i].Key == key {
			return &project.BatchCommits[i]
		}
	}
	return nil
}

// appendBatchCommitReceipt records a committed batch, retaining at most
// MaxProjectBatchCommits newest receipts.
func appendBatchCommitReceipt(receipts []BatchCommitReceipt, receipt BatchCommitReceipt) []BatchCommitReceipt {
	receipts = append(receipts, receipt)
	if len(receipts) > MaxProjectBatchCommits {
		receipts = append([]BatchCommitReceipt(nil), receipts[len(receipts)-MaxProjectBatchCommits:]...)
	}
	return receipts
}

func validateBatchMutation(mutation BatchMutation) error {
	invalid := func(message string) error {
		return fmt.Errorf("%w: %s", ErrInvalidProjectMutation, message)
	}
	if !validID(mutation.LobbyID) {
		return invalid("Lobby IDs must be between 1 and 128 bytes")
	}
	switch mutation.Operation {
	case "lobby.create", "lobby.update":
		if mutation.YapID != "" || len(mutation.Data) != 0 {
			return invalid(mutation.Operation + " accepts only lobbyId and name")
		}
		if strings.TrimSpace(mutation.Name) == "" || len(mutation.Name) > 256 {
			return invalid("Lobby names must be between 1 and 256 bytes")
		}
	case "lobby.delete":
		if mutation.YapID != "" || mutation.Name != "" || len(mutation.Data) != 0 {
			return invalid("lobby.delete accepts only lobbyId")
		}
	case "yap.create", "yap.update":
		if mutation.Name != "" {
			return invalid(mutation.Operation + " does not accept name")
		}
		if !validID(mutation.YapID) {
			return invalid("Yap IDs must be between 1 and 128 bytes")
		}
		if !json.Valid(mutation.Data) {
			return invalid(mutation.Operation + " requires valid JSON data")
		}
	case "yap.delete":
		if mutation.Name != "" || len(mutation.Data) != 0 {
			return invalid("yap.delete accepts only lobbyId and yapId")
		}
		if !validID(mutation.YapID) {
			return invalid("Yap IDs must be between 1 and 128 bytes")
		}
	default:
		return invalid("operation must be lobby.create, lobby.update, lobby.delete, yap.create, yap.update, or yap.delete")
	}
	return nil
}

func lobbyMetadata(lobby Lobby) Lobby {
	return Lobby{
		ID: lobby.ID, Name: lobby.Name, CreatedAt: lobby.CreatedAt,
		Yaps: map[string]json.RawMessage{},
	}
}
