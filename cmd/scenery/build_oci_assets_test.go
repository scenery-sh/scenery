package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appcfg "scenery.sh/internal/app"
)

func TestOCINativeAssetBuildStagesAndContextExport(t *testing.T) {
	// 1. Config validation checks for oci_build.
	badCases := []string{
		`{"name":"demo","envs":{"local":{"default":true,"port":4920}},"assets":[{"name":"native","source":"bin","bundle":false,"oci_build":{"context":"native","commands":["make"]}}]}`,
		`{"name":"demo","envs":{"local":{"default":true,"port":4920}},"assets":[{"name":"native","source":"bin","bundle":true,"oci_build":{"context":"../escape","commands":["make"]}}]}`,
		`{"name":"demo","envs":{"local":{"default":true,"port":4920}},"assets":[{"name":"native","source":"bin","bundle":true,"oci_build":{"context":"native","commands":[]}}]}`,
		`{"name":"demo","envs":{"local":{"default":true,"port":4920}},"assets":[{"name":"native","source":"bin","bundle":true,"oci_build":{"context":"native","commands":["make"],"output":"relative/out"}}]}`,
	}
	for i, raw := range badCases {
		if _, err := appcfg.ParseConfig(t.TempDir(), []byte(raw)); err == nil {
			t.Fatalf("case %d: expected validation error", i)
		}
	}

	// 2. Collect static + oci_build assets (host source for oci_build does not need to exist!).
	appRoot := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		full := filepath.Join(appRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("assets/brand/logo.svg", "<svg/>")
	write("house/native/CMakeLists.txt", "cmake_minimum_required(VERSION 3.20)\n")
	write("house/native/src/main.cpp", "int main() { return 0; }\n")
	write("house/native/build/darwin_binary", "mach-o-ignored")

	cfg, err := appcfg.ParseConfig(appRoot, []byte(`{
  "name": "demo",
  "envs": {"local": {"default": true, "port": 4920}},
  "assets": [
    {"name": "brand", "source": "assets/brand", "bundle": true},
    {
      "name": "house-native",
      "source": "house/native/build/bin",
      "target": "house/native/build/bin",
      "bundle": true,
      "oci_build": {
        "image": "debian:bookworm-slim",
        "context": "house/native",
        "exclude": ["build"],
        "commands": [
          "cmake -S . -B /tmp/build && cmake --build /tmp/build -j",
          "mkdir -p /out && cp /tmp/build/bin/* /out/"
        ],
        "output": "/out"
      }
    }
  ]
}`))
	if err != nil {
		t.Fatalf("ParseConfig failed: %v", err)
	}

	manifestAssets, ociAssets, err := collectOCIWorkerAssets(appRoot, cfg)
	if err != nil {
		t.Fatalf("collectOCIWorkerAssets failed: %v", err)
	}
	if len(manifestAssets) != 2 || len(ociAssets) != 1 {
		t.Fatalf("unexpected asset split: manifest=%+v oci=%+v", manifestAssets, ociAssets)
	}

	bundle := workerBundle{
		Version:          1,
		ContractRevision: "sha256:test",
		Assets:           manifestAssets,
	}
	contextDir := filepath.Join(t.TempDir(), "oci-ctx")
	if err := writeOCIContext(bundle, nil, nil, nil, nil, contextDir, ociPlatforms["linux/amd64"], ociAssets...); err != nil {
		t.Fatalf("writeOCIContext failed: %v", err)
	}

	// Static brand asset copied into bundle/assets/assets/brand/logo.svg.
	if _, err := os.Stat(filepath.Join(contextDir, "bundle", "assets", "assets", "brand", "logo.svg")); err != nil {
		t.Fatalf("missing static brand asset in bundle: %v", err)
	}
	// OCI build context exported cleanly without excluded build/ directory.
	if _, err := os.Stat(filepath.Join(contextDir, "oci-assets", "house-native", "CMakeLists.txt")); err != nil {
		t.Fatalf("missing exported CMakeLists.txt: %v", err)
	}
	if _, err := os.Stat(filepath.Join(contextDir, "oci-assets", "house-native", "build")); !os.IsNotExist(err) {
		t.Fatalf("excluded build/ directory should not be exported")
	}

	// Dockerfile includes dedicated builder stage and copies output to /app/assets/...
	dockerfileBytes, err := os.ReadFile(filepath.Join(contextDir, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	dockerfile := string(dockerfileBytes)
	for _, want := range []string{
		"FROM debian:bookworm-slim AS asset-house-native\n",
		"COPY oci-assets/house-native/ /src/\n",
		"RUN cmake -S . -B /tmp/build && cmake --build /tmp/build -j\n",
		"COPY --from=asset-house-native /out/ /app/assets/house/native/build/bin/\n",
	} {
		if !strings.Contains(dockerfile, want) {
			t.Fatalf("Dockerfile missing %q:\n%s", want, dockerfile)
		}
	}

	// manifest.json lists both assets with clean targets.
	manifestBytes, err := os.ReadFile(filepath.Join(contextDir, "bundle", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Assets []struct {
			Name   string `json:"name"`
			Target string `json:"target"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(manifestBytes, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Assets) != 2 {
		t.Fatalf("expected 2 assets in manifest.json, got %+v", decoded.Assets)
	}
}
