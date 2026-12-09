package main

import (
	"testing"

	"scenery.sh/internal/graph"
)

func TestDedicatedComputeWorkerAndRoundRobinFairnessProjection(t *testing.T) {
	manifest := &graph.Manifest{
		Resources: []graph.Resource{
			{
				Address: "designs/service/designs",
				Module:  "designs",
				Kind:    "scenery.service",
				Name:    "designs",
				Origin:  graph.Origin{Kind: "authored"},
				Spec: map[string]any{
					"runtime":        "go",
					"implementation": map[string]any{"constructor": "NewService"},
				},
			},
			{
				Address: "designs/record/sim_in",
				Module:  "designs",
				Kind:    "scenery.record",
				Name:    "sim_in",
				Spec: map[string]any{
					"field": []any{
						map[string]any{"name": "tenant_id", "type": map[string]any{"$ref": "string"}},
					},
				},
			},
			{
				Address: "designs/operation/run_sim",
				Module:  "designs",
				Kind:    "scenery.operation",
				Name:    "run_sim",
				Spec: map[string]any{
					"service": map[string]any{"$ref": "service.designs"},
					"input":   map[string]any{"$ref": "record.sim_in"},
					"handler": map[string]any{"method": "RunSim"},
				},
			},
			{
				Address: "designs/execution/run_sim_durable",
				Module:  "designs",
				Kind:    "scenery.execution",
				Name:    "run_sim_durable",
				Spec: map[string]any{
					"operation":        map[string]any{"$ref": "operation.run_sim"},
					"mode":             "durable",
					"engine":           map[string]any{"$ref": "execution_engine.jobs"},
					"dedicated_worker": true,
					"concurrency": map[string]any{
						"key":           map[string]any{"$ref": "input.tenant_id"},
						"limit":         4,
						"per_key_limit": 2,
						"fairness":      "round_robin",
					},
				},
			},
		},
	}

	services, err := projectWorkerServicesForMode(manifest, "packed")
	if err != nil {
		t.Fatalf("projectWorkerServicesForMode failed: %v", err)
	}
	if len(services) != 1 {
		t.Fatalf("expected 1 service, got %d", len(services))
	}
	dur := services[0].Durable["designs/execution/run_sim_durable"]
	if dur.Process == "" || dur.Process == services[0].Process {
		t.Fatalf("expected isolated compute process != %q, got %q", services[0].Process, dur.Process)
	}
	if dur.Registration.Fairness != "round_robin" {
		t.Fatalf("expected Fairness=round_robin, got %q", dur.Registration.Fairness)
	}
}
