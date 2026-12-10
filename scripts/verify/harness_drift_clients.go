package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"scenery.sh/internal/generate"
)

const tsClientDescriptorFileName = "scenery.typescript-client-generated.json"

type committedTSClientTarget struct {
	appRoot        string
	appRel         string
	descriptorPath string
	selector       string
}

// appendCommittedTypeScriptClientDiagnostics verifies every committed
// generated TypeScript client in the repository matches its current .scn graph
// and generator output.
func appendCommittedTypeScriptClientDiagnostics(repoRoot string, diagnostics []checkDiagnostic) []checkDiagnostic {
	targets, scanDiags := discoverCommittedTypeScriptClientTargets(repoRoot)
	diagnostics = append(diagnostics, scanDiags...)
	for _, target := range targets {
		res, err := generate.GenerateTypeScriptClients(target.appRoot, target.selector, true)
		if err != nil {
			diagnostics = append(diagnostics, checkDiagnostic{
				Stage:           "contract drift checks",
				Severity:        "error",
				File:            filepath.ToSlash(target.descriptorPath),
				Message:         fmt.Sprintf("committed TypeScript client %s in %s is stale: %v", target.selector, target.appRel, err),
				SuggestedAction: fmt.Sprintf("Run `go run ./scripts/verify --fix-fixtures --summary --write` (or `go run ./cmd/scenery generate --target %s --app-root %s -o json`).", target.selector, target.appRel),
			})
			continue
		}
		if len(res.Changed) > 0 {
			diagnostics = append(diagnostics, checkDiagnostic{
				Stage:           "contract drift checks",
				Severity:        "error",
				File:            filepath.ToSlash(target.descriptorPath),
				Message:         fmt.Sprintf("committed TypeScript client %s in %s has stale files: %s", target.selector, target.appRel, strings.Join(res.Changed, ", ")),
				SuggestedAction: fmt.Sprintf("Run `go run ./scripts/verify --fix-fixtures --summary --write` (or `go run ./cmd/scenery generate --target %s --app-root %s -o json`).", target.selector, target.appRel),
			})
		}
	}
	return diagnostics
}

var regenerateCommittedTSClient = generate.GenerateTypeScriptClients

// fixCommittedTypeScriptClientFixtures regenerates every committed TypeScript
// client target discovered in the repository before verification runs.
func fixCommittedTypeScriptClientFixtures(repoRoot string) ([]string, error) {
	targets, scanDiags := discoverCommittedTypeScriptClientTargets(repoRoot)
	if len(scanDiags) > 0 {
		return nil, fmt.Errorf("discover committed TypeScript client fixtures: %s", scanDiags[0].Message)
	}
	var changed []string
	for _, target := range targets {
		res, err := regenerateCommittedTSClient(target.appRoot, target.selector, false)
		if err != nil {
			return nil, fmt.Errorf("regenerate committed TypeScript client %s in %s: %w", target.selector, target.appRel, err)
		}
		for _, rel := range res.Changed {
			changed = append(changed, filepath.ToSlash(filepath.Join(target.appRel, rel)))
		}
	}
	sort.Strings(changed)
	return changed, nil
}

func discoverCommittedTypeScriptClientTargets(repoRoot string) ([]committedTSClientTarget, []checkDiagnostic) {
	var targets []committedTSClientTarget
	var diagnostics []checkDiagnostic
	seen := map[string]bool{}

	err := filepath.WalkDir(repoRoot, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		rel, relErr := filepath.Rel(repoRoot, path)
		if relErr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if entry.IsDir() {
			base := entry.Name()
			if base == ".git" || base == ".scenery" || base == "node_modules" || base == "target" || (rel != "." && architectureSkipDir(rel)) {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Name() != tsClientDescriptorFileName {
			return nil
		}
		appRoot := findEnclosingSceneryAppRoot(repoRoot, filepath.Dir(path))
		if appRoot == "" {
			return nil
		}
		selector, parseErr := readTypeScriptClientSelector(path)
		if parseErr != nil {
			diagnostics = append(diagnostics, checkDiagnostic{
				Stage:           "contract drift checks",
				Severity:        "error",
				File:            filepath.ToSlash(path),
				Message:         "invalid TypeScript client descriptor: " + parseErr.Error(),
				SuggestedAction: "Regenerate the committed TypeScript client with `scenery generate`.",
			})
			return nil
		}
		appRel, err := filepath.Rel(repoRoot, appRoot)
		if err != nil {
			appRel = appRoot
		}
		appRel = filepath.ToSlash(appRel)
		key := appRel + "::" + selector
		if seen[key] {
			return nil
		}
		seen[key] = true
		targets = append(targets, committedTSClientTarget{
			appRoot:        appRoot,
			appRel:         appRel,
			descriptorPath: path,
			selector:       selector,
		})
		return nil
	})
	if err != nil {
		diagnostics = append(diagnostics, checkDiagnostic{
			Stage:           "contract drift checks",
			Severity:        "error",
			Message:         "committed TypeScript client scan failed: " + err.Error(),
			SuggestedAction: "Inspect repository permissions and rerun `go run ./scripts/verify`.",
		})
	}
	sort.Slice(targets, func(i, j int) bool {
		if targets[i].appRel != targets[j].appRel {
			return targets[i].appRel < targets[j].appRel
		}
		return targets[i].selector < targets[j].selector
	})
	return targets, diagnostics
}

func findEnclosingSceneryAppRoot(repoRoot, startDir string) string {
	cleanRoot := filepath.Clean(repoRoot)
	dir := filepath.Clean(startDir)
	for {
		if _, err := os.Stat(filepath.Join(dir, ".scenery.json")); err == nil {
			return dir
		}
		if _, err := os.Stat(filepath.Join(dir, "app.scn")); err == nil {
			return dir
		}
		if dir == cleanRoot {
			return ""
		}
		parent := filepath.Dir(dir)
		if parent == dir || !strings.HasPrefix(parent, cleanRoot) {
			return ""
		}
		dir = parent
	}
}

func readTypeScriptClientSelector(descriptorPath string) (string, error) {
	data, err := os.ReadFile(descriptorPath)
	if err != nil {
		return "", err
	}
	var payload struct {
		Target string `json:"target"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return "", err
	}
	const prefix = "app/typescript_client/"
	if !strings.HasPrefix(payload.Target, prefix) || len(payload.Target) == len(prefix) {
		return "", fmt.Errorf("unexpected target %q", payload.Target)
	}
	return "typescript_client." + strings.TrimPrefix(payload.Target, prefix), nil
}
