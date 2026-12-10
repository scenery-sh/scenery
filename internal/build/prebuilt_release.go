package build

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/semver"

	"scenery.sh/internal/devcache"
	"scenery.sh/internal/devprocess"
	"scenery.sh/internal/envpolicy"
)

const (
	defaultReleaseBaseURL   = "https://github.com/scenery-sh/scenery/releases/download"
	maxPrebuiltArchiveBytes = 256 << 20
	maxPrebuiltEntryBytes   = 128 << 20
	maxChecksumsBytes       = 1 << 20
)

// prebuiltReleasePlatforms lists the <goos>-<goarch> pairs published by
// .github/workflows/release.yml and accepted by scripts/install.sh.
var prebuiltReleasePlatforms = []string{"darwin-arm64", "linux-amd64", "linux-arm64"}

// PrebuiltReleaseOptions configures checksum-verified prebuilt release
// resolution for a pinned framework_version.
type PrebuiltReleaseOptions struct {
	CacheRoot string
	BaseURL   string
	GOOS      string
	GOARCH    string
	Client    *http.Client
}

// PrebuiltRelease describes an installed, checksum-verified prebuilt release
// directory holding both `scenery` and `scenery-kernel` (plus its source digest).
type PrebuiltRelease struct {
	Version          string
	Platform         string
	Dir              string
	Executable       string
	ExecutableDigest string
	Kernel           string
	KernelDigest     string
	ArchiveSHA256    string
}

// PrebuiltReleaseDir returns the deterministic cache path for a prebuilt
// Scenery release of (version, goos, goarch).
func PrebuiltReleaseDir(cacheRoot, version, goos, goarch string) string {
	return filepath.Join(cacheRoot, "releases", version, goos+"-"+goarch)
}

// EnsurePrebuiltRelease resolves an already-cached prebuilt release or
// downloads, verifies against checksums.txt, and atomically installs the
// `scenery-<version>-<goos>-<goarch>.tar.gz` bundle containing `scenery`,
// `scenery-kernel`, and `scenery-kernel.digest`.
func EnsurePrebuiltRelease(ctx context.Context, version string, opts PrebuiltReleaseOptions) (PrebuiltRelease, error) {
	version = strings.TrimSpace(version)
	if version == "" || semver.Canonical(version) != version {
		return PrebuiltRelease{}, fmt.Errorf("prebuilt release requires an exact semantic version such as v0.4.0, got %q", version)
	}
	goos := strings.TrimSpace(opts.GOOS)
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := strings.TrimSpace(opts.GOARCH)
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	platform := goos + "-" + goarch
	if !slices.Contains(prebuiltReleasePlatforms, platform) {
		return PrebuiltRelease{}, fmt.Errorf("prebuilt Scenery releases are supported for %s (got %s)", strings.Join(prebuiltReleasePlatforms, ", "), platform)
	}

	cacheRoot := strings.TrimSpace(opts.CacheRoot)
	if cacheRoot == "" {
		var err error
		cacheRoot, err = devcache.Root()
		if err != nil {
			return PrebuiltRelease{}, err
		}
	}
	cacheRoot, err := filepath.Abs(cacheRoot)
	if err != nil {
		return PrebuiltRelease{}, err
	}

	releaseDir := PrebuiltReleaseDir(cacheRoot, version, goos, goarch)
	if installed, ok := readInstalledPrebuiltRelease(releaseDir, version, platform); ok {
		return installed, nil
	}

	releasesRoot := filepath.Join(cacheRoot, "releases")
	if err := os.MkdirAll(releasesRoot, 0o700); err != nil {
		return PrebuiltRelease{}, err
	}
	unlock, err := devprocess.LockSubstrate(releasesRoot, "release-"+version+"-"+platform, devprocess.LockOptions{})
	if err != nil {
		return PrebuiltRelease{}, err
	}
	defer unlock()

	if installed, ok := readInstalledPrebuiltRelease(releaseDir, version, platform); ok {
		return installed, nil
	}

	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if baseURL == "" {
		baseURL = strings.TrimRight(strings.TrimSpace(envpolicy.Get("SCENERY_RELEASE_BASE_URL")), "/")
	}
	if baseURL == "" {
		baseURL = defaultReleaseBaseURL + "/" + version
	}
	client := opts.Client
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}

	archiveName := fmt.Sprintf("scenery-%s-%s.tar.gz", version, platform)
	checksumsBytes, err := fetchReleaseBytes(ctx, client, baseURL+"/checksums.txt", maxChecksumsBytes)
	if err != nil {
		return PrebuiltRelease{}, fmt.Errorf("download release checksums for %s: %w", version, err)
	}
	expectedSHA, ok := parseReleaseChecksum(checksumsBytes, archiveName)
	if !ok {
		return PrebuiltRelease{}, fmt.Errorf("release %s checksums.txt does not list %s", version, archiveName)
	}

	archiveBytes, err := fetchReleaseBytes(ctx, client, baseURL+"/"+archiveName, maxPrebuiltArchiveBytes)
	if err != nil {
		return PrebuiltRelease{}, fmt.Errorf("download %s: %w", archiveName, err)
	}
	actualSum := sha256.Sum256(archiveBytes)
	actualSHA := hex.EncodeToString(actualSum[:])
	if !strings.EqualFold(actualSHA, expectedSHA) {
		return PrebuiltRelease{}, fmt.Errorf("checksum mismatch for %s: expected %s, got %s", archiveName, expectedSHA, actualSHA)
	}

	if err := os.MkdirAll(filepath.Dir(releaseDir), 0o700); err != nil {
		return PrebuiltRelease{}, err
	}
	staging, err := os.MkdirTemp(filepath.Dir(releaseDir), ".release-*")
	if err != nil {
		return PrebuiltRelease{}, err
	}
	defer func() { _ = os.RemoveAll(staging) }()

	if err := extractPrebuiltArchive(archiveBytes, staging); err != nil {
		return PrebuiltRelease{}, fmt.Errorf("extract %s: %w", archiveName, err)
	}
	if err := os.WriteFile(filepath.Join(staging, "release.sha256"), []byte(actualSHA+"\n"), 0o600); err != nil {
		return PrebuiltRelease{}, err
	}
	if err := os.Rename(staging, releaseDir); err != nil {
		if installed, ok := readInstalledPrebuiltRelease(releaseDir, version, platform); ok {
			return installed, nil
		}
		return PrebuiltRelease{}, err
	}

	installed, ok := readInstalledPrebuiltRelease(releaseDir, version, platform)
	if !ok {
		return PrebuiltRelease{}, fmt.Errorf("installed prebuilt release %s is incomplete", releaseDir)
	}
	return installed, nil
}

func readInstalledPrebuiltRelease(dir, version, platform string) (PrebuiltRelease, bool) {
	cliPath := filepath.Join(dir, "scenery")
	kernelPath := filepath.Join(dir, "scenery-kernel")
	digestPath := filepath.Join(dir, "scenery-kernel.digest")
	for _, p := range []string{cliPath, kernelPath} {
		info, err := os.Lstat(p)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode()&0o100 == 0 {
			return PrebuiltRelease{}, false
		}
	}
	cliDigest, err := digestExecutable(cliPath)
	if err != nil {
		return PrebuiltRelease{}, false
	}
	kernelDigestBytes, _ := os.ReadFile(digestPath)
	archiveSHABytes, _ := os.ReadFile(filepath.Join(dir, "release.sha256"))
	return PrebuiltRelease{
		Version:          version,
		Platform:         platform,
		Dir:              dir,
		Executable:       cliPath,
		ExecutableDigest: cliDigest,
		Kernel:           kernelPath,
		KernelDigest:     strings.TrimSpace(string(kernelDigestBytes)),
		ArchiveSHA256:    strings.TrimSpace(string(archiveSHABytes)),
	}, true
}

func fetchReleaseBytes(ctx context.Context, client *http.Client, url string, maxBytes int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("response from %s exceeds %d byte limit", url, maxBytes)
	}
	return data, nil
}

func parseReleaseChecksum(checksums []byte, filename string) (string, bool) {
	for _, line := range strings.Split(string(checksums), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		sum := strings.ToLower(strings.TrimSpace(fields[0]))
		name := strings.TrimPrefix(strings.TrimSpace(fields[1]), "*")
		if name != filename || len(sum) != 64 {
			continue
		}
		if _, err := hex.DecodeString(sum); err != nil {
			continue
		}
		return sum, true
	}
	return "", false
}

func extractPrebuiltArchive(archive []byte, dest string) error {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return err
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	allowed := map[string]os.FileMode{
		"scenery":               0o755,
		"scenery-kernel":        0o755,
		"scenery-kernel.digest": 0o644,
	}
	extracted := map[string]bool{}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeDir {
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			return fmt.Errorf("archive contains unsupported entry type %q for %q", hdr.Typeflag, hdr.Name)
		}
		cleanName := filepath.ToSlash(filepath.Clean(strings.TrimPrefix(hdr.Name, "./")))
		mode, ok := allowed[cleanName]
		if !ok {
			return fmt.Errorf("archive contains unexpected entry %q", hdr.Name)
		}
		if hdr.Size < 0 || hdr.Size > maxPrebuiltEntryBytes {
			return fmt.Errorf("archive entry %q exceeds size limit", cleanName)
		}
		outPath := filepath.Join(dest, cleanName)
		outFile, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode)
		if err != nil {
			return err
		}
		written, copyErr := io.Copy(outFile, io.LimitReader(tr, maxPrebuiltEntryBytes+1))
		closeErr := outFile.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		if written != hdr.Size {
			return fmt.Errorf("archive entry %q size mismatch", cleanName)
		}
		extracted[cleanName] = true
	}
	if !extracted["scenery"] || !extracted["scenery-kernel"] {
		return errors.New("prebuilt archive must contain both scenery and scenery-kernel executables")
	}
	return nil
}
