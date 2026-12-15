package generate

import "testing"

func TestGoContractClosureEmbedsAppSharedTypes(t *testing.T) {
	appRecord := Resource{
		Address: "app/record/pagination",
		Module:  "app",
		Name:    "pagination",
		Kind:    "scenery.record",
		Spec: map[string]any{
			"field": []any{map[string]any{"name": "limit", "type": map[string]any{"$ref": "int32"}}},
		},
	}
	op := Resource{
		Address: "orders/operation/list",
		Module:  "orders",
		Name:    "list",
		Kind:    "scenery.operation",
		Spec: map[string]any{
			"input": map[string]any{"$ref": "record.pagination"},
		},
	}
	all := []Resource{appRecord, op}
	local := []Resource{op}
	closure, embedded, err := goContractTypeClosure("orders", local, newResourceIndex(all), nil)
	if err != nil {
		t.Fatalf("goContractTypeClosure failed: %v", err)
	}
	if !embedded["app/record/pagination"] {
		t.Fatalf("expected app/record/pagination to be embedded in closure, embedded=%+v", embedded)
	}
	found := false
	for _, r := range closure {
		if r.Address == "app/record/pagination" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected app/record/pagination in closure resources, got %+v", closure)
	}
	resolver := newGoContractTypeResolver("orders", all, embedded)
	if got := resolver.Type(map[string]any{"$ref": "record.pagination"}); got != "Pagination" {
		t.Fatalf("expected Pagination, got %q", got)
	}
	if err := resolver.Err(); err != nil {
		t.Fatalf("unexpected resolver error: %v", err)
	}

	// Cross-module client projection must resolve app-root fallback before rewriting to module/<kind>/<name>.
	byAddr := resourcesByAddress(&Manifest{Resources: all})
	qualified := qualifyProjectedGoTypes(op, byAddr)
	if ref := refString(qualified["input"]); ref != "app/record/pagination" {
		t.Fatalf("expected app/record/pagination, got %q", ref)
	}
}
