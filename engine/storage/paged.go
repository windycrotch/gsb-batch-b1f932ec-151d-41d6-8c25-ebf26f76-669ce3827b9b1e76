package storage

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	rizzcrypto "rizzbase/engine/crypto"
	"rizzbase/engine/encoding"
)

const (
	PagedPageSize       = 64 << 10
	pagedManifestName   = "manifest.rizz"
	pagedPagesDirectory = "pages"
	pagedCreatingSuffix = ".creating"
	pagedFormatVersion  = 2
	pagedNonceSize      = 12
	pagedTagSize        = 16
	maxPagedPages       = 1 << 16
)

type pagedManifest struct {
	Version  int      `json:"version"`
	PageSize int      `json:"pageSize"`
	StoreID  string   `json:"storeId"`
	Key      []byte   `json:"key"`
	Size     int64    `json:"size"`
	Pages    []string `json:"pages"`
}

type PagedReader struct {
	path     string
	manifest pagedManifest
	guard    *lockGuard
	page     []byte
	offset   int
	index    int
	closed   bool
}

func CreatePaged(path, passphrase string, plaintext []byte) (result error) {
	return createPaged(path, passphrase, plaintext, syncDirectory)
}

func createPaged(
	path, passphrase string,
	plaintext []byte,
	syncParent func(string) error,
) (result error) {
	if err := validatePath(path); err != nil {
		return err
	}
	if passphrase == "" {
		return errors.New("passphrase must not be empty")
	}
	guard, err := lockRecoveryGuard(path + ".lock")
	if err != nil {
		return fmt.Errorf("coordinate paged project creation: %w", err)
	}
	defer func() {
		result = errors.Join(result, guard.Close())
	}()
	if err := recoverPagedCreation(path, syncParent); err != nil {
		return err
	}
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("create paged project directory: %w", os.ErrExist)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect paged project destination: %w", err)
	}
	markerPath := path + pagedCreatingSuffix
	if err := os.Mkdir(markerPath, 0700); err != nil {
		return fmt.Errorf("reserve paged project creation: %w", err)
	}
	markerOwned := true
	projectDirectoryCreated := false
	committed := false
	defer func() {
		if committed {
			return
		}
		var cleanupErr error
		if projectDirectoryCreated {
			cleanupErr = errors.Join(cleanupErr, os.RemoveAll(path))
		}
		if markerOwned {
			cleanupErr = errors.Join(cleanupErr, os.RemoveAll(markerPath))
		}
		result = errors.Join(result, cleanupErr)
	}()
	if err := syncParent(filepath.Dir(markerPath)); err != nil {
		return fmt.Errorf("sync paged project creation reservation: %w", err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		return fmt.Errorf("create paged project directory: %w", err)
	}
	projectDirectoryCreated = true
	if err := syncParent(filepath.Dir(path)); err != nil {
		return fmt.Errorf("sync paged project directory: %w", err)
	}
	pagesPath := filepath.Join(path, pagedPagesDirectory)
	if err := os.Mkdir(pagesPath, 0700); err != nil {
		return fmt.Errorf("create paged project pages: %w", err)
	}

	manifest, err := newPagedManifest(len(plaintext))
	if err != nil {
		return err
	}
	if err := writePagedPages(path, &manifest, plaintext); err != nil {
		clear(manifest.Key)
		return err
	}
	if err := publishPagedManifestWithCommit(path, manifest, passphrase, false, func() error {
		committed = true
		return nil
	}); err != nil {
		clear(manifest.Key)
		return err
	}
	clear(manifest.Key)
	if err := os.Remove(markerPath); err != nil {
		return fmt.Errorf("remove paged project creation reservation: %w", err)
	}
	markerOwned = false
	if err := syncParent(filepath.Dir(markerPath)); err != nil {
		return fmt.Errorf("sync paged project parent directory: %w", err)
	}
	return nil
}

func recoverPagedCreation(path string, syncParent func(string) error) error {
	markerPath := path + pagedCreatingSuffix
	markerInfo, err := os.Lstat(markerPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect paged project creation reservation: %w", err)
	}
	if !markerInfo.IsDir() {
		return errors.New("paged project creation reservation is not a directory")
	}
	markerEntries, err := os.ReadDir(markerPath)
	if err != nil {
		return fmt.Errorf("inspect paged project creation reservation: %w", err)
	}
	if len(markerEntries) != 0 {
		return errors.New("paged project creation reservation contains unexpected data")
	}

	projectInfo, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.Remove(markerPath); err != nil {
			return fmt.Errorf("remove abandoned paged project reservation: %w", err)
		}
		return syncParent(filepath.Dir(markerPath))
	}
	if err != nil {
		return fmt.Errorf("inspect interrupted paged project: %w", err)
	}
	if !projectInfo.IsDir() {
		return errors.New("paged project creation reservation conflicts with a non-directory destination")
	}

	manifestPath := filepath.Join(path, pagedManifestName)
	if _, err := os.Lstat(manifestPath); err == nil {
		if err := os.Remove(markerPath); err != nil {
			return fmt.Errorf("remove completed paged project reservation: %w", err)
		}
		return syncParent(filepath.Dir(markerPath))
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect interrupted paged project manifest: %w", err)
	}
	if err := validateIncompletePagedDirectory(path); err != nil {
		return err
	}
	if err := os.RemoveAll(path); err != nil {
		return fmt.Errorf("remove interrupted paged project: %w", err)
	}
	if err := os.Remove(markerPath); err != nil {
		return fmt.Errorf("remove interrupted paged project reservation: %w", err)
	}
	return syncParent(filepath.Dir(markerPath))
}

func validateIncompletePagedDirectory(path string) error {
	entries, err := os.ReadDir(path)
	if err != nil {
		return fmt.Errorf("inspect interrupted paged project: %w", err)
	}
	for _, entry := range entries {
		entryPath := filepath.Join(path, entry.Name())
		info, err := os.Lstat(entryPath)
		if err != nil {
			return fmt.Errorf("inspect interrupted paged project entry %q: %w", entry.Name(), err)
		}
		if entry.Name() == pagedPagesDirectory {
			if !info.IsDir() {
				return errors.New("interrupted paged project pages entry is not a directory")
			}
			if err := validateIncompletePagedPages(entryPath); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(entry.Name(), ".rizzbase-") && info.Mode().IsRegular() {
			continue
		}
		return fmt.Errorf("interrupted paged project contains unexpected entry %q", entry.Name())
	}
	return nil
}

func validateIncompletePagedPages(path string) error {
	entries, err := os.ReadDir(path)
	if err != nil {
		return fmt.Errorf("inspect interrupted paged project pages: %w", err)
	}
	for _, entry := range entries {
		info, err := os.Lstat(filepath.Join(path, entry.Name()))
		if err != nil {
			return fmt.Errorf("inspect interrupted paged project page %q: %w", entry.Name(), err)
		}
		if info.Mode().IsRegular() &&
			(strings.HasPrefix(entry.Name(), ".rizzbase-page-") ||
				(strings.HasSuffix(entry.Name(), ".page") && validPageID(strings.TrimSuffix(entry.Name(), ".page")))) {
			continue
		}
		return fmt.Errorf("interrupted paged project contains unexpected page entry %q", entry.Name())
	}
	return nil
}

func OpenPagedReader(path, passphrase string) (*PagedReader, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("paged project must be a directory")
	}
	guard, err := lockRecoveryGuard(path + ".lock")
	if err != nil {
		return nil, fmt.Errorf("coordinate paged project read: %w", err)
	}
	manifest, err := readPagedManifest(path, passphrase)
	if err != nil {
		guardErr := guard.Close()
		return nil, errors.Join(err, guardErr)
	}
	return &PagedReader{path: path, manifest: manifest, guard: guard}, nil
}

func readPaged(path, passphrase string) ([]byte, error) {
	reader, err := OpenPagedReader(path, passphrase)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(reader)
	closeErr := reader.Close()
	if err = errors.Join(err, closeErr); err != nil {
		clear(data)
		return nil, err
	}
	return data, nil
}

func readPagedManifest(path, passphrase string) (pagedManifest, error) {
	manifestPath := filepath.Join(path, pagedManifestName)
	file, err := os.Open(manifestPath)
	if err != nil {
		return pagedManifest{}, err
	}
	info, err := file.Stat()
	if err != nil {
		return pagedManifest{}, errors.Join(err, file.Close())
	}
	if !info.Mode().IsRegular() || info.Size() > MaxFileSize {
		return pagedManifest{}, errors.Join(errors.New("paged project manifest is invalid or too large"), file.Close())
	}
	text, err := io.ReadAll(io.LimitReader(file, MaxFileSize+1))
	closeErr := file.Close()
	if err = errors.Join(err, closeErr); err != nil {
		clear(text)
		return pagedManifest{}, err
	}
	if len(text) > MaxFileSize {
		clear(text)
		return pagedManifest{}, errors.New("paged project manifest is too large")
	}
	envelope, err := encoding.Decode(string(text))
	clear(text)
	if err != nil {
		return pagedManifest{}, err
	}
	plaintext, err := rizzcrypto.Open(envelope, passphrase)
	clear(envelope)
	if err != nil {
		return pagedManifest{}, err
	}
	defer clear(plaintext)
	decoder := json.NewDecoder(bytes.NewReader(plaintext))
	decoder.DisallowUnknownFields()
	var manifest pagedManifest
	if err := decoder.Decode(&manifest); err != nil {
		clear(manifest.Key)
		return pagedManifest{}, fmt.Errorf("decode paged project manifest: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		clear(manifest.Key)
		return pagedManifest{}, errors.New("paged project manifest has trailing data")
	}
	if err := validatePagedManifest(manifest); err != nil {
		clear(manifest.Key)
		return pagedManifest{}, err
	}
	return manifest, nil
}

func validatePagedManifest(manifest pagedManifest) error {
	if manifest.Version != pagedFormatVersion || manifest.PageSize != PagedPageSize ||
		manifest.Size < 0 || len(manifest.Key) != 32 || !validPageID(manifest.StoreID) {
		return errors.New("unsupported or invalid paged project manifest")
	}
	expectedPages := int64(0)
	if manifest.Size > 0 {
		expectedPages = 1 + (manifest.Size-1)/int64(manifest.PageSize)
	}
	if expectedPages > maxPagedPages || expectedPages != int64(len(manifest.Pages)) {
		return errors.New("paged project manifest has an invalid page count")
	}
	seen := make(map[string]struct{}, len(manifest.Pages))
	for _, pageID := range manifest.Pages {
		if !validPageID(pageID) {
			return errors.New("paged project manifest contains an invalid page ID")
		}
		if _, exists := seen[pageID]; exists {
			return errors.New("paged project manifest contains duplicate page IDs")
		}
		seen[pageID] = struct{}{}
	}
	return nil
}

func newPagedManifest(plaintextSize int) (pagedManifest, error) {
	manifest := pagedManifest{
		Version:  pagedFormatVersion,
		PageSize: PagedPageSize,
		Size:     int64(plaintextSize),
		Key:      make([]byte, 32),
	}
	storeID := make([]byte, 16)
	if _, err := rand.Read(manifest.Key); err != nil {
		clear(manifest.Key)
		return pagedManifest{}, fmt.Errorf("generate paged project key: %w", err)
	}
	if _, err := rand.Read(storeID); err != nil {
		clear(manifest.Key)
		return pagedManifest{}, fmt.Errorf("generate paged project ID: %w", err)
	}
	manifest.StoreID = hex.EncodeToString(storeID)
	clear(storeID)
	pageCount := 0
	if plaintextSize > 0 {
		pageCount = 1 + (plaintextSize-1)/PagedPageSize
	}
	if pageCount > maxPagedPages {
		clear(manifest.Key)
		return pagedManifest{}, errors.New("paged project exceeds the supported page count")
	}
	pages, err := newPagedPageIDs(pageCount)
	if err != nil {
		clear(manifest.Key)
		return pagedManifest{}, err
	}
	manifest.Pages = pages
	return manifest, nil
}

func newPagedPageIDs(count int) ([]string, error) {
	pages := make([]string, count)
	for i := range pages {
		pageID := make([]byte, 16)
		if _, err := rand.Read(pageID); err != nil {
			return nil, fmt.Errorf("generate page ID: %w", err)
		}
		pages[i] = hex.EncodeToString(pageID)
		clear(pageID)
	}
	return pages, nil
}

func writePagedPages(path string, manifest *pagedManifest, plaintext []byte) error {
	for index, pageID := range manifest.Pages {
		start := index * manifest.PageSize
		end := min(start+manifest.PageSize, len(plaintext))
		aad := pagedPageAAD(manifest.StoreID, pageID, uint64(index))
		sealed, err := sealPagedPage(manifest.Key, plaintext[start:end], aad)
		clear(aad)
		if err != nil {
			return fmt.Errorf("encrypt page %d: %w", index, err)
		}
		pagePath := filepath.Join(path, pagedPagesDirectory, pageID+".page")
		err = writePagedPage(pagePath, sealed)
		clear(sealed)
		if err != nil {
			return fmt.Errorf("write page %d: %w", index, err)
		}
	}
	if err := syncDirectory(filepath.Join(path, pagedPagesDirectory)); err != nil {
		return fmt.Errorf("sync pages directory: %w", err)
	}
	return nil
}

func writePagedPage(path string, data []byte) error {
	return writePagedPageUsing(path, data, writeAndSyncPagedPage)
}

func writePagedPageUsing(path string, data []byte, writeAndSync func(*os.File, []byte) error) error {
	directory := filepath.Dir(path)
	file, err := os.CreateTemp(directory, ".rizzbase-page-*")
	if err != nil {
		return err
	}
	temporary := file.Name()
	if err := writeAndSync(file, data); err != nil {
		closeErr := file.Close()
		removeErr := os.Remove(temporary)
		return errors.Join(err, closeErr, removeErr)
	}
	if err := file.Close(); err != nil {
		removeErr := os.Remove(temporary)
		return errors.Join(err, removeErr)
	}
	linkErr := os.Link(temporary, path)
	removeErr := os.Remove(temporary)
	return errors.Join(linkErr, removeErr)
}

func writeAndSyncPagedPage(file *os.File, data []byte) error {
	written, err := file.Write(data)
	if err != nil {
		return err
	}
	if written != len(data) {
		return io.ErrShortWrite
	}
	return file.Sync()
}

func publishPagedManifest(path string, manifest pagedManifest, passphrase string, replace bool) error {
	return publishPagedManifestWithCommit(path, manifest, passphrase, replace, nil)
}

func publishPagedManifestWithCommit(
	path string,
	manifest pagedManifest,
	passphrase string,
	replace bool,
	onCommit func() error,
) error {
	plaintext, err := json.Marshal(manifest)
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
	if len(text) > MaxFileSize {
		clear(text)
		return errors.New("paged project manifest exceeds the V1 file-size limit")
	}
	err = writeAtomicallyWithCallbacks(filepath.Join(path, pagedManifestName), text, replace, nil, onCommit)
	clear(text)
	return err
}

func replacePaged(path string, previous pagedManifest, passphrase string, plaintext []byte) (result error) {
	return replacePagedWithHooks(path, previous, passphrase, plaintext, nil, nil)
}

func replacePagedWithHooks(
	path string,
	previous pagedManifest,
	passphrase string,
	plaintext []byte,
	afterPages func(),
	afterCommit func(),
) (result error) {
	var hook func() error
	if afterCommit != nil {
		hook = func() error {
			afterCommit()
			return nil
		}
	}
	return replacePagedWithCommitHookAndHooks(path, previous, passphrase, plaintext, afterPages, hook)
}

func replacePagedWithCommitHook(
	path string,
	previous pagedManifest,
	passphrase string,
	plaintext []byte,
	afterCommit func() error,
) error {
	return replacePagedWithCommitHookAndHooks(path, previous, passphrase, plaintext, nil, afterCommit)
}

func replacePagedWithCommitHookAndHooks(
	path string,
	previous pagedManifest,
	passphrase string,
	plaintext []byte,
	afterPages func(),
	afterCommit func() error,
) (result error) {
	next := previous
	next.Size = int64(len(plaintext))
	pageCount := 0
	if len(plaintext) > 0 {
		pageCount = 1 + (len(plaintext)-1)/next.PageSize
	}
	if pageCount > maxPagedPages {
		return errors.New("paged project exceeds the supported page count")
	}
	next.Pages, result = newPagedPageIDs(pageCount)
	if result != nil {
		return result
	}
	defer clear(next.Key)

	if result = writePagedPages(path, &next, plaintext); result != nil {
		return errors.Join(result, removePagedPages(path, next.Pages))
	}
	if afterPages != nil {
		afterPages()
	}

	guard, err := lockRecoveryGuard(path + ".lock")
	if err != nil {
		return errors.Join(fmt.Errorf("coordinate paged project update: %w", err), removePagedPages(path, next.Pages))
	}
	publishErr := publishPagedManifestWithCommit(path, next, passphrase, true, afterCommit)
	if publishErr == nil {
		cleanupErr := cleanupPagedPages(path, next.Pages)
		guardErr := guard.Close()
		return errors.Join(cleanupErr, guardErr)
	}
	// Publication ran the commit hook after the manifest rename, so a failure
	// can leave the new manifest (and its new pages) published. Restore the
	// previous manifest and discard the new pages. The previous pages are still
	// on disk because cleanupPagedPages only runs after a successful publish.
	rollbackManifestErr := publishPagedManifestWithCommit(path, previous, passphrase, true, nil)
	rollbackPagesErr := removePagedPages(path, next.Pages)
	guardErr := guard.Close()
	return errors.Join(publishErr, rollbackManifestErr, rollbackPagesErr, guardErr)
}

func removePagedPages(path string, pageIDs []string) error {
	var result error
	for _, pageID := range pageIDs {
		err := os.Remove(filepath.Join(path, pagedPagesDirectory, pageID+".page"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, err)
		}
	}
	return result
}

func cleanupPagedPages(path string, keepIDs []string) error {
	keep := make(map[string]struct{}, len(keepIDs))
	for _, pageID := range keepIDs {
		keep[pageID+".page"] = struct{}{}
	}
	entries, err := os.ReadDir(filepath.Join(path, pagedPagesDirectory))
	if err != nil {
		return err
	}
	var result error
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if _, exists := keep[entry.Name()]; exists {
			continue
		}
		if filepath.Ext(entry.Name()) != ".page" &&
			!strings.HasPrefix(entry.Name(), ".rizzbase-page-") {
			continue
		}
		if err := os.Remove(filepath.Join(path, pagedPagesDirectory, entry.Name())); err != nil {
			result = errors.Join(result, fmt.Errorf("remove obsolete page %q: %w", entry.Name(), err))
		}
	}
	if result == nil {
		result = syncDirectory(filepath.Join(path, pagedPagesDirectory))
	}
	return result
}

func syncDirectory(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	err = directory.Sync()
	closeErr := directory.Close()
	return errors.Join(err, closeErr)
}

func sealPagedPage(key, plaintext, aad []byte) ([]byte, error) {
	nonce := make([]byte, pagedNonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("generate page nonce: %w", err)
	}
	return sealPagedPageWithNonce(key, nonce, plaintext, aad)
}

func sealPagedPageWithNonce(key, nonce, plaintext, aad []byte) ([]byte, error) {
	if len(nonce) != pagedNonceSize {
		return nil, errors.New("page nonce must be 12 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	sealed := make([]byte, 0, len(nonce)+len(plaintext)+pagedTagSize)
	sealed = append(sealed, nonce...)
	return gcm.Seal(sealed, nonce, plaintext, aad), nil
}

func openPagedPage(key, sealed, aad []byte) ([]byte, error) {
	if len(sealed) < pagedNonceSize+pagedTagSize {
		return nil, errors.New("paged project block is truncated")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plaintext, err := gcm.Open(nil, sealed[:pagedNonceSize], sealed[pagedNonceSize:], aad)
	if err != nil {
		return nil, errors.New("paged project block authentication failed")
	}
	return plaintext, nil
}

func pagedPageAAD(storeID, pageID string, index uint64) []byte {
	aad := make([]byte, 0, 16+len(storeID)+len(pageID))
	aad = append(aad, "RIZZBASE-PAGE-V2"...)
	aad = append(aad, storeID...)
	aad = append(aad, pageID...)
	var encodedIndex [8]byte
	binary.BigEndian.PutUint64(encodedIndex[:], index)
	return append(aad, encodedIndex[:]...)
}

func validPageID(pageID string) bool {
	if len(pageID) != 32 {
		return false
	}
	_, err := hex.DecodeString(pageID)
	return err == nil
}

func (r *PagedReader) Read(p []byte) (int, error) {
	if r.closed {
		return 0, os.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	total := 0
	for len(p) > 0 {
		if r.offset == len(r.page) {
			clear(r.page)
			r.page = nil
			r.offset = 0
			if r.index == len(r.manifest.Pages) {
				if total > 0 {
					return total, nil
				}
				return 0, io.EOF
			}
			if err := r.loadPage(); err != nil {
				if total > 0 {
					return total, err
				}
				return 0, err
			}
		}
		n := copy(p, r.page[r.offset:])
		r.offset += n
		total += n
		p = p[n:]
	}
	return total, nil
}

func (r *PagedReader) loadPage() error {
	index := r.index
	pageID := r.manifest.Pages[index]
	pagePath := filepath.Join(r.path, pagedPagesDirectory, pageID+".page")
	file, err := os.Open(pagePath)
	if err != nil {
		return fmt.Errorf("open page %d: %w", index, err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return err
	}
	expectedSize := int64(r.manifest.PageSize + pagedNonceSize + pagedTagSize)
	if index == len(r.manifest.Pages)-1 {
		remaining := r.manifest.Size - int64(index*r.manifest.PageSize)
		expectedSize = remaining + pagedNonceSize + pagedTagSize
	}
	if !info.Mode().IsRegular() || info.Size() != expectedSize {
		_ = file.Close()
		return fmt.Errorf("page %d has an invalid size or type", index)
	}
	sealed, readErr := io.ReadAll(io.LimitReader(file, expectedSize+1))
	closeErr := file.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		clear(sealed)
		return fmt.Errorf("read page %d: %w", index, err)
	}
	aad := pagedPageAAD(r.manifest.StoreID, pageID, uint64(index))
	plaintext, err := openPagedPage(r.manifest.Key, sealed, aad)
	clear(aad)
	clear(sealed)
	if err != nil {
		return fmt.Errorf("decrypt page %d: %w", index, err)
	}
	r.page = plaintext
	r.index++
	return nil
}

func (r *PagedReader) Reset() error {
	if r.closed {
		return os.ErrClosed
	}
	clear(r.page)
	r.page = nil
	r.offset = 0
	r.index = 0
	return nil
}

func (r *PagedReader) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	clear(r.page)
	clear(r.manifest.Key)
	return r.guard.Close()
}
