package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"scenery.sh/internal/generate"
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
	if !strings.Contains(diags[0].Message, "typescript_client.public_api") {
		t.Fatalf("missing client selector: %q", diags[0].Message)
	}
	if !strings.Contains(diags[0].SuggestedAction, "--fix-fixtures") {
		t.Fatalf("suggested action missing --fix-fixtures: %q", diags[0].SuggestedAction)
	}
	if _, err := fixCommittedTypeScriptClientFixtures(tmpRoot); err == nil {
		t.Fatal("repair accepted hand-edited output")
	}
	if got, err := os.ReadFile(clientPath); err != nil || !strings.HasSuffix(string(got), "// drift\n") {
		t.Fatalf("lost hand-edited client: %v", err)
	}
}

func TestRepairDiscoveredTypeScriptClientAfterContractChange(t *testing.T) {
	t.Parallel()
	tmpRoot := t.TempDir()
	app := filepath.Join(tmpRoot, "fixtures", "new client")
	copyTreeForDriftTest(t, filepath.Join(repoRootForTest(t), "internal/compiler/testdata/house"), app)
	source := filepath.Join(app, "house/package.scn")
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	updated := strings.Replace(string(data), "/house/process", "/house/reprocess", 1)
	if err := os.WriteFile(source, []byte(updated), 0o644); err != nil {
		t.Fatal(err)
	}
	if diags := appendCommittedTypeScriptClientDiagnostics(tmpRoot, nil); len(diags) != 1 {
		t.Fatalf("expected one stale client: %+v", diags)
	}
	changed, err := fixCommittedTypeScriptClientFixtures(tmpRoot)
	if err != nil || !slices.Contains(changed, "fixtures/new client/clients/generated/public_api/"+tsClientDescriptorFileName) {
		t.Fatalf("repair: %v, %v", changed, err)
	}
	if diags := appendCommittedTypeScriptClientDiagnostics(tmpRoot, nil); len(diags) != 0 {
		t.Fatalf("drift after repair: %+v", diags)
	}
	if changed, err := fixCommittedTypeScriptClientFixtures(tmpRoot); err != nil || len(changed) != 0 {
		t.Fatalf("second repair: %v, %v", changed, err)
	}
}

func TestFixCommittedTypeScriptClientFixturesRegeneratesContractDrift(t *testing.T) {
	tmpRoot := t.TempDir()
	for rel, content := range map[string]string{
		"fixtures/b/app.scn": `application "b" {}`,
		"fixtures/b/web/gen/" + tsClientDescriptorFileName: `{"target":"app/typescript_client/admin_api"}`,
		"fixtures/a/app.scn": `application "a" {}`,
		"fixtures/a/clients/generated/public/" + tsClientDescriptorFileName: `{"target":"app/typescript_client/public_api"}`,
	} {
		abs := filepath.Join(tmpRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var calls []string
	original := regenerateCommittedTSClient
	t.Cleanup(func() { regenerateCommittedTSClient = original })
	regenerateCommittedTSClient = func(appRoot, selector string, check bool) (generate.GenerateResult, error) {
		if check {
			t.Fatalf("expected check=false for %s %s", appRoot, selector)
		}
		rel, err := filepath.Rel(tmpRoot, appRoot)
		if err != nil {
			t.Fatal(err)
		}
		calls = append(calls, filepath.ToSlash(rel)+"::"+selector)
		return generate.GenerateResult{Changed: []string{"client.ts"}}, nil
	}

	changed, err := fixCommittedTypeScriptClientFixtures(tmpRoot)
	if err != nil {
		t.Fatalf("fixCommittedTypeScriptClientFixtures: %v", err)
	}
	wantCalls := []string{"fixtures/a::typescript_client.public_api", "fixtures/b::typescript_client.admin_api"}
	if !slices.Equal(calls, wantCalls) {
		t.Fatalf("calls = %v, want %v", calls, wantCalls)
	}
	wantChanged := []string{"fixtures/a/client.ts", "fixtures/b/client.ts"}
	if !slices.Equal(changed, wantChanged) {
		t.Fatalf("changed = %v, want %v", changed, wantChanged)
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
