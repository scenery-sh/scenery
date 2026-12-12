package main

import (
	"encoding/json"

	"os"
	"path/filepath"
	"reflect"

	"strings"
	"time"

	"scenery.sh/internal/compiler"
	"scenery.sh/internal/devtelemetry"
	"scenery.sh/internal/doctor"
	"scenery.sh/internal/feature"
	"scenery.sh/internal/machine"
)

const harnessSchemaValidationKind = "scenery.harness.schema_validation"

func runHarnessSchemaValidationStep(repoRoot string, resp harnessSelfResponse) (harnessStep, *harnessSchemaValidationReport) {
	started := time.Now()
	report := buildHarnessSchemaValidationReport(repoRoot, resp)
	step := harnessStep{
		Name:       "schema validation",
		Command:    harnessStaticCheckCommand(repoRoot),
		OK:         !hasErrorDiagnostics(report.Diagnostics),
		DurationMS: time.Since(started).Milliseconds(),
		Summary: map[string]any{
			"validated": len(report.Validated),
			"errors":    countSchemaValidationErrors(report.Validated),
		},
		Diagnostics: report.Diagnostics,
	}
	if !step.OK {
		step.Error = "schema validation failed"
	}
	return step, report
}

func buildHarnessSchemaValidationReport(repoRoot string, resp harnessSelfResponse) *harnessSchemaValidationReport {
	return buildHarnessSchemaValidationReportWithReader(repoRoot, resp, func(target any, args ...string) error {
		return readProductJSON(repoRoot, target, args...)
	})
}

func buildHarnessSchemaValidationReportWithReader(repoRoot string, resp harnessSelfResponse, read func(any, ...string) error) *harnessSchemaValidationReport {
	report := &harnessSchemaValidationReport{PayloadIdentity: newCLIPayloadIdentity(harnessSchemaValidationKind)}
	var versionPayload versionResponse
	versionErr := read(&versionPayload, "version", "-o", "json")
	if versionErr != nil {
		report.Diagnostics = append(report.Diagnostics, checkDiagnostic{Stage: "schema validation", Severity: "error", Message: "prepared product version: " + versionErr.Error()})
	}
	environmentRegistryPayload, environmentRegistryErr := harnessJSONFilePayload(filepath.Join(repoRoot, "docs", "environment.registry.json"))
	if environmentRegistryErr != nil {
		report.Diagnostics = append(report.Diagnostics, checkDiagnostic{
			Stage:           "schema validation",
			Severity:        "error",
			File:            filepath.ToSlash(filepath.Join(repoRoot, "docs", "environment.registry.json")),
			Message:         "failed to load environment registry JSON for schema validation: " + environmentRegistryErr.Error(),
			SuggestedAction: "Fix docs/environment.registry.json so it can be validated.",
		})
	}
	var inspectHarnessPayload any
	var harnessPayload map[string]any
	if inspectHarnessErr := read(&harnessPayload, "inspect", "harness", "--repo-root", repoRoot, "-o", "json"); inspectHarnessErr != nil {
		report.Diagnostics = append(report.Diagnostics, checkDiagnostic{
			Stage:           "schema validation",
			Severity:        "error",
			Message:         "failed to build inspect harness JSON for schema validation: " + inspectHarnessErr.Error(),
			SuggestedAction: "Run `scenery inspect harness -o json --repo-root <repo>` and fix the command before relying on schema validation.",
		})
	} else {
		inspectHarnessPayload = harnessPayload
	}
	artifactEvidencePayload := harnessEvidence{
		PayloadIdentity: newCLIPayloadIdentity(harnessArtifactEvidenceKind),
		Command:         []string{"go", "test", "-json", "./..."},
		CWD:             repoRoot,
		StartedAt:       "2026-06-07T00:00:00Z",
		DurationMS:      1234,
		ExitCode:        intPtr(1),
		StdoutTail:      "{}",
		Artifacts: []harnessEvidenceArtifact{{
			Name: "go-test-json",
			Path: ".scenery/harness/artifacts/20260607T000000Z/go-test.jsonl",
		}},
		ReproCommand: "cd " + repoRoot + " && go test -json ./...",
	}
	helpPayload := map[string]any{}
	if err := read(&helpPayload, "help", "-o", "json"); err != nil {
		report.Diagnostics = append(report.Diagnostics, checkDiagnostic{Stage: "schema validation", Severity: "error", Message: "prepared product help: " + err.Error()})
	}
	digest := "sha256:" + strings.Repeat("0", 64)
	whenSchemaExists := func(schemaRel string, payload any) any {
		if _, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(schemaRel))); err != nil {
			return nil
		}
		return payload
	}
	fixturePayload := func(schemaRel, fixtureRel string) any {
		if whenSchemaExists(schemaRel, true) == nil {
			return nil
		}
		payload, err := harnessJSONFilePayload(filepath.Join(repoRoot, filepath.FromSlash(fixtureRel)))
		if err == nil {
			return payload
		}
		report.Diagnostics = append(report.Diagnostics, checkDiagnostic{
			Stage:           "schema validation",
			Severity:        "error",
			File:            fixtureRel,
			Message:         "failed to load schema fixture: " + err.Error(),
			SuggestedAction: "Regenerate the committed conformance fixtures.",
		})
		return nil
	}
	artifact := func(kind string, values map[string]any) map[string]any {
		values["kind"], values["schema_revision"], values["spec_revision"], values["producer"] = kind, digest, currentMachineSpecRevision(), cliProducer()
		return values
	}
	buildInputManifest := artifact("scenery.go-build-input-manifest", map[string]any{"target": "development", "entries": []any{}, "digest": digest})
	storageScope := map[string]any{"app_id": "app", "app_root": "/tmp/app", "worktree_key": strings.Repeat("a", 64), "incarnation": strings.Repeat("b", 32), "generation": strings.Repeat("c", 32), "store": "files", "tenant": "tenant"}
	storageObject := map[string]any{"store": "files", "tenant": "tenant", "key": "photos/a.jpg", "size_bytes": 5, "etag": `"version"`, "sha256": strings.Repeat("d", 64), "modified_at": "2026-09-09T00:00:00Z", "metadata": map[string]string{"Case-Sensitive": "value"}}
	var manifestPayload any
	if whenSchemaExists("docs/schemas/scenery.manifest.schema.json", true) != nil {
		fixtureRoot := filepath.Join(repoRoot, "internal", "compiler", "testdata", "house")
		compiled, err := compiler.Compile(fixtureRoot)
		if err != nil || compiled == nil || compiled.Manifest == nil {
			message := "compiler returned no manifest"
			if err != nil {
				message = err.Error()
			}
			report.Diagnostics = append(report.Diagnostics, checkDiagnostic{
				Stage: "schema validation", Severity: "error", File: filepath.ToSlash(fixtureRoot),
				Message: "failed to build manifest/status schema fixtures: " + message, SuggestedAction: "Repair the committed House compiler fixture.",
			})
		} else {
			manifestPayload = compiled.Manifest
		}
	}
	featurePolicy, _ := harnessJSONFilePayload(filepath.Join(repoRoot, feature.PolicyFile))
	items := []struct {
		name      string
		schemaRel string
		payload   any
	}{
		{name: "feature", schemaRel: "docs/schemas/scenery.feature.schema.json", payload: whenSchemaExists("docs/schemas/scenery.feature.schema.json", struct {
			cliPayloadIdentity
			OK       bool             `json:"ok"`
			Action   string           `json:"action"`
			Overview feature.Overview `json:"overview"`
		}{newCLIPayloadIdentity("scenery.feature"), true, "list", feature.Overview{RepoRoot: repoRoot, Main: "main", Features: []feature.Row{}, Candidates: []feature.Candidate{}}})},
		{name: "feature.policy", schemaRel: "docs/schemas/scenery.feature.policy.schema.json", payload: featurePolicy},
		{name: "cli", schemaRel: "docs/schemas/scenery.cli.schema.json", payload: whenSchemaExists("docs/schemas/scenery.cli.schema.json", map[string]any{
			"kind": machine.EnvelopeKind, "schema_revision": machine.EnvelopeSchemaRevision, "spec_revision": currentMachineSpecRevision(), "producer": cliProducer(), "ok": true,
			"workspace_revision": digest, "contract_revision": digest, "implementation_revision": nil, "deployment_revision": nil,
			"data": map[string]any{"fixture": true}, "diagnostics": []any{},
		})},
		{name: "cli.event", schemaRel: "docs/schemas/scenery.cli.event.schema.json", payload: whenSchemaExists("docs/schemas/scenery.cli.event.schema.json", map[string]any{
			"kind": machine.EventEnvelopeKind, "schema_revision": machine.EventEnvelopeSchemaRevision, "spec_revision": currentMachineSpecRevision(), "producer": cliProducer(), "sequence": 1, "event": "summary", "terminal": true,
			"workspace_revision": nil, "contract_revision": nil, "implementation_revision": nil, "deployment_revision": nil,
			"data": map[string]any{"event_count": 0}, "diagnostics": []any{},
		})},
		{name: "generated.application", schemaRel: "docs/schemas/scenery.generated.schema.json", payload: fixturePayload(
			"docs/schemas/scenery.generated.schema.json", "internal/compiler/testdata/native/internal/scenerygen/scenery.generated.json",
		)},
		{name: "go.build-input", schemaRel: "docs/schemas/scenery.go-build-input-manifest.schema.json", payload: whenSchemaExists(
			"docs/schemas/scenery.go-build-input-manifest.schema.json", buildInputManifest,
		)},
		{name: "manifest", schemaRel: "docs/schemas/scenery.manifest.schema.json", payload: whenSchemaExists("docs/schemas/scenery.manifest.schema.json", manifestPayload)},
		{name: "generated.package", schemaRel: "docs/schemas/scenery.package-generated.schema.json", payload: fixturePayload(
			"docs/schemas/scenery.package-generated.schema.json", "internal/compiler/testdata/native/house/scenerycontract/scenery.package-generated.json",
		)},
		{name: "runtime.bundle", schemaRel: "docs/schemas/scenery.runtime-bundle.schema.json", payload: whenSchemaExists("docs/schemas/scenery.runtime-bundle.schema.json", artifact("scenery.runtime-bundle", map[string]any{
			"artifact_kind": "go_runtime_bundle", "application": "schema-fixture", "target": "development",
			"contract_revision": digest, "implementation_revision": digest, "build_input_manifest": buildInputManifest,
			"resolved_go_target": map[string]any{"resolved_platform": map[string]any{}, "resolved_toolchain": map[string]any{}}, "runtime_abi": "scenery.go-runtime/v1",
		}))},
		{name: "generated.typescript", schemaRel: "docs/schemas/scenery.typescript-client-generated.schema.json", payload: fixturePayload(
			"docs/schemas/scenery.typescript-client-generated.schema.json", "internal/compiler/testdata/native/clients/generated/public_api/scenery.typescript-client-generated.json",
		)},
		{name: "environment.registry", schemaRel: "docs/schemas/scenery.environment.registry.schema.json", payload: environmentRegistryPayload},
		{name: "help", schemaRel: "docs/schemas/scenery.help.schema.json", payload: helpPayload},
		{name: "version", schemaRel: "docs/schemas/scenery.version.schema.json", payload: versionPayload},
		{name: "worktree.upgrade", schemaRel: "docs/schemas/scenery.worktree.upgrade.schema.json", payload: withCLIPayloadIdentity("scenery.worktree.upgrade", map[string]any{
			"ok": true, "app_root": "/tmp/app", "worktree_key": strings.Repeat("a", 64), "target_spec_revision": currentMachineSpecRevision(),
			"revision": digest, "metadata_files": 4, "changed_files": 4, "updated_files": 0, "pending": false, "applied": false,
		})},
		{name: "build.result", schemaRel: "docs/schemas/scenery.build.result.schema.json", payload: withCLIPayloadIdentity("scenery.build.result", map[string]any{
			"output_path": "/tmp/app/dist/bundle",
		})},
		{name: "build.result.oci", schemaRel: "docs/schemas/scenery.build.result.schema.json", payload: withCLIPayloadIdentity("scenery.build.result", map[string]any{
			"oci": map[string]any{"image": "registry.example.com/app:1.0", "platform": "linux/amd64", "built": true, "image_id": digest},
		})},
		{name: "build.desktop", schemaRel: "docs/schemas/scenery.build.desktop.schema.json", payload: withCLIPayloadIdentity("scenery.build.desktop", map[string]any{
			"environment": "production",
			"frontends": []map[string]any{{
				"name": "app", "tauri_root": "/tmp/app", "frontend_dist": "/tmp/app/dist",
				"artifacts": []string{"/tmp/app/src-tauri/target/release/bundle/dmg/app.dmg"},
			}},
		})},
		{name: "doctor", schemaRel: "docs/schemas/scenery.doctor.result.schema.json", payload: buildHarnessDoctorSchemaPayload(versionPayload)},
		{name: "snapshot.save", schemaRel: "docs/schemas/scenery.snapshot.save.schema.json", payload: snapshotSaveResult{
			cliPayloadIdentity: newCLIPayloadIdentity("scenery.snapshot.save"), Archive: "/tmp/app.zip",
			App: snapshotAppResult{Name: "app", ID: "app", Root: "/tmp/app"},
			DB:  &snapshotDBResult{Database: "app_main", Source: "managed", Action: "saved"}, Files: 1, Bytes: 128,
			Storage: &snapshotStorageResult{Scope: storageScope, Stores: 1, Files: 1, Bytes: 5},
		}},
		{name: "snapshot.load", schemaRel: "docs/schemas/scenery.snapshot.load.schema.json", payload: snapshotLoadResult{
			cliPayloadIdentity: newCLIPayloadIdentity("scenery.snapshot.load"), Archive: "/tmp/app.zip",
			App: snapshotAppResult{Name: "app", ID: "app", Root: "/tmp/app"}, Mode: "overwrite",
			DB:      &snapshotDBResult{Database: "app_main", Source: "managed", Action: "overwrite"},
			Storage: &snapshotStorageResult{Scope: storageScope, Stores: 1, Files: 1, Bytes: 5, Cloned: 1},
		}},
		{name: "storage.object", schemaRel: "docs/schemas/scenery.storage.object.schema.json", payload: withCLIPayloadIdentity("scenery.storage.object", map[string]any{"scope": storageScope, "object": storageObject})},
		{name: "storage.list", schemaRel: "docs/schemas/scenery.storage.list.schema.json", payload: withCLIPayloadIdentity("scenery.storage.list", map[string]any{"scope": storageScope, "page": map[string]any{"objects": []any{storageObject}, "prefixes": []string{"photos/"}, "next_cursor": "opaque"}})},
		{name: "storage.delete", schemaRel: "docs/schemas/scenery.storage.delete.schema.json", payload: withCLIPayloadIdentity("scenery.storage.delete", map[string]any{"scope": storageScope, "key": "photos/a.jpg", "dry_run": false, "deleted": true})},
		{name: "storage.cleanup", schemaRel: "docs/schemas/scenery.storage.cleanup.schema.json", payload: withCLIPayloadIdentity("scenery.storage.cleanup", map[string]any{"scope": storageScope, "purge": true, "dry_run": false, "purge_result": map[string]any{"retired": true, "reclaimed": true}})},
		{name: "storage.inspect", schemaRel: "docs/schemas/scenery.storage.inspect.schema.json", payload: withCLIPayloadIdentity("scenery.storage.inspect", map[string]any{
			"app":     map[string]any{"name": "app", "root": "/tmp/app", "config_path": "/tmp/app/.scenery.json"},
			"storage": map[string]any{"configured": true, "declared": true, "readiness": "uninitialized", "scope": map[string]any{"app_id": "app", "app_root": "/tmp/app", "worktree_key": strings.Repeat("a", 64), "incarnation": nil, "generation": nil}},
			"stores":  []any{map[string]any{"name": "files", "kind": "local", "access": "auth", "tenant_scoped": true}},
		})},
		{name: "snapshot.verify", schemaRel: "docs/schemas/scenery.snapshot.verify.schema.json", payload: snapshotVerifyResult{
			cliPayloadIdentity: newCLIPayloadIdentity("scenery.snapshot.verify"), Archive: "/tmp/app.zip",
			App: snapshotManifestApp{Name: "app", ID: "app"}, CreatedAt: time.Date(2026, 7, 14, 0, 0, 0, 0, time.UTC),
			Files: 1, Bytes: 128, DB: true, SHA256: strings.Repeat("a", 64),
		}},
		{name: "snapshot.manifest", schemaRel: "docs/schemas/scenery.snapshot.manifest.schema.json", payload: snapshotManifest{
			Kind: snapshotManifestKind, SchemaRevision: snapshotManifestSchemaRevision, CreatedAt: time.Date(2026, 7, 13, 0, 0, 0, 0, time.UTC),
			App:   snapshotManifestApp{Name: "app", ID: "app"},
			DB:    &snapshotManifestDB{Database: "app_main", Source: "managed", DumpFile: "db/database.postgres.dump", DumpFormat: "pg_custom", Schemas: []snapshotManifestSchema{{Service: "api", Schema: "api"}}},
			Files: []snapshotManifestFile{{Path: "db/database.postgres.dump", Bytes: 128, SHA256: digest}},
		}},
		{name: "inspect.harness", schemaRel: "docs/schemas/scenery.inspect.harness.schema.json", payload: inspectHarnessPayload},
		{name: "telemetry", schemaRel: "docs/schemas/scenery.telemetry.schema.json", payload: telemetryResponse{
			cliPayloadIdentity: newCLIPayloadIdentity(cliTelemetryPayloadKind),
			Query:              telemetryQuery{Apps: []string{}, Commands: []string{}, Measurements: []string{}, Limit: defaultTelemetryLimit},
			Apps:               []telemetryAppStats{}, Commands: []telemetryCommandStats{}, Measurements: []telemetryMeasurementStats{}, Records: []cliTelemetryRecord{}, Events: []devtelemetry.Event{}, Warnings: []string{},
		}},
		{name: "harness.artifact", schemaRel: "docs/schemas/scenery.harness.artifact.schema.json", payload: artifactEvidencePayload},
		{name: "harness.self", schemaRel: "docs/schemas/scenery.harness.self.schema.json", payload: resp},
		{name: "harness.self.summary", schemaRel: "docs/schemas/scenery.harness.self.summary.schema.json", payload: buildHarnessSelfSummary(resp)},
		{name: "harness.toolchain", schemaRel: "docs/schemas/scenery.harness.toolchain.schema.json", payload: resp.Toolchain},
		{name: "harness.changed_area", schemaRel: "docs/schemas/scenery.harness.changed_area.schema.json", payload: resp.ChangedArea},
		{name: "harness.drift", schemaRel: "docs/schemas/scenery.harness.drift.schema.json", payload: resp.Drift},
		{name: "harness.test_timing", schemaRel: "docs/schemas/scenery.harness.test_timing.schema.json", payload: resp.TestTiming},
		{name: "harness.verification", schemaRel: "docs/schemas/scenery.harness.verification.schema.json", payload: resp.Verification},
		{name: "harness.fixture_matrix", schemaRel: "docs/schemas/scenery.harness.fixture_matrix.schema.json", payload: resp.FixtureMatrix},
		{name: "harness.schema_validation", schemaRel: "docs/schemas/scenery.harness.schema_validation.schema.json", payload: report},
		{name: "agent_context", schemaRel: "docs/schemas/scenery.agent_context.schema.json", payload: buildHarnessAgentContext(repoRoot, resp)},
		{name: "agent_context.summary", schemaRel: "docs/schemas/scenery.agent_context.summary.schema.json", payload: buildHarnessAgentContextSummary(resp, buildHarnessAgentContext(repoRoot, resp))},
	}
	// Exercise the source-wait failure branch nested in the call result as
	// well as the native test and module briefing payload shapes.
	dxFailure := map[string]any{"module": "quote", "file": "quote/service.ts", "line": 12, "column": 3, "stderr": "invalid implementation"}
	dxTiming := map[string]any{"generation": 1, "rebuilt_modules": []string{}, "skipped_modules": []string{"quote"}, "detect_ms": 10, "compile_ms": 30, "ready_ms": 0, "total_ms": 40}
	dxWait := withCLIPayloadIdentity("scenery.dev-runtime.wait", map[string]any{
		"ok": false, "outcome": "failed", "source_freshness": "stale", "target_source_snapshot_digest": strings.Repeat("a", 64),
		"compile_error": "invalid implementation", "build_failure": dxFailure, "rebuild_timing": dxTiming, "waited_ms": 1,
	})
	for _, fixture := range []struct {
		kind string
		data any
	}{
		{"scenery.db.query.result", withCLIPayloadIdentity("scenery.db.query.result", map[string]any{
			"service": "inventory", "schema": "warehouse", "columns": []string{"id"}, "rows": [][]any{{1}},
			"row_count": 1, "rows_affected": 0, "truncated": true, "duration_ms": 1,
		})},
		{"scenery.durable.run.result", withCLIPayloadIdentity("scenery.durable.run.result", map[string]any{
			"ok": true, "job_id": "job_123", "target": "inventory/execution/restock", "module": "inventory",
			"execution_kind": "durable", "state": "succeeded", "attempts": 1, "input": map[string]any{}, "output": map[string]any{},
			"trace_id": strings.Repeat("a", 32), "timed_out": false, "duration_ms": 2, "logs": []any{}, "spans": []any{},
		})},
		{"scenery.add.module.result", withCLIPayloadIdentity("scenery.add.module.result", map[string]any{
			"module": "inventory", "runtime": "go", "created_files": []string{"inventory/package.scn"},
			"updated_files": []string{"app.scn"}, "generated_roots": []string{"inventory/scenerycontract"}, "check_ok": true, "diagnostics": []any{},
		})},
		{"scenery.dev-runtime.wait", dxWait},
		{"scenery.call.result", withCLIPayloadIdentity("scenery.call.result", map[string]any{
			"target": "POST /api/quote", "ok": false, "http_status": 0, "headers": map[string]any{}, "duration_ms": 0,
			"generation": 0, "worker_pid": 0, "host_pid": 0, "trace_id": "", "logs": []any{}, "spans": []any{}, "source_wait": dxWait,
		})},
		{"scenery.context", withCLIPayloadIdentity("scenery.context", map[string]any{
			"module": "quote", "directory": "/tmp/app/quote", "runtime": "ts", "sources": []string{"quote/service.ts"},
			"generated_contract_root": "/tmp/app/quote/scenerycontract", "services": []any{}, "operations": []any{}, "types": []any{},
			"routes": []any{}, "internal_bindings": []any{}, "durable_executions": []any{}, "schedules": []any{},
			"events": []any{}, "publishers": []any{}, "subscriptions": []any{},
			"dependencies": map[string]any{"clients": []any{}, "sql": []any{}, "auth_policies": []any{}, "config_inputs": []string{}},
			"commands":     []string{"scenery test quote -o json"},
		})},
		{"scenery.test.result", withCLIPayloadIdentity("scenery.test.result", map[string]any{
			"ok": true, "app_root": "/tmp/app", "duration_ms": 30, "modules": []any{map[string]any{
				"module": "quote", "directory": "quote", "runtime": "python", "command": []string{"uv", "run", "--no-project", "python", "-m", "unittest"}, "ok": true, "duration_ms": 20,
				"database": map[string]any{"name": "scenery_test_quote_1234", "template": "scenery_tpl_app_12345678_1234", "clone_ms": 12},
			}},
			"database_template": map[string]any{"name": "scenery_tpl_app_12345678_1234", "template_hit": true, "setup_ms": 4},
			"test_host":         map[string]any{"url": "http://127.0.0.1:41234", "startup_ms": 28},
		})},
		{"scenery.replay.result", withCLIPayloadIdentity("scenery.replay.result", map[string]any{
			"ok": true, "mode": "live", "report_token": "rpt_" + strings.Repeat("a", 40), "status": "fixed",
			"original_cause": "division by zero", "invocation": map[string]any{
				"module": "quote", "runtime": "python", "service": "quote/service/quote", "operation": "quote/op/price",
				"mode": "direct", "contract_revision": digest, "generation": 1, "trace_id": strings.Repeat("b", 32),
			},
			"http_status": 200, "duration_ms": 14, "generation": 1, "trace_id": strings.Repeat("b", 32),
			"logs": []any{}, "spans": []any{},
		})},
		{"scenery.openapi.export", withCLIPayloadIdentity("scenery.openapi.export", map[string]any{
			"format": "json", "openapi_version": "3.1.1", "checked": false, "changed": []string{},
			"gateways": []any{map[string]any{
				"gateway": "app/http_gateway/public_api", "name": "public_api", "base_path": "/",
				"openapi_version": "3.1.1", "openapi_revision": digest, "http_surface_revision": digest,
				"operations": 1, "content_digest": digest, "document": map[string]any{"openapi": "3.1.1"},
			}},
		})},
		{"scenery.change.result", withCLIPayloadIdentity("scenery.change.result", map[string]any{
			"ok": true, "app_root": "/tmp/app", "mode": "preview", "baseline_ref": "main",
			"baseline_contract_revision": digest, "current_contract_revision": digest, "applied": false,
			"changes": []any{}, "impacts": []any{}, "actions": []any{}, "refusals": []any{},
			"rolling_upgrade": map[string]any{
				"ok": true, "baseline_ref": "main", "findings": []any{},
				"summary": map[string]any{
					"durable_executions_checked": 0, "openapi_gateways_checked": 1,
					"openapi_operations_checked": 2, "sql_migrations_checked": 0, "errors": 0, "warnings": 0,
				},
			},
		})},
		{"scenery.verify.result", withCLIPayloadIdentity("scenery.verify.result", map[string]any{
			"ok": true, "app_root": "/tmp/app", "contract_revision": digest, "duration_ms": 25,
			"rolling_upgrade": map[string]any{
				"ok": true, "baseline_ref": "main",
				"summary": map[string]any{
					"durable_executions_checked": 1, "openapi_gateways_checked": 1,
					"openapi_operations_checked": 2, "sql_migrations_checked": 1, "errors": 0, "warnings": 0,
				},
				"findings": []any{},
			},
			"fuzz": map[string]any{
				"ok": true, "duration_ms": 18, "concurrency": 4,
				"summary": map[string]any{
					"non_public_bindings_tested": 1, "auth_probes_executed": 3,
					"idempotent_ops_tested": 1, "database_branches_created": 3,
					"max_database_branch_ms": 14, "errors": 0, "warnings": 0,
				},
				"auth_probes":        []any{},
				"idempotency_probes": []any{},
				"findings":           []any{},
			},
		})},
	} {
		rel := "docs/schemas/" + fixture.kind + ".schema.json"
		items = append(items, struct {
			name, schemaRel string
			payload         any
		}{fixture.kind, rel, whenSchemaExists(rel, fixture.data)})
	}
	// Reporter artifacts can be nested inside a prepared-application probe's
	// summary. Validate their actual bytes, rather than only artifact headers.
	for _, reference := range harnessStructuredArtifacts(resp.Steps) {
		payload, err := harnessJSONFilePayload(filepath.Join(repoRoot, filepath.FromSlash(reference.Path)))
		if err != nil {
			report.Diagnostics = append(report.Diagnostics, checkDiagnostic{Stage: "schema validation", Severity: "error", File: reference.Path, Message: err.Error()})
			continue
		}
		items = append(items, struct {
			name, schemaRel string
			payload         any
		}{reference.Path, "docs/schemas/" + reference.Kind + ".schema.json", payload})
	}
	for _, item := range items {
		if harnessNilPayload(item.payload) {
			continue
		}
		schemaPath := filepath.Join(repoRoot, filepath.FromSlash(item.schemaRel))
		errs := validateHarnessJSONSchemaFile(schemaPath, item.payload)
		validation := harnessSchemaValidationItem{
			Name:   item.name,
			Schema: item.schemaRel,
			OK:     len(errs) == 0,
		}
		if len(errs) > 0 {
			validation.Error = strings.Join(errs, "; ")
			report.Diagnostics = append(report.Diagnostics, checkDiagnostic{
				Stage:           "schema validation",
				Severity:        "error",
				File:            filepath.ToSlash(schemaPath),
				Message:         item.name + " does not conform to " + item.schemaRel + ": " + validation.Error,
				SuggestedAction: "Update the JSON producer or schema so the contract matches.",
			})
		}
		report.Validated = append(report.Validated, validation)
	}
	return report
}

func harnessStructuredArtifacts(steps []harnessStep) []harnessEvidenceArtifact {
	encoded, _ := json.Marshal(steps)
	var value any
	_ = json.Unmarshal(encoded, &value)
	seen := map[string]bool{}
	var result []harnessEvidenceArtifact
	var visit func(any)
	visit = func(value any) {
		switch value := value.(type) {
		case map[string]any:
			kind, _ := value["kind"].(string)
			path, _ := value["path"].(string)
			if kind == harnessTestResultsKind && filepath.IsLocal(path) && strings.HasPrefix(path, ".scenery/harness/artifacts/") && !seen[path] {
				seen[path] = true
				result = append(result, harnessEvidenceArtifact{Path: path, Kind: kind})
			}
			for _, child := range value {
				visit(child)
			}
		case []any:
			for _, child := range value {
				visit(child)
			}
		}
	}
	visit(value)
	return result
}

func harnessJSONFilePayload(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, err
	}
	return payload, nil
}

func buildHarnessDoctorSchemaPayload(versionPayload versionResponse) doctorResponse {
	resp := doctorResponse{
		cliPayloadIdentity: newCLIPayloadIdentity(doctorResultKind),
		OK:                 true,
		Scenery:            versionPayload,
		App: &doctor.AppInfo{
			Root:       "/tmp/scenery-doctor-fixture",
			ConfigPath: "/tmp/scenery-doctor-fixture/.scenery.json",
			Name:       "doctorfixture",
			ID:         "doctorfixture",
		},
		Environment: doctor.Environment{
			GOOS:             "linux",
			GOARCH:           "amd64",
			NumCPU:           8,
			TotalMemoryBytes: 8 * 1024 * 1024 * 1024,
			Paths: []doctor.PathReport{{
				Kind:       "app_root",
				Path:       "/tmp/scenery-doctor-fixture",
				FreeBytes:  20 * 1024 * 1024 * 1024,
				TotalBytes: 40 * 1024 * 1024 * 1024,
			}},
		},
		Checks: []doctor.Check{
			{
				ID:       "os.runtime",
				Category: "host",
				Name:     "Operating system",
				Status:   doctor.StatusOK,
				Severity: doctor.SeverityInformational,
				Message:  "linux/amd64",
				Observed: map[string]any{"goos": "linux", "goarch": "amd64"},
			},
			{
				ID:       "tool.go",
				Category: "dependency",
				Name:     "Go toolchain",
				Status:   doctor.StatusOK,
				Severity: doctor.SeverityRequired,
				Message:  "go version go1.26.3 linux/amd64 at /usr/local/go/bin/go",
				Observed: map[string]any{"path": "/usr/local/go/bin/go", "version": "go version go1.26.3 linux/amd64"},
			},
		},
	}
	resp.Summary = doctor.Summarize(resp.Checks)
	return resp
}

func harnessNilPayload(value any) bool {
	if value == nil {
		return true
	}
	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

func countSchemaValidationErrors(items []harnessSchemaValidationItem) int {
	count := 0
	for _, item := range items {
		if !item.OK {
			count++
		}
	}
	return count
}
