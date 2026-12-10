package common

import (
	"embed"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"

	"github.com/pkg/errors"
)

//go:embed assets/unknown.png
var defaultAvatarFS embed.FS

type Storage interface {
	// Base
	Save(key string, bucket string, data []byte) error
	Read(key string, bucket string) ([]byte, error)
	Remove(key string, bucket string) error
	Download(url string, key string, bucket string) error
	CreateTempFile() (*os.File, error)

	// Replays
	GetReplayFile(replayId int) ([]byte, error)
	SaveReplayFile(replayId int, data []byte) error
	RemoveReplayFile(replayId int) error

	// Avatars
	GetAvatar(userId int) ([]byte, error)
	SaveAvatar(userId int, data []byte) error
	DefaultAvatar() ([]byte, error)
	EnsureDefaultAvatar() error

	// Beatmaps
	GetBeatmapFile(beatmapId int) ([]byte, error)
	GetBeatmapPackage(beatmapsetId int) ([]byte, error)
	GetBeatmapThumbnail(beatmapId int, large bool) ([]byte, error)
	GetBeatmapPreview(beatmapId int) ([]byte, error)
	SaveBeatmapFile(beatmapId int, data []byte) error
	SaveBeatmapPackage(beatmapsetId int, data []byte) error
	SaveBeatmapThumbnail(beatmapId int, data []byte, large bool) error
	SaveBeatmapPreview(beatmapId int, data []byte) error
	RemoveBeatmapFile(beatmapId int) error
	RemoveBeatmapPackage(beatmapsetId int) error
	RemoveBeatmapThumbnail(beatmapId int) error
	RemoveBeatmapPreview(beatmapId int) error
}

// ArtifactChange is one file replacement inside a transactional artifact batch.
// Folder is the storage bucket (e.g. "beatmaps", "packages") and Key is the
// object name inside it (e.g. "42").
type ArtifactChange struct {
	Folder string
	Key    string
	Data   []byte
}

// ArtifactSwap is a journaled, all-or-nothing batch of file replacements.
// PrepareArtifactSwap has already published the new files (atomically via
// temp+rename) and moved any previous files to backup paths. The caller must
// either Commit the swap once the surrounding database transaction succeeds,
// or Rollback it to restore the previous on-disk state.
type ArtifactSwap struct {
	storage *FileStorage
	entries []swapEntry
	done    bool
}

type swapEntry struct {
	folder  string
	key     string
	target  string
	backup  string
	existed bool
}

var swapBackupCounter uint64

type FileStorage struct {
	dataPath string
}

func NewFileStorage(dataPath string) Storage {
	return &FileStorage{dataPath: dataPath}
}

// DataPath returns the root directory of the file storage.
func (storage *FileStorage) DataPath() string {
	return storage.dataPath
}

// EnsureBaseDir creates the storage root directory.
func (storage *FileStorage) EnsureBaseDir() error {
	return os.MkdirAll(storage.dataPath, 0o755)
}

func (storage *FileStorage) path(key string, folder string) string {
	return filepath.Join(storage.dataPath, folder, key)
}

func (storage *FileStorage) Read(key string, folder string) ([]byte, error) {
	return os.ReadFile(storage.path(key, folder))
}

// Save writes data atomically: the bytes are first written to a temporary file
// in the destination directory, synced and then renamed over the target. A
// failed write or rename is reported instead of silently leaving a truncated
// file behind.
func (storage *FileStorage) Save(key string, folder string, data []byte) error {
	target := storage.path(key, folder)

	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}

	return writeFileAtomic(target, data, 0o644)
}

func writeFileAtomic(target string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(target)

	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}

	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}

	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}

	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}

	if err := tmp.Close(); err != nil {
		return err
	}

	if err := os.Rename(tmpName, target); err != nil {
		return err
	}

	cleanup = false
	return nil
}

func (storage *FileStorage) Remove(key string, folder string) error {
	err := os.Remove(storage.path(key, folder))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (storage *FileStorage) Download(url string, key string, folder string) error {
	resp, err := http.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Download failed: %s", resp.Status)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}

	return storage.Save(key, folder, data)
}

func (storage *FileStorage) CreateTempFile() (*os.File, error) {
	if err := storage.EnsureBaseDir(); err != nil {
		return nil, err
	}
	return os.CreateTemp(storage.dataPath, "temp")
}

// PrepareArtifactSwap applies a batch of artifact replacements with rollback
// journaling. Every target that already exists is moved to a unique backup
// path first; new content is published via atomic temp+rename. If any step
// fails, all changes applied so far are restored to their previous state and
// an error is returned.
func (storage *FileStorage) PrepareArtifactSwap(changes []ArtifactChange) (*ArtifactSwap, error) {
	swap := &ArtifactSwap{storage: storage}

	for _, change := range changes {
		entry := swapEntry{
			folder: change.Folder,
			key:    change.Key,
			target: storage.path(change.Key, change.Folder),
		}

		if err := os.MkdirAll(filepath.Dir(entry.target), 0o755); err != nil {
			_ = swap.Rollback()
			return nil, fmt.Errorf("create artifact directory for %s/%s: %w", change.Folder, change.Key, err)
		}

		if info, err := os.Stat(entry.target); err == nil && !info.IsDir() {
			entry.existed = true
			backupID := atomic.AddUint64(&swapBackupCounter, 1)
			entry.backup = fmt.Sprintf(
				"%s.bak-%d-%d",
				entry.target,
				os.Getpid(),
				backupID,
			)

			if err := os.Rename(entry.target, entry.backup); err != nil {
				_ = swap.Rollback()
				return nil, fmt.Errorf("back up %s: %w", entry.target, err)
			}
		} else if err != nil && !os.IsNotExist(err) {
			_ = swap.Rollback()
			return nil, fmt.Errorf("stat %s: %w", entry.target, err)
		}

		if err := writeFileAtomic(entry.target, change.Data, 0o644); err != nil {
			// Restore the previous file immediately for this entry.
			if entry.existed {
				_ = os.Rename(entry.backup, entry.target)
			}
			_ = swap.Rollback()
			return nil, fmt.Errorf("write artifact %s/%s: %w", change.Folder, change.Key, err)
		}

		swap.entries = append(swap.entries, entry)
	}

	return swap, nil
}

// Rollback restores every target to the state it had before the swap. It is
// safe to call once; subsequent calls are no-ops.
func (swap *ArtifactSwap) Rollback() error {
	if swap == nil || swap.done {
		return nil
	}
	swap.done = true

	var firstErr error

	for i := len(swap.entries) - 1; i >= 0; i-- {
		entry := swap.entries[i]

		if err := os.Remove(entry.target); err != nil && !os.IsNotExist(err) {
			if firstErr == nil {
				firstErr = err
			}
		}

		if entry.existed {
			if err := os.Rename(entry.backup, entry.target); err != nil && !os.IsNotExist(err) {
				if firstErr == nil {
					firstErr = err
				}
			}
		}
	}

	return firstErr
}

// Commit discards the backup files after the owning transaction has committed.
// It is best-effort: leftover backups are harmless and never served.
func (swap *ArtifactSwap) Commit() {
	if swap == nil || swap.done {
		return
	}
	swap.done = true

	for _, entry := range swap.entries {
		if entry.existed {
			_ = os.Remove(entry.backup)
		}
	}
}

func (storage *FileStorage) GetReplayFile(scoreId int) ([]byte, error) {
	return storage.Read(fmt.Sprintf("%d", scoreId), "replays")
}

func (storage *FileStorage) SaveReplayFile(scoreId int, data []byte) error {
	return storage.Save(strconv.Itoa(scoreId), "replays", data)
}

func (storage *FileStorage) RemoveReplayFile(scoreId int) error {
	return storage.Remove(strconv.Itoa(scoreId), "replays")
}

func (storage *FileStorage) GetAvatar(userId int) ([]byte, error) {
	avatar, err := storage.Read(fmt.Sprintf("%d", userId), "avatars")
	if err != nil {
		return storage.DefaultAvatar()
	}
	return avatar, nil
}

func (storage *FileStorage) SaveAvatar(userId int, data []byte) error {
	return storage.Save(strconv.Itoa(userId), "avatars", data)
}

func (storage *FileStorage) DefaultAvatar() ([]byte, error) {
	return storage.Read("unknown", "avatars")
}

func (storage *FileStorage) EnsureDefaultAvatar() error {
	if _, err := storage.DefaultAvatar(); err == nil {
		return nil
	}

	// Prefer the embedded default avatar so startup never depends on external
	// network access. The upstream image is the same asset shipped in the repo.
	if embedded, err := defaultAvatarFS.ReadFile("assets/unknown.png"); err == nil && len(embedded) > 0 {
		if err := storage.Save("unknown", "avatars", embedded); err == nil {
			return nil
		}
	}

	// Fall back to downloading the official default avatar.
	err := storage.Download(
		"https://raw.githubusercontent.com/hexis-revival/hexagon/refs/heads/main/.github/images/unknown.png",
		"unknown", "avatars",
	)

	if err != nil {
		return errors.Wrap(err, "failed to provision default avatar")
	}

	return nil
}

func (storage *FileStorage) GetBeatmapFile(beatmapId int) ([]byte, error) {
	return storage.Read(fmt.Sprintf("%d", beatmapId), "beatmaps")
}

func (storage *FileStorage) GetBeatmapPackage(beatmapsetId int) ([]byte, error) {
	return storage.Read(fmt.Sprintf("%d", beatmapsetId), "packages")
}

func (storage *FileStorage) GetBeatmapThumbnail(beatmapId int, large bool) ([]byte, error) {
	return storage.Read(formatThumbnailName(beatmapId, large), "thumbnails")
}

func (storage *FileStorage) GetBeatmapPreview(beatmapId int) ([]byte, error) {
	return storage.Read(fmt.Sprintf("%d", beatmapId), "previews")
}

func (storage *FileStorage) SaveBeatmapFile(beatmapId int, data []byte) error {
	return storage.Save(strconv.Itoa(beatmapId), "beatmaps", data)
}

func (storage *FileStorage) SaveBeatmapPackage(beatmapsetId int, data []byte) error {
	return storage.Save(strconv.Itoa(beatmapsetId), "packages", data)
}

func (storage *FileStorage) SaveBeatmapThumbnail(beatmapId int, data []byte, large bool) error {
	return storage.Save(formatThumbnailName(beatmapId, large), "thumbnails", data)
}

func (storage *FileStorage) SaveBeatmapPreview(beatmapId int, data []byte) error {
	return storage.Save(strconv.Itoa(beatmapId), "previews", data)
}

func (storage *FileStorage) RemoveBeatmapFile(beatmapId int) error {
	return storage.Remove(strconv.Itoa(beatmapId), "beatmaps")
}

func (storage *FileStorage) RemoveBeatmapPackage(beatmapsetId int) error {
	return storage.Remove(strconv.Itoa(beatmapsetId), "packages")
}

func (storage *FileStorage) RemoveBeatmapThumbnail(beatmapId int) error {
	err := storage.Remove(formatThumbnailName(beatmapId, true), "thumbnails")
	if err != nil {
		return err
	}
	return storage.Remove(formatThumbnailName(beatmapId, false), "thumbnails")
}

func (storage *FileStorage) RemoveBeatmapPreview(beatmapId int) error {
	return storage.Remove(strconv.Itoa(beatmapId), "previews")
}

func formatThumbnailName(beatmapId int, large bool) string {
	return fmt.Sprintf("%d%s", beatmapId, getThumbnailSuffix(large))
}

func getThumbnailSuffix(large bool) string {
	if large {
		return "_large"
	}
	return "_small"
}
