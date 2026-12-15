package generate

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"scenery.sh/internal/compiler"
	"scenery.sh/internal/gotarget"
)

func TestTrackGoVerifyCountsReusedIncrementalAndFullTargets(t *testing.T) {
	root := t.TempDir()
	for rel, content := range map[string]string{
		"go.mod": "module example.test/verifystats\n\ngo 1.23\n",
		"a/a.go": "package a\nfunc Value() int { return 1 }\n",
		"b/b.go": "package b\nfunc Other() int { return 1 }\n",
	} {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	SetImplementationProofProducer("sha256:test-stats-producer")
	t.Cleanup(func() { SetImplementationProofProducer("") })
	result := &compiler.Result{Root: root, Manifest: &Manifest{Application: ApplicationIdentity{Name: "verifystats"}}}
	targets := []compiler.GoBuildTarget{{Address: "app/go_target/main", Role: "contract", Context: gotarget.Context{ModuleRoot: root, Patterns: []string{"./..."}}}}
	verify := func() (GoVerifyStats, bool) {
		t.Helper()
		stop := TrackGoVerify(result)
		if diags := verifyGoTargetsIncremental(context.Background(), result, root, nil, targets, nil); len(diags) != 0 {
			t.Fatalf("verify: %+v", diags)
		}
		return stop()
	}

	if stats, ok := verify(); !ok || stats != (GoVerifyStats{Targets: 1, FullTargets: 1, AnalyzedPackages: 2, Packages: 2}) {
		t.Fatalf("cold stats = %+v (%t)", stats, ok)
	}
	if stats, ok := verify(); !ok || stats != (GoVerifyStats{Targets: 1, ReusedTargets: 1, Packages: 2}) {
		t.Fatalf("unchanged stats = %+v (%t)", stats, ok)
	}
	if err := os.WriteFile(filepath.Join(root, "a", "a.go"), []byte("package a\nfunc Value() int { return 2 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if stats, ok := verify(); !ok || stats != (GoVerifyStats{Targets: 1, IncrementalTargets: 1, AnalyzedPackages: 1, Packages: 2}) {
		t.Fatalf("incremental stats = %+v (%t)", stats, ok)
	}

	// A declaration change and an addition count once each. The app
	// digest and removed modules are outside the current module set.
	result.Manifest.Resources = []Resource{
		{Kind: "scenery.module", Module: "app", Name: "a"},
		{Kind: "scenery.module", Module: "app", Name: "b"},
		{Kind: "scenery.module", Module: "app", Name: "removed"},
		{Kind: "scenery.application", Module: "app", Name: "verifystats"},
	}
	verify()
	result.Manifest.Resources[0].Spec = map[string]any{"source": "./a"}
	result.Manifest.Resources[2].Name = "new"
	result.Manifest.Resources[3].Name = "renamed"
	if stats, ok := verify(); !ok || stats.ComparedModules != 3 || stats.ChangedModules != 2 {
		t.Fatalf("changed module contracts = %+v (%t)", stats, ok)
	}

	// A failed analysis leaves the counts unknown, and an untracked result
	// records nothing.
	if err := os.WriteFile(filepath.Join(root, "a", "a.go"), []byte("package a\nfunc Broken(\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stop := TrackGoVerify(result)
	_ = verifyGoTargetsIncremental(context.Background(), result, root, nil, targets, nil)
	if _, ok := stop(); ok {
		t.Fatal("failed verification reported known counts")
	}
	if _, tracked := goVerifyTrackers.Load(result); tracked {
		t.Fatal("tracker outlived its stop function")
	}
}
