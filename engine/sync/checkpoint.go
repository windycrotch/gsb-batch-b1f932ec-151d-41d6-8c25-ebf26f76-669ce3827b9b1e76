package sync

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"rizzbase/engine/storage"
)

const (
	MembershipCheckpointVersion = 1
	MaxMembershipCheckpointSize = 1 << 20
)

var (
	ErrInvalidMembershipCheckpoint = errors.New("invalid membership checkpoint")
	ErrMembershipCheckpointExists  = errors.New("membership checkpoint already exists")
	ErrMembershipCheckpointLocked  = errors.New("membership checkpoint is locked")
)

// MembershipCheckpoint stores the current signed roster and its pinned owner
// key. The caller must retain the trusted owner key independently and supply
// it when loading or advancing the checkpoint. The sidecar is not encrypted;
// restoring an older copy of the sidecar cannot be detected by this package.
type MembershipCheckpoint struct {
	Version        uint8              `json:"version"`
	ProjectID      string             `json:"projectId"`
	OwnerPublicKey ed25519.PublicKey  `json:"ownerPublicKey"`
	Manifest       MembershipManifest `json:"manifest"`
}

// CreateMembershipCheckpoint validates and atomically persists the initial
// signed roster. It never replaces an existing checkpoint.
func CreateMembershipCheckpoint(path string, manifest MembershipManifest, trustedOwner ed25519.PublicKey) (result error) {
	if err := VerifyMembershipManifest(manifest, trustedOwner); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidMembershipCheckpoint, err)
	}
	unlock, err := lockMembershipCheckpoint(path)
	if err != nil {
		return err
	}
	defer func() {
		result = errors.Join(result, unlock())
	}()

	if _, err := os.Lstat(path); err == nil {
		return ErrMembershipCheckpointExists
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect membership checkpoint: %w", err)
	}
	return writeMembershipCheckpoint(path, MembershipCheckpoint{
		Version:        MembershipCheckpointVersion,
		ProjectID:      manifest.ProjectID,
		OwnerPublicKey: append(ed25519.PublicKey(nil), trustedOwner...),
		Manifest:       cloneMembershipManifest(manifest),
	}, false)
}

// ReadMembershipCheckpoint loads and verifies a checkpoint against the
// independently pinned owner public key.
func ReadMembershipCheckpoint(path string, trustedOwner ed25519.PublicKey) (MembershipCheckpoint, error) {
	checkpoint, err := readMembershipCheckpoint(path, trustedOwner)
	if err != nil {
		return MembershipCheckpoint{}, err
	}
	return checkpoint, nil
}

// AdvanceMembershipCheckpoint accepts exactly the next signed roster and
// persists it before returning. A directory lock serializes cooperating
// writers. A lock left by a writer verified dead on this host, or by an
// interrupted lock initialization, is recovered automatically. Malformed,
// foreign host, unexpected entry and symlink locks fail closed.
func AdvanceMembershipCheckpoint(path string, next MembershipManifest, trustedOwner ed25519.PublicKey) (result error) {
	unlock, err := lockMembershipCheckpoint(path)
	if err != nil {
		return err
	}
	defer func() {
		result = errors.Join(result, unlock())
	}()

	current, err := readMembershipCheckpoint(path, trustedOwner)
	if err != nil {
		return err
	}
	if err := VerifyMembershipTransition(current.Manifest, next, trustedOwner); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidMembershipCheckpoint, err)
	}
	current.Manifest = cloneMembershipManifest(next)
	return writeMembershipCheckpoint(path, current, true)
}

func readMembershipCheckpoint(path string, trustedOwner ed25519.PublicKey) (MembershipCheckpoint, error) {
	if err := validateCheckpointPath(path); err != nil {
		return MembershipCheckpoint{}, err
	}
	file, err := os.Open(path)
	if err != nil {
		return MembershipCheckpoint{}, fmt.Errorf("open membership checkpoint: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return MembershipCheckpoint{}, fmt.Errorf("inspect membership checkpoint: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > MaxMembershipCheckpointSize {
		return MembershipCheckpoint{}, ErrInvalidMembershipCheckpoint
	}
	data, err := io.ReadAll(io.LimitReader(file, MaxMembershipCheckpointSize+1))
	if err != nil {
		return MembershipCheckpoint{}, fmt.Errorf("read membership checkpoint: %w", err)
	}
	defer clear(data)
	if len(data) > MaxMembershipCheckpointSize {
		return MembershipCheckpoint{}, ErrInvalidMembershipCheckpoint
	}
	var checkpoint MembershipCheckpoint
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&checkpoint); err != nil {
		return MembershipCheckpoint{}, fmt.Errorf("%w: decode: %v", ErrInvalidMembershipCheckpoint, err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return MembershipCheckpoint{}, ErrInvalidMembershipCheckpoint
	}
	if err := validateMembershipCheckpoint(checkpoint, trustedOwner); err != nil {
		return MembershipCheckpoint{}, err
	}
	return checkpoint, nil
}

func validateMembershipCheckpoint(checkpoint MembershipCheckpoint, trustedOwner ed25519.PublicKey) error {
	if checkpoint.Version != MembershipCheckpointVersion ||
		checkpoint.ProjectID != checkpoint.Manifest.ProjectID ||
		!bytes.Equal(checkpoint.OwnerPublicKey, trustedOwner) ||
		len(trustedOwner) != ed25519.PublicKeySize {
		return ErrInvalidMembershipCheckpoint
	}
	if err := VerifyMembershipManifest(checkpoint.Manifest, trustedOwner); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidMembershipCheckpoint, err)
	}
	return nil
}

func writeMembershipCheckpoint(path string, checkpoint MembershipCheckpoint, replace bool) error {
	if err := validateCheckpointPath(path); err != nil {
		return err
	}
	data, err := json.Marshal(checkpoint)
	if err != nil {
		return fmt.Errorf("encode membership checkpoint: %w", err)
	}
	if len(data) > MaxMembershipCheckpointSize {
		return ErrInvalidMembershipCheckpoint
	}
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, checkpointTempPrefix(path)+"*")
	if err != nil {
		return fmt.Errorf("create membership checkpoint temporary file: %w", err)
	}
	temp := file.Name()
	defer os.Remove(temp)
	n, err := file.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		_ = file.Close()
		return fmt.Errorf("write membership checkpoint: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("sync membership checkpoint: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close membership checkpoint: %w", err)
	}
	if replace {
		if err := os.Rename(temp, path); err != nil {
			return fmt.Errorf("replace membership checkpoint: %w", err)
		}
	} else if err := os.Link(temp, path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return ErrMembershipCheckpointExists
		}
		return fmt.Errorf("publish membership checkpoint: %w", err)
	}
	if runtime.GOOS != "windows" {
		directory, err := os.Open(dir)
		if err != nil {
			return fmt.Errorf("checkpoint published but directory sync failed: %w", err)
		}
		defer directory.Close()
		if err := directory.Sync(); err != nil {
			return fmt.Errorf("checkpoint published but directory sync failed: %w", err)
		}
	}
	return nil
}

// lockMembershipCheckpoint takes the recoverable directory lock shared with
// project writes, then removes orphaned temporary files for this checkpoint.
// Temporary names carry a hash of the checkpoint base name, so cleanup under
// this lock can never remove an active temporary file for another checkpoint
// in the same directory. Temporary files from older versions carry no hash,
// so ownership cannot be proven and they are left in place.
func lockMembershipCheckpoint(path string) (func() error, error) {
	if err := validateCheckpointPath(path); err != nil {
		return nil, err
	}
	lockPath := path + ".lock"
	unlock, err := storage.AcquireDirectoryLock(lockPath)
	if err != nil {
		if errors.Is(err, storage.ErrBusy) {
			return nil, fmt.Errorf("%w: %v", ErrMembershipCheckpointLocked, err)
		}
		return nil, fmt.Errorf("lock membership checkpoint: %w", err)
	}
	if err := cleanupCheckpointTempFiles(path); err != nil {
		return nil, errors.Join(err, unlock())
	}
	return unlock, nil
}

func checkpointTempPrefix(path string) string {
	sum := sha256.Sum256([]byte(filepath.Base(path)))
	return ".membership-checkpoint-" + hex.EncodeToString(sum[:8]) + "-"
}

func cleanupCheckpointTempFiles(path string) error {
	dir := filepath.Dir(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("inspect membership checkpoint temporary files: %w", err)
	}
	prefix := checkpointTempPrefix(path)
	var result error
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			result = errors.Join(result, fmt.Errorf("inspect membership checkpoint temporary file %q: %w", entry.Name(), err))
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, fmt.Errorf("remove orphaned membership checkpoint temporary file %q: %w", entry.Name(), err))
		}
	}
	return result
}

func validateCheckpointPath(path string) error {
	if strings.TrimSpace(path) == "" || filepath.Clean(path) == "." {
		return ErrInvalidMembershipCheckpoint
	}
	return nil
}
