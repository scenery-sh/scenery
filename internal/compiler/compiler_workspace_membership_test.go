package compiler

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The persisted membership walk must select exactly the implementation files
// the workspace revision hashes, including across a tree deep and wide enough
// to exercise the parallel directory walk.
func TestWalkWorkspaceRevisionMembershipMatchesRevisionInputs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeCompilerSnapshotFile(t, root, "app.scn", `application "membership" {}
workspace {
  implementation_root "go" {
    path             = "."
    revision_include = ["**/*.go", "go.mod"]
    revision_exclude = ["vendor/**", "**/testdata/**"]
  }
  implementation_root "tools" {
    path             = "tools"
    revision_include = ["**/*.sh"]
  }
}
`)
	writeCompilerSnapshotFile(t, root, "go.mod", "module example.test/membership\n")
	writeCompilerSnapshotFile(t, root, "tools/run.sh", "#!/bin/sh\n")
	for i := range 40 {
		for depth := range 4 {
			dir := fmt.Sprintf("svc%02d/%s", i, strings.Repeat("d/", depth))
			writeCompilerSnapshotFile(t, root, dir+"x.go", "package x\n")
			writeCompilerSnapshotFile(t, root, dir+"x.ts", "export {}\n")
		}
		writeCompilerSnapshotFile(t, root, fmt.Sprintf("svc%02d/testdata/t.go", i), "package t\n")
	}
	for _, skipped := range []string{"vendor/v.go", "web/node_modules/p/p.go", ".git/g.go"} {
		writeCompilerSnapshotFile(t, root, skipped, "package s\n")
	}
	result, err := Compile(root)
	if err != nil || !result.Valid() {
		t.Fatalf("compile: %v %v", err, result.Diagnostics)
	}
	roots, err := WorkspaceRevisionImplementationRoots(result)
	if err != nil || len(roots) != 2 {
		t.Fatalf("roots = %v, %v", roots, err)
	}
	got, err := WalkWorkspaceRevisionMembership(root, roots, nil)
	if err != nil {
		t.Fatal(err)
	}
	inputs, err := WorkspaceRevisionInputs(result)
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, input := range inputs {
		if input.Implementation && input.Present {
			want = append(want, input.Path)
		}
	}
	if !slices.Equal(got, want) || len(got) != 2+40*4 {
		t.Fatalf("membership has %d paths, revision inputs %d:\n%v", len(got), len(want), got)
	}

	if err := os.Symlink("x.go", filepath.Join(root, "svc07/d/d/link.go")); err != nil {
		t.Fatal(err)
	}
	if _, err := WalkWorkspaceRevisionMembership(root, roots, nil); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("selected symlink error = %v", err)
	}
}
