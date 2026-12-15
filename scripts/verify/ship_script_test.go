package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestShipScriptPublishesOnlyNamedFiles(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	script := filepath.Join(repoRootForTest(t), "scripts", "ship.sh")
	run := func(wantSuccess bool, name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = root
		cmd.Env = []string{"HOME=" + root, "PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_ALLOW_PROTOCOL=file"}
		out, err := cmd.CombinedOutput()
		if (err == nil) != wantSuccess {
			t.Fatalf("%s %v: %v\n%s", name, args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git := func(args ...string) string {
		t.Helper()
		return run(true, "git", args...)
	}
	git("init", "-b", "main")
	git("config", "user.name", "Ship Test")
	git("config", "user.email", "fixture@example.invalid")
	git("init", "--bare", "-b", "main", "origin.git")
	git("remote", "add", "origin", filepath.Join(root, "origin.git"))
	writeTestAppFile(t, root, "app/other", "base")
	writeTestAppFile(t, root, "app/a", "base")
	writeTestAppFile(t, root, "app/old/file", "obsolete")
	git("add", "app")
	git("commit", "-m", "baseline")
	git("push", "origin", "main")

	writeTestAppFile(t, root, "app/other", "staged")
	git("add", "app/other")
	writeTestAppFile(t, root, "app/other", "unstaged")
	writeTestAppFile(t, root, "app/a", "unrelated")
	writeTestAppFile(t, root, "app/[ab]", "task")
	run(true, "bash", script, "scoped change", "app/[ab]")

	if got := git("--git-dir=origin.git", "diff", "--name-only", "HEAD^", "HEAD"); got != "app/[ab]" {
		t.Fatalf("published paths = %q, want only app/[ab]", got)
	}
	if got := git("show", ":app/other"); got != "staged" {
		t.Fatalf("unrelated index contents = %q", got)
	}
	if got, err := os.ReadFile(filepath.Join(root, "app/other")); err != nil || string(got) != "unstaged" {
		t.Fatalf("unrelated working copy = %q, %v", got, err)
	}
	run(false, "bash", script, "unchanged file", "app/[ab]")
	run(false, "bash", script, "directory", "app")
	git("rm", "app/old/file")
	run(false, "bash", script, "deleted directory", "app/old")
	run(true, "bash", script, "delete one file", "app/old/file")
	if got := git("--git-dir=origin.git", "diff", "--name-status", "HEAD^", "HEAD"); got != "D\tapp/old/file" {
		t.Fatalf("published deletion = %q", got)
	}

	published := git("rev-parse", "HEAD")
	git("commit", "-m", "unpublished work")
	local := git("rev-parse", "HEAD")
	run(false, "bash", script, "another task", "app/a")
	if git("rev-parse", "HEAD") != local || git("--git-dir=origin.git", "rev-parse", "HEAD") != published {
		t.Fatal("shipping over an unpublished commit advanced a branch")
	}
}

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
