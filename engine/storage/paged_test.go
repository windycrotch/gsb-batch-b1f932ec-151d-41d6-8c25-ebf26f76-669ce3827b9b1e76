package storage

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestPagedProjectRoundTripAndModify(t *testing.T) {
	path := filepath.Join(t.TempDir(), "paged.rizz")
	original := bytes.Repeat([]byte("paged-project-data"), PagedPageSize/18+9)
	if err := CreatePaged(path, "correct horse", original); err != nil {
		t.Fatal(err)
	}
	if got, err := Read(path, "correct horse"); err != nil || !bytes.Equal(got, original) {
		t.Fatalf("Read() mismatch: err=%v, got %d bytes", err, len(got))
	}
	if _, err := Read(path, "wrong passphrase"); err == nil {
		t.Fatal("Read() with wrong passphrase succeeded")
	}

	if err := Modify(path, "correct horse", func(current []byte) ([]byte, error) {
		return append(append([]byte(nil), current...), []byte("updated")...), nil
	}); err != nil {
		t.Fatal(err)
	}
	got, err := Read(path, "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	want := append(append([]byte(nil), original...), []byte("updated")...)
	if !bytes.Equal(got, want) {
		t.Fatalf("modified project mismatch: got %d bytes, want %d", len(got), len(want))
	}
	entries, err := os.ReadDir(filepath.Join(path, pagedPagesDirectory))
	if err != nil {
		t.Fatal(err)
	}
	expectedPages := 1 + (len(want)-1)/PagedPageSize
	if len(entries) != expectedPages {
		t.Fatalf("page count after update = %d, want %d", len(entries), expectedPages)
	}
}

func TestPagedManifestEnforcesFourGiBPageBoundary(t *testing.T) {
	pages := make([]string, maxPagedPages)
	for index := range pages {
		pages[index] = fmt.Sprintf("%032x", index+1)
	}
	manifest := pagedManifest{
		Version:  pagedFormatVersion,
		PageSize: PagedPageSize,
		StoreID:  fmt.Sprintf("%032x", 0),
		Key:      make([]byte, 32),
		Size:     int64(maxPagedPages) * int64(PagedPageSize),
		Pages:    pages,
	}
	if err := validatePagedManifest(manifest); err != nil {
		t.Fatalf("manifest at the 4 GiB limit was rejected: %v", err)
	}

	overLimit := manifest
	overLimit.Size++
	overLimit.Pages = append(append([]string(nil), pages...), fmt.Sprintf("%032x", maxPagedPages+1))
	if err := validatePagedManifest(overLimit); err == nil {
		t.Fatal("manifest above the 4 GiB limit was accepted")
	}
}

func TestWritePagedPageHandlesDiskAndSyncFailures(t *testing.T) {
	tests := []struct {
		name        string
		failure     error
		writeBefore bool
	}{
		{name: "disk full", failure: errors.New("no space left on device")},
		{name: "sync failure", failure: errors.New("injected file sync failure"), writeBefore: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			directory := t.TempDir()
			path := filepath.Join(directory, "existing.page")
			original := []byte("keep existing page")
			if err := os.WriteFile(path, original, 0600); err != nil {
				t.Fatal(err)
			}
			err := writePagedPageUsing(path, []byte("replacement"), func(file *os.File, data []byte) error {
				if test.writeBefore {
					if _, err := file.Write(data); err != nil {
						return err
					}
				}
				return test.failure
			})
			if !errors.Is(err, test.failure) {
				t.Fatalf("writePagedPageUsing error = %v, want %v", err, test.failure)
			}
			got, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(got, original) {
				t.Fatalf("existing page changed: %q, %v", got, err)
			}
			temporaryFiles, err := filepath.Glob(filepath.Join(directory, ".rizzbase-page-*"))
			if err != nil {
				t.Fatal(err)
			}
			if len(temporaryFiles) != 0 {
				t.Fatalf("temporary page files were left behind: %v", temporaryFiles)
			}
		})
	}
}

func TestCreatePagedKeepsPublishedProjectWhenParentSyncFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sync-failure.rizz")
	want := []byte("published project")
	syncCount := 0
	err := createPaged(path, "correct horse", want, func(directory string) error {
		syncCount++
		if syncCount == 3 {
			return errors.New("injected parent sync failure")
		}
		return syncDirectory(directory)
	})
	if err == nil {
		t.Fatal("createPaged succeeded despite a parent sync failure")
	}
	if syncCount != 3 {
		t.Fatalf("parent sync calls = %d, want 3", syncCount)
	}
	got, readErr := Read(path, "correct horse")
	if readErr != nil {
		t.Fatalf("published project is not readable after sync failure: %v", readErr)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("published project = %q, want %q", got, want)
	}
}

func TestCreatePagedRecoversInterruptedInitialization(t *testing.T) {
	path := filepath.Join(t.TempDir(), "interrupted.rizz")
	if err := os.Mkdir(path+pagedCreatingSuffix, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	pagesPath := filepath.Join(path, pagedPagesDirectory)
	if err := os.Mkdir(pagesPath, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pagesPath, ".rizzbase-page-interrupted"), []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}

	want := []byte("recovered project")
	if err := CreatePaged(path, "correct horse", want); err != nil {
		t.Fatalf("CreatePaged did not recover an interrupted initialization: %v", err)
	}
	assertPagedProjectData(t, path, "correct horse", want)
}

func TestCreatePagedPreservesUnknownInterruptedDirectoryContents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unknown-interruption.rizz")
	if err := os.Mkdir(path+pagedCreatingSuffix, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	unrecognized := filepath.Join(path, "user-data.json")
	if err := os.WriteFile(unrecognized, []byte("keep me"), 0600); err != nil {
		t.Fatal(err)
	}

	if err := CreatePaged(path, "correct horse", []byte("replacement")); err == nil {
		t.Fatal("CreatePaged accepted unrecognized interrupted directory contents")
	}
	got, err := os.ReadFile(unrecognized)
	if err != nil || string(got) != "keep me" {
		t.Fatalf("unrecognized contents changed: %q, %v", got, err)
	}
}

func TestPagedUpdatePreCommitCrashPreservesPreviousSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pre-commit.rizz")
	const passphrase = "correct horse"
	previousData := []byte("previous snapshot")
	if err := CreatePaged(path, passphrase, previousData); err != nil {
		t.Fatal(err)
	}

	nextData := bytes.Repeat([]byte("new snapshot"), PagedPageSize/12+1)
	next := preparePagedUpdate(t, path, passphrase, nextData)
	defer clear(next.Key)

	got, err := Read(path, passphrase)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, previousData) {
		t.Fatalf("pre-commit snapshot = %q, want %q", got, previousData)
	}

	if err := Modify(path, passphrase, func([]byte) ([]byte, error) {
		return append([]byte(nil), nextData...), nil
	}); err != nil {
		t.Fatal(err)
	}
	assertPagedProjectData(t, path, passphrase, nextData)
	assertPagedPageCount(t, path, 1+(len(nextData)-1)/PagedPageSize)
}

func TestPagedUpdatePostCommitCrashKeepsNewSnapshotAndRecoversOrphans(t *testing.T) {
	path := filepath.Join(t.TempDir(), "post-commit.rizz")
	const passphrase = "correct horse"
	if err := CreatePaged(path, passphrase, []byte("previous snapshot")); err != nil {
		t.Fatal(err)
	}

	committedData := bytes.Repeat([]byte("committed snapshot"), PagedPageSize/18+1)
	next := preparePagedUpdate(t, path, passphrase, committedData)
	defer clear(next.Key)
	if err := publishPagedManifest(path, next, passphrase, true); err != nil {
		t.Fatal(err)
	}

	assertPagedProjectData(t, path, passphrase, committedData)
	if err := Modify(path, passphrase, func([]byte) ([]byte, error) {
		return []byte("after recovery"), nil
	}); err != nil {
		t.Fatal(err)
	}
	assertPagedProjectData(t, path, passphrase, []byte("after recovery"))
	assertPagedPageCount(t, path, 1)
}

func TestPagedUpdateSurvivesProcessExitAtCommitBoundaries(t *testing.T) {
	for _, stage := range []string{"before-commit", "after-commit"} {
		t.Run(stage, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "crash.rizz")
			const passphrase = "correct horse"
			previous := []byte("previous process snapshot")
			committed := []byte("committed process snapshot")
			if err := CreatePaged(path, passphrase, previous); err != nil {
				t.Fatal(err)
			}

			command := exec.Command(os.Args[0], "-test.run=^TestPagedUpdateCrashWorker$")
			command.Env = append(os.Environ(),
				"RIZZBASE_PAGED_CRASH_WORKER=1",
				"RIZZBASE_PAGED_CRASH_PATH="+path,
				"RIZZBASE_PAGED_CRASH_STAGE="+stage,
			)
			if output, err := command.CombinedOutput(); err != nil {
				t.Fatalf("crash worker failed: %v\n%s", err, output)
			}

			want := previous
			if stage == "after-commit" {
				want = committed
			}
			assertPagedProjectData(t, path, passphrase, want)
			if err := Modify(path, passphrase, func([]byte) ([]byte, error) {
				return []byte("recovered process snapshot"), nil
			}); err != nil {
				t.Fatalf("update after process exit: %v", err)
			}
			assertPagedProjectData(t, path, passphrase, []byte("recovered process snapshot"))
			assertPagedPageCount(t, path, 1)
		})
	}
}

func TestPagedUpdateCrashWorker(t *testing.T) {
	if os.Getenv("RIZZBASE_PAGED_CRASH_WORKER") != "1" {
		return
	}
	path := os.Getenv("RIZZBASE_PAGED_CRASH_PATH")
	const passphrase = "correct horse"
	manifest, err := readPagedManifest(path, passphrase)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(manifest.Key)
	metadata, err := newLockMetadata()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acquireLock(path+".lock", metadata, 0); err != nil {
		t.Fatal(err)
	}
	crash := func() { os.Exit(0) }
	var afterPages, afterCommit func()
	switch os.Getenv("RIZZBASE_PAGED_CRASH_STAGE") {
	case "before-commit":
		afterPages = crash
	case "after-commit":
		afterCommit = crash
	default:
		t.Fatal("unknown crash stage")
	}
	if err := replacePagedWithHooks(path, manifest, passphrase, []byte("committed process snapshot"), afterPages, afterCommit); err != nil {
		t.Fatal(err)
	}
	t.Fatal("crash hook did not terminate the process")
}

func preparePagedUpdate(t *testing.T, path, passphrase string, plaintext []byte) pagedManifest {
	t.Helper()
	current, err := readPagedManifest(path, passphrase)
	if err != nil {
		t.Fatal(err)
	}
	next := current
	next.Key = append([]byte(nil), current.Key...)
	clear(current.Key)
	next.Size = int64(len(plaintext))
	pageCount := 0
	if len(plaintext) > 0 {
		pageCount = 1 + (len(plaintext)-1)/next.PageSize
	}
	next.Pages, err = newPagedPageIDs(pageCount)
	if err != nil {
		clear(next.Key)
		t.Fatal(err)
	}
	if err := writePagedPages(path, &next, plaintext); err != nil {
		clear(next.Key)
		t.Fatal(err)
	}
	return next
}

func assertPagedProjectData(t *testing.T, path, passphrase string, want []byte) {
	t.Helper()
	got, err := Read(path, passphrase)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("project data = %q, want %q", got, want)
	}
}

func assertPagedPageCount(t *testing.T, path string, want int) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(path, pagedPagesDirectory))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != want {
		t.Fatalf("page count = %d, want %d", len(entries), want)
	}
}

func TestPagedProjectRejectsTamperedPage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tampered.rizz")
	if err := CreatePaged(path, "correct horse", bytes.Repeat([]byte("x"), PagedPageSize+1)); err != nil {
		t.Fatal(err)
	}
	manifest, err := readPagedManifest(path, "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	clear(manifest.Key)
	pagePath := filepath.Join(path, pagedPagesDirectory, manifest.Pages[0]+".page")
	page, err := os.ReadFile(pagePath)
	if err != nil {
		t.Fatal(err)
	}
	page[len(page)-1] ^= 0x80
	if err := os.WriteFile(pagePath, page, 0600); err != nil {
		t.Fatal(err)
	}
	_, err = Read(path, "correct horse")
	if err == nil {
		t.Fatal("Read() accepted a tampered page")
	}
	if !bytes.Contains([]byte(err.Error()), []byte("authentication failed")) {
		t.Fatalf("Read() error = %v, want authentication failure", err)
	}
}

func TestPagedReaderCoordinatesWithWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "coordinated.rizz")
	if err := CreatePaged(path, "correct horse", []byte("original")); err != nil {
		t.Fatal(err)
	}
	reader, err := OpenPagedReader(path, "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	started := make(chan struct{})
	go func() {
		close(started)
		done <- Modify(path, "correct horse", func([]byte) ([]byte, error) {
			return []byte("replacement"), nil
		})
	}()
	<-started
	time.Sleep(50 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("writer completed while a reader held the snapshot lock: %v", err)
	default:
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("writer did not complete after the reader closed")
	}
	got, err := Read(path, "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, []byte("replacement")) {
		t.Fatalf("Read() = %q, want replacement", got)
	}
}

func TestCreatePagedDoesNotReplaceExistingPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existing.rizz")
	if err := CreatePaged(path, "correct horse", []byte("original")); err != nil {
		t.Fatal(err)
	}
	if err := CreatePaged(path, "correct horse", []byte("replacement")); err == nil {
		t.Fatal("CreatePaged() replaced an existing project")
	}
	got, err := Read(path, "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, []byte("original")) {
		t.Fatalf("existing project was changed: %q", got)
	}
}

func TestOpenPagedReaderRequiresDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plain.rizz")
	if err := os.WriteFile(path, []byte("not a paged project"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := OpenPagedReader(path, "passphrase")
	if err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenPagedReader() error = %v, want directory error", err)
	}
}

func TestPagedPageConformanceVector(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "conformance", "format-v2-page.json"))
	if err != nil {
		t.Fatal(err)
	}
	var vector struct {
		Key              string `json:"key"`
		StoreID          string `json:"storeId"`
		PageID           string `json:"pageId"`
		Index            uint64 `json:"index"`
		Nonce            string `json:"nonce"`
		Plaintext        string `json:"plaintext"`
		AAD              string `json:"aad"`
		CiphertextAndTag string `json:"ciphertextAndTag"`
	}
	if err := json.Unmarshal(data, &vector); err != nil {
		t.Fatal(err)
	}
	decode := func(value string) []byte {
		t.Helper()
		decoded, err := hex.DecodeString(value)
		if err != nil {
			t.Fatal(err)
		}
		return decoded
	}
	key := decode(vector.Key)
	nonce := decode(vector.Nonce)
	wantCiphertextAndTag := decode(vector.CiphertextAndTag)
	wantAAD := decode(vector.AAD)
	aad := pagedPageAAD(vector.StoreID, vector.PageID, vector.Index)
	if !bytes.Equal(aad, wantAAD) {
		t.Fatalf("associated data = %x, want %x", aad, wantAAD)
	}
	sealed, err := sealPagedPageWithNonce(key, nonce, []byte(vector.Plaintext), aad)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(sealed[len(nonce):], wantCiphertextAndTag) {
		t.Fatalf("ciphertext and tag = %x, want %x", sealed[len(nonce):], wantCiphertextAndTag)
	}
	opened, err := openPagedPage(key, sealed, aad)
	if err != nil || string(opened) != vector.Plaintext {
		t.Fatalf("open conformance page: %q, %v", opened, err)
	}
}
