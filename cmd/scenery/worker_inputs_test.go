package main

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The Rust Host scans the same tree and must select the same files, or its
// source digest differs from the CLI's and it refuses the CLI's plan. Its
// `dev_inputs` tests run the cases of this fixture too.
func TestWorkerInputScopeMatchesTheHostFixture(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "worker-input-scope.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name      string            `json:"name"`
		Generated []string          `json:"generated"`
		Files     map[string]string `json:"files"`
		Inputs    []string          `json:"inputs"`
	}
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("fixture has no cases")
	}
	for _, test := range cases {
		root := t.TempDir()
		for name, content := range test.Files {
			path := filepath.Join(root, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		scope := &workerInputScope{root: root, generated: test.Generated}
		inputs, err := scope.capture()
		if err != nil {
			t.Fatalf("%s: %v", test.Name, err)
		}
		if got := slices.Sorted(maps.Keys(inputs)); !slices.Equal(got, test.Inputs) {
			t.Errorf("%s: inputs = %q, want %q", test.Name, got, test.Inputs)
		}
	}
}

func TestWorkerInputScopeAddExplicitTracksIgnoredBundledFilesOnlyWhenSafe(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{
		"svc/index.ts":                        "import './dist/vendor.ts';",
		"svc/dist/vendor.ts":                  "export const v = 1;",
		"node_modules/.store/linked/index.js": "module.exports = 'linked';",
		"node_modules/pkg/index.js":           "export const p = 2;",
		"svc/scenerycontract/main.ts":         "export {}",
		".scenery/secret.txt":                 "no",
		".env.local":                          "SECRET=1",
	} {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "node_modules", "linked"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../.store/linked/index.js", filepath.Join(root, "node_modules", "linked", "index.js")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../index.ts", filepath.Join(root, "svc", "dist", "escape.ts")); err != nil {
		t.Fatal(err)
	}
	scope := &workerInputScope{root: root}
	inputs, err := scope.capture()
	if err != nil {
		t.Fatal(err)
	}
	if err := scope.addExplicit(inputs, []string{
		"svc/dist/vendor.ts",
		"svc/dist/escape.ts",
		"node_modules/linked/index.js",
		"node_modules/pkg/index.js",
		"svc/scenerycontract/main.ts",
		".scenery/secret.txt",
		".env.local",
		"../outside.ts",
	}); err != nil {
		t.Fatal(err)
	}
	want := []string{"node_modules/linked/index.js", "node_modules/pkg/index.js", "svc/dist/vendor.ts", "svc/index.ts"}
	if got := slices.Sorted(maps.Keys(inputs)); !slices.Equal(got, want) {
		t.Fatalf("inputs = %q, want %q", got, want)
	}
}

func TestWorkerInputScopeRootsFiltersUnrelatedDirectories(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{
		"app.scn":                "app test",
		"go.mod":                 "module example.test/app\n",
		"solar/service.go":       "package solar",
		"solar/sub/helper.go":    "package sub",
		"apps/api/handler.go":    "package api",
		"apps/README.md":         "outside nested root",
		"apps/web/src/index.tsx": "export {}",
		"docs/guide.md":          "# docs",
		"research/large.bin":     "big",
	} {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	roots := normalizeWorkerScopeRoots([]string{".", "solar/sub", "solar", "apps/api", "apps/api"})
	if wantRoots := []string{"apps/api", "solar"}; !slices.Equal(roots, wantRoots) {
		t.Fatalf("roots = %q, want %q", roots, wantRoots)
	}
	scope := &workerInputScope{root: root, roots: roots}
	inputs, err := scope.capture()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"app.scn", "apps/api/handler.go", "go.mod", "solar/service.go", "solar/sub/helper.go"}
	if got := slices.Sorted(maps.Keys(inputs)); !slices.Equal(got, want) {
		t.Fatalf("inputs = %q, want %q", got, want)
	}
}

func TestWorkerInputScanPrunesGeneratedRootsAtAnyStartingDepth(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{"pkg/gen/sub/a.go", "pkg/generator/b.go"} {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("package example"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	watch := workerInputScope{root: root, generated: []string{"pkg/./gen/"}}
	for _, start := range []string{"pkg", "pkg/gen", "pkg/gen/sub"} {
		inputs := workerInputs{}
		if err := watch.scan(filepath.Join(root, start), inputs); err != nil {
			t.Fatal(err)
		}
		var want []string
		if start == "pkg" {
			want = []string{filepath.FromSlash("pkg/generator/b.go")}
		}
		if got := slices.Sorted(maps.Keys(inputs)); !slices.Equal(got, want) {
			t.Errorf("scan %s: got %v, want %v", start, got, want)
		}
	}
}
