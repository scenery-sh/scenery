package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	appcfg "scenery.sh/internal/app"
)

func TestFrameworkWrapperGenerateCheckAndExecute(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(appcfg.ConfigPath(root), []byte(`{"name":"demo","envs":{"local":{"default":true,"port":4920}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	decodeWrapper := func(raw []byte) frameworkWrapperResult {
		t.Helper()
		var env struct {
			Data frameworkWrapperResult `json:"data"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatalf("decode wrapper json: %v\nraw:\n%s", err, string(raw))
		}
		return env.Data
	}

	// 1. --check fails when wrapper is missing.
	var out bytes.Buffer
	if err := runFrameworkCommand(context.Background(), &out, []string{"wrapper", "--check", "--app-root", root, "-o", "json"}); err == nil {
		t.Fatal("expected --check to fail when wrapper is missing")
	}
	if got := decodeWrapper(out.Bytes()); got.OK || got.Status != "missing" {
		t.Fatalf("expected missing status JSON, got: %+v", got)
	}

	// 2. Generate wrapper at default scripts/scenery path.
	out.Reset()
	if err := runFrameworkCommand(context.Background(), &out, []string{"wrapper", "--app-root", root, "-o", "json"}); err != nil {
		t.Fatalf("framework wrapper failed: %v", err)
	}
	if got := decodeWrapper(out.Bytes()); !got.OK || got.Status != "written" || got.Path != "scripts/scenery" {
		t.Fatalf("unexpected wrapper result: %+v", got)
	}

	// 3. --check now succeeds with status "current".
	out.Reset()
	if err := runFrameworkCommand(context.Background(), &out, []string{"wrapper", "--check", "--app-root", root, "-o", "json"}); err != nil {
		t.Fatalf("framework wrapper --check failed: %v", err)
	}
	if got := decodeWrapper(out.Bytes()); !got.OK || got.Status != "current" {
		t.Fatalf("expected current status JSON, got: %+v", got)
	}

	// 4. Generated POSIX sh wrapper syntax-checks cleanly and dispatches via framework.json & runtime-framework.json.
	wrapperPath := filepath.Join(root, "scripts", "scenery")
	if syntaxOut, err := exec.Command("sh", "-n", wrapperPath).CombinedOutput(); err != nil {
		t.Fatalf("sh -n failed: %v\n%s", err, syntaxOut)
	}

	fakeMain := filepath.Join(root, ".scenery", "fake-main")
	fakeRuntime := filepath.Join(root, ".scenery", "fake-runtime")
	if err := os.MkdirAll(filepath.Join(root, ".scenery", "build"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeMain, []byte("#!/bin/sh\necho main:$*\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeRuntime, []byte("#!/bin/sh\necho runtime:$*\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".scenery", "build", "framework.json"), []byte(fmt.Sprintf(`{"executable": %q}`, fakeMain)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".scenery", "build", "runtime-framework.json"), []byte(fmt.Sprintf(`{"executable": %q}`, fakeRuntime)), 0o600); err != nil {
		t.Fatal(err)
	}

	gotMain, err := exec.Command(wrapperPath, "check", "-o", "json").CombinedOutput()
	if err != nil || strings.TrimSpace(string(gotMain)) != "main:check -o json" {
		t.Fatalf("wrapper check dispatch = %q err=%v", string(gotMain), err)
	}
	gotRuntime, err := exec.Command(wrapperPath, "ps", "-o", "json").CombinedOutput()
	if err != nil || strings.TrimSpace(string(gotRuntime)) != "runtime:ps -o json" {
		t.Fatalf("wrapper ps dispatch = %q err=%v", string(gotRuntime), err)
	}

	// 5. Drifted wrapper is detected by --check.
	if err := os.WriteFile(wrapperPath, []byte("#!/bin/sh\necho drifted\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := runFrameworkCommand(context.Background(), &out, []string{"wrapper", "--check", "--app-root", root, "-o", "json"}); err == nil {
		t.Fatal("expected --check to fail on drifted wrapper")
	}
	if got := decodeWrapper(out.Bytes()); got.OK || got.Status != "drifted" {
		t.Fatalf("expected drifted status JSON, got: %+v", got)
	}
}

func TestFrameworkWrapperDownloadsVerifiedPrebuiltReleaseWithoutGo(t *testing.T) {
	platform := runtime.GOOS + "-" + runtime.GOARCH
	switch platform {
	case "darwin-arm64", "linux-amd64", "linux-arm64":
	default:
		t.Skipf("prebuilt release platform %s not in release matrix", platform)
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not available")
	}

	const version = "v0.9.1"
	archiveName := fmt.Sprintf("scenery-%s-%s.tar.gz", version, platform)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	files := map[string]string{
		"scenery":        "#!/bin/sh\necho prebuilt-ok:$*\n",
		"scenery-kernel": "#!/bin/sh\necho kernel\n",
	}
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	_ = tw.Close()
	_ = gz.Close()
	archive := buf.Bytes()
	sum := sha256.Sum256(archive)
	checksums := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), archiveName)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/checksums.txt":
			_, _ = w.Write([]byte(checksums))
		case "/" + archiveName:
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	root := t.TempDir()
	if err := os.WriteFile(appcfg.ConfigPath(root), []byte(`{"name":"demo","framework_version":"v0.9.1","envs":{"local":{"default":true,"port":4920}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runFrameworkCommand(context.Background(), &bytes.Buffer{}, []string{"wrapper", "--app-root", root}); err != nil {
		t.Fatalf("generate wrapper: %v", err)
	}

	cmd := exec.Command(filepath.Join(root, "scripts", "scenery"), "version")
	cmd.Env = append(os.Environ(),
		"SCENERY_DEV_CACHE_DIR="+t.TempDir(),
		"SCENERY_RELEASE_BASE_URL="+srv.URL,
	)
	got, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(got)) != "prebuilt-ok:version" {
		t.Fatalf("prebuilt wrapper execution = %q err=%v", string(got), err)
	}
}
