package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const releaseTestVersion = "v0.9.0"

func TestReleaseShellScriptsParse(t *testing.T) {
	t.Parallel()
	root := repoRootForTest(t)
	for _, check := range [][2]string{
		{"sh", "install.sh"},
		{"sh", "render-homebrew-formula.sh"},
		{"bash", "release-artifacts.sh"},
	} {
		path := filepath.Join(root, "scripts", check[1])
		if out, err := exec.Command(check[0], "-n", path).CombinedOutput(); err != nil {
			t.Errorf("%s -n %s: %v\n%s", check[0], check[1], err, out)
		}
		if info, err := os.Stat(path); err != nil || info.Mode()&0o111 == 0 {
			t.Errorf("scripts/%s must be executable", check[1])
		}
	}
}

// releaseTarGz builds a synthetic release archive from name -> (mode, body).
func releaseTarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range []string{"scenery", "scenery-kernel", "scenery-kernel.digest", "extra"} {
		body, ok := files[name]
		if !ok {
			continue
		}
		mode := int64(0o644)
		if name != "scenery-kernel.digest" {
			mode = 0o600 // the installer must mark executables 0755 itself
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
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

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

var completeReleaseFiles = map[string]string{
	"scenery":               "#!/bin/sh\necho scenery " + releaseTestVersion + "\n",
	"scenery-kernel":        "#!/bin/sh\nexit 0\n",
	"scenery-kernel.digest": strings.Repeat("ab", 32) + "\n",
}

// runInstallScript serves files as a synthetic release for the host platform
// and runs scripts/install.sh against it into a fresh install directory.
// checksums renders checksums.txt from the archive name and its real SHA-256.
func runInstallScript(t *testing.T, files map[string]string, checksums func(archiveName, sum string) string) (string, string, error) {
	t.Helper()
	platform := runtime.GOOS + "-" + runtime.GOARCH
	switch platform {
	case "darwin-arm64", "linux-amd64", "linux-arm64":
	default:
		t.Skipf("no prebuilt release for %s", platform)
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is required")
	}
	archiveName := fmt.Sprintf("scenery-%s-%s.tar.gz", releaseTestVersion, platform)
	archive := releaseTarGz(t, files)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + releaseTestVersion + "/checksums.txt":
			_, _ = w.Write([]byte(checksums(archiveName, sha256Hex(archive))))
		case "/" + releaseTestVersion + "/" + archiveName:
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	// Spaces and single quotes in HOME, TMPDIR, and the install directory must
	// never be interpreted by the script.
	home := filepath.Join(t.TempDir(), "it's a home")
	tmpDir := filepath.Join(home, "tmp 'dir'")
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	installDir := filepath.Join(home, "my 'bin'")
	cmd := exec.Command("sh", filepath.Join(repoRootForTest(t), "scripts", "install.sh"),
		"--version", releaseTestVersion, "--dir", installDir, "--base-url", server.URL+"/"+releaseTestVersion+"/")
	cmd.Env = []string{"HOME=" + home, "TMPDIR=" + tmpDir, "PATH=" + os.Getenv("PATH")}
	out, err := cmd.CombinedOutput()
	return installDir, string(out), err
}

func listArchive(archiveName, sum string) string { return sum + "  " + archiveName + "\n" }

func TestInstallScriptInstallsVerifiedRelease(t *testing.T) {
	t.Parallel()
	installDir, out, err := runInstallScript(t, completeReleaseFiles, listArchive)
	if err != nil {
		t.Fatalf("install.sh failed: %v\n%s", err, out)
	}
	for name, wantMode := range map[string]os.FileMode{"scenery": 0o755, "scenery-kernel": 0o755, "scenery-kernel.digest": 0o644} {
		path := filepath.Join(installDir, name)
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !info.Mode().IsRegular() || info.Mode().Perm() != wantMode {
			t.Errorf("%s mode = %v, want regular %v", name, info.Mode(), wantMode)
		}
		if body, _ := os.ReadFile(path); string(body) != completeReleaseFiles[name] {
			t.Errorf("%s content = %q, want %q", name, body, completeReleaseFiles[name])
		}
	}
	if entries, _ := os.ReadDir(installDir); len(entries) != 3 {
		t.Errorf("install dir has %d entries, want exactly 3 (no staging leftovers)", len(entries))
	}
	for _, want := range []string{"installed scenery " + releaseTestVersion, "is not on your PATH"} {
		if !strings.Contains(out, want) {
			t.Errorf("install.sh output %q lacks %q", out, want)
		}
	}
}

// expectInstallFailure runs install.sh against a broken release and requires
// a failure mentioning wantErr that leaves the install directory untouched.
func expectInstallFailure(t *testing.T, files map[string]string, checksums func(archiveName, sum string) string, wantErr string) {
	t.Helper()
	installDir, out, err := runInstallScript(t, files, checksums)
	if err == nil || !strings.Contains(out, wantErr) {
		t.Fatalf("install.sh err = %v, output %q, want failure containing %q", err, out, wantErr)
	}
	if _, statErr := os.Stat(installDir); !os.IsNotExist(statErr) {
		t.Fatalf("failed install touched %s (stat err %v)", installDir, statErr)
	}
}

func TestInstallScriptRejectsChecksumMismatch(t *testing.T) {
	t.Parallel()
	expectInstallFailure(t, completeReleaseFiles, func(archiveName, _ string) string { return listArchive(archiveName, strings.Repeat("0", 64)) }, "checksum mismatch")
}

func TestInstallScriptRejectsMissingChecksumEntry(t *testing.T) {
	t.Parallel()
	expectInstallFailure(t, completeReleaseFiles, func(_, sum string) string { return listArchive("scenery-v0.9.0-other.tar.gz", sum) }, "checksums.txt does not list scenery-v0.9.0-")
}

func TestInstallScriptRejectsMissingArchiveFile(t *testing.T) {
	t.Parallel()
	withoutDigest := map[string]string{"scenery": completeReleaseFiles["scenery"], "scenery-kernel": completeReleaseFiles["scenery-kernel"]}
	expectInstallFailure(t, withoutDigest, listArchive, "missing regular file 'scenery-kernel.digest'")
}

func TestInstallScriptRejectsUnexpectedArchiveEntry(t *testing.T) {
	t.Parallel()
	withExtra := map[string]string{"extra": "x"}
	for name, body := range completeReleaseFiles {
		withExtra[name] = body
	}
	expectInstallFailure(t, withExtra, listArchive, "unexpected entry 'extra'")
}

func TestInstallScriptRejectsNonURLBaseURL(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	cmd := exec.Command("sh", filepath.Join(repoRootForTest(t), "scripts", "install.sh"),
		"--version", releaseTestVersion, "--dir", filepath.Join(home, "bin"), "--base-url", "-K/etc/passwd")
	cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "--base-url must be an https://, http://, or file:// URL") {
		t.Fatalf("install.sh err = %v, output %q, want base URL rejection", err, out)
	}
}

func TestRenderHomebrewFormula(t *testing.T) {
	t.Parallel()
	script := filepath.Join(repoRootForTest(t), "scripts", "render-homebrew-formula.sh")
	sums := map[string]string{
		"darwin-arm64": strings.Repeat("a1", 32),
		"linux-amd64":  strings.Repeat("b2", 32),
		"linux-arm64":  strings.Repeat("c3", 32),
	}
	var checksums strings.Builder
	for _, platform := range []string{"darwin-arm64", "linux-amd64", "linux-arm64"} {
		fmt.Fprintf(&checksums, "%s  scenery-%s-%s.tar.gz\n", sums[platform], releaseTestVersion, platform)
	}
	dir := t.TempDir()
	checksumsPath := filepath.Join(dir, "checksums.txt")
	if err := os.WriteFile(checksumsPath, []byte(checksums.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("sh", script, releaseTestVersion, checksumsPath).Output()
	if err != nil {
		t.Fatalf("render-homebrew-formula.sh: %v", err)
	}
	formula := string(out)
	want := []string{
		"class Scenery < Formula",
		`version "0.9.0"`,
		`libexec.install "scenery", "scenery-kernel", "scenery-kernel.digest"`,
		`bin.install_symlink libexec/"scenery"`,
	}
	// darwin-arm64 sits one nesting level shallower than the Linux entries.
	indent := map[string]string{"darwin-arm64": "    ", "linux-amd64": "      ", "linux-arm64": "      "}
	for platform, sum := range sums {
		want = append(want, fmt.Sprintf("%[3]surl \"https://github.com/scenery-sh/scenery/releases/download/%[1]s/scenery-%[1]s-%[2]s.tar.gz\"\n%[3]ssha256 \"%[4]s\"\n",
			releaseTestVersion, platform, indent[platform], sum))
	}
	for _, w := range want {
		if !strings.Contains(formula, w) {
			t.Errorf("formula lacks %q:\n%s", w, formula)
		}
	}

	// A checksums.txt missing a platform must fail instead of rendering a partial formula.
	partial := filepath.Join(dir, "partial.txt")
	if err := os.WriteFile(partial, []byte(strings.SplitAfter(checksums.String(), "\n")[0]), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sh", script, releaseTestVersion, partial).CombinedOutput(); err == nil || !strings.Contains(string(out), "does not list") {
		t.Fatalf("partial checksums rendered: err=%v output=%s", err, out)
	}
}
