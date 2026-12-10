package sync

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"rizzbase/engine/storage"
)

const checkpointLockCrashPathEnv = "RIZZBASE_CHECKPOINT_LOCK_CRASH_PATH"

func TestMembershipCheckpointLockCrashHelper(t *testing.T) {
	path := os.Getenv(checkpointLockCrashPathEnv)
	if path == "" {
		return
	}
	unlock, err := lockMembershipCheckpoint(path)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := os.WriteFile(path+".locked", []byte("ready"), 0600); err != nil {
		t.Fatal(err)
	}
	for {
		time.Sleep(time.Hour)
	}
}

func writeCheckpointLock(t *testing.T, lockPath string, metadata storage.LockMetadata) {
	t.Helper()
	if err := os.Mkdir(lockPath, 0700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lockPath, "lock.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func staleCheckpointLockMetadata(t *testing.T) storage.LockMetadata {
	t.Helper()
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	return storage.LockMetadata{
		PID:           2_147_483_647,
		Hostname:      hostname,
		StartedAt:     time.Now().UTC(),
		EngineVersion: storage.EngineVersion,
		Token:         "0123456789abcdef0123456789abcdef",
	}
}

func TestMembershipCheckpointPersistsAndAdvancesEpoch(t *testing.T) {
	owner := newIdentity(t)
	editor := newIdentity(t)
	path := filepath.Join(t.TempDir(), "membership.json")
	initial := membershipFor(t, owner, 1, memberSpec{identity: editor, role: RoleEditor})
	if err := CreateMembershipCheckpoint(path, initial, owner.SigningPublicKey()); err != nil {
		t.Fatalf("create checkpoint: %v", err)
	}

	loaded, err := ReadMembershipCheckpoint(path, owner.SigningPublicKey())
	if err != nil {
		t.Fatalf("read checkpoint: %v", err)
	}
	if loaded.Manifest.Epoch != 1 || loaded.ProjectID != initial.ProjectID {
		t.Fatalf("unexpected initial checkpoint: %+v", loaded)
	}

	next := membershipFor(t, owner, 2)
	if err := AdvanceMembershipCheckpoint(path, next, owner.SigningPublicKey()); err != nil {
		t.Fatalf("advance checkpoint: %v", err)
	}
	loaded, err = ReadMembershipCheckpoint(path, owner.SigningPublicKey())
	if err != nil {
		t.Fatalf("read advanced checkpoint: %v", err)
	}
	if loaded.Manifest.Epoch != 2 || len(loaded.Manifest.Members) != 1 {
		t.Fatalf("membership removal was not persisted: %+v", loaded.Manifest)
	}
	if err := AdvanceMembershipCheckpoint(path, next, owner.SigningPublicKey()); !errors.Is(err, ErrInvalidMembershipCheckpoint) {
		t.Fatalf("replayed current manifest was accepted: %v", err)
	}
}

func TestMembershipCheckpointRejectsReplayAndWrongPinnedOwner(t *testing.T) {
	owner := newIdentity(t)
	otherOwner := newIdentity(t)
	path := filepath.Join(t.TempDir(), "membership.json")
	initial := membershipFor(t, owner, 1)
	if err := CreateMembershipCheckpoint(path, initial, owner.SigningPublicKey()); err != nil {
		t.Fatal(err)
	}

	if err := AdvanceMembershipCheckpoint(path, initial, owner.SigningPublicKey()); !errors.Is(err, ErrInvalidMembershipCheckpoint) {
		t.Fatalf("replayed manifest was accepted: %v", err)
	}
	if _, err := ReadMembershipCheckpoint(path, otherOwner.SigningPublicKey()); !errors.Is(err, ErrInvalidMembershipCheckpoint) {
		t.Fatalf("wrong owner key was accepted: %v", err)
	}
	loaded, err := ReadMembershipCheckpoint(path, owner.SigningPublicKey())
	if err != nil || loaded.Manifest.Epoch != 1 {
		t.Fatalf("rejected update changed the checkpoint: epoch=%d err=%v", loaded.Manifest.Epoch, err)
	}
}

func TestMembershipCheckpointRejectsExistingFileAndTampering(t *testing.T) {
	owner := newIdentity(t)
	path := filepath.Join(t.TempDir(), "membership.json")
	initial := membershipFor(t, owner, 1)
	if err := CreateMembershipCheckpoint(path, initial, owner.SigningPublicKey()); err != nil {
		t.Fatal(err)
	}
	if err := CreateMembershipCheckpoint(path, initial, owner.SigningPublicKey()); !errors.Is(err, ErrMembershipCheckpointExists) {
		t.Fatalf("existing checkpoint was overwritten: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)/2] ^= 1
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadMembershipCheckpoint(path, owner.SigningPublicKey()); !errors.Is(err, ErrInvalidMembershipCheckpoint) {
		t.Fatalf("tampered checkpoint was accepted: %v", err)
	}
}

func TestMembershipCheckpointRequiresValidOwnerKey(t *testing.T) {
	owner := newIdentity(t)
	path := filepath.Join(t.TempDir(), "membership.json")
	initial := membershipFor(t, owner, 1)
	if err := CreateMembershipCheckpoint(path, initial, ed25519.PublicKey{}); !errors.Is(err, ErrInvalidMembershipCheckpoint) {
		t.Fatalf("invalid trusted key was accepted: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid checkpoint was written: %v", err)
	}
}

func TestMembershipCheckpointRecoversLockAfterWriterCrash(t *testing.T) {
	owner := newIdentity(t)
	path := filepath.Join(t.TempDir(), "membership.json")
	initial := membershipFor(t, owner, 1)
	if err := CreateMembershipCheckpoint(path, initial, owner.SigningPublicKey()); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(os.Args[0], "-test.run=^TestMembershipCheckpointLockCrashHelper$")
	command.Env = append(os.Environ(), checkpointLockCrashPathEnv+"="+path)
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(path + ".locked"); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			_ = command.Process.Kill()
			_ = command.Wait()
			t.Fatalf("inspect checkpoint writer readiness: %v", err)
		}
		if time.Now().After(deadline) {
			_ = command.Process.Kill()
			_ = command.Wait()
			t.Fatal("checkpoint writer did not take the lock")
		}
		time.Sleep(time.Millisecond)
	}
	if err := command.Process.Kill(); err != nil {
		_ = command.Wait()
		t.Fatalf("kill checkpoint writer: %v", err)
	}
	if err := command.Wait(); err == nil {
		t.Fatal("checkpoint writer unexpectedly exited before it was killed")
	}
	next := membershipFor(t, owner, 2)
	if err := AdvanceMembershipCheckpoint(path, next, owner.SigningPublicKey()); err != nil {
		t.Fatalf("next checkpoint write did not recover crashed writer lock: %v", err)
	}
	loaded, err := ReadMembershipCheckpoint(path, owner.SigningPublicKey())
	if err != nil || loaded.Manifest.Epoch != 2 {
		t.Fatalf("unexpected checkpoint after recovery: epoch=%d err=%v", loaded.Manifest.Epoch, err)
	}
	if _, err := os.Stat(path + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("checkpoint lock remained after recovery write: %v", err)
	}
}

func TestMembershipCheckpointRecoversStaleAndIncompleteLocks(t *testing.T) {
	for _, name := range []string{"stale", "empty", "interrupted"} {
		t.Run(name, func(t *testing.T) {
			owner := newIdentity(t)
			path := filepath.Join(t.TempDir(), "membership.json")
			initial := membershipFor(t, owner, 1)
			if err := CreateMembershipCheckpoint(path, initial, owner.SigningPublicKey()); err != nil {
				t.Fatal(err)
			}
			lockPath := path + ".lock"
			switch name {
			case "stale":
				writeCheckpointLock(t, lockPath, staleCheckpointLockMetadata(t))
			case "empty":
				if err := os.Mkdir(lockPath, 0700); err != nil {
					t.Fatal(err)
				}
			case "interrupted":
				if err := os.Mkdir(lockPath, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(lockPath, ".lock-interrupted"), []byte("partial"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			next := membershipFor(t, owner, 2)
			if err := AdvanceMembershipCheckpoint(path, next, owner.SigningPublicKey()); err != nil {
				t.Fatalf("checkpoint write did not recover %s lock: %v", name, err)
			}
		})
	}
}

func TestMembershipCheckpointLockFailsClosedOnTamperCases(t *testing.T) {
	for _, name := range []string{"malformed", "foreign host", "unexpected entry", "symlink"} {
		t.Run(name, func(t *testing.T) {
			owner := newIdentity(t)
			dir := t.TempDir()
			path := filepath.Join(dir, "membership.json")
			initial := membershipFor(t, owner, 1)
			if err := CreateMembershipCheckpoint(path, initial, owner.SigningPublicKey()); err != nil {
				t.Fatal(err)
			}
			lockPath := path + ".lock"
			switch name {
			case "malformed":
				if err := os.Mkdir(lockPath, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(lockPath, "lock.json"), []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			case "foreign host":
				metadata := staleCheckpointLockMetadata(t)
				metadata.Hostname = "some-other-host.invalid"
				writeCheckpointLock(t, lockPath, metadata)
			case "unexpected entry":
				writeCheckpointLock(t, lockPath, staleCheckpointLockMetadata(t))
				if err := os.WriteFile(filepath.Join(lockPath, "user-data"), []byte("preserve"), 0600); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				target := filepath.Join(dir, "target")
				writeCheckpointLock(t, target, staleCheckpointLockMetadata(t))
				if err := os.Symlink(target, lockPath); err != nil {
					t.Skipf("symlink creation is unavailable: %v", err)
				}
			}
			next := membershipFor(t, owner, 2)
			err := AdvanceMembershipCheckpoint(path, next, owner.SigningPublicKey())
			if !errors.Is(err, ErrMembershipCheckpointLocked) {
				t.Fatalf("expected checkpoint lock to fail closed, got %v", err)
			}
			loaded, readErr := ReadMembershipCheckpoint(path, owner.SigningPublicKey())
			if readErr != nil || loaded.Manifest.Epoch != 1 {
				t.Fatalf("fail closed lock changed checkpoint: epoch=%d err=%v", loaded.Manifest.Epoch, readErr)
			}
			if name == "unexpected entry" {
				data, readErr := os.ReadFile(filepath.Join(lockPath, "user-data"))
				if readErr != nil || string(data) != "preserve" {
					t.Fatalf("unexpected lock entry was not preserved: %q, %v", data, readErr)
				}
			}
			if name == "symlink" {
				if _, statErr := os.Stat(filepath.Join(dir, "target", "lock.json")); statErr != nil {
					t.Fatalf("symlink target lock metadata was removed: %v", statErr)
				}
			}
		})
	}
}

func TestMembershipCheckpointCleansOnlyOwnOrphanedTempFiles(t *testing.T) {
	owner := newIdentity(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "membership.json")
	otherPath := filepath.Join(dir, "other.json")
	initial := membershipFor(t, owner, 1)
	if err := CreateMembershipCheckpoint(path, initial, owner.SigningPublicKey()); err != nil {
		t.Fatal(err)
	}
	ownOrphan := filepath.Join(dir, checkpointTempPrefix(path)+"orphan")
	otherOrphan := filepath.Join(dir, checkpointTempPrefix(otherPath)+"active")
	userFile := filepath.Join(dir, "notes.txt")
	legacyOrphan := filepath.Join(dir, ".membership-checkpoint-legacyorphan")
	for _, file := range []string{ownOrphan, otherOrphan, userFile, legacyOrphan} {
		if err := os.WriteFile(file, []byte("preserve or clean"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	next := membershipFor(t, owner, 2)
	if err := AdvanceMembershipCheckpoint(path, next, owner.SigningPublicKey()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ownOrphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("own orphaned checkpoint temporary file was not cleaned: %v", err)
	}
	for _, preserved := range []string{otherOrphan, userFile, legacyOrphan} {
		if _, err := os.Stat(preserved); err != nil {
			t.Fatalf("file that cleanup cannot prove it owns was removed: %s, %v", preserved, err)
		}
	}
}
