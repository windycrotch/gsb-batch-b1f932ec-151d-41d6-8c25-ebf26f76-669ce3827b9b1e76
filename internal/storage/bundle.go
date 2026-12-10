package storage

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const bundleMetaFileName = "bundle-meta.json"

// BundleMetadata describes a portable exported GoGraphCtx index bundle.
type BundleMetadata struct {
	FormatVersion int    `json:"format_version"`
	RepoName      string `json:"repo_name,omitempty"`
	NodeCount     int    `json:"node_count"`
	EdgeCount     int    `json:"edge_count"`
	CallSiteCount int    `json:"call_site_count"`
	HasManifest   bool   `json:"has_manifest"`
	ExportedAt    string `json:"exported_at"`
}

// ExportBundle exports the indexed graph in storeDir (compacting any pending WAL
// frames into a canonical snapshot) alongside manifest.json into outPath as a
// gzip-compressed tar archive.
func ExportBundle(storeDir, repoName, outPath string) (BundleMetadata, error) {
	if strings.TrimSpace(storeDir) == "" {
		return BundleMetadata{}, fmt.Errorf("storage: empty store directory")
	}
	if strings.TrimSpace(outPath) == "" {
		return BundleMetadata{}, fmt.Errorf("storage: empty bundle output path")
	}
	snapPath := filepath.Join(storeDir, SnapshotFileName)
	if _, err := os.Stat(snapPath); err != nil {
		return BundleMetadata{}, fmt.Errorf("storage: snapshot not found at %s (run `gographctx index` first): %w", snapPath, err)
	}

	store, g, _, err := LoadStore(storeDir, WriteOptions{Compress: true}, WALOptions{}, LoadOptions{})
	if err != nil {
		return BundleMetadata{}, fmt.Errorf("storage: load store for export: %w", err)
	}
	if store != nil {
		_ = store.Close()
	}

	tmpDir, err := os.MkdirTemp("", "ggctx-export-*")
	if err != nil {
		return BundleMetadata{}, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	tmpSnap := filepath.Join(tmpDir, SnapshotFileName)
	if _, err := WriteSnapshot(tmpSnap, g, WriteOptions{Compress: true}); err != nil {
		return BundleMetadata{}, fmt.Errorf("storage: write bundle snapshot: %w", err)
	}
	snapBytes, err := os.ReadFile(tmpSnap)
	if err != nil {
		return BundleMetadata{}, err
	}

	var manifestBytes []byte
	manifestPath := filepath.Join(storeDir, "manifest.json")
	if mb, mErr := os.ReadFile(manifestPath); mErr == nil {
		manifestBytes = mb
	}

	st := g.Stats()
	meta := BundleMetadata{
		FormatVersion: 1,
		RepoName:      repoName,
		NodeCount:     st.NodeCount,
		EdgeCount:     st.EdgeCount,
		CallSiteCount: st.CallSiteCount,
		HasManifest:   len(manifestBytes) > 0,
		ExportedAt:    time.Now().UTC().Format(time.RFC3339),
	}
	metaBytes, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return BundleMetadata{}, err
	}

	if parent := filepath.Dir(outPath); parent != "" && parent != "." {
		if err := os.MkdirAll(parent, 0o755); err != nil {
			return BundleMetadata{}, err
		}
	}
	tmpOut := outPath + ".tmp"
	f, err := os.OpenFile(tmpOut, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return BundleMetadata{}, err
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpOut)
		}
	}()

	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)

	writeEntry := func(name string, data []byte) error {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(data)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	}

	if err := writeEntry(bundleMetaFileName, metaBytes); err != nil {
		_ = tw.Close()
		_ = gz.Close()
		_ = f.Close()
		return BundleMetadata{}, err
	}
	if err := writeEntry(SnapshotFileName, snapBytes); err != nil {
		_ = tw.Close()
		_ = gz.Close()
		_ = f.Close()
		return BundleMetadata{}, err
	}
	if len(manifestBytes) > 0 {
		if err := writeEntry("manifest.json", manifestBytes); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			_ = f.Close()
			return BundleMetadata{}, err
		}
	}

	if err := tw.Close(); err != nil {
		_ = gz.Close()
		_ = f.Close()
		return BundleMetadata{}, err
	}
	if err := gz.Close(); err != nil {
		_ = f.Close()
		return BundleMetadata{}, err
	}
	if err := f.Close(); err != nil {
		return BundleMetadata{}, err
	}

	if err := os.Rename(tmpOut, outPath); err != nil {
		return BundleMetadata{}, err
	}
	cleanupTmp = false
	return meta, nil
}

// ImportBundle validates a portable GoGraphCtx bundle at bundlePath and installs
// its snapshot (and manifest.json if present) into targetStoreDir.
func ImportBundle(bundlePath, targetStoreDir string, overwrite bool) (BundleMetadata, error) {
	if strings.TrimSpace(bundlePath) == "" {
		return BundleMetadata{}, fmt.Errorf("storage: empty bundle path")
	}
	if strings.TrimSpace(targetStoreDir) == "" {
		return BundleMetadata{}, fmt.Errorf("storage: empty target store directory")
	}
	targetSnap := filepath.Join(targetStoreDir, SnapshotFileName)
	if !overwrite {
		if _, err := os.Stat(targetSnap); err == nil {
			return BundleMetadata{}, fmt.Errorf("storage: index already exists at %s (pass --force to overwrite)", targetSnap)
		}
	}

	f, err := os.Open(bundlePath)
	if err != nil {
		return BundleMetadata{}, err
	}
	defer func() { _ = f.Close() }()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return BundleMetadata{}, fmt.Errorf("storage: invalid gzip bundle %s: %w", bundlePath, err)
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	var snapBytes, manifestBytes, metaBytes []byte

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return BundleMetadata{}, fmt.Errorf("storage: read bundle tar: %w", err)
		}
		base := filepath.Base(hdr.Name)
		if hdr.Size < 0 || hdr.Size > 512*1024*1024 {
			return BundleMetadata{}, fmt.Errorf("storage: invalid entry size for %q", hdr.Name)
		}
		data, err := io.ReadAll(io.LimitReader(tr, hdr.Size+1))
		if err != nil {
			return BundleMetadata{}, err
		}
		switch base {
		case SnapshotFileName:
			snapBytes = data
		case "manifest.json":
			manifestBytes = data
		case bundleMetaFileName:
			metaBytes = data
		}
	}

	if len(snapBytes) == 0 {
		return BundleMetadata{}, fmt.Errorf("storage: bundle %s missing %s", bundlePath, SnapshotFileName)
	}

	tmpDir, err := os.MkdirTemp("", "ggctx-import-*")
	if err != nil {
		return BundleMetadata{}, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	tmpSnap := filepath.Join(tmpDir, SnapshotFileName)
	if err := os.WriteFile(tmpSnap, snapBytes, 0o644); err != nil {
		return BundleMetadata{}, err
	}
	g, _, err := ReadSnapshot(tmpSnap)
	if err != nil {
		return BundleMetadata{}, fmt.Errorf("storage: bundle snapshot integrity check failed: %w", err)
	}

	var meta BundleMetadata
	if len(metaBytes) > 0 {
		_ = json.Unmarshal(metaBytes, &meta)
	}
	st := g.Stats()
	if meta.FormatVersion == 0 {
		meta.FormatVersion = 1
	}
	meta.NodeCount = st.NodeCount
	meta.EdgeCount = st.EdgeCount
	meta.CallSiteCount = st.CallSiteCount
	meta.HasManifest = len(manifestBytes) > 0

	if err := os.MkdirAll(targetStoreDir, 0o755); err != nil {
		return BundleMetadata{}, err
	}
	// Remove stale WAL so imported snapshot loads cleanly.
	_ = os.Remove(filepath.Join(targetStoreDir, WALFileName))

	if err := atomicWriteBytes(targetSnap, snapBytes); err != nil {
		return BundleMetadata{}, err
	}
	if len(manifestBytes) > 0 {
		if err := atomicWriteBytes(filepath.Join(targetStoreDir, "manifest.json"), manifestBytes); err != nil {
			return BundleMetadata{}, err
		}
	}
	return meta, nil
}

func atomicWriteBytes(dst string, data []byte) error {
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
