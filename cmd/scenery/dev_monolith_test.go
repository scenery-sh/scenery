package main

import (
	"testing"

	"scenery.sh/internal/graph"
)

func TestProjectWorkerServicesDevMonolithCollapsesGoServices(t *testing.T) {
	authored := graph.Origin{Kind: "authored"}
	manifest := &graph.Manifest{
		Resources: []graph.Resource{
			{
				Address: "a/service/a", Module: "a", Name: "a", Kind: "scenery.service", Origin: authored,
				Spec: map[string]any{"runtime": "go", "worker_group": "core", "implementation": map[string]any{"constructor": "NewService"}},
			},
			{
				Address: "a/operation/ping", Module: "a", Name: "ping", Kind: "scenery.operation", Origin: authored,
				Spec: map[string]any{"service": map[string]any{"$ref": "service.a"}, "input": map[string]any{"$ref": "std.type.unit"}, "handler": map[string]any{"method": "Ping"}},
			},
			{
				Address: "b/service/b", Module: "b", Name: "b", Kind: "scenery.service", Origin: authored,
				Spec: map[string]any{"runtime": "go", "implementation": map[string]any{"constructor": "NewService"}},
			},
			{
				Address: "b/operation/pong", Module: "b", Name: "pong", Kind: "scenery.operation", Origin: authored,
				Spec: map[string]any{"service": map[string]any{"$ref": "service.b"}, "input": map[string]any{"$ref": "std.type.unit"}, "handler": map[string]any{"method": "Pong"}},
			},
			{
				Address: "c/service/c", Module: "c", Name: "c", Kind: "scenery.service", Origin: authored,
				Spec: map[string]any{"runtime": "rust", "implementation": map[string]any{"constructor": "NewService"}},
			},
			{
				Address: "c/operation/rust_op", Module: "c", Name: "rust_op", Kind: "scenery.operation", Origin: authored,
				Spec: map[string]any{"service": map[string]any{"$ref": "service.c"}, "input": map[string]any{"$ref": "std.type.unit"}, "handler": map[string]any{"method": "RustOp"}},
			},
		},
	}

	isolated, err := projectWorkerServicesForRole(manifest, false)
	if err != nil {
		t.Fatalf("isolated projectWorkerServicesForRole failed: %v", err)
	}
	if len(isolated) != 3 {
		t.Fatalf("expected 3 services, got %d", len(isolated))
	}
	if isolated[0].Process == isolated[1].Process {
		t.Fatalf("expected distinct processes in isolated mode, both got %q", isolated[0].Process)
	}

	monolith, err := projectWorkerServicesForRole(manifest, true)
	if err != nil {
		t.Fatalf("monolith projectWorkerServicesForRole failed: %v", err)
	}
	if monolith[0].Process != monolith[1].Process {
		t.Fatalf("expected Go services to share dev-monolith process, got %q vs %q", monolith[0].Process, monolith[1].Process)
	}
	if monolith[0].Process == monolith[2].Process {
		t.Fatalf("expected Rust service to remain in its own process, got shared %q", monolith[2].Process)
	}
}
