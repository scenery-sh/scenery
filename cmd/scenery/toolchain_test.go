package main

import (
	"bytes"
	"strings"
	"testing"

	"scenery.sh/internal/toolchain"
)

func TestRunToolchainListJSON(t *testing.T) {
	t.Setenv("SCENERY_TOOLCHAIN_DIR", t.TempDir())
	var out bytes.Buffer
	if err := runToolchain(t.Context(), &out, []string{"list", "-o", "json"}); err != nil {
		t.Fatalf("runToolchain list: %v", err)
	}
	var payload struct {
		Kind           string `json:"kind"`
		SchemaRevision string `json:"schema_revision"`
		Artifacts      []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"artifacts"`
		SourceLocks []struct {
			Name string `json:"name"`
		} `json:"source_locks"`
	}
	if err := decodeCLIJSON(out.Bytes(), &payload); err != nil {
		t.Fatalf("decodeCLIJSON: %v\n%s", err, out.String())
	}
	if payload.Kind != toolchain.StatusKind || payload.SchemaRevision != toolchain.StatusSchemaRevision {
		t.Fatalf("identity = %q %q", payload.Kind, payload.SchemaRevision)
	}
	if len(payload.Artifacts) == 0 || len(payload.SourceLocks) == 0 {
		t.Fatalf("payload missing artifacts or source locks: %+v", payload)
	}
}

func TestVersionJSONIncludesToolchainManifest(t *testing.T) {
	t.Parallel()

	resp := buildVersionResponse()
	if resp.Toolchain == nil {
		t.Fatal("toolchain manifest metadata missing")
	}
	if resp.Toolchain.Kind != toolchain.ManifestKind || resp.Toolchain.SchemaRevision != toolchain.ManifestSchemaRevision {
		t.Fatalf("toolchain identity = %q %q", resp.Toolchain.Kind, resp.Toolchain.SchemaRevision)
	}
	if len(resp.Toolchain.SHA256) != 64 {
		t.Fatalf("toolchain sha = %q", resp.Toolchain.SHA256)
	}
}

func TestRunToolchainUnknownToolFailsClosed(t *testing.T) {
	t.Setenv("SCENERY_TOOLCHAIN_DIR", t.TempDir())
	for _, args := range [][]string{
		{"sync", "-o", "json", "--tool", "missing"},
		{"path", "-o", "json", "--tool", "missing"},
	} {
		var out bytes.Buffer
		err := runToolchain(t.Context(), &out, args)
		if err == nil || !strings.Contains(err.Error(), `unknown toolchain artifact "missing"`) {
			t.Fatalf("runToolchain(%v) unknown tool error = %v", args, err)
		}
		if out.Len() != 0 {
			t.Fatalf("runToolchain(%v) wrote output: %s", args, out.String())
		}
	}
}
