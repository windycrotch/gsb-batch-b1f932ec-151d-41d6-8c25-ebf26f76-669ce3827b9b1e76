package storage

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/roshankumar0036singh/gographctx/internal/graph"
)

func TestExportAndImportBundleRoundTrip(t *testing.T) {
	srcStore := filepath.Join(t.TempDir(), ".ggctx")
	g := graph.New()
	_, _ = g.AddNode(graph.Node{Kind: graph.KindFile, Name: "a.go", File: "a.go", StartLine: 1})
	_, _ = g.AddNode(graph.Node{Kind: graph.KindFunction, Name: "Alpha", QName: "pkg::Alpha", File: "a.go", StartLine: 3, EndLine: 6, Exported: true})

	store, err := OpenStore(srcStore, WriteOptions{Compress: true}, WALOptions{})
	if err != nil {
		t.Fatalf("OpenStore failed: %v", err)
	}
	if _, err := store.SaveSnapshot(g); err != nil {
		t.Fatalf("SaveSnapshot failed: %v", err)
	}
	_ = store.Close()

	if err := os.WriteFile(filepath.Join(srcStore, "manifest.json"), []byte(`{"version":1,"files":{}}`), 0o600); err != nil {
		t.Fatalf("WriteFile manifest failed: %v", err)
	}

	bundlePath := filepath.Join(t.TempDir(), "repo.ggctx.tar.gz")
	expMeta, err := ExportBundle(srcStore, "demo-repo", bundlePath)
	if err != nil {
		t.Fatalf("ExportBundle failed: %v", err)
	}
	if expMeta.NodeCount != 2 || !expMeta.HasManifest {
		t.Fatalf("unexpected export meta: %+v", expMeta)
	}

	dstStore := filepath.Join(t.TempDir(), ".ggctx")
	impMeta, err := ImportBundle(bundlePath, dstStore, false)
	if err != nil {
		t.Fatalf("ImportBundle failed: %v", err)
	}
	if impMeta.NodeCount != 2 || !impMeta.HasManifest {
		t.Fatalf("unexpected import meta: %+v", impMeta)
	}

	// Non-force second import should reject overwrite.
	if _, err := ImportBundle(bundlePath, dstStore, false); err == nil {
		t.Fatal("expected overwrite refusal without --force")
	}
	if _, err := ImportBundle(bundlePath, dstStore, true); err != nil {
		t.Fatalf("expected overwrite with force=true to succeed: %v", err)
	}

	loaded, _, err := ReadSnapshot(filepath.Join(dstStore, SnapshotFileName))
	if err != nil {
		t.Fatalf("ReadSnapshot imported bundle failed: %v", err)
	}
	if loaded.Stats().NodeCount != 2 {
		t.Fatalf("expected 2 nodes in imported graph, got %+v", loaded.Stats())
	}
}
