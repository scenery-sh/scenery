package main

import (
	"os"
	"path/filepath"
	"testing"

	"scenery.sh/internal/assistantcontrol"
	"scenery.sh/internal/spec"
)

func TestAssistantControlSchemaRevisionsMatchDocuments(t *testing.T) {
	t.Parallel()
	root := repoRootForTest(t)
	for name, want := range map[string]string{
		"scenery.assistant.control.request.schema.json":    assistantcontrol.RequestSchemaRevision,
		"scenery.assistant.control.response.schema.json":   assistantcontrol.ResponseSchemaRevision,
		"scenery.assistant.control.event.schema.json":      assistantcontrol.EventSchemaRevision,
		"scenery.assistant.runtime-descriptor.schema.json": assistantcontrol.DescriptorSchemaRevision,
	} {
		data, err := os.ReadFile(filepath.Join(root, "docs", "schemas", name))
		if err != nil {
			t.Fatal(err)
		}
		got, err := spec.SchemaDocumentRevision(data)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("%s revision = %q, want %q", name, got, want)
		}
	}
}
