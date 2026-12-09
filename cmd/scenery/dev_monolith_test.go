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

	isolated, err := projectWorkerServicesForMode(manifest, "isolated")
	if err != nil {
		t.Fatalf("isolated projectWorkerServicesForMode failed: %v", err)
	}
	if len(isolated) != 3 {
		t.Fatalf("expected 3 services, got %d", len(isolated))
	}
	if isolated[0].Process == isolated[1].Process {
		t.Fatalf("expected distinct processes in isolated mode, both got %q", isolated[0].Process)
	}

	monolith, err := projectWorkerServicesForMode(manifest, "monolith")
	if err != nil {
		t.Fatalf("monolith projectWorkerServicesForMode failed: %v", err)
	}
	if monolith[0].Process != monolith[1].Process {
		t.Fatalf("expected Go services to share dev-monolith process, got %q vs %q", monolith[0].Process, monolith[1].Process)
	}
	if monolith[0].Process == monolith[2].Process {
		t.Fatalf("expected Rust service to remain in its own process, got shared %q", monolith[2].Process)
	}
}

func TestProjectWorkerServicesPackedDefaultAndProcessIsolation(t *testing.T) {
	authored := graph.Origin{Kind: "authored"}
	manifest := &graph.Manifest{
		Resources: []graph.Resource{
			{
				Address: "a/service/a", Module: "a", Name: "a", Kind: "scenery.service", Origin: authored,
				Spec: map[string]any{"runtime": "go", "implementation": map[string]any{"constructor": "NewService"}},
			},
			{
				Address: "a/operation/op", Module: "a", Name: "op", Kind: "scenery.operation", Origin: authored,
				Spec: map[string]any{"service": map[string]any{"$ref": "service.a"}, "input": map[string]any{"$ref": "std.type.unit"}, "handler": map[string]any{"method": "Op"}},
			},
			{
				Address: "b/service/b", Module: "b", Name: "b", Kind: "scenery.service", Origin: authored,
				Spec: map[string]any{"runtime": "go", "implementation": map[string]any{"constructor": "NewService"}},
			},
			{
				Address: "b/operation/op", Module: "b", Name: "op", Kind: "scenery.operation", Origin: authored,
				Spec: map[string]any{"service": map[string]any{"$ref": "service.b"}, "input": map[string]any{"$ref": "std.type.unit"}, "handler": map[string]any{"method": "Op"}},
			},
			{
				Address: "c/service/c", Module: "c", Name: "c", Kind: "scenery.service", Origin: authored,
				Spec: map[string]any{"runtime": "go", "isolation": "process", "implementation": map[string]any{"constructor": "NewService"}},
			},
			{
				Address: "c/operation/op", Module: "c", Name: "op", Kind: "scenery.operation", Origin: authored,
				Spec: map[string]any{"service": map[string]any{"$ref": "service.c"}, "input": map[string]any{"$ref": "std.type.unit"}, "handler": map[string]any{"method": "Op"}},
			},
			{
				Address: "d/service/d", Module: "d", Name: "d", Kind: "scenery.service", Origin: authored,
				Spec: map[string]any{"runtime": "go", "worker_group": "custom", "implementation": map[string]any{"constructor": "NewService"}},
			},
			{
				Address: "d/operation/op", Module: "d", Name: "op", Kind: "scenery.operation", Origin: authored,
				Spec: map[string]any{"service": map[string]any{"$ref": "service.d"}, "input": map[string]any{"$ref": "std.type.unit"}, "handler": map[string]any{"method": "Op"}},
			},
		},
	}

	packed, err := projectWorkerServices(manifest)
	if err != nil {
		t.Fatalf("projectWorkerServices failed: %v", err)
	}
	byAddr := map[string]string{}
	for _, svc := range packed {
		byAddr[svc.Address] = svc.Process
	}
	if byAddr["a/service/a"] != byAddr["b/service/b"] {
		t.Fatalf("expected ungrouped Go services to pack together by default: a=%q b=%q", byAddr["a/service/a"], byAddr["b/service/b"])
	}
	if byAddr["c/service/c"] == byAddr["a/service/a"] {
		t.Fatalf("expected isolation=process service c to stay out of packed group: %q", byAddr["c/service/c"])
	}
	if byAddr["d/service/d"] == byAddr["a/service/a"] || byAddr["d/service/d"] == byAddr["c/service/c"] {
		t.Fatalf("expected explicit worker_group=custom service d to stay in its own group: %q", byAddr["d/service/d"])
	}
}
