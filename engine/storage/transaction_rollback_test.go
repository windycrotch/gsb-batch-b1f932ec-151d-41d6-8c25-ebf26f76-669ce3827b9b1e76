package storage

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var abtxStorageHookFault = errors.New("abtx injected commit hook failure")

// TestModifyWithCommitHookRollsBackRegularSnapshotOnHookError verifies the
// storage compensation contract: when the commit hook fails after the atomic
// project replacement, the exact previous encrypted snapshot is restored and
// the hook error is returned unchanged.
func TestModifyWithCommitHookRollsBackRegularSnapshotOnHookError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollback-hook.rizz")
	const passphrase = "abtx-passphrase"
	originalPlain := []byte(`{"version":1,"name":"before","createdAt":"2025-01-01T00:00:00Z","lobbies":{}}`)
	if err := Create(path, passphrase, originalPlain); err != nil {
		t.Fatal(err)
	}
	beforeRaw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	err = ModifyWithCommitHook(path, passphrase,
		func([]byte) ([]byte, error) {
			return []byte(`{"version":1,"name":"after","createdAt":"2025-01-01T00:00:00Z","lobbies":{}}`), nil
		},
		func() error { return abtxStorageHookFault },
	)
	if !errors.Is(err, abtxStorageHookFault) {
		t.Fatalf("hook error = %v, want injected fault", err)
	}

	afterRaw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(afterRaw, beforeRaw) {
		t.Fatal("regular project snapshot was not restored byte-for-byte after hook failure")
	}
	plain, err := Read(path, passphrase)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(plain, originalPlain) {
		t.Fatalf("decrypted snapshot = %q, want original", plain)
	}
	if _, err := os.Stat(path + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock directory remained: %v", err)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), tempFilePrefix(path)) {
			t.Fatalf("temporary file remained: %s", entry.Name())
		}
	}
}

// TestModifyWithCommitHookRollsBackPagedSnapshotOnHookError verifies paged
// compensation: the previous manifest and pages are restored and the new pages
// are removed when the commit hook fails.
func TestModifyWithCommitHookRollsBackPagedSnapshotOnHookError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rollback-paged.rizz")
	const passphrase = "abtx-paged-passphrase"
	originalPlain := bytes.Repeat([]byte(`{"version":1,"name":"paged-before","lobbies":{}}`), 4096)
	if err := CreatePaged(path, passphrase, originalPlain); err != nil {
		t.Fatal(err)
	}

	err := ModifyWithCommitHook(path, passphrase,
		func([]byte) ([]byte, error) {
			return bytes.Repeat([]byte(`{"version":1,"name":"paged-after","lobbies":{}}`), 4096), nil
		},
		func() error { return abtxStorageHookFault },
	)
	if !errors.Is(err, abtxStorageHookFault) {
		t.Fatalf("paged hook error = %v, want injected fault", err)
	}

	plain, err := Read(path, passphrase)
	if err != nil {
		t.Fatalf("restored paged project unreadable: %v", err)
	}
	if !bytes.Equal(plain, originalPlain) {
		t.Fatal("paged project contents were not restored after hook failure")
	}
	if _, err := os.Stat(path + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock directory remained: %v", err)
	}
	pageEntries, err := os.ReadDir(filepath.Join(path, pagedPagesDirectory))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range pageEntries {
		if strings.HasPrefix(entry.Name(), ".rizzbase-page-") {
			t.Fatalf("temporary page file remained: %s", entry.Name())
		}
	}
}
