package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiscoverCommittedTypeScriptClientTargets(t *testing.T) {
	t.Parallel()

	repoRoot := repoRootForTest(t)
	targets, scanDiags := discoverCommittedTypeScriptClientTargets(repoRoot)
	if len(scanDiags) != 0 {
		t.Fatalf("unexpected scan diagnostics: %+v", scanDiags)
	}
	if len(targets) < 5 {
		t.Fatalf("expected at least 5 committed TypeScript client targets, got %+v", targets)
	}
}

func TestAppendCommittedTypeScriptClientDiagnosticsDetectsStaleFile(t *testing.T) {
	t.Parallel()

	repoRoot := repoRootForTest(t)
	tmpRoot := t.TempDir()
	srcApp := filepath.Join(repoRoot, "internal", "compiler", "testdata", "house")
	dstApp := filepath.Join(tmpRoot, "fixtures", "house")
	copyTreeForDriftTest(t, srcApp, dstApp)

	clientPath := filepath.Join(dstApp, "clients", "generated", "public_api", "client.ts")
	data, err := os.ReadFile(clientPath)
	if err != nil {
		t.Fatalf("read copied client.ts: %v", err)
	}
	if err := os.WriteFile(clientPath, append(data, []byte("\n// drift\n")...), 0o644); err != nil {
		t.Fatalf("mutate client.ts: %v", err)
	}

	diags := appendCommittedTypeScriptClientDiagnostics(tmpRoot, nil)
	if len(diags) != 1 {
		t.Fatalf("expected 1 stale client diagnostic, got %+v", diags)
	}
	if !strings.Contains(diags[0].Message, "stale") {
		t.Fatalf("unexpected diagnostic message: %q", diags[0].Message)
	}
	if !strings.Contains(diags[0].SuggestedAction, "typescript_client.public_api") {
		t.Fatalf("unexpected suggested action: %q", diags[0].SuggestedAction)
	}
}

func copyTreeForDriftTest(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if entry.IsDir() {
			if entry.Name() == ".scenery" || entry.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatalf("copy %s -> %s: %v", src, dst, err)
	}
}
