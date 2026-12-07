package spec

import (
	"strings"
	"testing"
)

func TestCurrentCatalogUsesUnversionedKindsAndContentRevisions(t *testing.T) {
	catalog := Current()
	if len(catalog.ResourceSchemas) == 0 || len(catalog.StructuralSchemas) != 7 || len(catalog.DiagnosticRules) == 0 {
		t.Fatalf("incomplete current catalog: resources=%d structural=%d diagnostics=%d", len(catalog.ResourceSchemas), len(catalog.StructuralSchemas), len(catalog.DiagnosticRules))
	}
	for kind, schema := range catalog.ResourceSchemas {
		if !strings.HasPrefix(string(kind), "scenery.") || strings.Contains(string(kind), "/") {
			t.Errorf("resource kind %q is not an unversioned logical kind", kind)
		}
		if schema["kind"] != string(kind) {
			t.Errorf("schema kind = %#v, want %q", schema["kind"], kind)
		}
		for _, field := range []string{"schema_revision", "source_schema_revision"} {
			if revision, _ := schema[field].(string); !canonicalDigest(revision) {
				t.Errorf("%s %s = %q", kind, field, revision)
			}
		}
	}
	for name, schema := range catalog.StructuralSchemas {
		if revision, _ := schema["schema_revision"].(string); !canonicalDigest(revision) {
			t.Errorf("structural schema %s revision = %q", name, revision)
		}
	}
	semantics, err := MarshalCanonical(catalog.Semantics)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(semantics), "sha256:") != 7 {
		t.Fatalf("semantic revision gates = %s", semantics)
	}
}

func TestCurrentRevisionIsDeterministicCanonicalCatalogDigest(t *testing.T) {
	first := RevisionOf(Current())
	second := CurrentRevision()
	if first != second || !canonicalDigest(string(first)) {
		t.Fatalf("catalog revisions = %q and %q", first, second)
	}
}

func TestCatalogAccessorsDoNotExposeMutableSpecificationStorage(t *testing.T) {
	want := CurrentRevision()

	resources := ResourceSchemas()
	provider := resources["scenery.provider"]
	provider.Attributes[0] = "mutated"
	provider.CanonicalOnly["locked_integrity"] = "mutated"
	delete(resources, "scenery.record")

	structural := StructuralSourceSchemas()
	structural["workspace"].Revision = "mutated"
	delete(structural, "application")

	children := ResourceSourceChildren()
	children["record"]["field"].Schema.Revision = "mutated"
	dynamic := DynamicResourceRevisionDomains()
	delete(dynamic["scenery.service"], "config")
	overrides := AuthoredFieldOverrides()
	for key, override := range overrides {
		override.Constraints["mutated"] = true
		overrides[key] = override
		break
	}

	if got := CurrentRevision(); got != want {
		t.Fatalf("mutating exported catalog copies changed current revision: %s -> %s", want, got)
	}
	if ResourceSchemas()["scenery.provider"].Attributes[0] == "mutated" || StructuralSourceSchemas()["workspace"].Revision == "mutated" {
		t.Fatal("an exported schema accessor returned live specification storage")
	}
	if ResourceSourceChildren()["record"]["field"].Schema.Revision == "mutated" || DynamicResourceRevisionDomains()["scenery.service"]["config"].SchemaField == "" {
		t.Fatal("an exported nested schema accessor returned live specification storage")
	}
}

func TestDiagnosticExplanatoryTextIsSeparateFromSemanticRuleIdentity(t *testing.T) {
	encoded, err := MarshalCanonical(Current().DiagnosticRules)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "meaning") || strings.Contains(string(encoded), "documentation") {
		t.Fatalf("semantic diagnostic rules include explanatory prose: %s", encoded)
	}
}
func TestCanonicalSourceSchemaCatalogReusesIdentityAndDetachesExports(t *testing.T) {
	canonical, ok := authoredResourceSourceSchema("operation")
	if !ok {
		t.Fatal("operation source schema is unavailable")
	}
	again, _ := authoredResourceSourceSchema("operation")
	if canonical != again {
		t.Fatal("internal resource schema lookup rebuilt the canonical root")
	}
	revision := SourceSchemaRevision(canonical)
	if allocations := testing.AllocsPerRun(100, func() {
		if SourceSchemaRevision(canonical) != revision {
			t.Fatal("canonical source schema revision changed")
		}
	}); allocations != 0 {
		t.Fatalf("canonical source schema revision lookup allocates %.2f times, want 0", allocations)
	}

	detached := ResourceSourceSchemas()
	if detached["operation"] == canonical {
		t.Fatal("exported resource schema catalog aliases canonical storage")
	}
	if detached["table_page"].Children["search"].Schema != detached["split_page"].Children["search"].Schema {
		t.Fatal("detached resource catalog did not preserve shared child identity")
	}
	detached["operation"].Revision = "mutated"
	if canonical.Revision == "mutated" {
		t.Fatal("mutating an exported catalog changed canonical storage")
	}
	if SourceSchemaRevision(detached["operation"]) == revision {
		t.Fatal("a detached schema mutation reused the canonical revision")
	}
	if got := SourceSchemaRevision(ResourceSourceSchemas()["operation"]); got != revision {
		t.Fatalf("detached source schema revision = %q, want %q", got, revision)
	}
}

func canonicalDigest(value string) bool {
	if len(value) != len("sha256:")+64 || !strings.HasPrefix(value, "sha256:") {
		return false
	}
	for _, character := range strings.TrimPrefix(value, "sha256:") {
		if character < '0' || character > '9' && character < 'a' || character > 'f' {
			return false
		}
	}
	return true
}
