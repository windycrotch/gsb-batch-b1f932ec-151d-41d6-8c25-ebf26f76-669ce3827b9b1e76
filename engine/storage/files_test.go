package storage

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const atomicCrashPathEnv = "RIZZBASE_ATOMIC_CRASH_PATH"
const lockCrashPathEnv = "RIZZBASE_LOCK_CRASH_PATH"
const commitCrashPathEnv = "RIZZBASE_COMMIT_CRASH_PATH"
const createCrashPathEnv = "RIZZBASE_CREATE_CRASH_PATH"

func TestAtomicWriteCrashHelper(t *testing.T) {
	path := os.Getenv(atomicCrashPathEnv)
	if path == "" {
		return
	}
	readyPath := path + ".ready"
	err := writeAtomicallyBeforePublish(path, bytes.Repeat([]byte("replacement"), 1<<15), true, func() error {
		if err := os.WriteFile(readyPath, []byte("ready"), 0600); err != nil {
			return err
		}
		for {
			time.Sleep(time.Hour)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestModifyCrashHelper(t *testing.T) {
	path := os.Getenv(lockCrashPathEnv)
	if path == "" {
		return
	}
	err := Modify(path, "passphrase", func([]byte) ([]byte, error) {
		if err := os.WriteFile(path+".mutating", []byte("ready"), 0600); err != nil {
			return nil, err
		}
		for {
			time.Sleep(time.Hour)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestModifyCommitCrashHelper(t *testing.T) {
	path := os.Getenv(commitCrashPathEnv)
	if path == "" {
		return
	}
	err := ModifyWithCommitHook(path, "passphrase", func([]byte) ([]byte, error) {
		return []byte("after"), nil
	}, func() error {
		if err := os.WriteFile(path+".committed", []byte("ready"), 0600); err != nil {
			return err
		}
		for {
			time.Sleep(time.Hour)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCreateCrashHelper(t *testing.T) {
	path := os.Getenv(createCrashPathEnv)
	if path == "" {
		return
	}
	err := writeAtomicallyBeforePublish(path, []byte("unpublished"), false, func() error {
		if err := os.WriteFile(path+".ready", []byte("ready"), 0600); err != nil {
			return err
		}
		for {
			time.Sleep(time.Hour)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

func killCrashHelper(t *testing.T, testName, envName, path, readyPath string) {
	t.Helper()
	command := exec.Command(os.Args[0], "-test.run=^"+testName+"$")
	command.Env = append(os.Environ(), envName+"="+path)
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(readyPath); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			_ = command.Process.Kill()
			_ = command.Wait()
			t.Fatalf("inspect child readiness: %v", err)
		}
		if time.Now().After(deadline) {
			_ = command.Process.Kill()
			_ = command.Wait()
			t.Fatal("writer did not reach the crash point")
		}
		time.Sleep(time.Millisecond)
	}
	if err := command.Process.Kill(); err != nil {
		_ = command.Wait()
		t.Fatalf("kill writer at crash point: %v", err)
	}
	if err := command.Wait(); err == nil {
		t.Fatal("writer unexpectedly exited before it was killed")
	}
}

// Kill after the rename commit point, inside the sidecar hook stage and
// before directory sync and lock release. The new state must stand and the
// next write must recover the lock with no manual cleanup.
func TestModifyCrashAfterCommitKeepsNewStateAndRecovers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "commit-crash.rizz")
	if err := Create(path, "passphrase", []byte("before")); err != nil {
		t.Fatal(err)
	}
	killCrashHelper(t, "TestModifyCommitCrashHelper", commitCrashPathEnv, path, path+".committed")
	got, err := Read(path, "passphrase")
	if err != nil || string(got) != "after" {
		t.Fatalf("committed state did not survive writer crash: %q, %v", got, err)
	}
	if err := Modify(path, "passphrase", func([]byte) ([]byte, error) {
		return []byte("recovered"), nil
	}); err != nil {
		t.Fatalf("next write did not recover after commit crash: %v", err)
	}
	got, err = Read(path, "passphrase")
	if err != nil || string(got) != "recovered" {
		t.Fatalf("unexpected contents after recovery write: %q, %v", got, err)
	}
	if report := Diagnose(path); report.Lock.Present {
		t.Fatalf("lock remained after recovery write: %#v", report.Lock)
	}
}

// Kill on the create path after the temporary file is synced and before the
// link publish. No project may appear, a retry must succeed, and the next
// write must clean the orphaned temporary file.
func TestCreateCrashBeforePublishLeavesNoProjectAndRecovers(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "create-crash.rizz")
	killCrashHelper(t, "TestCreateCrashHelper", createCrashPathEnv, path, path+".ready")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unpublished create left a project behind: %v", err)
	}
	if err := Create(path, "passphrase", []byte("created")); err != nil {
		t.Fatalf("create retry after crash failed: %v", err)
	}
	if err := Modify(path, "passphrase", func([]byte) ([]byte, error) {
		return []byte("after"), nil
	}); err != nil {
		t.Fatal(err)
	}
	temporaryFiles, err := filepath.Glob(filepath.Join(dir, ".rizzbase-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(temporaryFiles) != 0 {
		t.Fatalf("create crash orphan was not cleaned automatically: %v", temporaryFiles)
	}
	got, err := Read(path, "passphrase")
	if err != nil || string(got) != "after" {
		t.Fatalf("unexpected contents after create recovery: %q, %v", got, err)
	}
}

func TestAtomicWriteCrashBeforePublishPreservesOriginal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "crash.rizz")
	original := []byte(`{"version":1,"name":"safe","createdAt":"2025-01-01T00:00:00Z","lobbies":{}}`)
	if err := Create(path, "passphrase", original); err != nil {
		t.Fatal(err)
	}
	originalFile, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	command := exec.Command(os.Args[0], "-test.run=^TestAtomicWriteCrashHelper$")
	command.Env = append(os.Environ(), atomicCrashPathEnv+"="+path)
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	readyPath := path + ".ready"
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(readyPath); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			_ = command.Process.Kill()
			_ = command.Wait()
			t.Fatalf("inspect child readiness: %v", err)
		}
		if time.Now().After(deadline) {
			_ = command.Process.Kill()
			_ = command.Wait()
			t.Fatal("writer did not reach the pre-publish point")
		}
		time.Sleep(time.Millisecond)
	}
	if err := command.Process.Kill(); err != nil {
		_ = command.Wait()
		t.Fatalf("kill writer before publish: %v", err)
	}
	if err := command.Wait(); err == nil {
		t.Fatal("writer unexpectedly exited before it was killed")
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("original project was lost after writer crash: %v", err)
	}
	if !bytes.Equal(got, originalFile) {
		t.Fatal("original encrypted project changed after writer crash")
	}
	reopened, err := Read(path, "passphrase")
	if err != nil || !bytes.Equal(reopened, original) {
		t.Fatalf("original project could not be reopened after writer crash: %v", err)
	}
	temporaryFiles, err := filepath.Glob(filepath.Join(dir, ".rizzbase-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(temporaryFiles) != 1 {
		t.Fatalf("expected one unpublished temporary file, got %v", temporaryFiles)
	}
	partial, err := os.ReadFile(temporaryFiles[0])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(partial, bytes.Repeat([]byte("replacement"), 1<<15)) {
		t.Fatal("temporary file was not fully written before simulated crash")
	}
	// The next write recovers with no manual cleanup and removes the orphan.
	if err := Modify(path, "passphrase", func([]byte) ([]byte, error) {
		return []byte("after"), nil
	}); err != nil {
		t.Fatalf("next write did not recover after writer crash: %v", err)
	}
	temporaryFiles, err = filepath.Glob(filepath.Join(dir, ".rizzbase-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(temporaryFiles) != 0 {
		t.Fatalf("orphaned temporary files were not cleaned automatically: %v", temporaryFiles)
	}
	reopened, err = Read(path, "passphrase")
	if err != nil || string(reopened) != "after" {
		t.Fatalf("unexpected project contents after recovery write: %q, %v", reopened, err)
	}
}

func TestModifyCleansOnlyOwnOrphanedTempFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mine.rizz")
	otherPath := filepath.Join(dir, "other.rizz")
	for _, project := range []string{path, otherPath} {
		if err := Create(project, "passphrase", []byte("before")); err != nil {
			t.Fatal(err)
		}
	}
	ownOrphan := filepath.Join(dir, tempFilePrefix(path)+"orphan")
	ownSidecarOrphan := filepath.Join(dir, tempFilePrefix(path+".indexes")+"orphan")
	otherOrphan := filepath.Join(dir, tempFilePrefix(otherPath)+"active")
	userFile := filepath.Join(dir, "notes.txt")
	legacyOrphan := filepath.Join(dir, ".rizzbase-legacyorphan")
	for _, file := range []string{ownOrphan, ownSidecarOrphan, otherOrphan, userFile, legacyOrphan} {
		if err := os.WriteFile(file, []byte("preserve or clean"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := Modify(path, "passphrase", func([]byte) ([]byte, error) {
		return []byte("after"), nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, removed := range []string{ownOrphan, ownSidecarOrphan} {
		if _, err := os.Stat(removed); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("own orphaned temporary file was not cleaned: %s, %v", removed, err)
		}
	}
	for _, preserved := range []string{otherOrphan, userFile, legacyOrphan} {
		if _, err := os.Stat(preserved); err != nil {
			t.Fatalf("file that cleanup cannot prove it owns was removed: %s, %v", preserved, err)
		}
	}
}

func TestModifyCleansPagedOrphanedTempFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "paged.rizz")
	if err := CreatePaged(path, "passphrase", []byte("before")); err != nil {
		t.Fatal(err)
	}
	manifestOrphan := filepath.Join(path, tempFilePrefix(filepath.Join(path, pagedManifestName))+"orphan")
	sidecarOrphan := filepath.Join(path, tempFilePrefix(filepath.Join(path, "indexes.rizz"))+"orphan")
	pageOrphan := filepath.Join(path, pagedPagesDirectory, ".rizzbase-page-orphan")
	userFile := filepath.Join(path, "notes.txt")
	for _, file := range []string{manifestOrphan, sidecarOrphan, pageOrphan, userFile} {
		if err := os.WriteFile(file, []byte("partial"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := Modify(path, "passphrase", func([]byte) ([]byte, error) {
		return []byte("after"), nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, removed := range []string{manifestOrphan, sidecarOrphan, pageOrphan} {
		if _, err := os.Stat(removed); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("paged orphaned temporary file was not cleaned: %s, %v", removed, err)
		}
	}
	if _, err := os.Stat(userFile); err != nil {
		t.Fatalf("user file inside paged project was removed: %v", err)
	}
	got, err := Read(path, "passphrase")
	if err != nil || string(got) != "after" {
		t.Fatalf("unexpected paged contents after cleanup write: %q, %v", got, err)
	}
}

func TestAtomicWriteFailureBeforePublishPreservesOriginal(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "write.rizz")
	original := []byte("original snapshot")
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	publishErr := errors.New("injected publish failure")
	err := writeAtomicallyBeforePublish(path, []byte("replacement"), true, func() error {
		return publishErr
	})
	if !errors.Is(err, publishErr) {
		t.Fatalf("writeAtomicallyBeforePublish error = %v, want %v", err, publishErr)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, original) {
		t.Fatalf("original file changed: %q, %v", got, err)
	}
	temporaryFiles, err := filepath.Glob(filepath.Join(directory, ".rizzbase-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(temporaryFiles) != 0 {
		t.Fatalf("temporary atomic-write files were left behind: %v", temporaryFiles)
	}
}

func TestModifyRecoversLockAfterWriterProcessCrashes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crashed-writer.rizz")
	if err := Create(path, "passphrase", []byte("before")); err != nil {
		t.Fatal(err)
	}

	command := exec.Command(os.Args[0], "-test.run=^TestModifyCrashHelper$")
	command.Env = append(os.Environ(), lockCrashPathEnv+"="+path)
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	readyPath := path + ".mutating"
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(readyPath); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			_ = command.Process.Kill()
			_ = command.Wait()
			t.Fatalf("inspect writer readiness: %v", err)
		}
		if time.Now().After(deadline) {
			_ = command.Process.Kill()
			_ = command.Wait()
			t.Fatal("writer did not reach the in-mutation point")
		}
		time.Sleep(time.Millisecond)
	}
	if err := command.Process.Kill(); err != nil {
		_ = command.Wait()
		t.Fatalf("kill writer while holding project lock: %v", err)
	}
	if err := command.Wait(); err == nil {
		t.Fatal("writer unexpectedly exited before it was killed")
	}

	if err := Modify(path, "passphrase", func([]byte) ([]byte, error) {
		return []byte("after"), nil
	}); err != nil {
		t.Fatalf("next write did not recover the crashed writer's lock: %v", err)
	}
	got, err := Read(path, "passphrase")
	if err != nil || string(got) != "after" {
		t.Fatalf("unexpected project contents after crash recovery: %q, %v", got, err)
	}
}

func TestModifyWritesOwnerMetadataAndReportsActiveWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "active.rizz")
	if err := Create(path, "passphrase", []byte(`{"project":true}`)); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		finished <- Modify(path, "passphrase", func(data []byte) ([]byte, error) {
			close(entered)
			<-release
			return data, nil
		})
	}()
	<-entered

	report := Diagnose(path)
	if !report.Lock.Present || report.Lock.State != "active" || report.Lock.Metadata == nil {
		t.Fatalf("expected active lock metadata, got %#v", report.Lock)
	}
	metadata := report.Lock.Metadata
	if metadata.PID != os.Getpid() || metadata.Hostname == "" || metadata.StartedAt.IsZero() ||
		metadata.EngineVersion == "" || metadata.Token == "" {
		t.Fatalf("incomplete lock metadata: %#v", metadata)
	}
	err := Modify(path, "passphrase", func(data []byte) ([]byte, error) { return data, nil })
	var busy *BusyError
	if !errors.Is(err, ErrBusy) || !errors.As(err, &busy) || busy.Lock.State != "active" ||
		!strings.Contains(err.Error(), "PID") || !strings.Contains(err.Error(), "doctor") {
		t.Fatalf("expected actionable busy error, got %v", err)
	}
	close(release)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if Diagnose(path).Lock.Present {
		t.Fatal("lock remained after successful write")
	}
}

func TestLockInspectionDistinguishesStaleAndMalformedMetadata(t *testing.T) {
	for _, test := range []struct {
		name  string
		setup func(string) error
		state string
	}{
		{
			name: "dead owner",
			setup: func(path string) error {
				if err := os.Mkdir(path, 0700); err != nil {
					return err
				}
				metadata, err := newLockMetadata()
				if err != nil {
					return err
				}
				metadata.PID = 2_147_483_647
				return writeLockMetadata(filepath.Join(path, "lock.json"), metadata)
			},
			state: "stale",
		},
		{
			name: "malformed",
			setup: func(path string) error {
				if err := os.Mkdir(path, 0700); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(path, "lock.json"), []byte("{"), 0600)
			},
			state: "unknown",
		},
		{
			name: "oversized",
			setup: func(path string) error {
				if err := os.Mkdir(path, 0700); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(path, "lock.json"), make([]byte, maxLockMetadataSize+1), 0600)
			},
			state: "unknown",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			lockPath := filepath.Join(t.TempDir(), "project.rizz.lock")
			if err := test.setup(lockPath); err != nil {
				t.Fatal(err)
			}
			lock := inspectLock(lockPath)
			if !lock.Present || lock.State != test.state {
				t.Fatalf("expected %s, got %#v", test.state, lock)
			}
			if test.state == "unknown" && lock.Metadata != nil {
				t.Fatal("malformed lock metadata was trusted")
			}
		})
	}
}

func TestDiagnoseReportsHealthyAndTruncatedProjects(t *testing.T) {
	path := filepath.Join(t.TempDir(), "diagnose.rizz")
	if err := Create(path, "passphrase", []byte(`{"project":true}`)); err != nil {
		t.Fatal(err)
	}
	healthy := Diagnose(path)
	if !healthy.Exists || !healthy.Regular || !healthy.Readable || !healthy.FormatValid ||
		!healthy.FormatCompatible || healthy.EncodedSize == 0 || healthy.Permissions == "" {
		t.Fatalf("unexpected healthy report: %#v", healthy)
	}

	lockPath := path + ".lock"
	if err := os.Mkdir(lockPath, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lockPath, ".lock-interrupted"), []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	if report := Diagnose(path); len(report.TempFiles) != 1 || report.TempFiles[0] != filepath.Join(filepath.Base(lockPath), ".lock-interrupted") {
		t.Fatalf("interrupted lock metadata temp file was not reported: %#v", report.TempFiles)
	}
	if err := os.Remove(filepath.Join(lockPath, ".lock-interrupted")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte("rizz skibidi"), 0600); err != nil {
		t.Fatal(err)
	}
	truncated := Diagnose(path)
	if !truncated.Exists || !truncated.Readable || truncated.FormatValid || len(truncated.Problems) == 0 {
		t.Fatalf("truncated project was not reported: %#v", truncated)
	}
}

func TestModifyWaitsOnlyForConfiguredLockBudget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wait.rizz")
	if err := Create(path, "passphrase", []byte(`{"project":true}`)); err != nil {
		t.Fatal(err)
	}
	lockPath := path + ".lock"
	if err := os.Mkdir(lockPath, 0700); err != nil {
		t.Fatal(err)
	}
	metadata, err := newLockMetadata()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeLockMetadata(filepath.Join(lockPath, "lock.json"), metadata); err != nil {
		t.Fatal(err)
	}

	started := time.Now()
	err = Modify(path, "passphrase", func(data []byte) ([]byte, error) { return data, nil }, 60*time.Millisecond)
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("expected lock timeout, got %v", err)
	}
	if elapsed := time.Since(started); elapsed < 50*time.Millisecond || elapsed > time.Second {
		t.Fatalf("unexpected lock wait duration: %s", elapsed)
	}
}

func TestModifyContinuesWhenLockIsReleasedWithinBudget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "released.rizz")
	if err := Create(path, "passphrase", []byte(`{"project":true}`)); err != nil {
		t.Fatal(err)
	}
	lockPath := path + ".lock"
	if err := os.Mkdir(lockPath, 0700); err != nil {
		t.Fatal(err)
	}
	metadata, err := newLockMetadata()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeLockMetadata(filepath.Join(lockPath, "lock.json"), metadata); err != nil {
		t.Fatal(err)
	}
	released := make(chan error, 1)
	go func() {
		// The release delay and wait budget keep a wide margin so the test
		// stays deterministic on heavily loaded CI or shared Windows hosts
		// where the test process can be descheduled or a file removal can
		// briefly hit a sharing violation (antivirus/indexer).
		time.Sleep(100 * time.Millisecond)
		var releaseErr error
		for attempt := 0; attempt < 50; attempt++ {
			if err := os.Remove(filepath.Join(lockPath, "lock.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
				releaseErr = err
				time.Sleep(50 * time.Millisecond)
				continue
			}
			if err := os.Remove(lockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				releaseErr = err
				time.Sleep(50 * time.Millisecond)
				continue
			}
			releaseErr = nil
			break
		}
		released <- releaseErr
	}()
	err = Modify(path, "passphrase", func(data []byte) ([]byte, error) { return data, nil }, 10*time.Second)
	if err != nil {
		select {
		case releaseErr := <-released:
			t.Fatalf("write did not proceed after the lock was released (release error=%v): %v", releaseErr, err)
		case <-time.After(2 * time.Second):
			t.Fatalf("write did not proceed after the lock was released and the releaser did not finish: %v", err)
		}
	}
	if releaseErr := <-released; releaseErr != nil {
		t.Fatalf("could not release simulated lock: %v", releaseErr)
	}
}

func TestModifyDoesNotWaitOnUnknownLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unknown.rizz")
	if err := Create(path, "passphrase", []byte(`{"project":true}`)); err != nil {
		t.Fatal(err)
	}
	lockPath := path + ".lock"
	if err := os.Mkdir(lockPath, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lockPath, "lock.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	err := Modify(path, "passphrase", func(data []byte) ([]byte, error) { return data, nil }, time.Second)
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("expected unknown lock to fail closed, got %v", err)
	}
	if elapsed := time.Since(started); elapsed > 100*time.Millisecond {
		t.Fatalf("waited on an unknown lock for %s", elapsed)
	}
	if _, err := os.Stat(filepath.Join(lockPath, "lock.json")); err != nil {
		t.Fatalf("unknown lock metadata was removed: %v", err)
	}
}

func TestModifyAutomaticallyRecoversStaleOrIncompleteLocks(t *testing.T) {
	for _, name := range []string{"stale", "empty", "interrupted"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "recover.rizz")
			if err := Create(path, "passphrase", []byte("0")); err != nil {
				t.Fatal(err)
			}
			lockPath := path + ".lock"
			if err := os.Mkdir(lockPath, 0700); err != nil {
				t.Fatal(err)
			}
			if name == "stale" {
				metadata, err := newLockMetadata()
				if err != nil {
					t.Fatal(err)
				}
				metadata.PID = 2_147_483_647
				if err := writeLockMetadata(filepath.Join(lockPath, "lock.json"), metadata); err != nil {
					t.Fatal(err)
				}
			} else if name == "interrupted" {
				if err := os.WriteFile(filepath.Join(lockPath, ".lock-interrupted"), []byte("partial"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			err := Modify(path, "passphrase", func([]byte) ([]byte, error) {
				return []byte("1"), nil
			})
			if err != nil {
				t.Fatalf("write did not recover %s lock: %v", name, err)
			}
			got, err := Read(path, "passphrase")
			if err != nil || string(got) != "1" {
				t.Fatalf("unexpected project contents after recovery: %q, %v", got, err)
			}
			if report := Diagnose(path); report.Lock.Present {
				t.Fatalf("recovered lock remained present: %#v", report.Lock)
			}
		})
	}
}

func TestModifySerializesConcurrentWritersDuringStaleRecovery(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "concurrent.rizz.lock")
	if err := os.Mkdir(lockPath, 0700); err != nil {
		t.Fatal(err)
	}
	metadata, err := newLockMetadata()
	if err != nil {
		t.Fatal(err)
	}
	metadata.PID = 2_147_483_647
	if err := writeLockMetadata(filepath.Join(lockPath, "lock.json"), metadata); err != nil {
		t.Fatal(err)
	}

	const writers = 8
	var group sync.WaitGroup
	errors := make(chan error, writers)
	var committed sync.Mutex
	committedWrites := 0
	for range writers {
		group.Add(1)
		go func() {
			defer group.Done()
			metadata, err := newLockMetadata()
			if err != nil {
				errors <- err
				return
			}
			_, err = acquireLock(lockPath, metadata, 5*time.Second)
			if err != nil {
				errors <- err
				return
			}
			committed.Lock()
			committedWrites++
			committed.Unlock()
			errors <- removeOwnedLock(lockPath, metadata.Token)
		}()
	}
	group.Wait()
	close(errors)
	for err := range errors {
		if err != nil {
			t.Fatalf("concurrent write failed: %v", err)
		}
	}

	if committedWrites != writers {
		t.Fatalf("expected %d serialized writers, got %d", writers, committedWrites)
	}
}

func TestModifyPreservesUnexpectedEntriesInStaleLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unexpected.rizz")
	if err := Create(path, "passphrase", []byte("before")); err != nil {
		t.Fatal(err)
	}
	lockPath := path + ".lock"
	if err := os.Mkdir(lockPath, 0700); err != nil {
		t.Fatal(err)
	}
	metadata, err := newLockMetadata()
	if err != nil {
		t.Fatal(err)
	}
	metadata.PID = 2_147_483_647
	if err := writeLockMetadata(filepath.Join(lockPath, "lock.json"), metadata); err != nil {
		t.Fatal(err)
	}
	unexpectedPath := filepath.Join(lockPath, "user-data")
	if err := os.WriteFile(unexpectedPath, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}

	err = Modify(path, "passphrase", func(data []byte) ([]byte, error) {
		return data, nil
	})
	if err == nil {
		t.Fatal("expected recovery to fail closed on an unexpected lock entry")
	}
	if data, readErr := os.ReadFile(unexpectedPath); readErr != nil || string(data) != "preserve" {
		t.Fatalf("unexpected lock entry was not preserved: %q, %v", data, readErr)
	}
}

func TestModifyDoesNotRecoverStaleSymlinkLockDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "symlink.rizz")
	if err := Create(path, "passphrase", []byte("before")); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "target")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	metadata, err := newLockMetadata()
	if err != nil {
		t.Fatal(err)
	}
	metadata.PID = 2_147_483_647
	targetMetadata := filepath.Join(target, "lock.json")
	if err := writeLockMetadata(targetMetadata, metadata); err != nil {
		t.Fatal(err)
	}
	lockPath := path + ".lock"
	if err := os.Symlink(target, lockPath); err != nil {
		t.Skipf("symlink creation is unavailable: %v", err)
	}

	err = Modify(path, "passphrase", func([]byte) ([]byte, error) {
		return []byte("after"), nil
	})
	if err == nil {
		t.Fatal("write unexpectedly recovered a symlink lock path")
	}
	if _, err := os.Stat(targetMetadata); err != nil {
		t.Fatalf("target lock metadata was removed: %v", err)
	}
	got, err := Read(path, "passphrase")
	if err != nil || string(got) != "before" {
		t.Fatalf("symlink lock changed project contents: %q, %v", got, err)
	}
}
