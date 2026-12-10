package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"scenery.sh/internal/compiler"
	"scenery.sh/internal/scn"
)

func TestNewScaffoldsDefaultGoApp(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "demo")
	var out bytes.Buffer
	if err := runNew(context.Background(), &out, []string{"demo", "--dir", dir, "-o", "json"}); err != nil {
		t.Fatalf("runNew: %v\n%s", err, out.String())
	}
	var envelope struct {
		OK   bool            `json:"ok"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &envelope); err != nil || !envelope.OK {
		t.Fatalf("envelope ok=%t err=%v: %s", envelope.OK, err, out.String())
	}
	var payload any
	if err := json.Unmarshal(envelope.Data, &payload); err != nil {
		t.Fatal(err)
	}
	if diagnostics := validateHarnessJSONSchemaFile(filepath.Join(repoRootForTest(t), "docs", "schemas", "scenery.new.result.schema.json"), payload); len(diagnostics) != 0 {
		t.Fatalf("payload violates schema: %v", diagnostics)
	}
	var result newAppResult
	if err := json.Unmarshal(envelope.Data, &result); err != nil {
		t.Fatal(err)
	}
	if result.Runtime != "go" || result.Frontend != "none" || result.DB || result.Auth || !result.CheckOK ||
		!slices.Contains(result.CreatedFiles, "hello/service.go") || !slices.Contains(result.GeneratedRoots, "hello/scenerycontract") {
		t.Fatalf("unexpected result: %+v", result)
	}
	goMod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil || !bytes.Contains(goMod, []byte("module example.com/demo\n")) || !bytes.Contains(goMod, []byte("require scenery.sh ")) {
		t.Fatalf("go.mod = %s (%v)", goMod, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "hello/scenerycontract")); err != nil {
		t.Fatalf("contracts were not generated: %v", err)
	}
}

// Every runtime compiles with a different flag combination; contract
// generation is covered once above to keep this matrix fast.
func TestNewScaffoldsEveryRuntimeAndFeature(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		runtime string
		flags   []string
		starter []string
	}{
		{"go", nil, []string{"go.mod", "hello/service.go", "hello/service_test.go"}},
		{"rust", []string{"--db"}, []string{"Cargo.toml", "hello/Cargo.toml", "hello/src/lib.rs"}},
		{"ts", []string{"--auth", "--frontend", "vite"}, []string{"package.json", "hello/service.ts", "hello/service.test.ts"}},
		{"js", []string{"--db", "--auth"}, []string{"package.json", "hello/service.js", "hello/service.test.js"}},
		{"python", []string{"--db", "--auth", "--frontend", "vite"}, []string{"hello/service.py", "hello/test_service.py"}},
	} {
		t.Run(test.runtime, func(t *testing.T) {
			t.Parallel()
			opts, err := parseNewArgs(append([]string{"shop", "--runtime", test.runtime}, test.flags...))
			if err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			_, created, err := writeNewApp(root, opts)
			if err != nil {
				t.Fatal(err)
			}
			expected := append([]string{".gitignore", ".scenery.json", "app.scn", "hello/package.scn"}, test.starter...)
			if opts.frontend == "vite" {
				expected = append(expected, "web/package.json", "web/index.html", "web/src/main.ts")
				mainTS, err := os.ReadFile(filepath.Join(root, "web/src/main.ts"))
				if err != nil || !bytes.Contains(mainTS, []byte("url(window.location.origin)")) {
					t.Errorf("web/src/main.ts must wrap baseUrl with url(...): %s (%v)", mainTS, err)
				}
			}
			for _, path := range expected {
				if !slices.Contains(created, path) {
					t.Errorf("missing %s in %v", path, created)
				}
			}
			if slices.Contains(created, "app.lock.scn") != opts.db {
				t.Errorf("app.lock.scn created = %t, want %t", !opts.db, opts.db)
			}
			if formatted, err := scn.FormatPaths(root, []string{"app.scn", "hello/package.scn"}, true); err != nil {
				t.Errorf("scaffolded .scn is not canonical (%v): %v", formatted.Changed, err)
			}
			compiled, err := compiler.Compile(root)
			if err != nil || !compiled.Valid() {
				t.Fatalf("compile = %+v, %v", compiled.Diagnostics, err)
			}
			kinds := map[string]bool{}
			for _, resource := range compiled.Manifest.Resources {
				kinds[resource.Kind] = true
			}
			if kinds["scenery.data-source"] != opts.db || kinds["scenery.authentication"] != opts.auth || kinds["scenery.typescript-client"] != (opts.frontend == "vite") {
				t.Errorf("declared kinds do not follow the flags %v", test.flags)
			}
			roots, err := compiler.ManagedGeneratedRoots(compiled)
			if err != nil {
				t.Fatal(err)
			}
			gitignore, err := os.ReadFile(filepath.Join(root, ".gitignore"))
			if err != nil {
				t.Fatal(err)
			}
			for _, generated := range roots {
				if !bytes.Contains(gitignore, []byte("/"+generated+"/\n")) {
					t.Errorf(".gitignore does not cover generated root %s:\n%s", generated, gitignore)
				}
			}
		})
	}
}

func TestNewRejectsInvalidInputAndOccupiedTargets(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{}, {"a", "b"}, {"Demo"}, {"../demo"}, {"app"}, {"std"}, {"scenery_demo"}, {"node_modules"},
		{"type"}, {"main"}, {"demo", "--runtime", "java"}, {"demo", "--frontend", "react"},
		{"demo", "--dir", ""}, {"demo", "--unknown"}, {"class", "--runtime", "python"},
	} {
		if _, err := parseNewArgs(args); cliExitCode(err) != 2 {
			t.Errorf("args %q: expected usage error, got %v", args, err)
		}
	}
	if _, err := parseNewArgs([]string{"main", "--runtime", "ts"}); err != nil {
		t.Errorf("TypeScript app main: %v", err)
	}

	root := t.TempDir()
	occupied := filepath.Join(root, "occupied")
	if err := os.MkdirAll(occupied, 0o755); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(occupied, "keep.txt")
	file := filepath.Join(root, "file")
	for _, path := range []string{keep, file} {
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{occupied, file} {
		if err := runNew(context.Background(), &bytes.Buffer{}, []string{"demo", "--dir", dir}); cliExitCode(err) != 3 {
			t.Errorf("target %s: expected failed_precondition, got %v", dir, err)
		}
	}
	if data, err := os.ReadFile(keep); err != nil || string(data) != "x" {
		t.Fatalf("existing content changed: %q, %v", data, err)
	}

	// A failed scaffold removes every directory the command created.
	nested := filepath.Join(root, "created", "nested", "demo")
	target, rollback, err := prepareNewTarget(nested)
	if err != nil || filepath.Base(target) != "demo" {
		t.Fatalf("prepare = %q, %v", target, err)
	}
	if err := os.WriteFile(filepath.Join(target, "app.scn"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	rollback()
	if _, err := os.Lstat(filepath.Join(root, "created")); !os.IsNotExist(err) {
		t.Fatalf("rollback left created directories: %v", err)
	}

	// Non-directory and dangling-symlink parents classify as failed_precondition.
	dangling := filepath.Join(root, "dangling")
	if err := os.Symlink(filepath.Join(root, "missing-target"), dangling); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{filepath.Join(file, "demo"), filepath.Join(dangling, "demo")} {
		if _, _, err := prepareNewTarget(bad); cliExitCode(err) != 3 {
			t.Errorf("prepareNewTarget(%q): expected exit 3 (failed_precondition), got exit %d (%v)", bad, cliExitCode(err), err)
		}
	}
	if os.Geteuid() != 0 {
		readonly := filepath.Join(root, "readonly")
		if err := os.MkdirAll(readonly, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(readonly, 0o755) })
		if _, _, err := prepareNewTarget(filepath.Join(readonly, "demo")); cliExitCode(err) != 5 {
			t.Errorf("readonly parent: expected exit 5 (permission_denied), got exit %d (%v)", cliExitCode(err), err)
		}
		if err := runNew(context.Background(), &bytes.Buffer{}, []string{"demo", "--dir", readonly}); cliExitCode(err) != 5 {
			t.Errorf("existing empty readonly dir: expected exit 5 (permission_denied), got exit %d (%v)", cliExitCode(err), err)
		}
	}
}

func TestNewNextStepsByRuntimeAndVersion(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, devVersion := range []string{"dev", "v0.3.7-0.20261210194520-a5af1afcbc2d", "v0.3.7-0.20261210194520-a5af1afcbc2d+dirty", "v0.4.0+dirty"} {
		if got := newAppFrameworkModuleVersion(devVersion); got != "v0.0.0" {
			t.Errorf("newAppFrameworkModuleVersion(%q) = %q, want v0.0.0", devVersion, got)
		}
		goDev := newAppNextSteps(root, newAppOptions{runtime: "go", frontend: "none"}, "hello", devVersion)
		if !slices.Contains(goDev, "scenery framework use --source <scenery-checkout>") || slices.Contains(goDev, "scenery framework use") {
			t.Errorf("dev Go next steps (%q) = %v", devVersion, goDev)
		}
	}
	goRelease := newAppNextSteps(root, newAppOptions{runtime: "go", frontend: "none"}, "hello", "v0.4.0")
	if !slices.Contains(goRelease, "go mod tidy") || slices.ContainsFunc(goRelease, func(step string) bool { return strings.HasPrefix(step, "scenery framework use") }) {
		t.Errorf("release Go next steps = %v", goRelease)
	}
	rustSteps := newAppNextSteps(root, newAppOptions{runtime: "rust", frontend: "none"}, "hello", "v0.4.0")
	lockIdx := slices.Index(rustSteps, "cargo +1.99.1 generate-lockfile")
	checkIdx := slices.Index(rustSteps, "scenery check")
	if lockIdx < 0 || checkIdx < 0 || lockIdx >= checkIdx {
		t.Errorf("rust next steps must generate Cargo.lock before scenery check: %v", rustSteps)
	}
}

func TestNewAppConfigPinsReleaseFrameworkVersion(t *testing.T) {
	t.Parallel()
	opts := newAppOptions{name: "demo", runtime: "go", frontend: "none"}
	for version, want := range map[string]string{
		"v0.4.0":                               "v0.4.0",
		"dev":                                  "",
		"v0.3.7-0.20261210194520-a5af1afcbc2d": "",
		"v0.4.0+dirty":                         "",
	} {
		var config struct {
			FrameworkVersion *string `json:"framework_version"`
		}
		if err := json.Unmarshal([]byte(newAppConfig(opts, version)), &config); err != nil {
			t.Fatal(err)
		}
		got := ""
		if config.FrameworkVersion != nil {
			got = *config.FrameworkVersion
			if got == "" {
				t.Errorf("framework_version for %q must be omitted, not empty", version)
			}
		}
		if got != want {
			t.Errorf("newAppConfig(%q) framework_version = %q, want %q", version, got, want)
		}
	}
}
