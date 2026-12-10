package build

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"scenery.sh/internal/devcache"
	"scenery.sh/internal/machine"
)

func TestPreparedFrameworkIsIndependentOfDesiredModule(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	origin := filepath.Join(root, "origin")
	writeBuildTestFile(t, origin, "go.mod", "module scenery.sh\n\ngo 1.27.0\n")
	writeBuildTestFile(t, origin, "runtime.go", "package scenery\n")
	source, err := FrameworkSourceManifest(origin)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(root, ".scenery/framework/source", strings.TrimPrefix(source.Digest, "sha256:"))
	if err := materializeFrameworkSource(source, snapshot); err != nil {
		t.Fatal(err)
	}
	source, err = FrameworkSourceManifest(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	writeBuildTestFile(t, root, "candidate", "immutable executable bytes")
	digest, err := digestExecutable(filepath.Join(root, "candidate"))
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(root, ".scenery/framework/bin", strings.TrimPrefix(source.Digest, "sha256:"), "test-platform", strings.TrimPrefix(digest, "sha256:"), "scenery")
	writeBuildTestFile(t, filepath.Dir(binary), "scenery", "immutable executable bytes")
	selection := FrameworkSelection{ArtifactIdentity: machine.NewArtifactIdentity(frameworkSelectionKind, frameworkSelectionSchema), AppRoot: root, Source: source, Executable: binary, ExecutableDigest: digest}
	writeBuildTestFile(t, root, "go.mod", "module app\n\ngo 1.27.0\nrequire scenery.sh v0.0.0\nreplace scenery.sh => ./origin\n")
	if err := VerifyFrameworkSelection(context.Background(), selection); err != nil {
		t.Fatal(err)
	}
	writeBuildTestFile(t, origin, "runtime.go", "package scenery\nconst Changed = true\n")
	if err := VerifyPreparedFramework(selection); err != nil {
		t.Fatalf("desired edit invalidated immutable producer: %v", err)
	}
	if err := VerifyFrameworkSelection(context.Background(), selection); err == nil {
		t.Fatal("desired module mismatch accepted")
	}
	selection.Source.Inputs.SpecRevision = "sha256:" + strings.Repeat("f", 64)
	if err := VerifyPreparedFramework(selection); err == nil {
		t.Fatal("another producer's nested manifest accepted")
	}
	if err := WriteFrameworkSelection(selection); err == nil {
		t.Fatal("bootstrap published another executable's receipt")
	}
}

func TestPrepareFrameworkReusesSharedBinaryCacheAcrossWorktrees(t *testing.T) {
	cacheDir := t.TempDir()
	t.Cleanup(devcache.SetRoot(cacheDir))

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	origin := filepath.Join(base, "origin")
	writeBuildTestFile(t, origin, "go.mod", "module scenery.sh\n\ngo 1.27.0\n")
	writeBuildTestFile(t, origin, "runtime.go", "package scenery\n")

	builds := 0
	originalCompile := compileFrameworkBinary
	t.Cleanup(func() { compileFrameworkBinary = originalCompile })
	compileFrameworkBinary = func(_ context.Context, _, _ string, _ []string, outputPath string) error {
		builds++
		return os.WriteFile(outputPath, []byte("deterministic-producer-binary"), 0o755)
	}

	wt1 := filepath.Join(base, "wt1")
	wt2 := filepath.Join(base, "wt2")
	wt3 := filepath.Join(base, "wt3")
	for _, dir := range []string{wt1, wt2, wt3} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	sel1, err := PrepareFramework(context.Background(), wt1, origin, "v0.3.7", "abc123")
	if err != nil {
		t.Fatalf("PrepareFramework wt1: %v", err)
	}
	if builds != 1 {
		t.Fatalf("builds after wt1 = %d, want 1", builds)
	}

	sel2, err := PrepareFramework(context.Background(), wt2, origin, "v0.3.7", "abc123")
	if err != nil {
		t.Fatalf("PrepareFramework wt2: %v", err)
	}
	if builds != 1 {
		t.Fatalf("builds after wt2 = %d, want 1 (shared cache hit)", builds)
	}
	if sel2.ExecutableDigest != sel1.ExecutableDigest || sel2.Executable == sel1.Executable {
		t.Fatalf("wt2 selection = %+v, wt1 = %+v", sel2, sel1)
	}
	if err := VerifyPreparedFramework(sel2); err != nil {
		t.Fatalf("VerifyPreparedFramework wt2: %v", err)
	}

	// Corrupting the cached binary must be rejected via sha256 verification and rebuilt.
	cachedBinaries, err := filepath.Glob(filepath.Join(cacheDir, "build", "framework-binaries", sharedFrameworkBinaryCacheVersion, "artifacts", "*", "scenery"))
	if err != nil || len(cachedBinaries) != 1 {
		t.Fatalf("cached binaries = %v, err = %v", cachedBinaries, err)
	}
	if err := os.WriteFile(cachedBinaries[0], []byte("corrupted"), 0o755); err != nil {
		t.Fatal(err)
	}

	sel3, err := PrepareFramework(context.Background(), wt3, origin, "v0.3.7", "abc123")
	if err != nil {
		t.Fatalf("PrepareFramework wt3 after corruption: %v", err)
	}
	if builds != 2 {
		t.Fatalf("builds after corrupted cache = %d, want 2", builds)
	}
	if sel3.ExecutableDigest != sel1.ExecutableDigest {
		t.Fatalf("repaired digest = %s, want %s", sel3.ExecutableDigest, sel1.ExecutableDigest)
	}
}
