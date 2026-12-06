package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestForbiddenTrackedArtifactRejectsLocalAndVendoredState(t *testing.T) {
	t.Parallel()

	for _, path := range []string{
		".scenery/state.json",
		"examples/app/.scenery/gen/a.go",
		"coverage/out.txt",
		"oracle/report.json",
		"node_modules/pkg/index.js",
		"ui/node_modules/pkg/index.js",
		".env",
		".env.local",
		"apps/web/.env.production",
		".DS_Store",
		"internal/.DS_Store",
		".codex-tmp/file.txt",
	} {
		if !forbiddenTrackedArtifact(path) {
			t.Errorf("forbiddenTrackedArtifact(%q) = false, want true", path)
		}
	}

	for _, allowed := range []string{
		"AGENTS.md",
		"cmd/scenery/main.go",
		"docs/environment.registry.json",
		"internal/envpolicy/scan.go",
	} {
		if forbiddenTrackedArtifact(allowed) {
			t.Errorf("forbiddenTrackedArtifact(%q) = true, want false", allowed)
		}
	}
}

func TestShipScriptRejectsBlanketAndForbiddenPaths(t *testing.T) {
	t.Parallel()

	repoRoot := repoRootForTest(t)
	script := filepath.Join(repoRoot, "scripts", "ship.sh")

	cases := []struct {
		name string
		arg  string
		want string
	}{
		{name: "dot", arg: ".", want: "Refusing blanket path"},
		{name: "all short", arg: "-A", want: "Refusing blanket path"},
		{name: "all long", arg: "--all", want: "Refusing blanket path"},
		{name: "scenery dir", arg: ".scenery/foo", want: "Refusing forbidden artifact path"},
		{name: "node_modules", arg: "ui/node_modules/a.js", want: "Refusing forbidden artifact path"},
		{name: "dotenv", arg: ".env.local", want: "Refusing forbidden artifact path"},
		{name: "ds_store", arg: "internal/.DS_Store", want: "Refusing forbidden artifact path"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command("bash", script, "test commit", tc.arg)
			cmd.Dir = repoRoot
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("ship.sh accepted %q; output: %s", tc.arg, string(out))
			}
			if !strings.Contains(string(out), tc.want) {
				t.Fatalf("ship.sh(%q) output = %q, want substring %q", tc.arg, string(out), tc.want)
			}
		})
	}
}
