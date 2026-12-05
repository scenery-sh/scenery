package generate

import (
	"strings"
	"testing"

	"scenery.sh/internal/compiler"
)

func TestTypeScriptClientEmitsBrandNeutralProblemErrorUnwrapAndOrThrow(t *testing.T) {
	t.Parallel()

	operation := Resource{
		Address: "items/operation/get_item",
		Module:  "items",
		Kind:    "scenery.operation",
		Name:    "get_item",
		Origin:  Origin{Kind: "authored"},
		Spec: map[string]any{
			"input":  map[string]any{"$ref": "std.type.unit"},
			"result": map[string]any{"name": "success", "type": map[string]any{"$ref": "string"}},
			"error":  map[string]any{"name": "not_found", "type": map[string]any{"$ref": "std.type.problem"}},
		},
	}
	binding := Resource{
		Address: "items/binding/get_item_http",
		Module:  "items",
		Kind:    "scenery.binding",
		Name:    "get_item_http",
		Origin: Origin{
			Kind: "expanded",
			ExpansionLineage: []compiler.ExpansionStep{{
				Generator:               "items/operation/get_item",
				GeneratorSchemaRevision: "scenery.operation",
				Key:                     "http",
			}},
		},
		Spec: map[string]any{
			"gateway":   map[string]any{"$ref": "http_gateway.public"},
			"operation": map[string]any{"$ref": "operation.get_item"},
			"protocol":  "http",
			"delivery":  "call",
			"http": map[string]any{
				"method": "GET",
				"path":   "/items",
				"response": []any{
					map[string]any{"name": "success", "when": map[string]any{"$ref": "result.success"}, "status": "200", "body": map[string]any{"codec": "json", "from": map[string]any{"$ref": "result.success"}}},
					map[string]any{"name": "not_found", "when": map[string]any{"$ref": "error.not_found"}, "status": "404", "body": map[string]any{"codec": "problem_json", "from": map[string]any{"$ref": "error.not_found"}}},
				},
			},
		},
	}
	target := Resource{
		Name: "public",
		Kind: "scenery.typescript-client",
		Spec: map[string]any{
			"gateways": []any{map[string]any{"$ref": "http_gateway.public"}},
		},
	}

	selected := publicHTTPBindings([]Resource{operation, binding}, target)
	if len(selected) != 1 || selected[0].Address != binding.Address {
		t.Fatalf("publicHTTPBindings skipped operation-expanded HTTP binding: %#v", selected)
	}

	typesSrc := renderTSTypes([]Resource{operation}, selected)
	runtimeSrc := renderTSRuntime(allTSRuntimeCapabilities())
	clientSrc := renderTSClient(target, selected, []Resource{operation})

	for label, source := range map[string]string{"types.ts": typesSrc, "runtime.ts": runtimeSrc, "client.ts": clientSrc} {
		if strings.Contains(strings.ToLower(source), "scenery") {
			t.Fatalf("%s leaked framework branding", label)
		}
	}
	for _, want := range []string{
		"export class ProblemError extends Error",
		"export function isProblemError(error: unknown): error is ProblemError",
		"export type OutcomeValue<T>",
		"export function unwrap<T extends { readonly kind: string; readonly name: string }>(outcome: T): OutcomeValue<T>",
		"export function createThrowingClient<T extends object, R>",
	} {
		if !strings.Contains(runtimeSrc, want) {
			t.Fatalf("runtime.ts missing %q", want)
		}
	}
	for _, want := range []string{
		"export interface PublicClientThrowing {",
		"readonly getItem: (_input: Types.GetItemInput, options?: Runtime.CallOptions) => Promise<Runtime.OutcomeValue<Types.GetItemOutcome>>;",
		"readonly orThrow: PublicClientThrowing;",
		"this.orThrow = Runtime.createThrowingClient<PublicClient, PublicClientThrowing>(this, Object.keys(bindings));",
	} {
		if !strings.Contains(clientSrc, want) {
			t.Fatalf("client.ts missing %q:\n%s", want, clientSrc)
		}
	}
}
