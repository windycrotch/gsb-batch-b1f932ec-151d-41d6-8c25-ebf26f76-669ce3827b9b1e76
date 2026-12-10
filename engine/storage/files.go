// Package storage persists encrypted Brainrot-encoded .rizz files.
package storage

import (
	"crypto/rand"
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
	"time"

	rizzcrypto "rizzbase/engine/crypto"
	"rizzbase/engine/encoding"
)

// A conservative V1 limit on the encoded file, not on decrypted document size.
const MaxFileSize = 64 << 20
const maxLockMetadataSize = 16 << 10

var (
	ErrBusy       = errors.New("project is busy")
	errLockTamper = errors.New("lock state cannot be recovered safely")
	EngineVersion = "dev"
)

type LockMetadata struct {
	PID           int       `json:"pid"`
	Hostname      string    `json:"hostname"`
	StartedAt     time.Time `json:"startedAt"`
	EngineVersion string    `json:"engineVersion"`
	Token         string    `json:"token"`
}

type LockInfo struct {
	Present  bool          `json:"present"`
	State    string        `json:"state"`
	AgeMs    int64         `json:"ageMs,omitempty"`
	Metadata *LockMetadata `json:"metadata,omitempty"`
	Problem  string        `json:"problem,omitempty"`
}

type Diagnostics struct {
	Exists             bool     `json:"exists"`
	Regular            bool     `json:"regular"`
	Paged              bool     `json:"paged"`
	Readable           bool     `json:"readable"`
	EncodedSize        int64    `json:"encodedSize"`
	FormatVersion      int      `json:"formatVersion"`
	FormatValid        bool     `json:"formatValid"`
	Permissions        string   `json:"permissions,omitempty"`
	Lock               LockInfo `json:"lock"`
	TempFiles          []string `json:"tempFiles"`
	EngineVersion      string   `json:"engineVersion"`
	FormatCompatible   bool     `json:"formatCompatible"`
	ProjectValid       *bool    `json:"projectValid,omitempty"`
	ProjectCheckReason string   `json:"projectCheckReason,omitempty"`
	Problems           []string `json:"problems"`
}

type BusyError struct {
	Lock LockInfo
}

func (e *BusyError) Error() string {
	switch {
	case e.Lock.Metadata != nil && e.Lock.State == "active":
		return fmt.Sprintf("project is locked by PID %d on host %q (started %s); wait for that writer to finish, or inspect with doctor", e.Lock.Metadata.PID, e.Lock.Metadata.Hostname, e.Lock.Metadata.StartedAt.Format(time.RFC3339))
	case e.Lock.Metadata != nil && e.Lock.State == "stale":
		return fmt.Sprintf("project lock belongs to PID %d on host %q, which is not running; the next write will attempt safe automatic recovery", e.Lock.Metadata.PID, e.Lock.Metadata.Hostname)
	default:
		return "project lock owner is unknown; inspect with doctor before removing the .lock directory"
	}
}

func (e *BusyError) Is(target error) bool {
	return target == ErrBusy
}

func Read(path, passphrase string) ([]byte, error) {
	if err := validatePath(path); err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return readPaged(path, passphrase)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err = f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("project must be a regular file")
	}
	if info.Size() > MaxFileSize {
		return nil, errors.New("project exceeds the V1 file-size limit")
	}
	text, err := io.ReadAll(io.LimitReader(f, MaxFileSize+1))
	if err != nil {
		return nil, err
	}
	if len(text) > MaxFileSize {
		return nil, errors.New("project exceeds the V1 file-size limit")
	}
	envelope, err := encoding.Decode(string(text))
	if err != nil {
		return nil, err
	}
	return rizzcrypto.Open(envelope, passphrase)
}

// Create publishes a fully written file without replacing an existing project.
// Hard-link publication is atomic and requires a local filesystem that supports
// hard links. Updates and write-ahead logging are deliberately not exposed yet.
func Create(path, passphrase string, plaintext []byte) error {
	if err := validatePath(path); err != nil {
		return err
	}
	envelope, err := rizzcrypto.Seal(plaintext, passphrase)
	if err != nil {
		return err
	}
	text := encoding.Encode(envelope) + "\n"
	if len(text) > MaxFileSize {
		return errors.New("project exceeds the V1 file-size limit")
	}
	return writeAtomically(path, []byte(text), false)
}

// Modify locks one project, decrypts its current contents, runs the caller's
// mutation, then atomically replaces the file with a freshly encrypted copy.
// A pre-existing lock fails closed unless a bounded wait was supplied. Locks
// proven stale locally and interrupted lock initialization are recovered under
// a process-wide coordination file.
func Modify(path, passphrase string, mutate func([]byte) ([]byte, error), lockWait ...time.Duration) (result error) {
	return ModifyWithCommitHook(path, passphrase, mutate, nil, lockWait...)
}

// ModifyWithCommitHook invokes afterCommit after the Project snapshot has
// been published and while the project lock is still held. The hook must not
// modify the Project itself.
func ModifyWithCommitHook(
	path, passphrase string,
	mutate func([]byte) ([]byte, error),
	afterCommit func() error,
	lockWait ...time.Duration,
) (result error) {
	if err := validatePath(path); err != nil {
		return err
	}
	lockPath := path + ".lock"
	wait := time.Duration(0)
	if len(lockWait) > 0 {
		wait = lockWait[0]
	}
	if wait < 0 || wait > time.Minute {
		return errors.New("lock wait must be between 0 and 1 minute")
	}
	metadata, err := newLockMetadata()
	if err != nil {
		return err
	}
	_, err = acquireLock(lockPath, metadata, wait)
	if err != nil {
		return err
	}
	defer func() {
		if err := removeOwnedLock(lockPath, metadata.Token); err != nil {
			result = errors.Join(result, fmt.Errorf("remove project lock: %w", err))
		}
	}()

	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if err := cleanupProjectTempFiles(path, info.IsDir()); err != nil {
		return err
	}
	var manifest pagedManifest
	if info.IsDir() {
		manifest, err = readPagedManifest(path, passphrase)
		if err != nil {
			return err
		}
		defer clear(manifest.Key)
	}
	plaintext, err := Read(path, passphrase)
	if err != nil {
		return err
	}
	defer clear(plaintext)
	next, err := mutate(plaintext)
	if err != nil {
		return err
	}
	defer clear(next)
	if info.IsDir() {
		return replacePagedWithCommitHook(path, manifest, passphrase, next, afterCommit)
	}
	// Capture the exact published snapshot before replacing it. If publication
	// or the commit hook fails after the atomic rename, this bytes are used to
	// restore the pre-modification project so a failed Modify leaves no
	// committed half-state.
	previousRaw, err := readPublishedSnapshot(path)
	if err != nil {
		return err
	}
	envelope, err := rizzcrypto.Seal(next, passphrase)
	if err != nil {
		return err
	}
	text := []byte(encoding.Encode(envelope) + "\n")
	if len(text) > MaxFileSize {
		return errors.New("project exceeds the V1 file-size limit")
	}
	publishErr := writeAtomicallyWithCallbacks(path, text, true, nil, afterCommit)
	if publishErr == nil {
		return nil
	}
	if restoreErr := restorePublishedSnapshot(path, previousRaw); restoreErr != nil {
		return errors.Join(publishErr, fmt.Errorf("rollback project snapshot after failed commit: %w", restoreErr))
	}
	return publishErr
}

// readPublishedSnapshot returns the exact encrypted bytes currently published
// at a regular project path, bounded by the V1 file-size limit.
func readPublishedSnapshot(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > MaxFileSize {
		return nil, errors.New("project snapshot is invalid or too large")
	}
	data, err := io.ReadAll(io.LimitReader(file, MaxFileSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxFileSize {
		return nil, errors.New("project snapshot exceeds the V1 file-size limit")
	}
	return data, nil
}

// restorePublishedSnapshot atomically writes a previously captured project
// snapshot back to its path as compensation for a failed commit. The caller
// must hold the project lock.
func restorePublishedSnapshot(path string, previousRaw []byte) error {
	return writeAtomicallyWithCallbacks(path, previousRaw, true, nil, nil)
}

// AcquireProjectLock excludes engine writers while callers inspect a Project
// and its auxiliary encrypted sidecars.
func AcquireProjectLock(path string, wait time.Duration) (func() error, error) {
	if err := validatePath(path); err != nil {
		return nil, err
	}
	if wait < 0 || wait > time.Minute {
		return nil, errors.New("lock wait must be between 0 and 1 minute")
	}
	metadata, err := newLockMetadata()
	if err != nil {
		return nil, err
	}
	_, err = acquireLock(path+".lock", metadata, wait)
	if err != nil {
		return nil, err
	}
	release := func() error {
		return removeOwnedLock(path+".lock", metadata.Token)
	}
	info, err := os.Stat(path)
	if err == nil {
		err = cleanupProjectTempFiles(path, info.IsDir())
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, errors.Join(err, release())
	}
	return release, nil
}

// AcquireDirectoryLock takes the same recoverable directory lock used for
// projects at an explicit lock path. A lock whose owner is verified dead on
// this host, or whose initialization was interrupted, is recovered under the
// coordination guard. Malformed, foreign host, unexpected entry and symlink
// locks fail closed. It exists for auxiliary engine files, such as the
// membership checkpoint, that need identical crash recovery behaviour.
func AcquireDirectoryLock(lockPath string) (func() error, error) {
	if strings.TrimSpace(lockPath) == "" {
		return nil, errors.New("lock path must not be empty")
	}
	metadata, err := newLockMetadata()
	if err != nil {
		return nil, err
	}
	if _, err := acquireLock(lockPath, metadata, 0); err != nil {
		return nil, err
	}
	return func() error {
		return removeOwnedLock(lockPath, metadata.Token)
	}, nil
}

// SnapshotFingerprint identifies the exact encrypted V1 file or V2 manifest
// currently published at path. V2 pages are authenticated when read.
func SnapshotFingerprint(path string) (string, error) {
	if err := validatePath(path); err != nil {
		return "", err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	target := path
	if info.IsDir() {
		target = filepath.Join(path, pagedManifestName)
	}
	file, err := os.Open(target)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err = file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > MaxFileSize {
		return "", errors.New("project snapshot is invalid or too large")
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, io.LimitReader(file, MaxFileSize+1)); err != nil {
		return "", err
	}
	if info.Size() > MaxFileSize {
		return "", errors.New("project snapshot is too large")
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// WriteAuxiliaryAtomic atomically replaces an owner-only file used for
// encrypted, rebuildable Project metadata.
func WriteAuxiliaryAtomic(path string, data []byte) error {
	if len(data) > MaxFileSize {
		return errors.New("auxiliary Project data exceeds the 64 MiB limit")
	}
	return writeAtomically(path, data, true)
}

func Diagnose(path string) Diagnostics {
	report := Diagnostics{
		EngineVersion: EngineVersion,
		TempFiles:     []string{},
		Problems:      []string{},
		Lock:          inspectLock(path + ".lock"),
	}
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			report.Problems = append(report.Problems, "project file does not exist")
		} else {
			report.Problems = append(report.Problems, "cannot inspect project file: "+err.Error())
		}
	} else {
		report.Exists = true
		report.Permissions = fmt.Sprintf("%04o", info.Mode().Perm())
		if info.IsDir() {
			report.Paged = true
			diagnosePaged(path, &report)
		} else {
			report.Regular = info.Mode().IsRegular()
			report.EncodedSize = info.Size()
			if !report.Regular {
				report.Problems = append(report.Problems, "project path is not a regular file or paged directory")
			} else if info.Size() > MaxFileSize {
				report.Problems = append(report.Problems, "project exceeds the V1 file-size limit")
			} else {
				file, openErr := os.Open(path)
				if openErr != nil {
					report.Problems = append(report.Problems, "project file is not readable: "+openErr.Error())
				} else {
					data, readErr := io.ReadAll(io.LimitReader(file, MaxFileSize+1))
					closeErr := file.Close()
					if readErr != nil {
						report.Problems = append(report.Problems, "cannot read project file: "+readErr.Error())
					} else if closeErr != nil {
						report.Problems = append(report.Problems, "cannot close project file after reading: "+closeErr.Error())
					} else {
						report.Readable = true
						envelope, decodeErr := encoding.Decode(string(data))
						if decodeErr != nil {
							report.Problems = append(report.Problems, "project encoding is invalid: "+decodeErr.Error())
						} else {
							report.FormatVersion, decodeErr = rizzcrypto.Inspect(envelope)
							report.FormatValid = decodeErr == nil
							report.FormatCompatible = report.FormatValid && report.FormatVersion == 1
							if decodeErr != nil {
								report.Problems = append(report.Problems, "project envelope is truncated or unsupported")
							} else if !report.FormatCompatible {
								report.Problems = append(report.Problems, fmt.Sprintf("project format %d is not supported by this engine", report.FormatVersion))
							}
							clear(envelope)
						}
						clear(data)
					}
				}
			}
		}
	}
	if report.Lock.Present && report.Lock.State == "stale" {
		report.Problems = append(report.Problems, "project lock appears stale; the next write will attempt safe automatic recovery")
	}
	if report.Lock.Present && report.Lock.State == "unknown" {
		report.Problems = append(report.Problems, "project lock owner could not be verified")
	}
	tempFiles, err := listTempFiles(filepath.Dir(path), path+".lock")
	if err != nil {
		report.Problems = append(report.Problems, "cannot inspect temporary files: "+err.Error())
	} else {
		report.TempFiles = tempFiles
	}
	if report.Paged {
		pageTemps, err := listTempFiles(filepath.Join(path, pagedPagesDirectory), path+".lock")
		if err != nil {
			report.Problems = append(report.Problems, "cannot inspect paged-project temporary files: "+err.Error())
		} else {
			report.TempFiles = append(report.TempFiles, pageTemps...)
		}
	}
	return report
}

func diagnosePaged(path string, report *Diagnostics) {
	report.FormatVersion = pagedFormatVersion
	pagesPath := filepath.Join(path, pagedPagesDirectory)
	pagesInfo, err := os.Stat(pagesPath)
	if err != nil {
		report.Problems = append(report.Problems, "cannot inspect paged-project pages: "+err.Error())
	} else if !pagesInfo.IsDir() {
		report.Problems = append(report.Problems, "paged-project pages path is not a directory")
	}

	manifestPath := filepath.Join(path, pagedManifestName)
	file, err := os.Open(manifestPath)
	if err != nil {
		report.Problems = append(report.Problems, "cannot read paged-project manifest: "+err.Error())
		return
	}
	info, err := file.Stat()
	if err != nil {
		report.Problems = append(report.Problems, "cannot inspect paged-project manifest: "+err.Error())
		if closeErr := file.Close(); closeErr != nil {
			report.Problems = append(report.Problems, "cannot close paged-project manifest: "+closeErr.Error())
		}
		return
	}
	if !info.Mode().IsRegular() || info.Size() > MaxFileSize {
		report.Problems = append(report.Problems, "paged-project manifest is invalid or too large")
		if closeErr := file.Close(); closeErr != nil {
			report.Problems = append(report.Problems, "cannot close paged-project manifest: "+closeErr.Error())
		}
		return
	}
	data, readErr := io.ReadAll(io.LimitReader(file, MaxFileSize+1))
	closeErr := file.Close()
	if readErr != nil {
		report.Problems = append(report.Problems, "cannot read paged-project manifest: "+readErr.Error())
		return
	}
	if closeErr != nil {
		report.Problems = append(report.Problems, "cannot close paged-project manifest: "+closeErr.Error())
		return
	}
	report.Readable = true
	report.EncodedSize = int64(len(data))
	envelope, err := encoding.Decode(string(data))
	clear(data)
	if err != nil {
		report.Problems = append(report.Problems, "paged-project manifest encoding is invalid: "+err.Error())
		return
	}
	wrapperVersion, err := rizzcrypto.Inspect(envelope)
	clear(envelope)
	report.FormatValid = err == nil && wrapperVersion == 1
	report.FormatCompatible = report.FormatValid
	if !report.FormatValid {
		report.Problems = append(report.Problems, "paged-project manifest envelope is unsupported")
	}
	if pagesInfo == nil || !pagesInfo.IsDir() {
		return
	}
	entries, err := os.ReadDir(pagesPath)
	if err != nil {
		report.Problems = append(report.Problems, "cannot list paged-project pages: "+err.Error())
		return
	}
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ".page" {
			continue
		}
		pageInfo, err := entry.Info()
		if err != nil {
			report.Problems = append(report.Problems, fmt.Sprintf("cannot inspect page %q: %v", entry.Name(), err))
			continue
		}
		if !pageInfo.Mode().IsRegular() {
			report.Problems = append(report.Problems, fmt.Sprintf("page %q is not a regular file", entry.Name()))
			continue
		}
		report.EncodedSize += pageInfo.Size()
	}
}

func newLockMetadata() (LockMetadata, error) {
	hostname, err := os.Hostname()
	if err != nil {
		return LockMetadata{}, fmt.Errorf("identify lock host: %w", err)
	}
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return LockMetadata{}, fmt.Errorf("generate lock token: %w", err)
	}
	return LockMetadata{
		PID:           os.Getpid(),
		Hostname:      hostname,
		StartedAt:     time.Now().UTC(),
		EngineVersion: EngineVersion,
		Token:         hex.EncodeToString(random),
	}, nil
}

func acquireLock(lockPath string, metadata LockMetadata, wait time.Duration) (LockInfo, error) {
	deadline := time.Now().Add(wait)
	for {
		guard, err := lockRecoveryGuard(lockPath)
		if err != nil {
			return LockInfo{}, fmt.Errorf("coordinate project lock: %w", err)
		}
		err = os.Mkdir(lockPath, 0700)
		if err == nil {
			if err := writeLockMetadata(filepath.Join(lockPath, "lock.json"), metadata); err != nil {
				cleanupErr := removeIncompleteLock(lockPath)
				guardErr := guard.Close()
				return LockInfo{}, errors.Join(fmt.Errorf("write lock metadata: %w", err), cleanupErr, guardErr)
			}
			if err := guard.Close(); err != nil {
				cleanupErr := removeOwnedLock(lockPath, metadata.Token)
				return LockInfo{}, errors.Join(fmt.Errorf("release project lock coordination: %w", err), cleanupErr)
			}
			return LockInfo{Present: true, State: "active", Metadata: &metadata}, nil
		}
		if !errors.Is(err, os.ErrExist) {
			guardErr := guard.Close()
			return LockInfo{}, errors.Join(fmt.Errorf("lock project: %w", err), guardErr)
		}
		current := inspectLock(lockPath)
		incomplete, incompleteErr := isIncompleteLock(lockPath)
		if incompleteErr != nil {
			current.Problem = "cannot inspect incomplete lock: " + incompleteErr.Error()
			current.State = "unknown"
		}
		if current.State == "stale" || incomplete {
			cleanupErr := removeRecoverableLock(lockPath)
			guardErr := guard.Close()
			if err := errors.Join(cleanupErr, guardErr); err != nil {
				if errors.Is(cleanupErr, errLockTamper) {
					current.State = "unknown"
					current.Problem = cleanupErr.Error()
					return current, &BusyError{Lock: current}
				}
				return current, fmt.Errorf("recover project lock: %w", err)
			}
			continue
		}
		guardErr := guard.Close()
		if guardErr != nil {
			return current, fmt.Errorf("release project lock coordination: %w", guardErr)
		}
		if current.State != "active" || time.Now().After(deadline) {
			return current, &BusyError{Lock: current}
		}
		time.Sleep(min(25*time.Millisecond, max(time.Until(deadline), time.Millisecond)))
	}
}

func isIncompleteLock(lockPath string) (bool, error) {
	entries, err := os.ReadDir(lockPath)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if entry.Name() == "lock.json" || !strings.HasPrefix(entry.Name(), ".lock-") || entry.IsDir() {
			return false, nil
		}
	}
	return true, nil
}

func removeRecoverableLock(lockPath string) error {
	info, err := os.Lstat(lockPath)
	if err != nil {
		return fmt.Errorf("inspect lock before recovery: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: lock path is not a real directory", errLockTamper)
	}
	entries, err := os.ReadDir(lockPath)
	if err != nil {
		return fmt.Errorf("inspect lock before recovery: %w", err)
	}
	for _, entry := range entries {
		if (entry.Name() != "lock.json" && !strings.HasPrefix(entry.Name(), ".lock-")) || entry.IsDir() {
			return fmt.Errorf("%w: lock contains unexpected entry %q", errLockTamper, entry.Name())
		}
	}
	return removeIncompleteLock(lockPath)
}

func writeLockMetadata(path string, metadata LockMetadata) error {
	data, err := json.Marshal(metadata)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".lock-*")
	if err != nil {
		return err
	}
	temp := file.Name()
	cleanup := func(cause error) error {
		removeErr := os.Remove(temp)
		if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return errors.Join(cause, fmt.Errorf("remove temporary lock metadata: %w", removeErr))
		}
		return cause
	}
	n, writeErr := file.Write(data)
	if writeErr == nil && n != len(data) {
		writeErr = io.ErrShortWrite
	}
	if writeErr != nil {
		closeErr := file.Close()
		return cleanup(errors.Join(writeErr, closeErr))
	}
	if err := file.Sync(); err != nil {
		closeErr := file.Close()
		return cleanup(errors.Join(err, closeErr))
	}
	if err := file.Close(); err != nil {
		return cleanup(err)
	}
	if err := os.Rename(temp, path); err != nil {
		return cleanup(err)
	}
	return nil
}

func removeIncompleteLock(lockPath string) error {
	var cleanupErr error
	entries, err := os.ReadDir(lockPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("inspect incomplete lock directory: %w", err)
	}
	for _, entry := range entries {
		if err := os.Remove(filepath.Join(lockPath, entry.Name())); err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("remove incomplete lock file %q: %w", entry.Name(), err))
		}
	}
	if cleanupErr == nil {
		if err := os.Remove(lockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			cleanupErr = fmt.Errorf("remove incomplete lock directory: %w", err)
		}
	}
	return cleanupErr
}

func inspectLock(lockPath string) LockInfo {
	info := LockInfo{}
	if _, err := os.Stat(lockPath); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			info.Present = true
			info.State = "unknown"
			info.Problem = "cannot inspect lock directory: " + err.Error()
		}
		return info
	}
	info.Present = true
	info.State = "unknown"
	file, err := os.Open(filepath.Join(lockPath, "lock.json"))
	if err != nil {
		info.Problem = "lock metadata is unavailable: " + err.Error()
		return info
	}
	data, readErr := io.ReadAll(io.LimitReader(file, maxLockMetadataSize+1))
	closeErr := file.Close()
	if readErr != nil || closeErr != nil || len(data) > maxLockMetadataSize {
		info.Problem = "lock metadata could not be read within the size limit"
		return info
	}
	var metadata LockMetadata
	if err := json.Unmarshal(data, &metadata); err != nil ||
		metadata.PID <= 0 || strings.TrimSpace(metadata.Hostname) == "" ||
		metadata.StartedAt.IsZero() || len(metadata.Token) != 32 || !validToken(metadata.Token) ||
		strings.TrimSpace(metadata.EngineVersion) == "" {
		info.Problem = "lock metadata is malformed"
		return info
	}
	info.Metadata = &metadata
	if age := time.Since(metadata.StartedAt); age > 0 {
		info.AgeMs = age.Milliseconds()
	}
	host, err := os.Hostname()
	if err != nil {
		info.Problem = "cannot identify local host: " + err.Error()
		return info
	}
	if !strings.EqualFold(metadata.Hostname, host) {
		info.Problem = "lock belongs to a different host"
		return info
	}
	alive, err := processAlive(metadata.PID)
	if err != nil {
		info.Problem = "cannot verify lock owner process: " + err.Error()
		return info
	}
	if alive {
		info.State = "active"
	} else {
		info.State = "stale"
	}
	return info
}

func validToken(token string) bool {
	_, err := hex.DecodeString(token)
	return err == nil
}

func removeOwnedLock(lockPath, token string) error {
	guard, err := lockRecoveryGuard(lockPath)
	if err != nil {
		return fmt.Errorf("coordinate project lock cleanup: %w", err)
	}
	removeErr := removeOwnedLockUnderGuard(lockPath, token)
	guardErr := guard.Close()
	return errors.Join(removeErr, guardErr)
}

func removeOwnedLockUnderGuard(lockPath, token string) error {
	data, err := os.ReadFile(filepath.Join(lockPath, "lock.json"))
	if err != nil {
		return err
	}
	var metadata LockMetadata
	if err := json.Unmarshal(data, &metadata); err != nil || metadata.Token != token {
		return errors.New("lock ownership changed before cleanup")
	}
	if err := os.Remove(filepath.Join(lockPath, "lock.json")); err != nil {
		return err
	}
	return os.Remove(lockPath)
}

func listTempFiles(dir, lockPath string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".rizzbase-") {
			files = append(files, entry.Name())
		}
	}
	lockEntries, err := os.ReadDir(lockPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, entry := range lockEntries {
		if strings.HasPrefix(entry.Name(), ".lock-") {
			files = append(files, filepath.Join(filepath.Base(lockPath), entry.Name()))
		}
	}
	return files, nil
}

// tempFilePrefix names temporary files for one destination. The destination
// base name hash lets the next writer, holding that destination lock, tell
// its own orphaned temporary files apart from an active writer temporary
// file for another project in the same directory. Temporary files written by
// older versions carry no destination hash, so ownership cannot be proven
// and they are left for diagnosis rather than deleted on a guess.
func tempFilePrefix(path string) string {
	sum := sha256.Sum256([]byte(filepath.Base(path)))
	return ".rizzbase-" + hex.EncodeToString(sum[:8]) + "-"
}

// cleanupProjectTempFiles removes orphaned temporary files for one project.
// The caller must hold the project lock, which excludes every other writer
// for the same destinations. Only regular files with the destination
// specific prefix are removed. User files, symlinks and temporary files for
// other destinations are never touched.
func cleanupProjectTempFiles(path string, paged bool) error {
	targets := []string{path, path + ".indexes"}
	if paged {
		targets = []string{
			filepath.Join(path, pagedManifestName),
			filepath.Join(path, "indexes.rizz"),
		}
	}
	for _, target := range targets {
		if err := cleanupTempFiles(filepath.Dir(target), tempFilePrefix(target)); err != nil {
			return err
		}
	}
	if paged {
		if err := cleanupTempFiles(filepath.Join(path, pagedPagesDirectory), ".rizzbase-page-"); err != nil {
			return err
		}
	}
	return nil
}

func cleanupTempFiles(dir, prefix string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("inspect temporary files: %w", err)
	}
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
			result = errors.Join(result, fmt.Errorf("inspect temporary file %q: %w", entry.Name(), err))
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, fmt.Errorf("remove orphaned temporary file %q: %w", entry.Name(), err))
		}
	}
	return result
}

// writeAtomically publishes a complete, synced file in the destination
// directory. create=false uses an atomic hard-link so existing files are safe.
func writeAtomically(path string, data []byte, replace bool) error {
	return writeAtomicallyBeforePublish(path, data, replace, nil)
}

func writeAtomicallyBeforePublish(path string, data []byte, replace bool, beforePublish func() error) error {
	return writeAtomicallyWithCallbacks(path, data, replace, beforePublish, nil)
}

func writeAtomicallyWithCallbacks(
	path string,
	data []byte,
	replace bool,
	beforePublish func() error,
	afterPublish func() error,
) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, tempFilePrefix(path)+"*")
	if err != nil {
		return err
	}
	temp := f.Name()
	defer os.Remove(temp)
	defer f.Close()
	// CreateTemp uses 0600: only the owner can read/write the project on Unix.
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if beforePublish != nil {
		if err := beforePublish(); err != nil {
			return err
		}
	}
	if replace {
		if err := os.Rename(temp, path); err != nil {
			return fmt.Errorf("atomically replace project: %w", err)
		}
	} else if err := os.Link(temp, path); err != nil {
		return fmt.Errorf("publish project (existing files are never overwritten): %w", err)
	}
	var afterPublishErr error
	if afterPublish != nil {
		afterPublishErr = afterPublish()
	}
	// Windows does not support syncing directories through os.File.Sync.
	if runtime.GOOS != "windows" {
		d, err := os.Open(dir)
		if err != nil {
			return errors.Join(afterPublishErr, fmt.Errorf("file published but directory sync failed: %w", err))
		}
		defer d.Close()
		if err := d.Sync(); err != nil {
			return errors.Join(afterPublishErr, fmt.Errorf("file published but directory sync failed: %w", err))
		}
	}
	return afterPublishErr
}

func validatePath(path string) error {
	if filepath.Ext(path) != ".rizz" {
		return errors.New("Invalid project path: expected a .rizz file.")
	}
	return nil
}
