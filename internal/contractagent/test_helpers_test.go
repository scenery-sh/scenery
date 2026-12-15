package contractagent

import (
	"slices"

	"scenery.sh/internal/graph"
	"scenery.sh/internal/spec"
)

var DiagnosticCatalog = graph.DiagnosticCatalog()

func CoreSchema(kind string) (map[string]any, bool) { return spec.CoreSchema(kind) }

var resourceSchemas = spec.ResourceSchemas()

func resourceCreateSchemaRevisions() []string { return spec.ResourceCreateSchemaRevisions() }

func containsExactString(values []string, want string) bool { return slices.Contains(values, want) }
