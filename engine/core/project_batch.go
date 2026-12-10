package core

import (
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
// mutations under one project lock and one storage commit.
func ApplyProjectBatch(path, passphrase string, mutations []BatchMutation, lockWait ...time.Duration) error {
	if len(mutations) == 0 || len(mutations) > MaxProjectBatchMutations {
		return fmt.Errorf("%w: batch must contain 1 to %d mutations", ErrInvalidProjectMutation, MaxProjectBatchMutations)
	}
	for _, mutation := range mutations {
		if err := validateBatchMutation(mutation); err != nil {
			return err
		}
	}
	return modifyProject(path, passphrase, func(project *Project) error {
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
	}, lockWait...)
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
