package app

import (
	"fmt"
	"path/filepath"
	"strings"
)

// AssetConfig declares a workspace-relative native data file or directory
// (e.g., ML models, weather packs, geospatial fixtures) packaged into bundles,
// OCI images, and/or cloned into linked worktrees.
type AssetConfig struct {
	Name          string               `json:"name"`
	Source        string               `json:"source"`
	Target        string               `json:"target,omitempty"`
	WorktreeClone bool                 `json:"worktree_clone,omitempty"`
	Bundle        bool                 `json:"bundle,omitempty"`
	Optional      bool                 `json:"optional,omitempty"`
	OCIBuild      *AssetOCIBuildConfig `json:"oci_build,omitempty"`
}

// AssetOCIBuildConfig declares a cross-platform container build stage executed
// by `scenery build --oci` to compile native binaries or libraries (C++, CMake,
// Rust, etc.) for the target Linux platform instead of copying host binaries
// from Source.
type AssetOCIBuildConfig struct {
	Image    string   `json:"image,omitempty"`
	Context  string   `json:"context"`
	Exclude  []string `json:"exclude,omitempty"`
	Commands []string `json:"commands"`
	Output   string   `json:"output,omitempty"`
}

func validateAssetsConfig(assets []AssetConfig) error {
	seenNames := map[string]bool{}
	seenTargets := map[string]bool{}
	for i, asset := range assets {
		name := strings.TrimSpace(asset.Name)
		if name == "" || name != asset.Name {
			return fmt.Errorf("assets[%d].name must be a non-empty trimmed identifier", i)
		}
		if seenNames[name] {
			return fmt.Errorf("assets contains duplicate name %q", name)
		}
		seenNames[name] = true
		src := strings.TrimSpace(asset.Source)
		if src == "" || filepath.IsAbs(src) {
			return fmt.Errorf("assets.%s.source must be a workspace-relative path", name)
		}
		cleanSrc := filepath.Clean(filepath.FromSlash(src))
		if cleanSrc == "." || cleanSrc == ".." || strings.HasPrefix(cleanSrc, ".."+string(filepath.Separator)) {
			return fmt.Errorf("assets.%s.source must stay within the workspace", name)
		}
		target := strings.TrimSpace(asset.Target)
		if target == "" {
			target = filepath.ToSlash(cleanSrc)
		}
		if filepath.IsAbs(target) {
			return fmt.Errorf("assets.%s.target must be a relative path", name)
		}
		cleanTarget := filepath.Clean(filepath.FromSlash(target))
		if cleanTarget == "." || cleanTarget == ".." || strings.HasPrefix(cleanTarget, ".."+string(filepath.Separator)) {
			return fmt.Errorf("assets.%s.target must stay within the assets directory", name)
		}
		slashTarget := filepath.ToSlash(cleanTarget)
		if seenTargets[slashTarget] {
			return fmt.Errorf("assets contains duplicate target path %q", slashTarget)
		}
		seenTargets[slashTarget] = true
		if asset.OCIBuild != nil {
			if err := validateAssetOCIBuild(name, asset.Bundle, asset.OCIBuild); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateAssetOCIBuild(name string, bundle bool, cfg *AssetOCIBuildConfig) error {
	if !bundle {
		return fmt.Errorf("assets.%s.oci_build requires bundle = true", name)
	}
	if img := strings.TrimSpace(cfg.Image); img != "" {
		if strings.ContainsAny(img, " \t\r\n;'\"\\$`|&<>") {
			return fmt.Errorf("assets.%s.oci_build.image %q contains invalid characters", name, img)
		}
	}
	ctxPath := strings.TrimSpace(cfg.Context)
	if ctxPath == "" || filepath.IsAbs(ctxPath) {
		return fmt.Errorf("assets.%s.oci_build.context must be a workspace-relative path", name)
	}
	cleanCtx := filepath.Clean(filepath.FromSlash(ctxPath))
	if cleanCtx == ".." || strings.HasPrefix(cleanCtx, ".."+string(filepath.Separator)) {
		return fmt.Errorf("assets.%s.oci_build.context must stay within the workspace", name)
	}
	for _, ex := range cfg.Exclude {
		trimmed := strings.TrimSpace(ex)
		if trimmed == "" || filepath.IsAbs(trimmed) {
			return fmt.Errorf("assets.%s.oci_build.exclude %q must be a relative path", name, ex)
		}
		cleanEx := filepath.Clean(filepath.FromSlash(trimmed))
		if cleanEx == "." || cleanEx == ".." || strings.HasPrefix(cleanEx, ".."+string(filepath.Separator)) {
			return fmt.Errorf("assets.%s.oci_build.exclude %q must stay within oci_build.context", name, ex)
		}
	}
	if len(cfg.Commands) == 0 {
		return fmt.Errorf("assets.%s.oci_build.commands must declare at least one build command", name)
	}
	for i, cmd := range cfg.Commands {
		if strings.TrimSpace(cmd) == "" || strings.ContainsAny(cmd, "\x00\r\n") {
			return fmt.Errorf("assets.%s.oci_build.commands[%d] must be a non-empty single-line command", name, i)
		}
	}
	if out := strings.TrimSpace(cfg.Output); out != "" {
		if !strings.HasPrefix(out, "/") || strings.ContainsAny(out, " \t\r\n;'\"\\$`|&<>") || strings.Contains(out, "..") {
			return fmt.Errorf("assets.%s.oci_build.output %q must be a clean absolute container path", name, out)
		}
	}
	return nil
}
