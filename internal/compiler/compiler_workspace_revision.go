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
	if lockData, err := os.ReadFile(filepath.Join(root, "scenery.lock")); err == nil {
		entries["scenery.lock"] = lockData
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
	if readDir == nil {
		readDir = os.ReadDir
	}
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
	managedRoots, err := workspaceManagedGeneratedRoots(workspace, sources)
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

func workspaceManagedGeneratedRoots(workspace *Block, sources []*Source) ([]string, error) {
	result := []string{}
	seen := map[string]bool{}
	if workspace != nil {
		roots := literalStringList(workspace, "managed_generated_roots")
		result = make([]string, 0, len(roots))
		for _, declared := range roots {
			clean := filepath.ToSlash(filepath.Clean(declared))
			if declared == "" || filepath.IsAbs(declared) || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || forbiddenWorkspacePath(clean) {
				return nil, fmt.Errorf("managed_generated_roots requires a safe workspace-relative path: %s", declared)
			}
			if !seen[clean] {
				seen[clean] = true
				result = append(result, clean)
			}
		}
	}
	for _, source := range sources {
		if source == nil || source.External || source.Relative != scn.AppFilename {
			continue
		}
		for _, block := range source.Blocks {
			if block.Type != "module" {
				continue
			}
			modSource, err := requireLiteralString(block, "source")
			if err != nil || !strings.HasPrefix(modSource, "./") {
				continue
			}
			clean := filepath.ToSlash(filepath.Clean(modSource))
			if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || forbiddenWorkspacePath(clean) {
				continue
			}
			contractRoot := clean + "/scenerycontract"
			if !seen[contractRoot] {
				seen[contractRoot] = true
				result = append(result, contractRoot)
			}
		}
	}
	sort.Strings(result)
	return result, nil
}

// ManagedGeneratedRoots returns declared publication scopes plus each local
// root module's `<source>/scenerycontract` directory. Membership remains exact
// descriptor-owned paths, rather than everything beneath these roots.
func ManagedGeneratedRoots(result *Result) ([]string, error) {
	if result == nil {
		return nil, nil
	}
	var workspace *Block
	for _, source := range result.Sources {
		if source == nil || source.External {
			continue
		}
		for _, block := range source.Blocks {
			if block.Type == "workspace" {
				workspace = block
				break
			}
		}
		if workspace != nil {
			break
		}
	}
	return workspaceManagedGeneratedRoots(workspace, result.Sources)
}

func workspacePathWithinManagedRoot(path string, roots []string) bool {
	path = filepath.ToSlash(filepath.Clean(path))
	for _, root := range roots {
		if path == root || strings.HasPrefix(path, root+"/") {
			return true
		}
	}
	return false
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

func forbiddenWorkspacePath(path string) bool {
	for segment := range strings.SplitSeq(filepath.ToSlash(path), "/") {
		switch segment {
		case ".git", ".hg", ".svn", "node_modules", ".scenery":
			return true
		}
	}
	return false
}

func declaredResourceFileInputs(root string, sources []*Source) ([]workspaceRevisionInputPath, error) {
	paths := map[string]workspaceRevisionInputPath{}
	add := func(path string, present bool) {
		paths[path] = workspaceRevisionInputPath{relative: path, present: present}
	}
	for _, source := range sources {
		for _, block := range source.Blocks {
			var declarations []string
			switch block.Type {
			case "renderer":
				if module, ok := literalString(block, "module"); ok {
					declarations = append(declarations, module)
				}
			}
			for _, declared := range declarations {
				if filepath.IsAbs(declared) || strings.HasPrefix(filepath.Clean(declared), "..") {
					return nil, fmt.Errorf("declared resource file must be workspace-relative: %s", declared)
				}
				path := filepath.Clean(filepath.Join(filepath.Dir(source.Path), filepath.FromSlash(declared)))
				if !pathWithin(root, path) {
					return nil, fmt.Errorf("declared resource file escapes workspace: %s", declared)
				}
				readPaths := []string{path}
				if block.Type == "renderer" {
					readPaths = nil
					resolved := false
					for _, candidate := range declaredModuleCandidates(path) {
						info, statErr := os.Stat(candidate)
						if statErr != nil || !info.Mode().IsRegular() {
							readPaths = append(readPaths, candidate)
							continue
						}
						readPaths = append(readPaths, candidate)
						resolved = true
						break
					}
					if !resolved {
						return nil, fmt.Errorf("read declared resource file %s: file is unavailable", declared)
					}
				} else {
					if err := rejectPathSymlinks(root, path); err != nil {
						return nil, fmt.Errorf("read declared resource file %s: %w", declared, err)
					}
					if info, statErr := os.Stat(path); statErr != nil || !info.Mode().IsRegular() {
						if statErr != nil {
							return nil, fmt.Errorf("read declared resource file %s: %w", declared, statErr)
						}
						return nil, fmt.Errorf("read declared resource file %s: file is unavailable", declared)
					}
				}
				selected := false
				for _, readPath := range readPaths {
					info, statErr := os.Stat(readPath)
					present := statErr == nil && info.Mode().IsRegular()
					if present {
						if err := rejectPathSymlinks(root, readPath); err != nil {
							return nil, fmt.Errorf("read declared resource file %s: %w", declared, err)
						}
						selected = true
					}
					relative, err := filepath.Rel(root, readPath)
					if err != nil {
						return nil, err
					}
					add(filepath.ToSlash(relative), present)
					if selected {
						break
					}
				}
			}
		}
	}
	result := make([]workspaceRevisionInputPath, 0, len(paths))
	for _, input := range paths {
		result = append(result, input)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].relative < result[j].relative })
	return result, nil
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
	managedRoots, err := workspaceManagedGeneratedRoots(workspace, sources)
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
			rawPaths, walkErr = walkImplementationRoots(root, workspace, managedRoots, nil, os.ReadDir)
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
	var walked []string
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
		includeMatcher, excludeMatcher := newGlobMatcher(includes), newGlobMatcher(excludes)
		walkRoot := filepath.Join(root, filepath.FromSlash(rootPath))
		if err := rejectPathSymlinks(root, walkRoot); err != nil {
			return nil, fmt.Errorf("workspace implementation_root %s: %w", rootPath, err)
		}
		rootEntries, err := readDir(walkRoot)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		var subdirs []string
		for _, entry := range rootEntries {
			filePath := filepath.Join(walkRoot, entry.Name())
			workspaceRelative, err := filepath.Rel(root, filePath)
			if err != nil {
				return nil, err
			}
			workspaceRelative = filepath.ToSlash(workspaceRelative)
			if generatedPaths[workspaceRelative] && workspacePathWithinManagedRoot(workspaceRelative, managedRoots) {
				continue
			}
			relToImplementation := filepath.ToSlash(entry.Name())
			if entry.IsDir() {
				if entry.Name() == ".git" || entry.Name() == ".scenery" || entry.Name() == "node_modules" {
					continue
				}
				if excludeMatcher.coversDirectory(relToImplementation) {
					continue
				}
				subdirs = append(subdirs, filePath)
				continue
			}
			var storage [16]string
			segments := splitGlobValue(relToImplementation, storage[:0])
			included, excluded := includeMatcher.matchesSegments(segments), excludeMatcher.matchesSegments(segments)
			if !included || excluded {
				continue
			}
			if entry.Type()&os.ModeSymlink != 0 {
				return nil, fmt.Errorf("workspace revision input is a symlink: %s", filePath)
			}
			walked = append(walked, workspaceRelative)
		}
		if len(subdirs) > 0 {
			type branchResult struct {
				paths []string
				err   error
			}
			results := make([]branchResult, len(subdirs))
			var wg sync.WaitGroup
			for i, dir := range subdirs {
				wg.Go(func() {
					var local []string
					err := walkRevisionTree(dir, readDir, func(filePath string, entry os.DirEntry, walkErr error) error {
						if walkErr != nil {
							return walkErr
						}
						workspaceRelative, err := filepath.Rel(root, filePath)
						if err != nil {
							return err
						}
						workspaceRelative = filepath.ToSlash(workspaceRelative)
						if generatedPaths[workspaceRelative] && workspacePathWithinManagedRoot(workspaceRelative, managedRoots) {
							return nil
						}
						relToImplementation, err := filepath.Rel(walkRoot, filePath)
						if err != nil {
							return err
						}
						relToImplementation = filepath.ToSlash(relToImplementation)
						if entry.IsDir() {
							if entry.Name() == ".git" || entry.Name() == ".scenery" || entry.Name() == "node_modules" {
								return filepath.SkipDir
							}
							if excludeMatcher.coversDirectory(relToImplementation) {
								return filepath.SkipDir
							}
							return nil
						}
						var storage [16]string
						segments := splitGlobValue(relToImplementation, storage[:0])
						included, excluded := includeMatcher.matchesSegments(segments), excludeMatcher.matchesSegments(segments)
						if !included || excluded {
							return nil
						}
						if entry.Type()&os.ModeSymlink != 0 {
							return fmt.Errorf("workspace revision input is a symlink: %s", filePath)
						}
						local = append(local, workspaceRelative)
						return nil
					})
					results[i] = branchResult{paths: local, err: err}
				})
			}
			wg.Wait()
			for _, res := range results {
				if res.err != nil {
					return nil, res.err
				}
				walked = append(walked, res.paths...)
			}
		}
	}
	sort.Strings(walked)
	return walked, nil
}

// WorkspaceRevisionWatchedDirs returns the sorted, workspace-relative
// directories scanned beneath workspace implementation_root blocks using the
// same skip and revision_exclude rules as workspace revision hashing.
func WorkspaceRevisionWatchedDirs(result *Result) ([]string, error) {
	if result == nil {
		return nil, errors.New("compiler result is unavailable")
	}
	workspace := rootWorkspaceBlock(result.Sources)
	if workspace == nil {
		return nil, nil
	}
	seen := map[string]bool{}
	for _, implementationRoot := range workspace.Blocks {
		if implementationRoot.Type != "implementation_root" {
			continue
		}
		rootPath, ok := literalString(implementationRoot, "path")
		if !ok || filepath.IsAbs(rootPath) || strings.HasPrefix(filepath.Clean(rootPath), "..") {
			return nil, fmt.Errorf("workspace implementation_root requires a workspace-relative path")
		}
		excludes := literalStringList(implementationRoot, "revision_exclude")
		if err := validateWorkspaceGlobs(excludes); err != nil {
			return nil, err
		}
		excludeMatcher := newGlobMatcher(excludes)
		walkRoot := filepath.Join(result.Root, filepath.FromSlash(rootPath))
		if err := rejectPathSymlinks(result.Root, walkRoot); err != nil {
			return nil, fmt.Errorf("workspace implementation_root %s: %w", rootPath, err)
		}
		if _, err := os.Lstat(walkRoot); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, err
		}
		err := walkRevisionTree(walkRoot, os.ReadDir, func(filePath string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if !entry.IsDir() {
				return nil
			}
			if filePath != walkRoot {
				if entry.Name() == ".git" || entry.Name() == ".scenery" || entry.Name() == "node_modules" {
					return filepath.SkipDir
				}
				relToImpl, err := filepath.Rel(walkRoot, filePath)
				if err != nil {
					return err
				}
				if excludeMatcher.coversDirectory(filepath.ToSlash(relToImpl)) {
					return filepath.SkipDir
				}
			}
			rel, err := filepath.Rel(result.Root, filePath)
			if err != nil {
				return err
			}
			seen[filepath.ToSlash(filepath.Clean(rel))] = true
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	dirs := make([]string, 0, len(seen))
	for dir := range seen {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	return dirs, nil
}
