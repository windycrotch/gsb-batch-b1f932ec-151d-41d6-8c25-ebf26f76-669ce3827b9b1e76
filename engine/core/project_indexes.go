package core

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	rizzcrypto "rizzbase/engine/crypto"
	"rizzbase/engine/encoding"
	"rizzbase/engine/storage"
)

const (
	MaxProjectIndexes      = 16
	MaxIndexNameBytes      = 64
	MaxIndexFieldPathBytes = 256
	MaxIndexPathDepth      = 8
	MaxIndexSegmentBytes   = 64
	MaxIndexEntries        = 50_000
	MaxIndexScalarBytes    = 512
	indexCatalogVersion    = 1
	indexLockWait          = time.Second
)

var (
	ErrIndexNotFound = errors.New("Project index not found.")
	ErrIndexExists   = errors.New("Project index already exists.")
	ErrIndexLimit    = errors.New("Project index exceeds the supported size limits.")
	indexNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`)
)

type IndexDefinition struct {
	Name      string `json:"name"`
	FieldPath string `json:"fieldPath"`
}

type indexCatalog struct {
	Version  int           `json:"version"`
	Snapshot string        `json:"snapshot"`
	Ready    bool          `json:"ready"`
	Indexes  []storedIndex `json:"indexes"`
}

type storedIndex struct {
	Name      string       `json:"name"`
	FieldPath string       `json:"fieldPath"`
	Usable    bool         `json:"usable"`
	Entries   []indexEntry `json:"entries"`
}

type indexEntry struct {
	LobbyID     string          `json:"lobbyId"`
	YapID       string          `json:"yapId"`
	Value       json.RawMessage `json:"value,omitempty"`
	Unsupported bool            `json:"unsupported,omitempty"`
}

type scalarIndexLookup struct {
	indexes map[string]map[string]indexedValue
}

type indexedValue struct {
	value   any
	present bool
}

func CreateProjectIndex(path, passphrase, name, fieldPath string) error {
	definition := IndexDefinition{Name: name, FieldPath: fieldPath}
	if err := validateIndexDefinition(definition); err != nil {
		return err
	}
	release, err := storage.AcquireProjectLock(path, indexLockWait)
	if err != nil {
		return err
	}
	defer func() { _ = release() }()

	data, err := storage.Read(path, passphrase)
	if err != nil {
		return err
	}
	defer clear(data)
	project, err := decodeProject(data)
	if err != nil {
		return err
	}
	fingerprint, err := storage.SnapshotFingerprint(path)
	if err != nil {
		return err
	}
	catalog, found, err := readIndexCatalog(path, passphrase)
	if err != nil {
		return err
	}
	definitions := []IndexDefinition{}
	if found {
		definitions = indexDefinitions(catalog)
	}
	replaced := false
	for i := range definitions {
		if definitions[i].Name != name {
			continue
		}
		if definitions[i].FieldPath != fieldPath {
			return ErrIndexExists
		}
		replaced = true
	}
	if !replaced {
		if len(definitions) >= MaxProjectIndexes {
			return fmt.Errorf("%w: at most %d indexes are allowed", ErrIndexLimit, MaxProjectIndexes)
		}
		definitions = append(definitions, definition)
	}
	next, err := buildIndexCatalog(project, definitions, fingerprint)
	if err != nil {
		return err
	}
	if !next.Ready {
		return ErrIndexLimit
	}
	return writeIndexCatalog(path, passphrase, next)
}

func ListProjectIndexes(path, passphrase string) ([]IndexDefinition, error) {
	catalog, _, found, err := loadCurrentIndexCatalog(path, passphrase)
	if err != nil || !found {
		return []IndexDefinition{}, err
	}
	return indexDefinitions(catalog), nil
}

func DropProjectIndex(path, passphrase, name string) error {
	if !indexNamePattern.MatchString(name) || len(name) > MaxIndexNameBytes {
		return errors.New("index name must be 1-64 ASCII letters, digits, underscores, or hyphens and start with a letter")
	}
	release, err := storage.AcquireProjectLock(path, indexLockWait)
	if err != nil {
		return err
	}
	defer func() { _ = release() }()

	data, err := storage.Read(path, passphrase)
	if err != nil {
		return err
	}
	defer clear(data)
	project, err := decodeProject(data)
	if err != nil {
		return err
	}
	fingerprint, err := storage.SnapshotFingerprint(path)
	if err != nil {
		return err
	}
	catalog, found, err := readIndexCatalog(path, passphrase)
	if err != nil {
		return err
	}
	if !found {
		return ErrIndexNotFound
	}
	definitions := indexDefinitions(catalog)
	nextDefinitions := definitions[:0]
	dropped := false
	for _, definition := range definitions {
		if definition.Name == name {
			dropped = true
			continue
		}
		nextDefinitions = append(nextDefinitions, definition)
	}
	if !dropped {
		return ErrIndexNotFound
	}
	next, err := buildIndexCatalog(project, nextDefinitions, fingerprint)
	if err != nil {
		return err
	}
	if !next.Ready {
		next = disabledIndexCatalog(nextDefinitions, fingerprint)
	}
	return writeIndexCatalog(path, passphrase, next)
}

func validateIndexDefinition(definition IndexDefinition) error {
	if len(definition.Name) == 0 || len(definition.Name) > MaxIndexNameBytes || !indexNamePattern.MatchString(definition.Name) {
		return errors.New("index name must be 1-64 ASCII letters, digits, underscores, or hyphens and start with a letter")
	}
	if len(definition.FieldPath) == 0 || len(definition.FieldPath) > MaxIndexFieldPathBytes {
		return fmt.Errorf("index field path must be 1-%d bytes", MaxIndexFieldPathBytes)
	}
	segments := strings.Split(definition.FieldPath, ".")
	if len(segments) > MaxIndexPathDepth {
		return fmt.Errorf("index field path must have at most %d segments", MaxIndexPathDepth)
	}
	for _, segment := range segments {
		if len(segment) == 0 || len(segment) > MaxIndexSegmentBytes || strings.TrimSpace(segment) != segment {
			return fmt.Errorf("each index field-path segment must be 1-%d bytes without surrounding whitespace", MaxIndexSegmentBytes)
		}
	}
	return nil
}

func buildIndexCatalog(project *Project, definitions []IndexDefinition, fingerprint string) (*indexCatalog, error) {
	catalog := &indexCatalog{
		Version: indexCatalogVersion, Snapshot: fingerprint, Ready: true,
		Indexes: make([]storedIndex, len(definitions)),
	}
	for i, definition := range definitions {
		if err := validateIndexDefinition(definition); err != nil {
			return nil, err
		}
		index := storedIndex{
			Name: definition.Name, FieldPath: definition.FieldPath,
			Usable: true, Entries: make([]indexEntry, 0),
		}
		for lobbyID, lobby := range project.Lobbies {
			for yapID, raw := range lobby.Yaps {
				value, exists, err := indexFieldValue(raw, definition.FieldPath)
				if err != nil {
					return nil, err
				}
				if !exists {
					continue
				}
				if !isIndexScalar(value) || len(value) > MaxIndexScalarBytes {
					index.Usable = false
					continue
				}
				index.Entries = append(index.Entries, indexEntry{
					LobbyID: lobbyID, YapID: yapID, Value: append(json.RawMessage(nil), value...),
				})
				if len(index.Entries) > MaxIndexEntries {
					return nil, ErrIndexLimit
				}
			}
		}
		sort.Slice(index.Entries, func(i, j int) bool {
			if index.Entries[i].LobbyID != index.Entries[j].LobbyID {
				return index.Entries[i].LobbyID < index.Entries[j].LobbyID
			}
			return index.Entries[i].YapID < index.Entries[j].YapID
		})
		if !index.Usable {
			for i := range index.Entries {
				clear(index.Entries[i].Value)
			}
			index.Entries = []indexEntry{}
		}
		catalog.Indexes[i] = index
	}
	serialized, err := json.Marshal(catalog)
	if err != nil {
		return nil, err
	}
	defer clear(serialized)
	if len(serialized) > storage.MaxFileSize/2 {
		return nil, ErrIndexLimit
	}
	return catalog, nil
}

func disabledIndexCatalog(definitions []IndexDefinition, fingerprint string) *indexCatalog {
	catalog := &indexCatalog{
		Version: indexCatalogVersion, Snapshot: fingerprint, Ready: false,
		Indexes: make([]storedIndex, len(definitions)),
	}
	for i, definition := range definitions {
		catalog.Indexes[i] = storedIndex{
			Name: definition.Name, FieldPath: definition.FieldPath,
			Usable: false, Entries: []indexEntry{},
		}
	}
	return catalog
}

func indexFieldValue(data []byte, path string) (json.RawMessage, bool, error) {
	value, err := decodeValue(data)
	if err != nil {
		return nil, false, err
	}
	for _, segment := range strings.Split(path, ".") {
		object, ok := value.(map[string]any)
		if !ok {
			return nil, false, nil
		}
		value, ok = object[segment]
		if !ok {
			return nil, false, nil
		}
	}
	raw, err := json.Marshal(value)
	return raw, true, err
}

func isIndexScalar(raw []byte) bool {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return false
	}
	switch item := value.(type) {
	case nil, bool:
		return true
	case string:
		return len(item) <= MaxIndexScalarBytes
	case json.Number:
		return len(item) <= 128
	default:
		return false
	}
}

func indexDefinitions(catalog *indexCatalog) []IndexDefinition {
	definitions := make([]IndexDefinition, len(catalog.Indexes))
	for i, index := range catalog.Indexes {
		definitions[i] = IndexDefinition{Name: index.Name, FieldPath: index.FieldPath}
	}
	return definitions
}

func readIndexCatalog(path, passphrase string) (*indexCatalog, bool, error) {
	sidecar := indexSidecarPath(path)
	info, err := os.Lstat(sidecar)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() || info.Size() > storage.MaxFileSize {
		return nil, false, errors.New("encrypted index sidecar is invalid or too large")
	}
	text, err := os.ReadFile(sidecar)
	if err != nil {
		return nil, false, err
	}
	defer clear(text)
	envelope, err := encoding.Decode(string(text))
	if err != nil {
		return nil, false, fmt.Errorf("decode encrypted index sidecar: %w", err)
	}
	plaintext, err := rizzcrypto.Open(envelope, passphrase)
	clear(envelope)
	if err != nil {
		return nil, false, fmt.Errorf("authenticate encrypted index sidecar: %w", err)
	}
	defer clear(plaintext)
	decoder := json.NewDecoder(bytes.NewReader(plaintext))
	decoder.DisallowUnknownFields()
	var catalog indexCatalog
	if err := decoder.Decode(&catalog); err != nil {
		return nil, false, fmt.Errorf("decode encrypted index catalog: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, false, errors.New("encrypted index catalog has trailing data")
	}
	if err := validateIndexCatalog(&catalog); err != nil {
		return nil, false, err
	}
	return &catalog, true, nil
}

func validateIndexCatalog(catalog *indexCatalog) error {
	if catalog.Version != indexCatalogVersion || len(catalog.Snapshot) != 64 {
		return errors.New("encrypted index catalog has an unsupported version or snapshot")
	}
	if _, err := hex.DecodeString(catalog.Snapshot); err != nil {
		return errors.New("encrypted index catalog has an invalid snapshot")
	}
	if len(catalog.Indexes) > MaxProjectIndexes {
		return errors.New("encrypted index catalog exceeds the index count limit")
	}
	seen := map[string]struct{}{}
	totalEntries := 0
	for _, index := range catalog.Indexes {
		definition := IndexDefinition{Name: index.Name, FieldPath: index.FieldPath}
		if err := validateIndexDefinition(definition); err != nil {
			return fmt.Errorf("encrypted index catalog has an invalid definition: %w", err)
		}
		if _, exists := seen[index.Name]; exists {
			return errors.New("encrypted index catalog has duplicate names")
		}
		seen[index.Name] = struct{}{}
		if !catalog.Ready && (index.Usable || len(index.Entries) != 0) {
			return errors.New("disabled encrypted index catalog contains lookup data")
		}
		totalEntries += len(index.Entries)
		if totalEntries > MaxIndexEntries {
			return errors.New("encrypted index catalog exceeds the lookup-entry limit")
		}
		ids := map[string]struct{}{}
		for _, entry := range index.Entries {
			if !validID(entry.LobbyID) || !validID(entry.YapID) ||
				entry.Unsupported || !isIndexScalar(entry.Value) {
				return errors.New("encrypted index catalog contains invalid lookup data")
			}
			key := entry.LobbyID + "\x00" + entry.YapID
			if _, exists := ids[key]; exists {
				return errors.New("encrypted index catalog contains duplicate lookup IDs")
			}
			ids[key] = struct{}{}
		}
	}
	return nil
}

func writeIndexCatalog(path, passphrase string, catalog *indexCatalog) error {
	if err := validateIndexCatalog(catalog); err != nil {
		return err
	}
	plaintext, err := json.Marshal(catalog)
	if err != nil {
		return err
	}
	defer clear(plaintext)
	envelope, err := rizzcrypto.Seal(plaintext, passphrase)
	if err != nil {
		return err
	}
	text := []byte(encoding.Encode(envelope) + "\n")
	clear(envelope)
	defer clear(text)
	if len(text) > storage.MaxFileSize {
		return ErrIndexLimit
	}
	return storage.WriteAuxiliaryAtomic(indexSidecarPath(path), text)
}

func indexSidecarPath(path string) string {
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return filepath.Join(path, "indexes.rizz")
	}
	return path + ".indexes"
}

func loadCurrentIndexCatalog(
	path, passphrase string,
) (*indexCatalog, string, bool, error) {
	for attempt := 0; attempt < 3; attempt++ {
		catalog, found, err := readIndexCatalog(path, passphrase)
		if err != nil || !found {
			return catalog, "", found, err
		}
		fingerprint, err := storage.SnapshotFingerprint(path)
		if err != nil {
			return nil, "", false, err
		}
		if catalog.Snapshot == fingerprint {
			return catalog, fingerprint, true, nil
		}
		data, err := storage.Read(path, passphrase)
		if err != nil {
			return nil, "", false, err
		}
		project, decodeErr := decodeProject(data)
		clear(data)
		if decodeErr != nil {
			return nil, "", false, decodeErr
		}
		afterRead, err := storage.SnapshotFingerprint(path)
		if err != nil {
			return nil, "", false, err
		}
		if afterRead != fingerprint {
			continue
		}
		rebuilt, buildErr := buildIndexCatalog(project, indexDefinitions(catalog), fingerprint)
		if errors.Is(buildErr, ErrIndexLimit) {
			rebuilt = disabledIndexCatalog(indexDefinitions(catalog), fingerprint)
		} else if buildErr != nil {
			return nil, "", false, buildErr
		}
		// Persist the rebuilt sidecar only under the project lock. Cleanup
		// under that lock removes orphaned sidecar temporary files, so an
		// unlocked rebuild could lose its temporary file to a writer that
		// starts while it is writing. When the lock is busy, serve the
		// rebuilt catalog from memory and leave persistence to a later call.
		release, lockErr := storage.AcquireProjectLock(path, 0)
		if lockErr == nil {
			writeErr := writeIndexCatalog(path, passphrase, rebuilt)
			releaseErr := release()
			if err := errors.Join(writeErr, releaseErr); err != nil {
				return nil, "", false, err
			}
		} else if !errors.Is(lockErr, storage.ErrBusy) {
			return nil, "", false, lockErr
		}
		current, err := storage.SnapshotFingerprint(path)
		if err != nil {
			return nil, "", false, err
		}
		if current == fingerprint {
			return rebuilt, fingerprint, true, nil
		}
	}
	return nil, "", false, errors.New("Project changed while rebuilding its index sidecar")
}

func makeScalarIndexLookup(catalog *indexCatalog) *scalarIndexLookup {
	if catalog == nil || !catalog.Ready {
		return nil
	}
	lookup := &scalarIndexLookup{indexes: make(map[string]map[string]indexedValue, len(catalog.Indexes))}
	for _, index := range catalog.Indexes {
		if !index.Usable {
			continue
		}
		values := make(map[string]indexedValue, len(index.Entries))
		for _, entry := range index.Entries {
			value, err := decodeValue(entry.Value)
			if err != nil {
				continue
			}
			values[entry.LobbyID+"\x00"+entry.YapID] = indexedValue{value: value, present: true}
		}
		lookup.indexes[index.FieldPath] = values
	}
	return lookup
}

func (lookup *scalarIndexLookup) get(path, lobbyID, yapID string) (any, bool, bool) {
	if lookup == nil {
		return nil, false, false
	}
	values, ok := lookup.indexes[path]
	if !ok {
		return nil, false, false
	}
	value, exists := values[lobbyID+"\x00"+yapID]
	if !exists {
		return nil, false, true
	}
	return value.value, value.present, true
}

func (lookup *scalarIndexLookup) has(path string) bool {
	if lookup == nil {
		return false
	}
	_, ok := lookup.indexes[path]
	return ok
}
