package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	pathpkg "path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"scenery.sh/internal/atomicfile"
	"scenery.sh/internal/build"
	cp "scenery.sh/internal/clientprojection"
	"scenery.sh/internal/compiler"
	"scenery.sh/internal/gotarget"
	"scenery.sh/internal/graph"
	"scenery.sh/internal/parse"
	"scenery.sh/internal/scn"
	"scenery.sh/internal/workspacetx"
)

// Version 2 replaced whole-directory listings of implementation roots with the
// exact revision membership, so unrelated entries no longer invalidate a hit.
const checkCacheVersion = 2

type checkCacheState struct {
	Version              int                        `json:"version"`
	ProducerDigest       string                     `json:"producer_digest"`
	ContractStatus       string                     `json:"contract_status"`
	ImplementationStatus string                     `json:"implementation_status"`
	WorkspaceRevision    string                     `json:"workspace_revision"`
	ContractRevision     string                     `json:"contract_revision"`
	HTTPSurfaceRevisions map[string]string          `json:"http_surface_revision"`
	OpenAPIRevisions     map[string]string          `json:"openapi_revision"`
	ManifestSummary      *checkCacheManifestSummary `json:"manifest_summary,omitempty"`
	Diagnostics          []graph.Diagnostic         `json:"diagnostics,omitempty"`
	SourceDirs           map[string][]string        `json:"source_dirs"`
	// ImplementationRoots are the workspace implementation_root rules of the
	// cached app source; its digest in Files keeps them current.
	ImplementationRoots []compiler.WorkspaceImplementationRoot `json:"implementation_roots,omitempty"`
	// Membership is WalkWorkspaceRevisionMembership of ImplementationRoots.
	Membership     []string                      `json:"membership,omitempty"`
	Files          map[string]string             `json:"files"`
	GeneratedPaths []string                      `json:"generated_paths"`
	AssistantFiles []string                      `json:"assistant_files,omitempty"`
	GoTargets      map[string]checkCacheGoTarget `json:"go_targets,omitempty"`
}

type checkCacheManifestSummary struct {
	Application     graph.ApplicationIdentity `json:"application"`
	Resources       int                       `json:"resources"`
	ResourcesByKind map[string]int            `json:"resources_by_kind"`
}

type checkCacheGoTarget struct {
	Context  gotarget.Context  `json:"context"`
	Identity string            `json:"identity"`
	Dirs     map[string]string `json:"dirs"`
}

var checkExecutableStamp = sync.OnceValue(func() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	info, err := os.Stat(exe)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256([]byte(exe + "\x00" + info.ModTime().UTC().String() + "\x00" + strconv.FormatInt(info.Size(), 10)))
	return hex.EncodeToString(sum[:])
})

func checkCachePath(root string) string {
	return filepath.Join(root, ".scenery", "cache", "check-state.json")
}

func checkCacheProducerDigest(root, pinned string) (string, bool) {
	exeStamp := checkExecutableStamp()
	if exeStamp == "" {
		return "", false
	}
	cfgDigest, ok := regularFileDigestOrAbsent(filepath.Join(root, ".scenery.json"))
	if !ok {
		return "", false
	}
	goTool, _ := gotarget.ToolIdentity(gotarget.Hermetic(nil))
	raw, err := json.Marshal([]any{
		checkCacheVersion,
		pinned,
		runningFrameworkVersion(),
		build.LinkedFrameworkDigest(),
		exeStamp,
		goTool,
		cfgDigest,
	})
	if err != nil {
		return "", false
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), true
}

func checkCacheEligible(result *compiler.Result) bool {
	if result == nil || !result.Valid() || len(result.Diagnostics) > 0 || result.Manifest == nil || len(result.Sources) == 0 {
		return false
	}
	if result.WorkspaceRevision == "" || result.Manifest.ContractRevision == "" {
		return false
	}
	for _, src := range result.Sources {
		if src == nil || src.External {
			return false
		}
	}
	for _, svc := range compiler.RuntimeServices(result.Manifest.Resources) {
		if compiler.IsExternalWorkerRuntime(cp.StringValue(svc.Spec["runtime"])) {
			return false
		}
	}
	for _, r := range result.Manifest.Resources {
		if r.Kind != "scenery.typescript-client" {
			continue
		}
		mat := cp.StringValue(r.Spec["materialization"])
		if mat == "" {
			mat = "source"
		}
		if mat == "source" && r.Spec["react"] != nil {
			// React source targets run external type-checking over arbitrary transitive imports.
			return false
		}
	}
	return true
}

// Check-cache outcome reasons reported by tryCheckCacheHitDetailed. They are a
// closed set of stable identifiers without paths or values, safe for telemetry.
const (
	checkCacheHit                   = "hit"
	checkCacheMissWorkspaceTx       = "workspace_transaction"
	checkCacheMissProducer          = "producer_unavailable"
	checkCacheMissAbsent            = "cache_absent"
	checkCacheMissUnreadable        = "cache_unreadable"
	checkCacheMissVersion           = "cache_version"
	checkCacheMissProducerChanged   = "producer_changed"
	checkCacheMissIneligible        = "cache_ineligible"
	checkCacheMissSourceDirs        = "source_dirs_changed"
	checkCacheMissMembership        = "membership_changed"
	checkCacheMissGeneratedPaths    = "generated_paths_changed"
	checkCacheMissGoTarget          = "go_target_changed"
	checkCacheMissFileChanged       = "file_changed"
	checkCacheMissWorkspaceUnstable = "workspace_unreadable"
)

// A cache observation walks the same tree for workspace membership,
// generated descriptors and Go inputs. Share immutable directory entries
// within this observation only. The next observation starts from disk.
func checkDirectoryReader() compiler.DirectoryReader {
	var listings sync.Map
	return func(path string) ([]os.DirEntry, error) {
		load, ok := listings.Load(path)
		if !ok {
			load, _ = listings.LoadOrStore(path, sync.OnceValues(func() ([]os.DirEntry, error) {
				return os.ReadDir(path)
			}))
		}
		return load.(func() ([]os.DirEntry, error))()
	}
}

// tryCheckCacheHitDetailed returns the first observed miss reason.
func tryCheckCacheHitDetailed(root, pinned string) (checkCacheState, bool, string) {
	if err := workspacetx.RecoverOrReject(root, workspacetx.NormalRead); err != nil {
		return checkCacheState{}, false, checkCacheMissWorkspaceTx
	}
	producerDigest, ok := checkCacheProducerDigest(root, pinned)
	if !ok {
		return checkCacheState{}, false, checkCacheMissProducer
	}
	path := checkCachePath(root)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return checkCacheState{}, false, checkCacheMissAbsent
	}
	if err != nil || !info.Mode().IsRegular() {
		return checkCacheState{}, false, checkCacheMissUnreadable
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return checkCacheState{}, false, checkCacheMissUnreadable
	}
	var state checkCacheState
	if err := json.Unmarshal(data, &state); err != nil {
		return checkCacheState{}, false, checkCacheMissUnreadable
	}
	if state.Version != checkCacheVersion {
		return checkCacheState{}, false, checkCacheMissVersion
	}
	if state.ProducerDigest != producerDigest {
		return checkCacheState{}, false, checkCacheMissProducerChanged
	}
	if state.ContractStatus != "valid" || state.ContractRevision == "" || len(state.Files) == 0 {
		return checkCacheState{}, false, checkCacheMissIneligible
	}

	// A symlinked parent can still point at an identical regular file.
	// Assistant validation rejects that path even when its digest matches.
	for _, rel := range state.AssistantFiles {
		if state.Files[rel] == "" || scn.RejectPathSymlinks(root, filepath.Join(root, filepath.FromSlash(rel))) != nil {
			return checkCacheState{}, false, checkCacheMissFileChanged
		}
	}
	readDir := checkDirectoryReader()
	var miss atomic.Pointer[string]
	fail := func(reason string) { miss.CompareAndSwap(nil, &reason) }
	failed := func() bool { return miss.Load() != nil }
	var wg sync.WaitGroup

	// 1. Verify .scn source directory listings.
	wg.Go(func() {
		for relDir, want := range state.SourceDirs {
			if failed() {
				return
			}
			names, err := checkCacheSourceDirNames(root, relDir)
			if err != nil || !slices.Equal(names, want) {
				fail(checkCacheMissSourceDirs)
				return
			}
		}
	})

	// 2. Verify the exact implementation-root membership. Entries the
	// revision rules do not select (build output, unrelated directories,
	// renames among them) leave it unchanged; any newly selected file, a
	// selected symlink or a reappearing root changes or fails it.
	wg.Go(func() {
		membership, err := compiler.WalkWorkspaceRevisionMembership(root, state.ImplementationRoots, readDir)
		if err != nil {
			fail(checkCacheMissWorkspaceUnstable)
			return
		}
		if !slices.Equal(membership, state.Membership) {
			fail(checkCacheMissMembership)
		}
	})

	// 3. Verify generated path set matches.
	wg.Go(func() {
		genSet, err := compiler.GeneratedPathsReading(root, readDir)
		if err != nil {
			fail(checkCacheMissWorkspaceUnstable)
			return
		}
		if !checkCacheSameSet(genSet, state.GeneratedPaths) {
			fail(checkCacheMissGeneratedPaths)
		}
	})

	// 4. Verify Go verification target stamps (covers go.mod/go.sum/replaces/all Go pkg dirs).
	wg.Go(func() {
		for _, target := range state.GoTargets {
			if failed() {
				return
			}
			identity, dirs, err := parse.CaptureTargetAnalysisStampReading(target.Context, readDir)
			if err != nil || identity != target.Identity || !maps.Equal(dirs, target.Dirs) {
				fail(checkCacheMissGoTarget)
				return
			}
		}
	})

	// 5. Verify exact file digests in parallel; "" records a relevant absence.
	filePaths := slices.Collect(maps.Keys(state.Files))
	workers := min(16, max(4, runtime.GOMAXPROCS(0)), len(filePaths))
	var next atomic.Int64
	for range workers {
		wg.Go(func() {
			for !failed() {
				i := int(next.Add(1)) - 1
				if i >= len(filePaths) {
					return
				}
				rel := filePaths[i]
				got, ok := regularFileDigestOrAbsent(filepath.Join(root, filepath.FromSlash(rel)))
				if !ok || got != state.Files[rel] {
					fail(checkCacheMissFileChanged)
					return
				}
			}
		})
	}
	wg.Wait()
	if reason := miss.Load(); reason != nil {
		return checkCacheState{}, false, *reason
	}
	return state, true, checkCacheHit
}

// checkCacheSourceDirNames lists the .scn source basenames of one
// workspace-relative source directory exactly as compilation discovers them.
func checkCacheSourceDirNames(root, relDir string) ([]string, error) {
	absDir := root
	if relDir != "." && relDir != "" {
		absDir = filepath.Join(root, filepath.FromSlash(relDir))
	}
	if err := scn.RejectPathSymlinks(root, absDir); err != nil {
		return nil, err
	}
	paths, err := scn.SourceFiles(absDir, absDir == root)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(paths))
	for i, p := range paths {
		names[i] = filepath.Base(p)
	}
	return names, nil
}

func checkCacheSameSet(set map[string]bool, list []string) bool {
	if len(set) != len(list) {
		return false
	}
	for _, p := range list {
		if !set[p] {
			return false
		}
	}
	return true
}

// checkCacheWorkspaceView is one observation of the workspace parts the cache
// compares without digesting: generated paths and implementation membership.
type checkCacheWorkspaceView struct {
	generated  map[string]bool
	membership []string
}

func observeCheckCacheWorkspace(root string, roots []compiler.WorkspaceImplementationRoot) (checkCacheWorkspaceView, error) {
	readDir := checkDirectoryReader()
	var view checkCacheWorkspaceView
	var genErr, walkErr error
	var wg sync.WaitGroup
	wg.Go(func() { view.generated, genErr = compiler.GeneratedPathsReading(root, readDir) })
	wg.Go(func() { view.membership, walkErr = compiler.WalkWorkspaceRevisionMembership(root, roots, readDir) })
	wg.Wait()
	return view, errors.Join(genErr, walkErr)
}

func (v checkCacheWorkspaceView) equal(other checkCacheWorkspaceView) bool {
	return maps.Equal(v.generated, other.generated) && slices.Equal(v.membership, other.membership)
}

// recordCheckCache persists a passing check result. It records nothing unless
// the workspace it observes provably matches what result compiled: source
// bytes equal the parsed bytes, the revision inputs rehash to the compiled
// workspace revision, and the membership and generated paths are unchanged
// across the whole capture, so edits racing the check cannot be cached.
func recordCheckCache(root, pinned string, result *compiler.Result, verifiedOutputs map[string]string) {
	if verifiedOutputs == nil || !checkCacheEligible(result) {
		return
	}
	producerDigest, ok := checkCacheProducerDigest(root, pinned)
	if !ok {
		return
	}
	implementationRoots, err := compiler.WorkspaceRevisionImplementationRoots(result)
	if err != nil {
		return
	}
	before, err := observeCheckCacheWorkspace(root, implementationRoots)
	// Discovery may reject a verification, but it cannot certify new files.
	// Only the paths and bytes checked together can enter the cache.
	genPaths := slices.Sorted(maps.Keys(verifiedOutputs))
	if err != nil || !checkCacheSameSet(before.generated, genPaths) {
		return
	}

	// Declaration sources: listings must name exactly the compiled sources.
	files := map[string]string{}
	compiledDirs := map[string][]string{}
	for _, src := range result.Sources {
		sum := sha256.Sum256(src.Bytes)
		files[src.Relative] = "sha256:" + hex.EncodeToString(sum[:])
		relDir := pathpkg.Dir(src.Relative)
		compiledDirs[relDir] = append(compiledDirs[relDir], pathpkg.Base(src.Relative))
	}
	sourceDirs := make(map[string][]string, len(compiledDirs))
	for relDir, compiled := range compiledDirs {
		names, err := checkCacheSourceDirNames(root, relDir)
		if err != nil {
			return
		}
		slices.Sort(compiled)
		if !slices.Equal(names, compiled) {
			return
		}
		sourceDirs[relDir] = names
	}

	inputs, err := compiler.WorkspaceRevisionInputsWithGenerated(result, before.generated)
	if err != nil {
		return
	}
	type capture struct {
		rel      string
		revision bool
		source   bool
		data     []byte
		present  bool
	}
	var captures []capture
	for rel := range files {
		captures = append(captures, capture{rel: rel, source: true})
	}
	for _, in := range inputs {
		if in.Present {
			captures = append(captures, capture{rel: in.Path, revision: true})
		} else {
			files[in.Path] = ""
		}
	}
	captured := make(map[string]bool, len(captures))
	for _, c := range captures {
		captured[c.rel] = true
	}
	// Assistant packages must exist even when the workspace selects only Go
	// sources. Both files live below the validated assistant source directory.
	assistantFiles := map[string]bool{}
	for _, resource := range result.Manifest.Resources {
		if resource.Kind != "scenery.assistant" {
			continue
		}
		implementation, _ := resource.Spec["implementation"].(map[string]any)
		for _, field := range []string{"package", "package_lock"} {
			rel := pathpkg.Clean(strings.TrimSpace(cp.StringValue(implementation[field])))
			if rel == "." || scn.RejectPathSymlinks(root, filepath.Join(root, filepath.FromSlash(rel))) != nil {
				return
			}
			assistantFiles[rel] = true
		}
	}
	requireFile := func(p string) {
		if !captured[p] {
			captures = append(captures, capture{rel: p})
			captured[p] = true
		}
	}
	for _, p := range genPaths {
		requireFile(p)
	}
	for p := range assistantFiles {
		requireFile(p)
	}
	var failed atomic.Bool
	if len(captures) > 0 {
		workers := min(16, max(4, runtime.GOMAXPROCS(0)), len(captures))
		var next atomic.Int64
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				for !failed.Load() {
					i := int(next.Add(1)) - 1
					if i >= len(captures) {
						return
					}
					data, present, ok := readRegularFileOrAbsent(filepath.Join(root, filepath.FromSlash(captures[i].rel)))
					if !ok {
						failed.Store(true)
						return
					}
					captures[i].data, captures[i].present = data, present
				}
			})
		}
		wg.Wait()
	}
	if failed.Load() {
		return
	}
	revisionBytes := map[string][]byte{}
	for _, c := range captures {
		// Optional absences were recorded when enumerating revision inputs.
		// Every capture here must exist, including every descriptor claim.
		if !c.present || (assistantFiles[c.rel] && pathpkg.Base(c.rel) == "package.json" && !json.Valid(c.data)) {
			return
		}
		if c.source {
			sum := sha256.Sum256(c.data)
			if files[c.rel] != "sha256:"+hex.EncodeToString(sum[:]) {
				return
			}
			continue
		}
		sum := sha256.Sum256(c.data)
		files[c.rel] = "sha256:" + hex.EncodeToString(sum[:])
		if c.revision {
			revisionBytes[c.rel] = c.data
		}
	}
	for rel, digest := range verifiedOutputs {
		if files[rel] != digest {
			return
		}
	}
	rebound := *result
	if err := compiler.BindCapturedWorkspaceRevision(&rebound, revisionBytes); err != nil || rebound.WorkspaceRevision != result.WorkspaceRevision {
		return
	}

	goTargets := map[string]checkCacheGoTarget{}
	targets, err := compiler.VerificationGoTargets(result)
	if err != nil {
		return
	}
	verified := readCheckCacheGoVerifyStamps(root)
	for _, target := range targets {
		relMod, err := filepath.Rel(root, target.Context.ModuleRoot)
		if err != nil || relMod == ".." || strings.HasPrefix(relMod, ".."+string(filepath.Separator)) {
			return
		}
		identity, dirs, err := parse.CaptureTargetAnalysisStamp(target.Context)
		if err != nil {
			return
		}
		// Go verification stamps its inputs before analyzing them; a newer
		// stamp here means Go sources changed after they were verified.
		if prior, ok := verified[target.Address]; ok && (prior.Identity != identity || !maps.Equal(prior.Dirs, dirs)) {
			return
		}
		goTargets[target.Address] = checkCacheGoTarget{
			Context:  target.Context,
			Identity: identity,
			Dirs:     dirs,
		}
	}

	after, err := observeCheckCacheWorkspace(root, implementationRoots)
	if err != nil || !before.equal(after) {
		return
	}

	byKind := map[string]int{}
	for _, r := range result.Manifest.Resources {
		byKind[r.Kind]++
	}
	state := checkCacheState{
		Version:              checkCacheVersion,
		ProducerDigest:       producerDigest,
		ContractStatus:       result.ContractStatus,
		ImplementationStatus: result.ImplementationStatus,
		WorkspaceRevision:    result.WorkspaceRevision,
		ContractRevision:     result.Manifest.ContractRevision,
		HTTPSurfaceRevisions: result.HTTPSurfaceRevisions,
		OpenAPIRevisions:     result.OpenAPIRevisions,
		ManifestSummary: &checkCacheManifestSummary{
			Application:     result.Manifest.Application,
			Resources:       len(result.Manifest.Resources),
			ResourcesByKind: byKind,
		},
		Diagnostics:         slices.Clone(result.Diagnostics),
		SourceDirs:          sourceDirs,
		ImplementationRoots: implementationRoots,
		Membership:          before.membership,
		Files:               files,
		GeneratedPaths:      genPaths,
		AssistantFiles:      slices.Sorted(maps.Keys(assistantFiles)),
		GoTargets:           goTargets,
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return
	}
	_ = atomicfile.Write(checkCachePath(root), encoded, 0o644, atomicfile.Options{})
}

// readCheckCacheGoVerifyStamps reads the per-target input stamps Go
// verification wrote for this workspace, keyed by target address. Absent or
// unreadable state yields nil: the stamp cross-check is then skipped.
func readCheckCacheGoVerifyStamps(root string) map[string]checkCacheGoTarget {
	data, err := os.ReadFile(filepath.Join(root, ".scenery", "cache", "go-verify-state.json"))
	if err != nil {
		return nil
	}
	var state struct {
		Targets map[string]checkCacheGoTarget `json:"targets"`
	}
	if json.Unmarshal(data, &state) != nil {
		return nil
	}
	return state.Targets
}

func readRegularFileOrAbsent(path string) ([]byte, bool, bool) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, true
	}
	if err != nil || !info.Mode().IsRegular() {
		return nil, false, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false, false
	}
	return data, true, true
}

func regularFileDigestOrAbsent(path string) (string, bool) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", true
	}
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:]), true
}

func writeCachedCheckResult(stdout io.Writer, output string, quiet bool, cached checkCacheState) error {
	diagnostics := cached.Diagnostics
	if diagnostics == nil {
		diagnostics = []graph.Diagnostic{}
	}
	data := map[string]any{
		"contract_status":       cached.ContractStatus,
		"implementation_status": cached.ImplementationStatus,
		"manifest_summary":      cached.ManifestSummary,
		"http_surface_revision": cached.HTTPSurfaceRevisions,
		"openapi_revision":      cached.OpenAPIRevisions,
	}
	if output == "json" {
		env := newCLIEnvelope(true, data, diagnostics)
		env.WorkspaceRevision = cached.WorkspaceRevision
		env.ContractRevision = cached.ContractRevision
		return json.NewEncoder(stdout).Encode(env)
	}
	if quiet {
		return nil
	}
	_, err := fmt.Fprintln(stdout, "scenery: contract ok", cached.ContractRevision)
	return err
}
