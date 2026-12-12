package compiler

import (
	"errors"
	"fmt"
	"os"
	pathpkg "path"
	"path/filepath"
	"sort"
	"strings"

	"scenery.sh/internal/scn"
)

func workspaceManagedGeneratedRoots(root string, workspace *Block, sources []*Source) ([]string, error) {
	result := []string{}
	seen := map[string]bool{}
	addSafe := func(clean string) {
		if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || forbiddenWorkspacePath(clean) || seen[clean] {
			return
		}
		seen[clean] = true
		result = append(result, clean)
	}
	if workspace != nil {
		roots := literalStringList(workspace, "managed_generated_roots")
		result = make([]string, 0, len(roots))
		for _, declared := range roots {
			clean := filepath.ToSlash(filepath.Clean(declared))
			if declared == "" || filepath.IsAbs(declared) || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || forbiddenWorkspacePath(clean) {
				return nil, fmt.Errorf("managed_generated_roots requires a safe workspace-relative path: %s", declared)
			}
			addSafe(clean)
		}
	}
	for _, source := range sources {
		if source == nil || source.External || strings.Contains(source.Relative, "/") {
			continue
		}
		for _, block := range source.Blocks {
			switch block.Type {
			case "module":
				modSource, err := requireLiteralString(block, "source")
				if err != nil || !strings.HasPrefix(modSource, "./") {
					continue
				}
				clean := filepath.ToSlash(filepath.Clean(modSource))
				if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || forbiddenWorkspacePath(clean) {
					continue
				}
				addSafe(clean + "/scenerycontract")
			case "typescript_client":
				materialization, _ := literalString(block, "materialization")
				if materialization == "cache" {
					continue
				}
				outputRoot, err := requireLiteralString(block, "output_root")
				if err != nil || filepath.IsAbs(outputRoot) || strings.Contains(outputRoot, "\\") {
					continue
				}
				clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(outputRoot)))
				if clean != outputRoot {
					continue
				}
				addSafe(clean)
			}
		}
	}
	if sourcesDeclareGoImplementation(root, sources) {
		addSafe("internal/scenerygen")
	}
	sort.Strings(result)
	return result, nil
}

func sourcesDeclareGoImplementation(root string, sources []*Source) bool {
	loadedDirs := map[string]bool{}
	var localModules []string
	for _, source := range sources {
		if source == nil || source.External {
			continue
		}
		isRoot := !strings.Contains(source.Relative, "/")
		if !isRoot {
			loadedDirs[pathpkg.Dir(source.Relative)] = true
		}
		for _, block := range source.Blocks {
			switch block.Type {
			case "go_module", "go_target", "go_toolchain":
				return true
			case "application", "package":
				for _, child := range block.Blocks {
					if child.Type == "go_contract" {
						return true
					}
				}
			case "service":
				if rt, ok := literalString(block, "runtime"); ok && rt == "go" {
					return true
				}
			case "module":
				if isRoot {
					if modSource, err := requireLiteralString(block, "source"); err == nil && strings.HasPrefix(modSource, "./") {
						clean := filepath.ToSlash(filepath.Clean(modSource))
						if clean != "." && clean != ".." && !strings.HasPrefix(clean, "../") && !forbiddenWorkspacePath(clean) {
							localModules = append(localModules, clean)
						}
					}
				}
			}
		}
	}
	if root == "" {
		return false
	}
	for _, modDir := range localModules {
		if loadedDirs[modDir] {
			continue
		}
		fullDir := filepath.Join(root, filepath.FromSlash(modDir))
		if !pathWithin(root, fullDir) || rejectPathSymlinks(root, fullDir) != nil {
			continue
		}
		pkgFiles, err := scn.SourceFiles(fullDir, false)
		if err != nil {
			continue
		}
		for _, pkgFile := range pkgFiles {
			pkgSrc, diags := scn.Parse(root, pkgFile)
			if len(diags) > 0 || pkgSrc == nil {
				continue
			}
			for _, block := range pkgSrc.Blocks {
				switch block.Type {
				case "package":
					for _, child := range block.Blocks {
						if child.Type == "go_contract" {
							return true
						}
					}
				case "service":
					if rt, ok := literalString(block, "runtime"); ok && rt == "go" {
						return true
					}
				}
			}
		}
	}
	return false
}

// ManagedGeneratedRoots returns declared publication scopes plus each local
// root module's `<source>/scenerycontract` directory, `internal/scenerygen`
// when Go implementations exist, and source-materialized TypeScript output
// roots. Membership remains exact descriptor-owned paths, rather than
// everything beneath these roots.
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
	return workspaceManagedGeneratedRoots(result.Root, workspace, result.Sources)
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
	var (
		hasGoUsage             bool
		hasExplicitGoModule    bool
		hasExplicitGoToolchain bool
		hasRustService         bool
		hasExplicitRustWS      bool
	)
	type moduleScan struct {
		hasRustService   bool
		hasExplicitCrate bool
	}
	modulesByDir := map[string]*moduleScan{}
	ensureModule := func(dir string) *moduleScan {
		entry := modulesByDir[dir]
		if entry == nil {
			entry = &moduleScan{}
			modulesByDir[dir] = entry
		}
		return entry
	}
	loadedDirs := map[string]bool{}
	var localModules []string

	scanPackageBlocks := func(modDir string, blocks []*Block) {
		ms := ensureModule(modDir)
		for _, block := range blocks {
			switch block.Type {
			case "package":
				for _, child := range block.Blocks {
					switch child.Type {
					case "go_contract":
						hasGoUsage = true
					case "rust_contract":
						if crate, ok := literalString(child, "crate"); ok && strings.TrimSpace(crate) != "" {
							ms.hasExplicitCrate = true
						}
					}
				}
			case "service":
				rt, _ := literalString(block, "runtime")
				switch rt {
				case "go":
					hasGoUsage = true
				case "rust":
					hasRustService = true
					ms.hasRustService = true
				}
			}
		}
	}

	for _, source := range sources {
		if source == nil || source.External {
			continue
		}
		if strings.Contains(source.Relative, "/") {
			modDir := pathpkg.Dir(source.Relative)
			loadedDirs[modDir] = true
			scanPackageBlocks(modDir, source.Blocks)
			continue
		}
		for _, block := range source.Blocks {
			switch block.Type {
			case "go_module":
				hasGoUsage = true
				hasExplicitGoModule = true
			case "go_toolchain":
				hasGoUsage = true
				hasExplicitGoToolchain = true
			case "go_target":
				hasGoUsage = true
			case "rust_workspace":
				hasExplicitRustWS = true
			case "application":
				for _, child := range block.Blocks {
					if child.Type == "go_contract" {
						hasGoUsage = true
					}
				}
			case "module":
				if modSource, err := requireLiteralString(block, "source"); err == nil && strings.HasPrefix(modSource, "./") {
					clean := filepath.ToSlash(filepath.Clean(modSource))
					if clean != "." && clean != ".." && !strings.HasPrefix(clean, "../") && !forbiddenWorkspacePath(clean) {
						localModules = append(localModules, clean)
					}
				}
			}
		}
	}

	if root != "" {
		for _, modDir := range localModules {
			if loadedDirs[modDir] {
				continue
			}
			fullDir := filepath.Join(root, filepath.FromSlash(modDir))
			if !pathWithin(root, fullDir) || rejectPathSymlinks(root, fullDir) != nil {
				continue
			}
			pkgFiles, err := scn.SourceFiles(fullDir, false)
			if err != nil {
				continue
			}
			for _, pkgFile := range pkgFiles {
				pkgSrc, diags := scn.Parse(root, pkgFile)
				if len(diags) == 0 && pkgSrc != nil {
					scanPackageBlocks(modDir, pkgSrc.Blocks)
				}
			}
		}
	}

	candidates := map[string]bool{}
	if hasGoUsage && (!hasExplicitGoModule || !hasExplicitGoToolchain) {
		candidates["go.mod"] = true
	}
	if hasRustService && !hasExplicitRustWS {
		candidates["Cargo.toml"] = true
	}
	for modDir, ms := range modulesByDir {
		if ms.hasRustService && !ms.hasExplicitCrate {
			candidates[modDir+"/Cargo.toml"] = true
		}
	}
	if len(candidates) == 0 {
		return []workspaceRevisionInputPath{}, nil
	}

	sorted := make([]string, 0, len(candidates))
	for rel := range candidates {
		sorted = append(sorted, rel)
	}
	sort.Strings(sorted)

	inputs := make([]workspaceRevisionInputPath, 0, len(sorted))
	for _, rel := range sorted {
		full := filepath.Join(root, filepath.FromSlash(rel))
		info, err := observedLstat(full)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
				return nil, fmt.Errorf("%s must be a regular workspace file", rel)
			}
			if err := rejectPathSymlinks(root, full); err != nil {
				return nil, err
			}
			inputs = append(inputs, workspaceRevisionInputPath{relative: rel, implementation: false, present: true})
		} else if errors.Is(err, os.ErrNotExist) {
			inputs = append(inputs, workspaceRevisionInputPath{relative: rel, implementation: false, present: false})
		} else {
			return nil, err
		}
	}
	return inputs, nil
}
