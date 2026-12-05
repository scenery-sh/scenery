package generate

import (
	"strings"
	"testing"
)

func TestGoContractAndWorkerEmitProblemErrorDispatch(t *testing.T) {
	t.Parallel()

	opWithProblems := Resource{
		Address: "items/operation/get_item",
		Module:  "items",
		Name:    "get_item",
		Kind:    "scenery.operation",
		Spec: map[string]any{
			"service": map[string]any{"$ref": "service.items"},
			"input":   map[string]any{"$ref": "std.type.unit"},
			"handler": map[string]any{"method": "GetItem"},
			"result":  map[string]any{"name": "success", "type": map[string]any{"$ref": "string"}},
			"error": []any{
				map[string]any{"name": "invalid_input", "type": map[string]any{"$ref": "std.type.problem"}},
				map[string]any{"name": "not_found", "type": map[string]any{"$ref": "std.type.problem"}},
			},
		},
	}
	opWithoutProblems := Resource{
		Address: "items/operation/ping",
		Module:  "items",
		Name:    "ping",
		Kind:    "scenery.operation",
		Spec: map[string]any{
			"service": map[string]any{"$ref": "service.items"},
			"input":   map[string]any{"$ref": "std.type.unit"},
			"handler": map[string]any{"method": "Ping"},
			"result":  map[string]any{"name": "ok", "type": map[string]any{"$ref": "string"}},
		},
	}

	var api strings.Builder
	renderOperationAPI(&api, opWithProblems, goType, false)
	renderOperationAPI(&api, opWithoutProblems, goType, false)
	apiSource := api.String()

	for _, want := range []string{
		"func MatchGetItemProblemError(err error) (GetItemOutcome, bool)",
		`case "invalid_input":`,
		"return GetItemInvalidInput{Problem: problemErr.NormalizedProblem()}, true",
		`case "not_found":`,
		"return GetItemNotFound{Problem: problemErr.NormalizedProblem()}, true",
	} {
		if !strings.Contains(apiSource, want) {
			t.Fatalf("generated contract API missing %q:\n%s", want, apiSource)
		}
	}
	if strings.Contains(apiSource, "MatchPingProblemError") {
		t.Fatalf("operation without problem errors should not emit MatchPingProblemError:\n%s", apiSource)
	}

	var worker strings.Builder
	renderWorkerOperations(&worker, []Resource{opWithProblems, opWithoutProblems}, nil)
	workerSource := worker.String()
	if !strings.Contains(workerSource, "contract.MatchGetItemProblemError(err)") {
		t.Fatalf("worker adapter missing problem error dispatch:\n%s", workerSource)
	}
	if !strings.Contains(workerSource, "_ = stream.Close()") {
		t.Fatalf("worker adapter does not close byte stream before returning matched ProblemError:\n%s", workerSource)
	}
	if strings.Contains(workerSource, "MatchPingProblemError") {
		t.Fatalf("worker adapter unexpectedly dispatched problem errors for ping:\n%s", workerSource)
	}
}
