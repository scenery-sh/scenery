package build

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func buildTestReleaseTarGz(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range entries {
		mode := int64(0o755)
		if strings.HasSuffix(name, ".digest") {
			mode = 0o644
		}
		if err := tw.WriteHeader(&tar.Header{
			Name:     name,
			Mode:     mode,
			Size:     int64(len(content)),
			Typeflag: tar.TypeReg,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestEnsurePrebuiltReleaseDownloadsVerifiesAndCaches(t *testing.T) {
	const (
		version  = "v0.4.0"
		goos     = "linux"
		goarch   = "amd64"
		filename = "scenery-v0.4.0-linux-amd64.tar.gz"
	)
	digest := strings.Repeat("a", 64)
	archive := buildTestReleaseTarGz(t, map[string]string{
		"scenery":               "#!/bin/sh\necho cli\n",
		"scenery-kernel":        "#!/bin/sh\necho kernel\n",
		"scenery-kernel.digest": digest + "\n",
	})
	sum := sha256.Sum256(archive)
	checksums := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), filename)

	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		switch r.URL.Path {
		case "/checksums.txt":
			_, _ = w.Write([]byte(checksums))
		case "/" + filename:
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cacheRoot := t.TempDir()
	opts := PrebuiltReleaseOptions{
		CacheRoot: cacheRoot,
		BaseURL:   server.URL,
		GOOS:      goos,
		GOARCH:    goarch,
		Client:    server.Client(),
	}
	rel, err := EnsurePrebuiltRelease(context.Background(), version, opts)
	if err != nil {
		t.Fatalf("EnsurePrebuiltRelease failed: %v", err)
	}
	if rel.Version != version || rel.KernelDigest != digest || rel.ArchiveSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("unexpected release metadata: %+v", rel)
	}
	if _, err := os.Stat(rel.Executable); err != nil {
		t.Fatalf("missing installed scenery: %v", err)
	}
	if _, err := os.Stat(rel.Kernel); err != nil {
		t.Fatalf("missing installed scenery-kernel: %v", err)
	}
	if hits != 2 {
		t.Fatalf("expected 2 HTTP fetches (checksums + archive), got %d", hits)
	}

	// Second call hits local cache with zero network requests.
	rel2, err := EnsurePrebuiltRelease(context.Background(), version, opts)
	if err != nil {
		t.Fatalf("cached EnsurePrebuiltRelease failed: %v", err)
	}
	if rel2.Executable != rel.Executable || hits != 2 {
		t.Fatalf("expected cache hit without HTTP requests: hits=%d rel2=%+v", hits, rel2)
	}

	// Tampered checksum fails closed without installing anything.
	badServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/checksums.txt":
			_, _ = w.Write([]byte(strings.Repeat("0", 64) + "  " + filename + "\n"))
		case "/" + filename:
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer badServer.Close()
	badOpts := PrebuiltReleaseOptions{
		CacheRoot: t.TempDir(),
		BaseURL:   badServer.URL,
		GOOS:      goos,
		GOARCH:    goarch,
		Client:    badServer.Client(),
	}
	if _, err := EnsurePrebuiltRelease(context.Background(), version, badOpts); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected checksum mismatch error, got %v", err)
	}
}
