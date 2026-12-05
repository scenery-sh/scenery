package validation

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

const autoGoProfileName = "auto:go"

// attachAutoGoSteps synthesizes focused `go test` steps for changed Go package
// files that are not already matched by an explicit profile (automatic or
// manual) or an exemption. It activates only when AppRoot is a Go module root
// (contains go.mod) and never crosses a nested go.mod boundary.
func (p Planner) attachAutoGoSteps(plan *ResolvedPlan, files []string) map[string]string {
	if p.AppRoot == "" || len(files) == 0 {
		return nil
	}
	if !regularFileExists(filepath.Join(p.AppRoot, "go.mod")) {
		return nil
	}

	explicitlyAccounted := map[string]bool{}
	for _, match := range plan.Selection.MatchedProfiles {
		for _, file := range match.MatchedFiles {
			explicitlyAccounted[file] = true
		}
	}
	for _, file := range files {
		if explicitlyAccounted[file] {
			continue
		}
		for _, exemption := range p.Config.Validation.Exemptions {
			if strings.TrimSpace(exemption.Reason) == "" {
				continue
			}
			for _, pattern := range exemption.Paths {
				if globMatches(pattern, file) {
					explicitlyAccounted[file] = true
					break
				}
			}
			if explicitlyAccounted[file] {
				break
			}
		}
	}

	fileToPattern := map[string]string{}
	patterns := map[string]bool{}
	pkgCache := map[string]*listedGoPackage{}
	for _, file := range files {
		if explicitlyAccounted[file] {
			continue
		}
		pattern := findOwningGoPackagePattern(p.AppRoot, file, pkgCache)
		if pattern == "" {
			continue
		}
		fileToPattern[file] = pattern
		patterns[pattern] = true
	}
	if len(patterns) == 0 {
		return nil
	}

	sortedPatterns := make([]string, 0, len(patterns))
	for pattern := range patterns {
		sortedPatterns = append(sortedPatterns, pattern)
	}
	sort.Strings(sortedPatterns)

	stepByPattern := make(map[string]string, len(sortedPatterns))
	for _, pattern := range sortedPatterns {
		stepID := "auto/go/" + pattern
		stepByPattern[pattern] = stepID
		plan.Steps = append(plan.Steps, PlanStep{
			ID:      stepID,
			Name:    "go test " + pattern,
			Kind:    "command",
			Profile: autoGoProfileName,
			Command: []string{"go", "test", pattern},
			CWD:     p.AppRoot,
		})
	}
	if !slices.Contains(plan.Profiles, autoGoProfileName) {
		plan.Profiles = append(plan.Profiles, autoGoProfileName)
	}
	if !slices.Contains(plan.Selection.ResolvedProfiles, autoGoProfileName) {
		plan.Selection.ResolvedProfiles = append(plan.Selection.ResolvedProfiles, autoGoProfileName)
	}

	stepByFile := make(map[string]string, len(fileToPattern))
	for file, pattern := range fileToPattern {
		stepByFile[file] = stepByPattern[pattern]
	}
	return stepByFile
}

type listedGoPackage struct {
	GoFiles      []string `json:"GoFiles"`
	CgoFiles     []string `json:"CgoFiles"`
	TestGoFiles  []string `json:"TestGoFiles"`
	XTestGoFiles []string `json:"XTestGoFiles"`
}

func (pkg *listedGoPackage) hasFiles() bool {
	return pkg != nil && (len(pkg.GoFiles)+len(pkg.CgoFiles)+len(pkg.TestGoFiles)+len(pkg.XTestGoFiles)) > 0
}

func (pkg *listedGoPackage) containsFile(base string) bool {
	if pkg == nil {
		return false
	}
	return slices.Contains(pkg.GoFiles, base) ||
		slices.Contains(pkg.CgoFiles, base) ||
		slices.Contains(pkg.TestGoFiles, base) ||
		slices.Contains(pkg.XTestGoFiles, base)
}

func listGoPackage(appRoot, pattern string, cache map[string]*listedGoPackage) *listedGoPackage {
	if pkg, cached := cache[pattern]; cached {
		return pkg
	}
	cmd := exec.Command("go", "list", "-mod=readonly", "-e", "-json", pattern)
	cmd.Dir = appRoot
	out, err := cmd.Output()
	if err != nil {
		cache[pattern] = nil
		return nil
	}
	var pkg listedGoPackage
	if err := json.Unmarshal(out, &pkg); err != nil {
		cache[pattern] = nil
		return nil
	}
	cache[pattern] = &pkg
	return &pkg
}

func findOwningGoPackagePattern(appRoot, file string, cache map[string]*listedGoPackage) string {
	clean := filepath.ToSlash(filepath.Clean(strings.TrimSpace(file)))
	if clean == "" || clean == "." || strings.HasPrefix(clean, "../") || filepath.IsAbs(clean) {
		return ""
	}
	for segment := range strings.SplitSeq(clean, "/") {
		if segment == "vendor" || segment == "node_modules" || strings.HasPrefix(segment, ".") {
			return ""
		}
	}
	isGo := strings.HasSuffix(clean, ".go")
	isGoAdjacent := isGo ||
		strings.HasSuffix(clean, ".scn") ||
		strings.HasSuffix(clean, ".sql") ||
		strings.Contains("/"+clean, "/testdata/")
	if !isGoAdjacent {
		return ""
	}

	dir := filepath.ToSlash(filepath.Dir(clean))
	// Reject files inside a nested Go module; running `go test` from appRoot
	// would fail across module boundaries.
	if crossesNestedGoMod(appRoot, dir) {
		return ""
	}

	if isGo {
		pattern := "."
		fullDir := appRoot
		if dir != "." {
			pattern = "./" + dir
			fullDir = filepath.Join(appRoot, filepath.FromSlash(dir))
		}
		// Verify via `go list` under the exact active environment (GOFLAGS,
		// CGO_ENABLED, GOOS/GOARCH) that `go test` actually compiles this file.
		pkg := listGoPackage(appRoot, pattern, cache)
		if regularFileExists(filepath.Join(fullDir, filepath.Base(clean))) {
			if !pkg.containsFile(filepath.Base(clean)) {
				return ""
			}
		} else if !pkg.hasFiles() {
			return ""
		}
		return pattern
	}

	if dir == "." {
		return ""
	}

	// For Go-adjacent non-Go files (.scn, .sql, testdata/), walk up to 4 levels
	// (e.g. solar/projects/db/migrations/0001.sql -> solar/projects) stopping
	// before root and targeting the exact owning package that has buildable Go files.
	current := dir
	for range 4 {
		if current == "." || current == "" {
			break
		}
		pattern := "./" + current
		if listGoPackage(appRoot, pattern, cache).hasFiles() {
			return pattern
		}
		parent := filepath.ToSlash(filepath.Dir(current))
		if parent == current {
			break
		}
		current = parent
	}
	return ""
}

func crossesNestedGoMod(appRoot, relDir string) bool {
	current := relDir
	for current != "" && current != "." {
		if regularFileExists(filepath.Join(appRoot, filepath.FromSlash(current), "go.mod")) {
			return true
		}
		parent := filepath.ToSlash(filepath.Dir(current))
		if parent == current {
			break
		}
		current = parent
	}
	return false
}

func regularFileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
