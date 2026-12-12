package generate

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// scenarioFixture is a document client with a nested snake_case revision,
// int32 and int64 fields, optional and nullable values, and a declared error.
func scenarioFixture() (Resource, []Resource, []Resource) {
	ref := func(value string) map[string]any { return map[string]any{"$ref": value} }
	expr := func(value string) map[string]any { return map[string]any{"$expression": value} }
	field := func(name string, typ map[string]any) map[string]any { return map[string]any{"name": name, "type": typ} }
	revision := Resource{Address: "docs/record/revision", Module: "docs", Kind: "scenery.record", Name: "revision", Spec: map[string]any{"field": []any{
		field("version", ref("int32")),
		field("size_bytes", ref("int64")),
	}}}
	document := Resource{Address: "docs/record/document", Module: "docs", Kind: "scenery.record", Name: "document", Spec: map[string]any{"field": []any{
		field("document_id", ref("string")),
		field("current_revision", ref("record.revision")),
		field("previous_revision", expr("optional(record.revision)")),
		field("archived_at", expr("nullable(int64)")),
	}}}
	lookup := Resource{Address: "docs/record/lookup", Module: "docs", Kind: "scenery.record", Name: "lookup", Spec: map[string]any{"field": []any{
		field("document_id", ref("string")),
	}}}
	operation := Resource{Address: "docs/operation/get_document", Module: "docs", Kind: "scenery.operation", Name: "get_document", Spec: map[string]any{
		"input":  ref("record.lookup"),
		"result": map[string]any{"name": "found", "type": ref("record.document")},
		"error":  map[string]any{"name": "missing", "type": ref("std.type.problem")},
	}}
	binding := Resource{Address: "docs/binding/get_document", Module: "docs", Kind: "scenery.binding", Name: "get_document", Spec: map[string]any{
		"operation": ref("operation.get_document"), "delivery": "call",
		"http": map[string]any{"method": "GET", "path": "/documents/{document_id}",
			"path_parameter": map[string]any{"name": "document_id", "to": ref("operation.get_document.input.document_id")},
			"response": []any{
				map[string]any{"name": "found", "when": ref("result.found"), "status": "200", "body": map[string]any{"codec": "json", "from": ref("result.found")}},
				map[string]any{"name": "missing", "when": ref("error.missing"), "status": "404", "body": map[string]any{"codec": "problem_json", "from": ref("error.missing")}},
			}},
	}}
	return Resource{Name: "docs_api"}, []Resource{binding}, []Resource{revision, document, lookup, operation}
}

func TestTypeScriptTestingRendersOfflineScenarioHelpers(t *testing.T) {
	target, bindings, resources := scenarioFixture()
	source := renderTSTesting(target, tsClientMethods(bindings, resources))
	for _, want := range []string{
		`import { DocsApiClient, bindings, typeRegistry, type DocsApiClientOptions } from "./client.js";`,
		"readonly getDocument: Types.GetDocumentOutcome;",
		"export async function outcomeResponse<M extends ScenarioMethod>",
		"export function createScenarioClient(scenarios: readonly Scenario[], options?: ScenarioClientOptions)",
		"Runtime.encodeTypedJSON(payload, candidate.body.value, typeRegistry)",
		"Runtime.matchResponse(response.clone(), binding, typeRegistry)",
	} {
		if !strings.Contains(source, want) {
			t.Fatalf("testing.ts missing %q:\n%s", want, source)
		}
	}
	if strings.Contains(source, "globalThis.fetch(") || strings.Contains(source, "__CLIENT__") {
		t.Fatalf("testing.ts must not reach the network or leak placeholders:\n%s", source)
	}
	client := renderTSClient(target, bindings, resources)
	if !strings.Contains(client, "export { bindings, typeRegistry };") {
		t.Fatalf("client.ts does not expose binding metadata to testing.ts:\n%s", client)
	}
}

func TestTypeScriptTestingScenariosRunAgainstGeneratedClient(t *testing.T) {
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("bun not available; skipping generated scenario verification")
	}
	target, bindings, resources := scenarioFixture()
	root := t.TempDir()
	generated := filepath.Join(root, "generated")
	files := map[string]string{
		"types.ts":   renderTSTypes(resources, bindings),
		"runtime.ts": renderTSRuntime(tsRuntimeCapabilitiesFor(target, bindings, resources)),
		"client.ts":  renderTSClient(target, bindings, resources),
		"testing.ts": renderTSTesting(target, tsClientMethods(bindings, resources)),
	}
	if err := os.MkdirAll(generated, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, source := range files {
		if err := os.WriteFile(filepath.Join(generated, name), []byte(source), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	testFile := filepath.Join(root, "scenario.test.ts")
	if err := os.WriteFile(testFile, []byte(typeScriptScenarioTest), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bunPath, "test", "--no-env-file", testFile)
	cmd.Dir = root
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bun test failed: %v\n%s", err, output)
	}
}

const typeScriptScenarioTest = `import { describe, expect, test } from "bun:test";
import { ClientError } from "./generated/runtime.ts";
import { createScenarioClient, outcomeResponse, ScenarioError } from "./generated/testing.ts";

const found = {
  kind: "result",
  name: "found",
  value: { documentId: "doc-1", currentRevision: { version: 1, sizeBytes: 9007199254740993n }, archivedAt: null },
} as const;

describe("generated scenario helpers", () => {
  test("encode a typed nested outcome to the exact wire form", async () => {
    const response = await outcomeResponse("getDocument", found);
    expect(response.status).toBe(200);
    expect(response.headers.get("content-type")).toBe("application/json");
    expect(await response.text()).toBe('{"archived_at":null,"current_revision":{"size_bytes":"9007199254740993","version":1},"document_id":"doc-1"}');
  });

  test("serve typed outcomes through the real client offline", async () => {
    const scenario = createScenarioClient([
      { method: "getDocument", outcome: found },
      { method: "getDocument", outcome: { kind: "result", name: "found", value: { documentId: "doc-2", currentRevision: { version: 3, sizeBytes: 1n }, previousRevision: { version: 2, sizeBytes: 0n }, archivedAt: 5n } } },
      { method: "getDocument", outcome: { kind: "error", name: "missing", problem: { code: "docs.missing", message: "no such document" } } },
    ]);
    expect(await scenario.client.getDocument({ documentId: "doc-1" })).toEqual(found);
    const second = await scenario.client.orThrow.getDocument({ documentId: "doc-2" });
    expect(second.previousRevision?.version).toBe(2);
    expect(second.archivedAt).toBe(5n);
    expect(await scenario.client.getDocument({ documentId: "doc 3" })).toEqual({ kind: "error", name: "missing", problem: { code: "docs.missing", message: "no such document" } });
    expect(scenario.calls.map((call) => new URL(call.request.url).pathname)).toEqual(["/documents/doc-1", "/documents/doc-2", "/documents/doc%203"]);
    scenario.assertDone();
  });

  test("reject invalid typed values with their field path", async () => {
    const bad = { kind: "result", name: "found", value: { documentId: "doc-1", currentRevision: { version: 1.5, sizeBytes: 1n }, archivedAt: null } } as const;
    await expect(outcomeResponse("getDocument", bad)).rejects.toThrow("$.currentRevision.version");
    const wrongProblem = { kind: "error", name: "unknown", problem: { code: "x", message: "y" } } as unknown as Parameters<typeof outcomeResponse<"getDocument">>[1];
    await expect(outcomeResponse("getDocument", wrongProblem)).rejects.toThrow(ScenarioError);
  });

  test("keep the field path of a malformed nested payload", async () => {
    const scenario = createScenarioClient([
      { method: "getDocument", response: new Response('{"archived_at":null,"current_revision":{"size_bytes":"1","version":1.5},"document_id":"doc-1"}', { status: 200, headers: { "content-type": "application/json" } }) },
    ]);
    const error = await scenario.client.getDocument({ documentId: "doc-1" }).catch((cause: unknown) => cause);
    expect(error).toBeInstanceOf(ClientError);
    expect((error as ClientError).code).toBe("contract_violation");
    expect((error as ClientError).message).toBe("malformed response body");
    expect(String(((error as ClientError).cause as Error).message)).toBe("$.currentRevision.version: expected integral JSON number");
    expect(JSON.stringify(error)).not.toContain("1.5");
  });

  test("fail loudly on unscripted, misrouted, and unconsumed requests", async () => {
    const empty = createScenarioClient([]);
    await expect(empty.client.getDocument({ documentId: "doc-1" })).rejects.toBeInstanceOf(ScenarioError);
    const pending = createScenarioClient([{ method: "getDocument", outcome: found }]);
    expect(() => pending.assertDone()).toThrow(ScenarioError);
    const misrouted = createScenarioClient([{ method: "getDocument", outcome: found }], { baseUrl: "https://scenario.invalid/api/" });
    await expect(misrouted.fetch("https://scenario.invalid/api/extra/documents/doc-1")).rejects.toThrow("expects GET /documents/{document_id}");
    expect(() => misrouted.assertDone()).toThrow(ScenarioError);
    expect(await misrouted.client.getDocument({ documentId: "doc-1" })).toEqual(found);
    misrouted.assertDone();
  });
});
`
