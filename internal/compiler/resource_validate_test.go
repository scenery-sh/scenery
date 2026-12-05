package compiler

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOperationIdempotencyRequiresOrderedTypedKeyComponents(t *testing.T) {
	tests := []struct {
		name string
		spec map[string]any
		want bool
	}{
		{name: "absent", spec: map[string]any{}, want: true},
		{name: "wrong block shape", spec: map[string]any{"idempotency": "keyed"}},
		{name: "none", spec: map[string]any{"idempotency": map[string]any{"mode": "none"}}, want: true},
		{
			name: "keyed",
			spec: map[string]any{"idempotency": map[string]any{
				"mode": "keyed",
				"key":  []any{map[string]any{"$expression": "input.tenant_id"}, map[string]any{"$expression": "input.scene_id"}},
			}},
			want: true,
		},
		{name: "missing key", spec: map[string]any{"idempotency": map[string]any{"mode": "keyed"}}},
		{name: "empty key", spec: map[string]any{"idempotency": map[string]any{"mode": "keyed", "key": []any{}}}},
		{name: "scalar key", spec: map[string]any{"idempotency": map[string]any{"mode": "keyed", "key": map[string]any{"$expression": "input.scene_id"}}}},
		{name: "literal component", spec: map[string]any{"idempotency": map[string]any{"mode": "keyed", "key": []any{"scene"}}}},
		{name: "computed component", spec: map[string]any{"idempotency": map[string]any{"mode": "keyed", "key": []any{map[string]any{"$expression": "input.scene_id + input.tenant_id"}}}}},
		{name: "non-input component", spec: map[string]any{"idempotency": map[string]any{"mode": "keyed", "key": []any{map[string]any{"$expression": "principal.uid"}}}}},
		{name: "missing input field", spec: map[string]any{"idempotency": map[string]any{"mode": "keyed", "key": []any{map[string]any{"$expression": "input.missing"}}}}},
		{name: "nested input field", spec: map[string]any{"idempotency": map[string]any{"mode": "keyed", "key": []any{map[string]any{"$expression": "input.scene_id.value"}}}}},
		{name: "unit input", spec: map[string]any{"input": map[string]any{"$ref": "std.type.unit"}, "idempotency": map[string]any{"mode": "keyed", "key": []any{map[string]any{"$expression": "input.scene_id"}}}}},
		{name: "none with key", spec: map[string]any{"idempotency": map[string]any{"mode": "none", "key": []any{map[string]any{"$expression": "input.scene_id"}}}}},
	}
	input := Resource{Address: "house/record/process_input", Module: "house", Name: "process_input", Kind: "scenery.record", Spec: map[string]any{"field": []any{
		map[string]any{"name": "tenant_id", "type": map[string]any{"$ref": "string"}},
		map[string]any{"name": "scene_id", "type": map[string]any{"$ref": "string"}},
	}}}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			spec := cloneMapValue(test.spec)
			if spec["input"] == nil {
				spec["input"] = map[string]any{"$ref": "record.process_input"}
			}
			operation := Resource{Address: "house/operation/process", Module: "house", Name: "process", Kind: "scenery.operation", Spec: spec}
			diagnostics := validateResourceSemantics([]Resource{input, operation})
			if got := !hasDiagnostic(diagnostics, "SCN2003"); got != test.want {
				t.Fatalf("valid = %t, want %t; diagnostics=%#v", got, test.want, diagnostics)
			}
		})
	}
}

func TestProfileValidationRejectsIncompleteDurableAndTriggerResources(t *testing.T) {
	resources := []Resource{
		{Address: "house/execution/process", Module: "house", Kind: "scenery.execution", Spec: map[string]any{"operation": map[string]any{"$ref": "operation.process"}, "mode": "durable", "revision": "0"}},
		{Address: "house/schedule/nightly", Module: "house", Kind: "scenery.schedule", Spec: map[string]any{"trigger": map[string]any{}, "invoke": map[string]any{}}},
		{Address: "house/binding/internal", Module: "house", Kind: "scenery.binding", Spec: map[string]any{"protocol": "internal", "delivery": "enqueue", "internal": map[string]any{"visibility": "application"}}},
	}
	diagnostics := validateResourceSemantics(resources)
	for _, code := range []string{"SCN2201", "SCN2202", "SCN2203", "SCN2301", "SCN2302", "SCN2401", "SCN2402"} {
		if !hasDiagnostic(diagnostics, code) {
			t.Errorf("missing %s in %#v", code, diagnostics)
		}
	}
}

func TestProfileValidationRejectsIncompatibleExecutionDelivery(t *testing.T) {
	resources := []Resource{
		{Address: "house/operation/process", Module: "house", Kind: "scenery.operation", Name: "process", Spec: map[string]any{}},
		{Address: "house/operation/other", Module: "house", Kind: "scenery.operation", Name: "other", Spec: map[string]any{}},
		{Address: "house/execution/process", Module: "house", Kind: "scenery.execution", Name: "process", Spec: map[string]any{"operation": map[string]any{"$ref": "operation.process"}, "mode": "direct"}},
		{Address: "house/binding/process", Module: "house", Kind: "scenery.binding", Name: "process", Spec: map[string]any{
			"operation": map[string]any{"$ref": "operation.other"}, "execution": map[string]any{"$ref": "execution.process"}, "protocol": "internal", "delivery": "enqueue",
			"authentication": map[string]any{"$ref": "std.authentication.inherit"}, "authorization": map[string]any{"$ref": "std.authorization.public"}, "pipeline": map[string]any{"$ref": "std.pipeline.empty"},
			"internal": map[string]any{"visibility": "application", "principal": "inherit"},
		}},
	}
	diagnostics := validateResourceSemantics(resources)
	for _, code := range []string{"SCN2403", "SCN2404"} {
		if !hasDiagnostic(diagnostics, code) {
			t.Errorf("missing %s in %#v", code, diagnostics)
		}
	}
}

func TestProfileValidationEnforcesDurableEngineAndKeySemantics(t *testing.T) {
	resources := []Resource{
		{Address: "app/data_source/not_an_engine", Module: "app", Kind: "scenery.data-source", Name: "not_an_engine", Spec: map[string]any{}},
		{Address: "house/operation/process", Module: "house", Kind: "scenery.operation", Name: "process", Spec: map[string]any{
			"idempotency": map[string]any{"mode": "keyed", "key": []any{map[string]any{"$expression": "input.id"}}},
		}},
		{Address: "house/execution/process", Module: "house", Kind: "scenery.execution", Name: "process", Spec: map[string]any{
			"operation": map[string]any{"$ref": "operation.process"}, "mode": "durable", "engine": map[string]any{"$ref": "app/data_source/not_an_engine"},
			"revision": "1", "timeout": "10s", "lease": "20s", "attempts": "0",
			"retry":       map[string]any{"strategy": "exponential", "initial": "2s", "factor": "1", "maximum": "1s"},
			"retention":   map[string]any{"success": "0s", "failure": "1d"},
			"concurrency": map[string]any{"key": map[string]any{"$expression": "principal.uid"}, "limit": "0"},
		}},
	}
	diagnostics := validateResourceSemantics(resources)
	for _, code := range []string{"SCN2205", "SCN2206", "SCN2207", "SCN2208", "SCN2209"} {
		if !hasDiagnostic(diagnostics, code) {
			t.Errorf("missing %s in %#v", code, diagnostics)
		}
	}
}

func TestProfileValidationRejectsIncompleteUIResources(t *testing.T) {
	resources := []Resource{
		{Address: "house/page/detail", Module: "house", Kind: "scenery.page", Spec: map[string]any{}},
		{Address: "house/renderer/detail", Module: "house", Kind: "scenery.renderer", Spec: map[string]any{}},
	}
	diagnostics := validateResourceSemantics(resources)
	for _, code := range []string{"SCN2601", "SCN2602"} {
		if !hasDiagnostic(diagnostics, code) {
			t.Errorf("missing %s in %#v", code, diagnostics)
		}
	}
}

func TestDurableRetryOnTimeoutAndOnFailureValidation(t *testing.T) {
	t.Parallel()

	compile := func(t *testing.T, extra string) *Result {
		t.Helper()
		root := t.TempDir()
		app := `application "durable_hooks" {}
provider "durable" { source = "registry.scenery.dev/core/durable" }
execution_engine "tasks" {
  provider = provider.durable
  lifecycle = "managed"
  require_capabilities = ["execution.durable/v1"]
}
module "jobs" {
  source = "./jobs"
  inputs = { tasks = execution_engine.tasks }
}
`
		pkg := `package "jobs" {
  go_contract { import_path = "example.test/durable/jobs" }
}
input "tasks" {
  type = resource_ref("execution_engine")
  phase = "deployment"
  requires = ["execution.durable/v1"]
}
service "jobs" {
  runtime = "go"
  implementation { constructor = "NewService" }
}
record "job_input" {
  field "run_id" { type = string }
}
record "job_failed_input" {
  field "job_id" { type = string }
  field "task_name" { type = string }
  field "attempt" { type = int32 }
  field "reason" { type = string }
  field "error" { type = string }
  field "input" { type = record.job_input }
}
operation "run" {
  service = service.jobs
  input = record.job_input
  handler { method = "Run" }
  result "ok" { type = std.type.unit }
}
operation "run_failed" {
  service = service.jobs
  input = record.job_failed_input
  handler { method = "RunFailed" }
  result "ok" { type = std.type.unit }
}
execution "run_failed_durable" {
  operation = operation.run_failed
  mode = "durable"
  engine = var.tasks
  revision = 1
  timeout = "1m"
  lease = "30s"
  attempts = 2
  retry { strategy = "none" }
  retention {
    success = "1d"
    failure = "7d"
  }
}
` + extra
		if err := os.WriteFile(filepath.Join(root, appFilename), []byte(app), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "jobs"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "jobs", packageFilename), []byte(pkg), 0o644); err != nil {
			t.Fatal(err)
		}
		lockPlan, err := PlanBuiltinProviderLocks(root)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "app.lock.scn"), lockPlan.After, 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := Compile(root)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	t.Run("valid retry.on_timeout and on_failure", func(t *testing.T) {
		res := compile(t, `
execution "run_durable" {
  operation = operation.run
  mode = "durable"
  engine = var.tasks
  revision = 1
  timeout = "1m"
  lease = "30s"
  attempts = 3
  retry {
    strategy = "exponential"
    initial = "1s"
    factor = 2
    maximum = "10s"
    on_timeout = true
  }
  retention {
    success = "1d"
    failure = "7d"
  }
  on_failure { execution = execution.run_failed_durable }
}
`)
		if !res.Valid() {
			t.Fatalf("expected valid, got diagnostics: %#v", res.Diagnostics)
		}
	})

	t.Run("rejects retry.on_timeout with strategy none", func(t *testing.T) {
		res := compile(t, `
execution "run_durable" {
  operation = operation.run
  mode = "durable"
  engine = var.tasks
  revision = 1
  timeout = "1m"
  lease = "30s"
  attempts = 2
  retry {
    strategy = "none"
    on_timeout = true
  }
  retention {
    success = "1d"
    failure = "7d"
  }
}
`)
		if !hasDiagnostic(res.Diagnostics, "SCN2208") {
			t.Fatalf("expected SCN2208, got %#v", res.Diagnostics)
		}
	})

	t.Run("rejects self-targeting on_failure", func(t *testing.T) {
		res := compile(t, `
execution "run_durable" {
  operation = operation.run
  mode = "durable"
  engine = var.tasks
  revision = 1
  timeout = "1m"
  lease = "30s"
  attempts = 2
  retry { strategy = "none" }
  retention {
    success = "1d"
    failure = "7d"
  }
  on_failure { execution = execution.run_durable }
}
`)
		if !hasDiagnostic(res.Diagnostics, "SCN2211") {
			t.Fatalf("expected SCN2211, got %#v", res.Diagnostics)
		}
	})

	t.Run("rejects mismatched on_failure input record", func(t *testing.T) {
		res := compile(t, `
operation "bad_failed" {
  service = service.jobs
  input = record.job_input
  handler { method = "BadFailed" }
  result "ok" { type = std.type.unit }
}
execution "bad_failed_durable" {
  operation = operation.bad_failed
  mode = "durable"
  engine = var.tasks
  revision = 1
  timeout = "1m"
  lease = "30s"
  attempts = 1
  retry { strategy = "none" }
  retention {
    success = "1d"
    failure = "7d"
  }
}
execution "run_durable" {
  operation = operation.run
  mode = "durable"
  engine = var.tasks
  revision = 1
  timeout = "1m"
  lease = "30s"
  attempts = 2
  retry { strategy = "none" }
  retention {
    success = "1d"
    failure = "7d"
  }
  on_failure { execution = execution.bad_failed_durable }
}
`)
		if !hasDiagnostic(res.Diagnostics, "SCN2211") {
			t.Fatalf("expected SCN2211, got %#v", res.Diagnostics)
		}
	})
}
