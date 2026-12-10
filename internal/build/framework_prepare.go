package build

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"scenery.sh/internal/app"
	"scenery.sh/internal/atomicfile"
	"scenery.sh/internal/envpolicy"
	"scenery.sh/internal/gotarget"
	"scenery.sh/internal/machine"
)

const frameworkSelectionKind = "scenery.framework-selection"
const frameworkSelectionSchema = `{"identity":"artifact","app_root":"path","source":"optional framework source manifest for source-bound producers","source_origin":"optional_path","source_revision":"optional_string","version":"string","executable":"path","executable_digest":"digest"}`

type FrameworkSelection struct {
	machine.ArtifactIdentity
	AppRoot          string          `json:"app_root"`
	Source           FrameworkSource `json:"source,omitzero"`
	SourceOrigin     string          `json:"source_origin,omitempty"`
	SourceRevision   string          `json:"source_revision,omitempty"`
	Version          string          `json:"version"`
	Executable       string          `json:"executable"`
	ExecutableDigest string          `json:"executable_digest"`
}

func FrameworkSelectionPath(appRoot string) string {
	return filepath.Join(appRoot, ".scenery", "build", "framework.json")
}

func ReadFrameworkSelection(appRoot string) (FrameworkSelection, error) {
	return readFrameworkSelection(appRoot, FrameworkSelectionPath(appRoot))
}

func readFrameworkSelection(appRoot, path string) (FrameworkSelection, error) {
	var selection FrameworkSelection
	data, err := os.ReadFile(path)
	if err != nil {
		return selection, err
	}
	if err := machine.DecodeArtifact(data, &selection, &selection.ArtifactIdentity, frameworkSelectionKind, frameworkSelectionSchema, "prepare the selected framework again"); err != nil {
		return selection, err
	}
	canonical, err := filepath.EvalSymlinks(appRoot)
	if err != nil || selection.AppRoot != canonical || !validFrameworkDigest(selection.ExecutableDigest) {
		return selection, fmt.Errorf("framework selection does not belong to this app root; prepare it again")
	}
	if selection.Source != (FrameworkSource{}) && !validFrameworkDigest(selection.Source.Digest) {
		return selection, fmt.Errorf("framework selection has an invalid source identity")
	}
	return selection, nil
}

// PrepareFramework snapshots the selected module inputs and compiles the CLI
// from those exact bytes. Its receipt reuses the Go build-input manifest; it is
// disposable build state, not another resource-ownership or dependency lock.
func PrepareFramework(ctx context.Context, appRoot, sourceRoot, version, revision string) (FrameworkSelection, error) {
	var selection FrameworkSelection
	canonical, err := filepath.EvalSymlinks(appRoot)
	if err != nil {
		return selection, err
	}
	canonical, err = filepath.Abs(canonical)
	if err != nil {
		return selection, err
	}
	stateRoot := filepath.Join(canonical, ".scenery", "framework")
	if err := ensureFrameworkStateRoot(canonical, stateRoot); err != nil {
		return selection, err
	}
	unlock, err := lockWorkspace(stateRoot)
	if err != nil {
		return selection, err
	}
	defer unlock()
	source, err := FrameworkSourceManifest(sourceRoot)
	if err != nil {
		return selection, err
	}
	snapshotRoot := filepath.Join(stateRoot, "source", strings.TrimPrefix(source.Digest, "sha256:"))
	if err := ensureFrameworkStateRoot(canonical, filepath.Dir(snapshotRoot)); err != nil {
		return selection, err
	}
	if err := materializeFrameworkSource(source, snapshotRoot); err != nil {
		return selection, err
	}
	snapshot, err := FrameworkSourceManifest(snapshotRoot)
	if err != nil {
		return selection, err
	}
	if snapshot.Digest != source.Digest {
		return selection, fmt.Errorf("framework source changed during materialization; retry from a stable source checkout")
	}
	// Repeated preparation can dispatch straight to an existing immutable
	// producer. Verification is required before reuse; a path hit is not proof.
	if retained, err := ReadFrameworkSelection(canonical); err == nil &&
		retained.Source.Digest == source.Digest && retained.Version == version &&
		VerifyPreparedFramework(retained) == nil {
		retained.SourceOrigin, retained.SourceRevision = source.Root, revision
		return retained, nil
	}
	// Finalization runs in the selected producer. Reuse its already verified,
	// content-addressed executable instead of rebuilding it recursively. The
	// source manifest above was constructed by this process, not the bootstrap.
	if executable, err := os.Executable(); err == nil {
		if executable, err = filepath.EvalSymlinks(executable); err == nil {
			if digest, err := digestExecutable(executable); err == nil {
				candidate := FrameworkSelection{
					ArtifactIdentity: machine.NewArtifactIdentity(frameworkSelectionKind, frameworkSelectionSchema),
					AppRoot:          canonical, Source: snapshot, SourceOrigin: source.Root, SourceRevision: revision,
					Version: version, Executable: executable, ExecutableDigest: digest,
				}
				if OwnsFrameworkSelection(candidate) && VerifyPreparedFramework(candidate) == nil {
					return candidate, nil
				}
			}
		}
	}
	// A prepared producer lives at bin/<source>/<platform>/<executable>/scenery
	// beside source/<source>. Naming its snapshot relative to itself keeps the
	// producer of one source byte-identical in every application root and
	// worktree, and with it every build identity that names the producer.
	flags, err := FrameworkProducerLinkerFlags(snapshot.Digest, app.ExecutableRelativeRoot+"../../../../source/"+strings.TrimPrefix(source.Digest, "sha256:"))
	if err != nil {
		return selection, err
	}
	if version == "" {
		version = "dev"
	}
	if strings.ContainsAny(version+revision, " \t\r\n\"'\\") {
		return selection, fmt.Errorf("invalid framework version or revision")
	}
	flags += " -X=main.sceneryVersion=" + version + " -X=main.sceneryCommit=" + revision
	binaryDir := filepath.Join(stateRoot, "bin", strings.TrimPrefix(source.Digest, "sha256:"), runtime.GOOS+"-"+runtime.GOARCH+"-"+runtime.Version())
	if err := ensureFrameworkStateRoot(canonical, binaryDir); err != nil {
		return selection, err
	}
	staging, err := os.MkdirTemp(binaryDir, ".build-*")
	if err != nil {
		return selection, err
	}
	defer func() { _ = os.RemoveAll(staging) }()
	binary := filepath.Join(staging, "scenery")
	// The snapshot directory never names compiled packages: a -trimpath build
	// shares Go build cache entries for identical source across snapshots and
	// app roots, and its output binary is byte-identical across worktrees.
	goEnv := frameworkGoEnvironment()
	if err := obtainPreparedFrameworkBinary(ctx, snapshot.Root, snapshot.Digest, flags, goEnv, binary); err != nil {
		return selection, err
	}
	after, err := FrameworkSourceManifest(snapshotRoot)
	if err != nil || after.Digest != source.Digest {
		return selection, fmt.Errorf("framework snapshot changed while compiling its CLI: %v", err)
	}
	digest, err := digestExecutable(binary)
	if err != nil {
		return selection, err
	}
	finalDir := filepath.Join(binaryDir, strings.TrimPrefix(digest, "sha256:"))
	finalBinary := filepath.Join(finalDir, "scenery")
	if info, err := os.Lstat(finalDir); errors.Is(err, os.ErrNotExist) {
		if err := os.Rename(staging, finalDir); err != nil {
			return selection, err
		}
	} else if err != nil {
		return selection, err
	} else if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return selection, fmt.Errorf("framework executable directory is not a non-symlink directory: %s", finalDir)
	} else if info, err := os.Lstat(finalBinary); err != nil || !info.Mode().IsRegular() {
		return selection, fmt.Errorf("retained framework executable is not a regular file: %s", finalBinary)
	} else if retainedDigest, err := digestExecutable(finalBinary); err != nil || retainedDigest != digest {
		return selection, fmt.Errorf("retained framework executable content changed: %s", finalBinary)
	}
	selection = FrameworkSelection{
		ArtifactIdentity: machine.NewArtifactIdentity(frameworkSelectionKind, frameworkSelectionSchema),
		AppRoot:          canonical, Source: snapshot, SourceOrigin: source.Root, SourceRevision: revision,
		Version: version, Executable: finalBinary, ExecutableDigest: digest,
	}
	return selection, nil
}

func WriteFrameworkSelection(selection FrameworkSelection) error {
	if !OwnsFrameworkSelection(selection) {
		return fmt.Errorf("only the selected executable may publish its framework selection")
	}
	if err := VerifyPreparedFramework(selection); err != nil {
		return err
	}
	return writeFrameworkSelectionAt(selection, FrameworkSelectionPath(selection.AppRoot))
}

func writeFrameworkSelectionAt(selection FrameworkSelection, path string) error {
	if err := ensureFrameworkStateRoot(selection.AppRoot, filepath.Dir(path)); err != nil {
		return err
	}
	data, err := json.MarshalIndent(selection, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(path, append(data, '\n'), 0o600, atomicfile.Options{SyncFile: true, SyncDir: true})
}

// OwnsFrameworkSelection is the finalization boundary, not an old-spec decoder.
// Bootstrap results locate a candidate but cannot authorize publishing its receipt.
func OwnsFrameworkSelection(selection FrameworkSelection) bool {
	if selection.Source.Digest == "" || linkedFrameworkDigest != selection.Source.Digest {
		return false
	}
	executable, err := os.Executable()
	if err != nil {
		return false
	}
	executable, err = filepath.EvalSymlinks(executable)
	return err == nil && executable == selection.Executable
}

func materializeFrameworkSource(source FrameworkSource, destination string) error {
	if info, err := os.Lstat(destination); err == nil {
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("framework snapshot is not a non-symlink directory: %s", destination)
		}
		retained, err := FrameworkSourceManifest(destination)
		if err != nil || retained.Digest != source.Digest {
			return fmt.Errorf("retained framework source is not the selected content: %s", destination)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(filepath.Dir(destination), ".source-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(staging) }()
	for _, input := range source.Inputs.Entries {
		relative := strings.TrimPrefix(input.Identity, "framework/source/")
		data, err := os.ReadFile(filepath.Join(source.Root, filepath.FromSlash(relative)))
		if err != nil {
			return err
		}
		target := filepath.Join(staging, filepath.FromSlash(relative))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		// The containing tree is unpublished until its verified rename.
		if err := os.WriteFile(target, data, 0o444); err != nil {
			return err
		}
	}
	staged, err := FrameworkSourceManifest(staging)
	if err != nil || staged.Digest != source.Digest {
		return fmt.Errorf("framework source changed while copying its inputs: %v", err)
	}
	return os.Rename(staging, destination)
}

func ensureFrameworkStateRoot(appRoot, stateRoot string) error {
	relative, err := filepath.Rel(appRoot, stateRoot)
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return fmt.Errorf("framework state must remain beneath the app root")
	}
	path := appRoot
	for _, segment := range strings.Split(relative, string(filepath.Separator)) {
		path = filepath.Join(path, segment)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			if err := os.Mkdir(path, 0o700); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("framework state root must be a non-symlink directory: %s", path)
		}
	}
	return nil
}

func frameworkGoEnvironment() []string {
	values := gotarget.Hermetic(nil)
	proxy := envpolicy.Get("GOPROXY")
	if proxy == "" {
		proxy = "https://proxy.golang.org,direct"
	}
	for index, value := range values {
		if strings.HasPrefix(value, "GOPROXY=") {
			values[index] = "GOPROXY=" + proxy
		} else if dir, ok := strings.CutPrefix(value, "TMPDIR="); ok && runtime.GOOS != "windows" && dir != "" {
			if info, err := os.Stat(dir); err != nil || !info.IsDir() {
				// A detached supervisor can outlive an ephemeral caller TMPDIR.
				values[index] = "TMPDIR=/tmp"
			}
		}
	}
	return values
}

const (
	sharedFrameworkBinaryCacheVersion = "v1"
	sharedFrameworkBinaryMaxEntries   = 12
)

var compileFrameworkBinary = defaultCompileFrameworkBinary

func defaultCompileFrameworkBinary(ctx context.Context, snapshotRoot, flags string, goEnv []string, outputPath string) error {
	args := []string{"build", "-trimpath", "-buildvcs=false", "-ldflags=" + flags, "-o", outputPath, "./cmd/scenery"}
	command := exec.CommandContext(ctx, "go", args...)
	command.Dir, command.Env = snapshotRoot, goEnv
	if output, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("build selected Scenery producer: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func sharedFrameworkBinaryRoot() (string, error) {
	root, err := CacheRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "build", "framework-binaries", sharedFrameworkBinaryCacheVersion), nil
}

func sharedFrameworkBinaryKey(sourceDigest, flags string, goEnv []string) (string, bool) {
	toolID, ok := gotarget.ToolIdentity(goEnv)
	if !ok || !validFrameworkDigest(sourceDigest) {
		return "", false
	}
	encoded, err := json.Marshal(struct {
		Version      string   `json:"version"`
		SourceDigest string   `json:"source_digest"`
		GOOS         string   `json:"goos"`
		GOARCH       string   `json:"goarch"`
		GoRuntime    string   `json:"go_runtime"`
		Flags        string   `json:"flags"`
		ToolIdentity []string `json:"tool_identity"`
	}{
		Version:      sharedFrameworkBinaryCacheVersion,
		SourceDigest: sourceDigest,
		GOOS:         runtime.GOOS,
		GOARCH:       runtime.GOARCH,
		GoRuntime:    runtime.Version(),
		Flags:        flags,
		ToolIdentity: toolID,
	})
	if err != nil {
		return "", false
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), true
}

// obtainPreparedFrameworkBinary reuses a digest-verified producer binary from
// the cross-worktree cache when one exists for the exact source snapshot,
// linker flags, and Go toolchain identity; otherwise it compiles and publishes
// the binary atomically.
func obtainPreparedFrameworkBinary(ctx context.Context, snapshotRoot, sourceDigest, flags string, goEnv []string, destination string) error {
	key, hasKey := sharedFrameworkBinaryKey(sourceDigest, flags, goEnv)
	sharedRoot, cacheErr := sharedFrameworkBinaryRoot()
	canCache := hasKey && cacheErr == nil && sharedRoot != ""
	if canCache {
		if restoreSharedFrameworkBinary(sharedRoot, key, destination) {
			return nil
		}
		if release, lockErr := acquireSharedBinaryLock(ctx, filepath.Join(sharedRoot, "locks", "framework-"+key[:2]+".lock")); lockErr == nil {
			defer release()
			if restoreSharedFrameworkBinary(sharedRoot, key, destination) {
				return nil
			}
		} else if ctx.Err() != nil {
			return lockErr
		}
	}
	if err := compileFrameworkBinary(ctx, snapshotRoot, flags, goEnv, destination); err != nil {
		return err
	}
	if canCache {
		// Cache publication is an optimization; a freshly built binary stays
		// authoritative even when the shared cache cannot be updated.
		_ = publishSharedFrameworkBinary(sharedRoot, key, destination)
		_ = pruneSharedFrameworkBinaries(sharedRoot, key)
	}
	return nil
}

func restoreSharedFrameworkBinary(sharedRoot, key, destination string) bool {
	entryDir := filepath.Join(sharedRoot, "artifacts", key)
	digestPath := filepath.Join(entryDir, "scenery.sha256")
	binaryPath := filepath.Join(entryDir, "scenery")
	if ok, err := regularArtifactPath(digestPath); err != nil || !ok {
		return false
	}
	if ok, err := regularArtifactPath(binaryPath); err != nil || !ok {
		return false
	}
	rawDigest, err := os.ReadFile(digestPath)
	if err != nil {
		return false
	}
	wantDigest := strings.TrimSpace(string(rawDigest))
	if !validFrameworkDigest(wantDigest) {
		return false
	}
	gotDigest, err := copyVerifiedExecutable(binaryPath, destination)
	if err != nil || gotDigest != wantDigest {
		_ = os.Remove(destination)
		return false
	}
	now := time.Now()
	_ = os.Chtimes(entryDir, now, now)
	return true
}

func publishSharedFrameworkBinary(sharedRoot, key, sourcePath string) error {
	entryDir := filepath.Join(sharedRoot, "artifacts", key)
	if err := os.MkdirAll(entryDir, 0o755); err != nil {
		return err
	}
	tempFile, err := os.CreateTemp(entryDir, ".scenery-*")
	if err != nil {
		return err
	}
	tempPath := tempFile.Name()
	if err := tempFile.Close(); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	defer func() { _ = os.Remove(tempPath) }()
	digest, err := copyVerifiedExecutable(sourcePath, tempPath)
	if err != nil {
		return err
	}
	finalBinary := filepath.Join(entryDir, "scenery")
	if err := os.Remove(finalBinary); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(tempPath, finalBinary); err != nil {
		return err
	}
	return atomicfile.Write(filepath.Join(entryDir, "scenery.sha256"), []byte(digest+"\n"), 0o644, atomicfile.Options{})
}

func copyVerifiedExecutable(srcPath, dstPath string) (string, error) {
	src, err := os.Open(srcPath)
	if err != nil {
		return "", err
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return "", err
	}
	hasher := sha256.New()
	if _, err := io.Copy(io.MultiWriter(dst, hasher), src); err != nil {
		_ = dst.Close()
		return "", err
	}
	if err := dst.Chmod(0o755); err != nil {
		_ = dst.Close()
		return "", err
	}
	if err := dst.Close(); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(hasher.Sum(nil)), nil
}

func pruneSharedFrameworkBinaries(sharedRoot, keep string) error {
	dir := filepath.Join(sharedRoot, "artifacts")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	type cachedEntry struct {
		name    string
		modTime time.Time
	}
	var cached []cachedEntry
	for _, entry := range entries {
		if !entry.IsDir() || len(entry.Name()) != 64 {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		cached = append(cached, cachedEntry{name: entry.Name(), modTime: info.ModTime()})
	}
	sort.Slice(cached, func(i, j int) bool { return cached[i].modTime.Before(cached[j].modTime) })
	for len(cached) > sharedFrameworkBinaryMaxEntries {
		item := cached[0]
		cached = cached[1:]
		if item.name == keep {
			cached = append(cached, item)
			if len(cached) == 1 {
				break
			}
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, item.name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
