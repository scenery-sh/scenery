package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWatchStampCacheReusesHashesAndInvalidatesOnEdit(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	files := map[string]string{
		".scenery.json": `{"name":"stampcache"}` + "\n",
		"go.mod":        "module example.test/stampcache\n\ngo 1.23\n",
		"a/a.go":        "package a\nfunc V() int { return 1 }\n",
	}
	for rel, content := range files {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	first, err := scanWatchedFiles(root)
	if err != nil {
		t.Fatalf("first scan: %v", err)
	}
	if first.scanStats.filesHashed == 0 {
		t.Fatalf("expected cold scan to hash files")
	}
	saveWatchStampCache(root, first)

	// Reload from disk into a fresh snapshot and scan again: unchanged files must not be re-hashed.
	seed := loadWatchStampCache(root)
	second, err := scanWatchedFilesReusing(root, seed)
	if err != nil {
		t.Fatalf("second scan: %v", err)
	}
	if second.scanStats.filesHashed != 1 {
		t.Fatalf("warm scan hashed %d files, want 1 (.scenery.json only)", second.scanStats.filesHashed)
	}
	if len(second.files[".scenery.json"].data) == 0 {
		t.Fatalf("expected .scenery.json stamp.data to stay populated for reloadConfig")
	}
	if second.files["a/a.go"].hash != first.files["a/a.go"].hash {
		t.Fatalf("hash mismatch after warm reuse")
	}

	// Modify a/a.go: must re-hash and detect new content.
	if err := os.WriteFile(filepath.Join(root, "a", "a.go"), []byte("package a\nfunc V() int { return 2 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	third, err := scanWatchedFilesReusing(root, loadWatchStampCache(root))
	if err != nil {
		t.Fatalf("third scan: %v", err)
	}
	if third.scanStats.filesHashed != 2 {
		t.Fatalf("edited scan hashed %d files, want 2 (.scenery.json + edited a/a.go)", third.scanStats.filesHashed)
	}
	if third.files["a/a.go"].hash == first.files["a/a.go"].hash {
		t.Fatalf("expected new hash after edit")
	}
}
