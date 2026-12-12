package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"scenery.sh/internal/devtelemetry"
)

func writeStaleClientFixture(t *testing.T, root string) {
	t.Helper()
	files := map[string]string{
		"go.mod": "module example.test/devcheck\n\ngo 1.27.0\n",
		"app.scn": `application "devcheck" {}
go_module "application" {
  import_path = "example.test/devcheck"
  root        = "."
}
module "alpha" {
  source = "./alpha"
}
`,
		"alpha/package.scn": `package "alpha" {
  go_contract { import_path = "example.test/devcheck/alpha" }
}
record "ping_out" {
  field "ok" {
    type = bool
  }
}
`,
	}
	for rel, content := range files {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// runCheckWithTelemetry runs one check and returns its output, recorded
// workflow detail and error.
func runCheckWithTelemetry(t *testing.T, args ...string) (string, *devtelemetry.Check, error) {
	t.Helper()
	invocation := newCLITelemetryInvocation(time.Now(), append([]string{"check"}, args...))
	var out bytes.Buffer
	err := runContractCheckContext(withCheckTelemetry(context.Background(), invocation), &out, args)
	return out.String(), invocation.check, err
}

func phaseNames(detail *devtelemetry.Check) []string {
	var names []string
	for _, phase := range detail.Phases {
		names = append(names, phase.Name)
	}
	return names
}

func TestCheckDevelopmentModeRefreshesManagedArtifactsAndRecordsWorkflow(t *testing.T) {
	t.Setenv("CI", "")
	t.Setenv("SCENERY_EXECUTION_PURPOSE", "development")
	root := t.TempDir()
	writeStaleClientFixture(t, root)

	// Validation profiles inherit the shell environment, but must never
	// regenerate the artifacts they have been asked to check.
	var nested bytes.Buffer
	if err := runSceneryCheck(t.Context(), &nested, []string{"--app-root", root, "-o", "json"}); err == nil {
		t.Fatalf("nested validation accepted stale artifacts: %s", nested.String())
	}

	// --check stays a strict read-only gate even under a development purpose.
	out, detail, err := runCheckWithTelemetry(t, "--app-root", root, "--check", "-o", "json")
	if err == nil {
		t.Fatalf("strict check of stale artifacts passed:\n%s", out)
	}
	if detail == nil || detail.Mode != "strict" || detail.Outcome != "invalid" || detail.Cache != "miss" || detail.CacheMissReason == "" || detail.RefreshedFiles != 0 {
		t.Fatalf("strict detail = %+v", detail)
	}

	// Without flags, the explicit development purpose refreshes stale
	// managed artifacts and verifies the result in one pass.
	out, detail, err = runCheckWithTelemetry(t, "--app-root", root, "-o", "json")
	if err != nil {
		t.Fatalf("development check failed: %v\n%s", err, out)
	}
	var envelope struct {
		OK   bool `json:"ok"`
		Data struct {
			FixedFiles []string `json:"fixed_files"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &envelope); err != nil || !envelope.OK || len(envelope.Data.FixedFiles) == 0 {
		t.Fatalf("development check payload = %s (%v)", out, err)
	}
	if detail == nil || detail.Mode != "development" || detail.Outcome != "valid" || detail.RefreshedFiles != len(envelope.Data.FixedFiles) || detail.Compilations != 2 {
		t.Fatalf("development detail = %+v", detail)
	}
	for _, want := range []string{"cache_lookup", "compile", "generate", "recompile", "implementation_check", "worker_bundle", "cache_record"} {
		if !slices.Contains(phaseNames(detail), want) {
			t.Fatalf("phases %v lack %s", phaseNames(detail), want)
		}
	}
	if !detail.Valid() {
		t.Fatalf("recorded detail is outside the vocabulary: %+v", detail)
	}

	// The refreshed workspace is answered from the check cache.
	_, detail, err = runCheckWithTelemetry(t, "--app-root", root, "-o", "json")
	if err != nil || detail == nil || detail.Cache != "hit" || detail.Outcome != "valid" || detail.Compilations != 0 || detail.CacheMissReason != "" {
		t.Fatalf("cached check err=%v detail=%+v", err, detail)
	}
}

func TestCheckModeRequiresExplicitDevelopmentOutsideCI(t *testing.T) {
	for _, tc := range []struct {
		purpose, ci string
		strict, fix bool
		want        string
	}{
		{"", "", false, false, "read_only"},
		{"verification", "", false, false, "read_only"},
		{"development", "", false, false, "development"},
		{"development", "true", false, false, "read_only"},
		{"development", "", true, false, "strict"},
		{"", "", false, true, "fix"},
	} {
		t.Setenv("SCENERY_EXECUTION_PURPOSE", tc.purpose)
		t.Setenv("CI", tc.ci)
		if got := checkMode(tc.strict, tc.fix); got != tc.want {
			t.Fatalf("checkMode(%+v) = %q, want %q", tc, got, tc.want)
		}
	}
}

func TestCheckTelemetryRecordCarriesDetailOnlyForCompletion(t *testing.T) {
	invocation := newCLITelemetryInvocation(time.Now(), []string{"check"})
	invocation.check = &devtelemetry.Check{Mode: "read_only", Cache: "miss", CacheMissReason: "file_changed", Outcome: "valid", Phases: []devtelemetry.CheckPhase{{Name: "compile", DurationMS: 12.5}}, Compilations: 1}
	record := invocation.recordData("", 0)
	if record.Check == nil || record.Check.CacheMissReason != "file_changed" {
		t.Fatalf("completion record = %+v", record)
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	// Foreign or corrupt detail is dropped on read without voiding the record.
	var decoded cliTelemetryRecord
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	decoded.Check.CacheMissReason = "/private/path"
	decoded.PurposeSource = "guess"
	sanitizeCLITelemetryDetail(&decoded)
	if decoded.Check != nil || decoded.PurposeSource != "" || !validCLITelemetryRecord(decoded) {
		t.Fatalf("sanitized record = %+v", decoded)
	}
}
