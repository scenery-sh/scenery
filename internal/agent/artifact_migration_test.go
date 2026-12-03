package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"scenery.sh/internal/machine"
	"scenery.sh/internal/stateupgrade"
)

func TestAgentStateRebindsUnchangedSchemaToCurrentSpec(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	state := State{
		ArtifactIdentity: agentStateIdentity(),
		PID:              123,
		Identity:         Identity{Version: "v1.2.3", Commit: "abc"},
		SocketPath:       "/tmp/agent.sock",
		RouterAddr:       "127.0.0.1:4040",
	}
	state.SpecRevision = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	encoded, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(encoded, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	loaded, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.SpecRevision != agentStateIdentity().SpecRevision {
		t.Fatalf("spec revision = %q", loaded.SpecRevision)
	}
	if loaded.PID != 123 || loaded.Version != "v1.2.3" || loaded.Commit != "abc" {
		t.Fatalf("state payload changed: %+v", loaded)
	}
	reloaded, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.SpecRevision != agentStateIdentity().SpecRevision || reloaded.PID != 123 {
		t.Fatalf("reloaded state = %+v", reloaded)
	}
}

func TestLegacyEdgeRegistryMigratesForMachineAndWorktree(t *testing.T) {
	legacyID := machine.NewArtifactIdentity(AgentRegistryKind, legacyEdgeRegistrySchemaDescriptor)

	appRoot := t.TempDir()
	machinePath := filepath.Join(t.TempDir(), "sessions.json")
	machineDoc := map[string]any{
		"kind":            legacyID.Kind,
		"schema_revision": legacyID.SchemaRevision,
		"spec_revision":   legacyID.SpecRevision,
		"producer":        legacyID.Producer,
		"sessions": []map[string]any{
			{
				"kind":                 SessionKind,
				"schema_revision":      sessionIdentity().SchemaRevision,
				"spec_revision":        sessionIdentity().SpecRevision,
				"session_id":           "main-abc",
				"base_app_id":          "demo",
				"environment":          "production",
				"runtime_app_id":       "demo--main-abc",
				"app_root":             appRoot,
				"state_root":           StateRoot(appRoot, "main-abc"),
				"status":               "stopped",
				"owner_pid":            999999,
				"owner":                map[string]any{"pid": 999999, "exe": "/nonexistent/scenery", "recorded_at": "2026-12-01T00:00:00Z"},
				"backends":             map[string]any{},
				"domain_host_conflict": map[string]any{"host": "local.example.test", "route": "__path", "session_id": "other"},
				"route_manifest": map[string]any{
					"kind":            RouteManifestKind,
					"schema_revision": routeManifestIdentity().SchemaRevision,
					"spec_revision":   routeManifestIdentity().SpecRevision,
					"mode":            "path",
					"base_url":        "http://localhost:4920",
					"domain_host":     "local.example.test",
					"domain_url":      "https://local.example.test",
				},
			},
			{
				"kind":            SessionKind,
				"schema_revision": sessionIdentity().SchemaRevision,
				"spec_revision":   sessionIdentity().SpecRevision,
				"session_id":      "proxy-lease",
				"base_app_id":     "demo",
				"environment":     "production",
				"runtime_app_id":  "demo--proxy-lease",
				"app_root":        appRoot,
				"status":          "running",
				"owner_pid":       999998,
				"owner":           map[string]any{"pid": 999998, "exe": "/nonexistent/scenery", "recorded_at": "2026-12-01T00:00:00Z"},
				"backends":        map[string]any{},
				"worktree_proxy":  map[string]any{"network": "tcp", "addr": "127.0.0.1:4920"},
			},
		},
		"current_by_app_root": map[string]string{
			appRoot: "proxy-lease",
		},
	}
	encoded, err := json.MarshalIndent(machineDoc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(machinePath, append(encoded, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	reg, err := OpenRegistry(machinePath, "127.0.0.1:9440")
	if err != nil {
		t.Fatalf("OpenRegistry on legacy machine registry failed: %v", err)
	}
	if _, ok := reg.Get("main-abc"); !ok {
		t.Fatal("expected normal session main-abc to be preserved")
	}
	if _, ok := reg.Get("proxy-lease"); ok {
		t.Fatal("expected obsolete worktree_proxy lease to be dropped")
	}

	// Now verify worktree control/sessions.json (strictCurrent=true) + PrepareSpecUpgrade.
	worktreePaths, err := PathsForWorktree(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := worktreePaths.Prepare(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(worktreePaths.ControlPaths().AgentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	worktreeDoc := map[string]any{
		"kind":            legacyID.Kind,
		"schema_revision": legacyID.SchemaRevision,
		"spec_revision":   "sha256:" + strings.Repeat("b", 64),
		"producer":        legacyID.Producer,
		"sessions": []map[string]any{
			{
				"kind":            SessionKind,
				"schema_revision": sessionIdentity().SchemaRevision,
				"spec_revision":   sessionIdentity().SpecRevision,
				"session_id":      "main-wt",
				"base_app_id":     "demo",
				"environment":     "local",
				"runtime_app_id":  "demo--main-wt",
				"app_root":        worktreePaths.AppRoot,
				"state_root":      StateRoot(worktreePaths.AppRoot, "main-wt"),
				"status":          "stopped",
				"owner_pid":       999999,
				"owner":           map[string]any{"pid": 999999, "exe": "/nonexistent/scenery", "recorded_at": "2026-12-01T00:00:00Z"},
				"backends":        map[string]any{},
				"route_manifest": map[string]any{
					"kind":            RouteManifestKind,
					"schema_revision": routeManifestIdentity().SchemaRevision,
					"spec_revision":   routeManifestIdentity().SpecRevision,
					"mode":            "path",
					"base_url":        "http://localhost:4920",
					"domain_host":     "local.example.test",
					"domain_url":      "https://local.example.test",
				},
			},
		},
		"current_by_app_root": map[string]string{
			worktreePaths.AppRoot: "main-wt",
		},
	}
	wtEncoded, err := json.MarshalIndent(worktreeDoc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(worktreePaths.ControlPaths().RegistryPath, append(wtEncoded, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	wtReg, err := worktreePaths.OpenRegistry("127.0.0.1:4920")
	if err != nil {
		t.Fatalf("WorktreePaths.OpenRegistry on legacy registry failed: %v", err)
	}
	if _, ok := wtReg.Get("main-wt"); !ok {
		t.Fatal("expected worktree session main-wt to be loaded")
	}

	record := NewWorktreeRecord(worktreePaths, "demo")
	record.SpecRevision = "sha256:" + strings.Repeat("b", 64)
	recordData, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(worktreePaths.Record, recordData, 0o600); err != nil {
		t.Fatal(err)
	}
	_, changes, err := worktreePaths.PrepareSpecUpgrade("demo")
	if err != nil {
		t.Fatalf("WorktreePaths.PrepareSpecUpgrade on legacy registry failed: %v", err)
	}
	if len(changes) != 2 || changes[1].Path != filepath.Join("control", "sessions.json") {
		t.Fatalf("unexpected upgrade changes: %+v", changes)
	}
	store, err := stateupgrade.Open(worktreePaths.Directory)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	plan, err := store.Resolve(changes)
	if err != nil {
		t.Fatalf("stateupgrade.Store.Resolve on legacy registry failed: %v", err)
	}
	if _, err := store.Apply(plan, plan.Revision); err != nil {
		t.Fatalf("stateupgrade.Store.Apply on legacy registry failed: %v", err)
	}
	if _, err := worktreePaths.OpenRegistry("127.0.0.1:4920"); err != nil {
		t.Fatalf("WorktreePaths.OpenRegistry after upgrade failed: %v", err)
	}

	// Verify CheckLegacyWorktreeClaim reads a legacy machine registry in-memory
	// without failing unrelated checkouts while still rejecting claimed checkouts.
	legacyMachinePaths := PathsForHome(t.TempDir())
	if err := EnsureDirs(legacyMachinePaths); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyMachinePaths.RegistryPath, append(encoded, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	unrelatedWorktree, err := PathsForWorktree(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckLegacyWorktreeClaim(legacyMachinePaths, unrelatedWorktree); err != nil {
		t.Fatalf("CheckLegacyWorktreeClaim rejected unrelated checkout: %v", err)
	}
	claimedWorktree, err := PathsForWorktree(t.TempDir(), appRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckLegacyWorktreeClaim(legacyMachinePaths, claimedWorktree); err == nil {
		t.Fatal("CheckLegacyWorktreeClaim allowed a checkout with a legacy machine claim")
	}

	// Corrupted legacy identity (missing producer/spec_revision) must be rejected.
	corruptedDoc := map[string]any{
		"kind":            legacyID.Kind,
		"schema_revision": legacyID.SchemaRevision,
		"sessions":        []any{},
	}
	corruptedBytes, err := json.Marshal(corruptedDoc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyMachinePaths.RegistryPath, append(corruptedBytes, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CheckLegacyWorktreeClaim(legacyMachinePaths, unrelatedWorktree); err == nil {
		t.Fatal("CheckLegacyWorktreeClaim accepted a legacy machine registry with missing producer/spec_revision")
	}
}
