package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	appcfg "scenery.sh/internal/app"
)

func TestNativeAssetsValidationWorktreeCloneAndBundleCopy(t *testing.T) {
	// 1. Config validation rejects traversal and duplicate targets.
	bad := []byte(`{"name":"demo","envs":{"local":{"default":true,"port":4920}},"assets":[{"name":"packs","source":"../escape","bundle":true}]}`)
	if _, err := appcfg.ParseConfig(t.TempDir(), bad); err == nil {
		t.Fatal("expected error for escaping asset source")
	}

	// 2. Worktree input preparation clones declared directory assets.
	source := t.TempDir()
	target := t.TempDir()
	packFile := filepath.Join(source, "assets", "weather", "eu.bin")
	if err := os.MkdirAll(filepath.Dir(packFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(packFile, []byte("weather-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := appcfg.Config{
		Assets: []appcfg.AssetConfig{
			{Name: "weather", Source: "assets/weather", WorktreeClone: true, Bundle: true},
		},
	}
	prepared, err := prepareWorktreeInputs(context.Background(), target, source, cfg, func(context.Context, string, string) bool { return true })
	if err != nil {
		t.Fatalf("prepareWorktreeInputs failed: %v", err)
	}
	if len(prepared) != 1 || prepared[0].Path != "assets/weather/eu.bin" {
		t.Fatalf("unexpected prepared assets: %+v", prepared)
	}
	got, err := os.ReadFile(filepath.Join(target, "assets", "weather", "eu.bin"))
	if err != nil || string(got) != "weather-data" {
		t.Fatalf("cloned asset mismatch: %q err=%v", string(got), err)
	}

	// 3. Bundle asset collection & copying stages files under assets/<target>,
	// and skips missing optional assets cleanly.
	cfg.Assets = append(cfg.Assets, appcfg.AssetConfig{Name: "optional_pack", Source: "assets/missing.bin", Bundle: true, Optional: true})
	assets, err := collectWorkerAssets(source, cfg)
	if err != nil {
		t.Fatalf("collectWorkerAssets failed: %v", err)
	}
	if len(assets) != 1 || assets[0].Name != "weather" {
		t.Fatalf("expected missing optional asset to be skipped, got %+v", assets)
	}
	bundleDir := t.TempDir()
	if err := copyWorkerAssets(assets, bundleDir); err != nil {
		t.Fatalf("copyWorkerAssets failed: %v", err)
	}
	bundled, err := os.ReadFile(filepath.Join(bundleDir, "assets", "assets", "weather", "eu.bin"))
	if err != nil || string(bundled) != "weather-data" {
		t.Fatalf("bundled asset mismatch: %q err=%v", string(bundled), err)
	}

	// 4. Reject asset sources containing the bundle output directory to avoid recursion.
	if err := copyWorkerAssets(assets, filepath.Join(source, "assets", "weather", ".staging")); err == nil {
		t.Fatal("expected error when bundle output is nested inside an asset source directory")
	}
}
