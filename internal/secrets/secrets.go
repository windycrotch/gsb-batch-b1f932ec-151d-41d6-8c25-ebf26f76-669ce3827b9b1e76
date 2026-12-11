// Package secrets stores tenant secret values on a central server's data
// directory, separate from tenant configs so values never appear in
// configs, deploy payloads, API/MCP responses or logs. A config keeps
// "${NAME}" references; the tenant store resolves them when loading.
package secrets

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

// MaxValueBytes bounds one secret value.
const MaxValueBytes = 64 * 1024

// ErrNotUTF8 is returned when a secret value is not valid UTF-8.
var ErrNotUTF8 = errors.New("secret value must be valid UTF-8")

// FileStore holds each tenant's secrets in
// {dataDir}/env/{tenantID}.json with owner-only permissions, separate from
// tenant configs so values never appear in configs, deploy payloads,
// API/MCP responses or logs.
type FileStore struct {
	dir string
}

// New opens the secret store rooted at dataDir (the same directory that
// holds the tenants/ folder).
func New(dataDir string) *FileStore {
	return &FileStore{dir: filepath.Join(dataDir, "env")}
}

func (s *FileStore) path(tenantID string) string {
	return filepath.Join(s.dir, tenantID+".json")
}

// load reads a tenant's secret map; a missing file is an empty store.
func (s *FileStore) load(tenantID string) (map[string]string, error) {
	data, err := os.ReadFile(s.path(tenantID))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	var vals map[string]string
	if len(data) > 0 {
		if err := json.Unmarshal(data, &vals); err != nil {
			return nil, fmt.Errorf("parse secrets for %q: %w", tenantID, err)
		}
	}
	if vals == nil {
		vals = map[string]string{}
	}
	return vals, nil
}

// save writes the map atomically with owner-only permissions.
func (s *FileStore) save(tenantID string, vals map[string]string) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(vals, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path(tenantID) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path(tenantID))
}

// Values returns all secret name/value pairs of a tenant.
func (s *FileStore) Values(tenantID string) (map[string]string, error) {
	return s.load(tenantID)
}

// Names returns the sorted names of the tenant's stored secrets (values
// are never exposed).
func (s *FileStore) Names(tenantID string) ([]string, error) {
	vals, err := s.load(tenantID)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(vals))
	for name := range vals {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// Set stores name=value for the tenant.
func (s *FileStore) Set(tenantID, name, value string) error {
	vals, err := s.load(tenantID)
	if err != nil {
		return err
	}
	vals[name] = value
	return s.save(tenantID, vals)
}

// Unset removes one secret; removing an absent name is not an error.
func (s *FileStore) Unset(tenantID, name string) error {
	vals, err := s.load(tenantID)
	if err != nil {
		return err
	}
	if _, ok := vals[name]; !ok {
		return nil
	}
	delete(vals, name)
	if len(vals) == 0 {
		return os.Remove(s.path(tenantID))
	}
	return s.save(tenantID, vals)
}

// Remove deletes every secret of a tenant (used when the tenant is
// purged). A missing file is not an error.
func (s *FileStore) Remove(tenantID string) error {
	err := os.Remove(s.path(tenantID))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
