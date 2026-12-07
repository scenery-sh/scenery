package contractagent

import (
	"encoding/json"
	"testing"
)

func TestAgentSchemaGetCoversEveryMutationAndDiagnosticValue(t *testing.T) {
	for _, name := range []string{
		"scenery.value", "scenery.diagnostic", "scenery.semantic-operation", DiagnosticCatalog, "SCN8001",
		"resource.create", "resource.delete", "resource.rename", "value.set", "value.unset", "module.configure",
	} {
		t.Run(name, func(t *testing.T) {
			schema, ok := AgentSchema(name)
			if !ok {
				t.Fatalf("schema %s is unavailable", name)
			}
			encoded, _ := json.Marshal(schema)
			if !json.Valid(encoded) || !containsJSONText(encoded, "schema_revision") {
				t.Fatalf("schema = %s", encoded)
			}
		})
	}
}
func TestAdvertisedResourceCreateSchemasHaveCompleteMetadata(t *testing.T) {
	advertised := resourceCreateSchemaRevisions()
	if len(advertised) != len(resourceSchemas) {
		t.Errorf("resource.create schema coverage = %d/%d; advertised=%v", len(advertised), len(resourceSchemas), advertised)
	}
	for _, required := range []string{"scenery.authentication", "scenery.binding", "scenery.operation", "scenery.record", "scenery.service"} {
		if !containsExactString(advertised, required) {
			t.Errorf("resource.create does not advertise required kind %s; advertised=%v", required, advertised)
		}
	}
	allowedDomains := map[string]bool{"contract": true, "implementation": true, "deployment": true, "workspace_only": true}
	seen := map[string]bool{}
	var inspect func(string)
	inspect = func(revision string) {
		if seen[revision] {
			return
		}
		seen[revision] = true
		schema, ok := AgentSchema(revision)
		if !ok {
			t.Errorf("schema.get missing %s", revision)
			return
		}
		if gaps, _ := schema["metadata_gaps"].([]string); len(gaps) != 0 {
			t.Errorf("schema %s metadata gaps = %v", revision, gaps)
		}
		fields, _ := schema["fields"].(map[string]any)
		for name, raw := range fields {
			field, _ := raw.(map[string]any)
			if field["metadata_status"] == "generic" {
				t.Errorf("schema %s field %s is generic", revision, name)
			}
			if domain, _ := field["revision_domain"].(string); !allowedDomains[domain] && field["revision_domain_source"] == nil {
				t.Errorf("schema %s field %s revision domain = %q without a dynamic source", revision, name, domain)
			}
			if child, _ := field["child_schema"].(string); child != "" {
				inspect(child)
			}
		}
	}
	for _, revision := range advertised {
		inspect(revision)
	}
}
func containsJSONText(value []byte, want string) bool {
	for index := 0; index+len(want) <= len(value); index++ {
		if string(value[index:index+len(want)]) == want {
			return true
		}
	}
	return false
}
