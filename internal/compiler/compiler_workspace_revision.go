package compiler

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	pathpkg "path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"scenery.sh/internal/scn"
)

func computeWorkspaceRevision(root string, sources []*Source) (string, error) {
	return computeWorkspaceRevisionWalked(root, sources, nil)
}

func computeDeclarationWorkspaceRevision(root string, sources []*Source) (string, error) {
	entries := map[string][]byte{}
	for _, source := range sources {
		if source.External {
			continue
		}
		entries[source.Relative] = source.Bytes
	}
	resourcePaths, err := declaredResourceFileInputs(root, sources)
	if err != nil {
		return "", err
	}
	for _, input := range resourcePaths {
		if !input.present {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(input.relative)))
		if err != nil {
			return "", err
		}
		entries[filepath.ToSlash(input.relative)] = data
	}
	lockPath := filepath.Join(root, scn.AppLockFilename)
	if info, err := os.Lstat(lockPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return "", fmt.Errorf("%s must be a regular workspace file", scn.AppLockFilename)
		}
		if err := rejectPathSymlinks(root, lockPath); err != nil {
			return "", err
		}
		lockData, readErr := os.ReadFile(lockPath)
		if readErr != nil {
			return "", readErr
		}
		entries[scn.AppLockFilename] = lockData
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return workspaceRevisionForEntries(entries), nil
}

func computeWorkspaceRevisionWalked(root string, sources []*Source, walk *implementationWalk) (string, error) {
	entries := map[string][]byte{}
	for _, source := range sources {
		if source.External {
			continue
		}
		entries[source.Relative] = source.Bytes
	}
	declared, err := declaredWorkspaceEntriesWalked(root, sources, walk)
	if err != nil {
		return "", err
	}
	maps.Copy(entries, declared)
	return workspaceRevisionForEntries(entries), nil
}

func workspaceRevisionForEntries(entries map[string][]byte) string {
	paths := make([]string, 0, len(entries))
	for path := range entries {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	h := sha256.New()
	_, _ = h.Write([]byte("scenery.workspace-revision\x00"))
	var length [8]byte
	for _, path := range paths {
		binary.BigEndian.PutUint64(length[:], uint64(len(path)))
		_, _ = h.Write(length[:])
		_, _ = h.Write([]byte(path))
		binary.BigEndian.PutUint64(length[:], uint64(len(entries[path])))
		_, _ = h.Write(length[:])
		_, _ = h.Write(entries[path])
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// WorkspaceRevisionInput names one non-declaration file that contributes to
// the exact workspace revision. Implementation is false for files whose bytes
// also affect the compiled contract graph (for example a view SQL module).
type WorkspaceRevisionInput struct {
	Path           string
	Implementation bool
	// Present distinguishes a consumed file from a relevant absent resolver
	// alternative. Callers retain both states so a newly appearing higher-
	// priority module or optional revision input invalidates the snapshot.
	Present bool
}

// WorkspaceRevisionInputs resolves the complete current membership selected by
// a compiled graph. Callers capture these files together with the declaration
// sources, then use BindCapturedWorkspaceRevision without another tree read.
func WorkspaceRevisionInputs(result *Result) ([]WorkspaceRevisionInput, error) {
	return WorkspaceRevisionInputsWithGenerated(result, nil)
}

// WorkspaceRevisionInputsWithGenerated is WorkspaceRevisionInputs with an
// already captured generated-path set. It avoids repeating descriptor
// discovery in long-lived watch owners that necessarily classified those
// paths before scanning authored files.
func WorkspaceRevisionInputsWithGenerated(result *Result, generated map[string]bool) ([]WorkspaceRevisionInput, error) {
	return WorkspaceRevisionInputsReading(result, generated, nil)
}

// DirectoryReader lists one directory sorted by name, as os.ReadDir does.
type DirectoryReader func(path string) ([]fs.DirEntry, error)

// WorkspaceRevisionInputsReading is WorkspaceRevisionInputsWithGenerated for a
// caller that enumerates the same workspace repeatedly, such as a development
// watcher: readDir supplies each directory's listing, so the caller may answer
// from listings it has proven current instead of reading every directory of
// the workspace again. A nil readDir reads each directory.
func WorkspaceRevisionInputsReading(result *Result, generated map[string]bool, readDir DirectoryReader) ([]WorkspaceRevisionInput, error) {
	if result == nil {
		return nil, errors.New("compiler result is unavailable")
	}
	paths, err := workspaceRevisionInputPathsReading(result.Root, result.Sources, generated, readDir)
	if err != nil {
		return nil, err
	}
	inputs := make([]WorkspaceRevisionInput, 0, len(paths))
	declarations := make(map[string]bool, len(result.Sources))
	for _, source := range result.Sources {
		if source != nil && !source.External {
			declarations[source.Relative] = true
		}
	}
	for _, path := range paths {
		if declarations[path.relative] {
			continue
		}
		inputs = append(inputs, WorkspaceRevisionInput{Path: path.relative, Implementation: path.implementation, Present: path.present})
	}
	return inputs, nil
}

// BindCapturedWorkspaceRevision binds an otherwise unchanged graph to exact
// captured revision bytes. The caller supplies precisely the membership from
// WorkspaceRevisionInputs; no filesystem reads occur here.
func BindCapturedWorkspaceRevision(result *Result, captured map[string][]byte) error {
	if result == nil {
		return errors.New("compiler result is unavailable")
	}
	entries := make(map[string][]byte, len(result.Sources)+len(captured))
	for _, source := range result.Sources {
		if source == nil || source.External {
			continue
		}
		entries[source.Relative] = source.Bytes
	}
	for path, data := range captured {
		clean := filepath.ToSlash(filepath.Clean(path))
		if path == "" || filepath.IsAbs(path) || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || forbiddenWorkspacePath(clean) {
			return fmt.Errorf("captured workspace revision input is unsafe: %s", path)
		}
		if _, declared := entries[clean]; declared {
			return fmt.Errorf("captured workspace revision input duplicates declaration source: %s", clean)
		}
		entries[clean] = data
	}
	result.WorkspaceRevision = workspaceRevisionForEntries(entries)
	return nil
}

func declaredWorkspaceEntriesWalked(root string, sources []*Source, walk *implementationWalk) (map[string][]byte, error) {
	paths, err := workspaceRevisionInputPathsWalked(root, sources, nil, nil, walk)
	if err != nil {
		return nil, err
	}
	present := make([]string, 0, len(paths))
	for _, input := range paths {
		if input.present {
			present = append(present, input.relative)
		}
	}
	entries := make(map[string][]byte, len(present))
	if len(present) == 0 {
		return entries, nil
	}
	type readResult struct {
		data []byte
		err  error
	}
	results := make([]readResult, len(present))
	workers := min(16, max(4, runtime.GOMAXPROCS(0)), len(present))
	var next atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for {
				i := int(next.Add(1)) - 1
				if i >= len(present) {
					return
				}
				data, readErr := os.ReadFile(filepath.Join(root, filepath.FromSlash(present[i])))
				results[i] = readResult{data: data, err: readErr}
			}
		})
	}
	wg.Wait()
	for i, res := range results {
		if res.err != nil {
			return nil, res.err
		}
		entries[present[i]] = res.data
	}
	return entries, nil
}

type workspaceRevisionInputPath struct {
	relative       string
	implementation bool
	present        bool
}

func workspaceRevisionInputPathsReading(root string, sources []*Source, generatedPaths map[string]bool, readDir DirectoryReader) ([]workspaceRevisionInputPath, error) {
	return workspaceRevisionInputPathsWalked(root, sources, generatedPaths, readDir, nil)
}

// workspaceRevisionInputPathsWalked is workspaceRevisionInputPathsReading
// with the implementation roots optionally walked ahead; see
// beginImplementationWalk.
func workspaceRevisionInputPathsWalked(root string, sources []*Source, generatedPaths map[string]bool, readDir DirectoryReader, walk *implementationWalk) ([]workspaceRevisionInputPath, error) {
	resourcePaths, err := declaredResourceFileInputs(root, sources)
	if err != nil {
		return nil, err
	}
	paths := make(map[string]workspaceRevisionInputPath, len(resourcePaths))
	add := func(rel string, implementation, present bool) {
		rel = filepath.ToSlash(rel)
		if current, exists := paths[rel]; exists {
			// Graph inputs dominate implementation-only classification and a
			// present observation dominates a semantic absence.
			implementation = implementation && current.implementation
			present = present || current.present
		}
		paths[rel] = workspaceRevisionInputPath{relative: rel, implementation: implementation, present: present}
	}
	for _, input := range resourcePaths {
		add(input.relative, false, input.present)
	}
	lockPath := filepath.Join(root, scn.AppLockFilename)
	if info, err := os.Lstat(lockPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s must be a regular workspace file", scn.AppLockFilename)
		}
		add(scn.AppLockFilename, false, true)
	} else if errors.Is(err, os.ErrNotExist) {
		add(scn.AppLockFilename, false, false)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var workspace *Block
	for _, source := range sources {
		if source.Relative != scn.AppFilename {
			continue
		}
		for _, block := range source.Blocks {
			if block.Type == "workspace" {
				workspace = block
			}
		}
	}
	if workspace == nil {
		return sortedWorkspaceRevisionInputPaths(paths), nil
	}
	managedRoots, err := workspaceManagedGeneratedRoots(root, workspace, sources)
	if err != nil {
		return nil, err
	}
	if generatedPaths == nil && walk == nil {
		generatedPaths, err = GeneratedPaths(root)
		if err != nil {
			return nil, err
		}
	}
	walked, err := walk.result(root, workspace, managedRoots, generatedPaths, readDir)
	if err != nil {
		return nil, err
	}
	for _, workspaceRelative := range walked {
		add(workspaceRelative, true, true)
	}
	seenRevisionInputs := map[string]bool{}
	for _, revisionInput := range workspace.Blocks {
		if revisionInput.Type != "revision_input" {
			continue
		}
		optional := false
		if expression, ok := revisionInput.Attributes["optional"]; ok {
			optional, _ = expression.Value.(bool)
		}
		for _, declared := range literalStringList(revisionInput, "paths") {
			clean := filepath.ToSlash(filepath.Clean(declared))
			if declared == "" || filepath.IsAbs(declared) || clean == "." || strings.HasPrefix(clean, "../") || forbiddenWorkspacePath(clean) {
				return nil, fmt.Errorf("revision_input path must be a safe exact workspace file: %s", declared)
			}
			if seenRevisionInputs[clean] {
				return nil, fmt.Errorf("revision_input path is declared more than once: %s", clean)
			}
			seenRevisionInputs[clean] = true
			path := filepath.Join(root, filepath.FromSlash(clean))
			info, err := os.Lstat(path)
			if errors.Is(err, os.ErrNotExist) && optional {
				add(clean, true, false)
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("revision_input %s: %w", clean, err)
			}
			if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
				return nil, fmt.Errorf("revision_input must be a regular non-symlink file: %s", clean)
			}
			if err := rejectPathSymlinks(root, path); err != nil {
				return nil, fmt.Errorf("revision_input %s: %w", clean, err)
			}
			add(clean, true, true)
		}
	}
	return sortedWorkspaceRevisionInputPaths(paths), nil
}

func sortedWorkspaceRevisionInputPaths(paths map[string]workspaceRevisionInputPath) []workspaceRevisionInputPath {
	result := make([]workspaceRevisionInputPath, 0, len(paths))
	for _, input := range paths {
		result = append(result, input)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].relative < result[j].relative })
	return result
}

func validateWorkspaceGlobs(patterns []string) error {
	for _, pattern := range patterns {
		if pattern == "" || filepath.IsAbs(pattern) || strings.Contains(pattern, "\\") || strings.ContainsAny(pattern, "[]\x00") || pathpkg.Clean(pattern) != pattern || strings.HasPrefix(pattern, "../") || pattern == ".." {
			return fmt.Errorf("workspace revision glob is invalid: %s", pattern)
		}
		for segment := range strings.SplitSeq(pattern, "/") {
			if segment == "" || segment == "." || segment == ".." || strings.Contains(segment, "**") && segment != "**" {
				return fmt.Errorf("workspace revision glob is invalid: %s", pattern)
			}
			if segment == "**" {
				continue
			}
		}
	}
	return nil
}

// walkRevisionTree walks root in the order and with the callback semantics of
// filepath.WalkDir, reading each directory through readDir.
func walkRevisionTree(root string, readDir DirectoryReader, fn fs.WalkDirFunc) error {
	info, err := os.Lstat(root)
	if err != nil {
		err = fn(root, nil, err)
	} else {
		err = walkRevisionDir(root, fs.FileInfoToDirEntry(info), readDir, fn)
	}
	if errors.Is(err, filepath.SkipDir) || errors.Is(err, filepath.SkipAll) {
		return nil
	}
	return err
}

func walkRevisionDir(path string, entry fs.DirEntry, readDir DirectoryReader, fn fs.WalkDirFunc) error {
	if err := fn(path, entry, nil); err != nil || !entry.IsDir() {
		if errors.Is(err, filepath.SkipDir) && entry.IsDir() {
			err = nil
		}
		return err
	}
	entries, err := readDir(path)
	if err != nil {
		if err = fn(path, entry, err); err != nil {
			if errors.Is(err, filepath.SkipDir) {
				err = nil
			}
			return err
		}
	}
	for _, child := range entries {
		if err := walkRevisionDir(filepath.Join(path, child.Name()), child, readDir, fn); err != nil {
			if errors.Is(err, filepath.SkipDir) {
				break
			}
			return err
		}
	}
	return nil
}

// implementationWalk is the enumeration of a workspace's implementation
// roots, started before the modules are compiled. The roots are declared by
// the root workspace block alone, so their files can be listed while the
// packages load; nil walks when asked.
type implementationWalk struct {
	workspace *Block
	done      chan struct{}
	paths     []string
	err       error
}

// beginImplementationWalk starts listing the implementation roots of the
// workspace block the root sources declare, or returns nil without one.
func beginImplementationWalk(root string, sources []*Source) *implementationWalk {
	workspace := rootWorkspaceBlock(sources)
	if workspace == nil {
		return nil
	}
	managedRoots, err := workspaceManagedGeneratedRoots(root, workspace, sources)
	if err != nil {
		return nil
	}
	walk := &implementationWalk{workspace: workspace, done: make(chan struct{})}
	go func() {
		defer close(walk.done)
		var (
			generated map[string]bool
			genErr    error
			rawPaths  []string
			walkErr   error
			wg        sync.WaitGroup
		)
		wg.Go(func() {
			generated, genErr = GeneratedPaths(root)
		})
		wg.Go(func() {
			rawPaths, walkErr = walkImplementationRoots(root, workspace, managedRoots, nil, nil)
		})
		wg.Wait()
		if genErr != nil {
			walk.err = genErr
			return
		}
		if walkErr != nil {
			walk.err = walkErr
			return
		}
		filtered := rawPaths[:0]
		for _, rel := range rawPaths {
			if generated[rel] && workspacePathWithinManagedRoot(rel, managedRoots) {
				continue
			}
			filtered = append(filtered, rel)
		}
		walk.paths = filtered
	}()
	return walk
}

// result is the enumeration of workspace's implementation roots: the one
// started ahead for this same block, or a walk now.
func (walk *implementationWalk) result(root string, workspace *Block, managedRoots []string, generatedPaths map[string]bool, readDir DirectoryReader) ([]string, error) {
	if walk != nil && walk.workspace == workspace {
		<-walk.done
		return walk.paths, walk.err
	}
	if generatedPaths == nil {
		var err error
		if generatedPaths, err = GeneratedPaths(root); err != nil {
			return nil, err
		}
	}
	return walkImplementationRoots(root, workspace, managedRoots, generatedPaths, readDir)
}

func rootWorkspaceBlock(sources []*Source) *Block {
	var workspace *Block
	for _, source := range sources {
		if source.Relative != scn.AppFilename {
			continue
		}
		for _, block := range source.Blocks {
			if block.Type == "workspace" {
				workspace = block
			}
		}
	}
	return workspace
}

// walkImplementationRoots lists, relative to root, every file the workspace's
// implementation roots contribute to the workspace revision.
func walkImplementationRoots(root string, workspace *Block, managedRoots []string, generatedPaths map[string]bool, readDir DirectoryReader) ([]string, error) {
	specs, err := implementationRootSpecs(workspace)
	if err != nil {
		return nil, err
	}
	return walkImplementationRootSpecs(root, specs, managedRoots, generatedPaths, readDir, readDir == nil)
}

// WorkspaceImplementationRoot is one validated workspace implementation_root:
// its workspace-relative path and revision_include/revision_exclude globs.
type WorkspaceImplementationRoot struct {
	Path    string   `json:"path"`
	Include []string `json:"include,omitempty"`
	Exclude []string `json:"exclude,omitempty"`
}

// implementationRootSpecs reads and validates every implementation_root of
// workspace in declaration order.
func implementationRootSpecs(workspace *Block) ([]WorkspaceImplementationRoot, error) {
	var specs []WorkspaceImplementationRoot
	for _, implementationRoot := range workspace.Blocks {
		if implementationRoot.Type != "implementation_root" {
			continue
		}
		rootPath, ok := literalString(implementationRoot, "path")
		if !ok || filepath.IsAbs(rootPath) || strings.HasPrefix(filepath.Clean(rootPath), "..") {
			return nil, fmt.Errorf("workspace implementation_root requires a workspace-relative path")
		}
		includes := literalStringList(implementationRoot, "revision_include")
		excludes := literalStringList(implementationRoot, "revision_exclude")
		if err := validateWorkspaceGlobs(append(append([]string(nil), includes...), excludes...)); err != nil {
			return nil, err
		}
		specs = append(specs, WorkspaceImplementationRoot{Path: rootPath, Include: includes, Exclude: excludes})
	}
	return specs, nil
}

// WorkspaceRevisionImplementationRoots returns the validated implementation
// roots of the result's root workspace block, or nil without one. Callers that
// snapshot workspace membership persist these rules next to the snapshot; the
// rules are valid for as long as the declaring app source is byte-identical.
func WorkspaceRevisionImplementationRoots(result *Result) ([]WorkspaceImplementationRoot, error) {
	if result == nil {
		return nil, errors.New("compiler result is unavailable")
	}
	workspace := rootWorkspaceBlock(result.Sources)
	if workspace == nil {
		return nil, nil
	}
	return implementationRootSpecs(workspace)
}

// WalkWorkspaceRevisionMembership lists, sorted and workspace-relative, every
// file the implementation roots select for the workspace revision, with the
// exact skip, glob, symlink and absent-root rules of revision hashing. It does
// not drop generated files of managed roots: callers comparing two snapshots
// compare the generated-path set separately, which makes both equal exactly
// when the filtered memberships are equal.
// When provided, readDir must permit concurrent calls at every depth.
func WalkWorkspaceRevisionMembership(root string, roots []WorkspaceImplementationRoot, readDir DirectoryReader) ([]string, error) {
	for _, spec := range roots {
		if spec.Path == "" || filepath.IsAbs(spec.Path) || strings.HasPrefix(filepath.Clean(spec.Path), "..") {
			return nil, fmt.Errorf("workspace implementation_root requires a workspace-relative path")
		}
		if err := validateWorkspaceGlobs(append(append([]string(nil), spec.Include...), spec.Exclude...)); err != nil {
			return nil, err
		}
	}
	return walkImplementationRootSpecs(root, roots, nil, nil, readDir, true)
}

// walkImplementationRootSpecs lists the revision files of every root.
// Watchers can restrict concurrency to the root's direct subdirectories.
func walkImplementationRootSpecs(root string, specs []WorkspaceImplementationRoot, managedRoots []string, generatedPaths map[string]bool, readDir DirectoryReader, parallelDepth bool) ([]string, error) {
	slots := make(chan struct{}, revisionWalkParallelism()-1)
	if readDir == nil {
		readDir = os.ReadDir
	}
	var walked []string
	for _, spec := range specs {
		walkRoot := filepath.Join(root, filepath.FromSlash(spec.Path))
		if err := rejectPathSymlinks(root, walkRoot); err != nil {
			return nil, fmt.Errorf("workspace implementation_root %s: %w", spec.Path, err)
		}
		rootEntries, err := readDir(walkRoot)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		rootRelative, err := filepath.Rel(root, walkRoot)
		if err != nil {
			return nil, err
		}
		walker := &revisionRootWalker{
			include:       newGlobMatcher(spec.Include),
			exclude:       newGlobMatcher(spec.Exclude),
			managedRoots:  managedRoots,
			generated:     generatedPaths,
			readDir:       readDir,
			slots:         slots,
			parallelDepth: parallelDepth,
		}
		walker.listed(walkRoot, filepath.ToSlash(rootRelative), "", rootEntries, true)
		walker.wg.Wait()
		if walker.err != nil {
			return nil, walker.err
		}
		walked = append(walked, walker.paths...)
	}
	sort.Strings(walked)
	return walked, nil
}

// revisionWalkParallelism bounds concurrent directory reads of one
// implementation-root walk. Large trees are dominated by open and getdents
// system calls, which overlap well beyond the CPU count.
func revisionWalkParallelism() int {
	return min(32, max(8, 2*runtime.GOMAXPROCS(0)))
}

// revisionRootWalker selects the revision files beneath one implementation
// root. Directories are read concurrently up to a bound; the selection rules
// are those of a sequential filepath.WalkDir over the root: the root's own
// entries are filtered once, each nested directory is then visited with its
// own name and the exclude globs, and selected symlinks are errors. Callers
// sort the result.
type revisionRootWalker struct {
	include, exclude globMatcher
	managedRoots     []string
	generated        map[string]bool
	readDir          DirectoryReader
	slots            chan struct{}
	parallelDepth    bool
	wg               sync.WaitGroup
	mu               sync.Mutex
	paths            []string
	err              error
	failed           atomic.Bool
}

func (w *revisionRootWalker) fail(err error) {
	w.mu.Lock()
	if w.err == nil {
		w.err = err
	}
	w.mu.Unlock()
	w.failed.Store(true)
}

// visit reads one nested directory. workspaceRelative and implRelative name it
// relative to the workspace and the implementation root.
func (w *revisionRootWalker) visit(dir, workspaceRelative, implRelative string) {
	if w.failed.Load() {
		return
	}
	entries, err := w.readDir(dir)
	if err != nil {
		w.fail(err)
		return
	}
	w.listed(dir, workspaceRelative, implRelative, entries, false)
}

func (w *revisionRootWalker) listed(dir, workspaceRelative, implRelative string, entries []fs.DirEntry, isRoot bool) {
	var local []string
	for _, entry := range entries {
		if w.failed.Load() {
			return
		}
		name := entry.Name()
		if !entry.IsDir() && !w.include.mayIncludeFile(name) {
			continue
		}
		childWorkspace := joinRevisionRelative(workspaceRelative, name)
		childImpl := joinRevisionRelative(implRelative, name)
		if w.generated[childWorkspace] && workspacePathWithinManagedRoot(childWorkspace, w.managedRoots) {
			if isRoot || !entry.IsDir() {
				continue
			}
			// A claimed nested directory is still descended, unfiltered.
			w.descend(filepath.Join(dir, name), childWorkspace, childImpl, false)
			continue
		}
		if entry.IsDir() {
			if name == ".git" || name == ".scenery" || name == "node_modules" || w.exclude.coversDirectory(childImpl) {
				continue
			}
			w.descend(filepath.Join(dir, name), childWorkspace, childImpl, isRoot)
			continue
		}
		var storage [16]string
		segments := splitGlobValue(childImpl, storage[:0])
		if !w.include.matchesSegments(segments) || w.exclude.matchesSegments(segments) {
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 {
			w.fail(fmt.Errorf("workspace revision input is a symlink: %s", filepath.Join(dir, name)))
			return
		}
		local = append(local, childWorkspace)
	}
	if len(local) > 0 {
		w.mu.Lock()
		w.paths = append(w.paths, local...)
		w.mu.Unlock()
	}
}

// descend reads inline when all slots are taken. Waiting for a slot here
// could deadlock a recursive walk.
func (w *revisionRootWalker) descend(dir, workspaceRelative, implRelative string, rootChild bool) {
	if !rootChild && !w.parallelDepth {
		w.visit(dir, workspaceRelative, implRelative)
		return
	}
	select {
	case w.slots <- struct{}{}:
		w.wg.Go(func() {
			defer func() { <-w.slots }()
			w.visit(dir, workspaceRelative, implRelative)
		})
	default:
		w.visit(dir, workspaceRelative, implRelative)
	}
}

func joinRevisionRelative(parent, name string) string {
	if parent == "" || parent == "." {
		return name
	}
	return parent + "/" + name
}
