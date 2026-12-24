package validation

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

const autoRustProfileName = "auto:rust"

type rustPackage struct {
	workspace string // App-relative workspace manifest, including for virtual roots.
	name      string
}

func (p Planner) attachAutoRustSteps(ctx context.Context, plan *ResolvedPlan, files []string) map[string]string {
	if p.AppRoot == "" {
		return nil
	}
	manifests := map[string]string{}
	for _, file := range files {
		if manifest := rustManifest(p.AppRoot, file); manifest != "" {
			manifests[file] = manifest
		}
	}
	if len(manifests) == 0 {
		return nil
	}
	root, err := filepath.EvalSymlinks(p.AppRoot)
	if err != nil {
		return nil
	}
	packages := map[string]rustPackage{}
	whole := map[string]bool{}
	for file, manifest := range manifests {
		if _, seen := packages[manifest]; !seen {
			packages[manifest] = rustPackage{}
			maps.Copy(packages, rustPackages(ctx, root, manifest))
		}
		if packages[manifest].workspace == manifest && (file == manifest || filepath.Base(file) == "Cargo.lock") {
			whole[manifest] = true
		}
	}
	steps := map[string]string{}
	selected := map[string]bool{}
	for file, manifest := range manifests {
		pkg := packages[manifest]
		if pkg.workspace == "" || (filepath.Base(file) == "Cargo.lock" && manifest != pkg.workspace) {
			continue
		}
		if pkg.name == "" && file != manifest && filepath.Base(file) != "Cargo.lock" {
			continue
		}
		if whole[pkg.workspace] {
			manifest = pkg.workspace
		}
		selected[manifest] = true
		steps[file] = "auto/rust/" + manifest
	}
	for _, manifest := range slices.Sorted(maps.Keys(selected)) {
		pkg := packages[manifest]
		args := []string{"cargo", "test", "--locked", "--manifest-path", manifest, "--message-format=json-render-diagnostics"}
		if whole[manifest] {
			args = append(args, "--workspace")
		} else {
			args = append(args, "--package", pkg.name)
		}
		plan.Steps = append(plan.Steps, PlanStep{
			ID: "auto/rust/" + manifest, Name: strings.Join(args, " "), Kind: "command",
			Profile: autoRustProfileName, Command: args, CWD: root,
			rustWorkspace: filepath.Dir(filepath.Join(root, pkg.workspace)),
		})
	}
	return steps
}

// Cargo, not an enclosing directory, establishes membership. A dry run
// must not resolve dependencies, download crates or create a missing lock.
func rustPackages(ctx context.Context, root, manifest string) map[string]rustPackage {
	cmd := exec.CommandContext(ctx, "cargo", "metadata", "--format-version=1", "--locked", "--offline", "--no-deps", "--manifest-path", manifest)
	cmd.Dir = root
	out, err := cmd.Output()
	var metadata struct {
		WorkspaceRoot string `json:"workspace_root"`
		Packages      []struct {
			Name         string `json:"name"`
			ManifestPath string `json:"manifest_path"`
		} `json:"packages"`
	}
	if err != nil || json.Unmarshal(out, &metadata) != nil || len(metadata.Packages) == 0 {
		return nil
	}
	local := func(path string) string {
		rel, err := filepath.Rel(root, path)
		if err != nil || !filepath.IsLocal(rel) {
			return ""
		}
		canonical, err := filepath.EvalSymlinks(path)
		if err != nil || canonical != path {
			return ""
		}
		return filepath.ToSlash(rel)
	}
	workspace := local(filepath.Join(metadata.WorkspaceRoot, "Cargo.toml"))
	if workspace == "" || !regularRustFile(filepath.Join(metadata.WorkspaceRoot, "Cargo.lock")) {
		return nil
	}
	packages := map[string]rustPackage{workspace: {workspace: workspace}}
	for _, pkg := range metadata.Packages {
		member := local(pkg.ManifestPath)
		if member == "" {
			return nil
		}
		packages[member] = rustPackage{workspace: workspace, name: pkg.Name}
	}
	return packages
}

func regularRustFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

func rustManifest(root, file string) string {
	if !strings.HasSuffix(file, ".rs") && filepath.Base(file) != "Cargo.toml" && filepath.Base(file) != "Cargo.lock" {
		return ""
	}
	if !filepath.IsLocal(file) || filepath.ToSlash(filepath.Clean(file)) != file {
		return ""
	}
	dir := "."
	manifest := ""
	for segment := range strings.SplitSeq(file, "/") {
		if segment == "vendor" || segment == "node_modules" || segment == "target" || strings.HasPrefix(segment, ".") {
			return ""
		}
		candidate := filepath.Join(dir, "Cargo.toml")
		if info, err := os.Lstat(filepath.Join(root, candidate)); err == nil {
			if !info.Mode().IsRegular() {
				return ""
			}
			manifest = filepath.ToSlash(candidate)
		} else if !os.IsNotExist(err) {
			return ""
		}
		dir = filepath.Join(dir, segment)
		info, err := os.Lstat(filepath.Join(root, dir))
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return ""
		}
	}
	if !regularRustFile(filepath.Join(root, file)) {
		return ""
	}
	if (filepath.Base(file) == "Cargo.lock" || filepath.Base(file) == "Cargo.toml") && filepath.Dir(file) != filepath.Dir(manifest) {
		return ""
	}
	return manifest
}

// A passing default-feature test need not compile every .rs file. Only accept
// inputs of this invocation's Cargo artifacts, including fresh cache hits.
// rustc emits a separate empty make rule for each dependency in the .d file.
func rustCompilerInputs(step PlanStep, output []byte) map[string]bool {
	inputs := map[string]bool{}
	add := func(path string) {
		if !filepath.IsAbs(path) {
			path = filepath.Join(step.rustWorkspace, path)
		}
		if rel, err := filepath.Rel(step.CWD, path); err == nil && filepath.IsLocal(rel) {
			inputs[filepath.ToSlash(rel)] = true
		}
	}
	for line := range bytes.Lines(output) {
		var msg struct {
			Reason string `json:"reason"`
			Target struct {
				Source string `json:"src_path"`
			} `json:"target"`
			Filenames []string `json:"filenames"`
		}
		if json.Unmarshal(line, &msg) != nil {
			continue
		}
		if msg.Reason == "build-finished" {
			break
		}
		if msg.Reason != "compiler-artifact" || msg.Target.Source == "" {
			continue
		}
		rel, err := filepath.Rel(step.CWD, msg.Target.Source)
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		add(msg.Target.Source)
		for _, file := range msg.Filenames {
			stem := strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))
			if strings.HasPrefix(filepath.Ext(file), ".r") {
				stem = strings.TrimPrefix(stem, "lib")
			}
			depfile := filepath.Join(filepath.Dir(file), stem+".d")
			if !regularRustFile(depfile) {
				continue
			}
			data, err := os.ReadFile(depfile)
			if err != nil {
				continue
			}
			for rule := range strings.Lines(string(data)) {
				if path, ok := strings.CutSuffix(strings.TrimSuffix(rule, "\n"), ".rs:"); ok {
					add(strings.ReplaceAll(path, `\ `, " ") + ".rs")
				}
			}
			break
		}
	}
	return inputs
}
