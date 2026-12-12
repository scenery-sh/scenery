// Package contractchange derives effective contract changes between two
// compiled manifests and plans narrow, provable mechanical migrations for them.
//
// The package is pure: it reads manifests and file bytes and returns plans. The
// CLI (`scenery change`) owns baseline materialization, consumer discovery and
// guarded application of the planned edits.
package contractchange

import (
	"encoding/json"
	"sort"
	"strings"

	cp "scenery.sh/internal/clientprojection"
	"scenery.sh/internal/graph"
)

// Change is one effective contract change between baseline and current.
type Change struct {
	Kind         string            `json:"kind"`
	Resource     string            `json:"resource"`
	ResourceKind string            `json:"resource_kind"`
	Member       string            `json:"member,omitempty"`
	Before       string            `json:"before,omitempty"`
	After        string            `json:"after,omitempty"`
	Summary      string            `json:"summary"`
	Operations   []OperationEffect `json:"operations"`
}

// OperationEffect locates a change inside one operation's wire shape.
type OperationEffect struct {
	Operation string `json:"operation"`
	Role      string `json:"role"` // input | result | error
	Variant   string `json:"variant,omitempty"`
	Path      string `json:"path"`
}

const (
	KindTypeAdded             = "type_added"
	KindTypeRemoved           = "type_removed"
	KindFieldAdded            = "field_added"
	KindFieldRemoved          = "field_removed"
	KindFieldTypeChanged      = "field_type_changed"
	KindFieldWireNameChanged  = "field_wire_name_changed"
	KindFieldConstraints      = "field_constraints_changed"
	KindEnumValueAdded        = "enum_value_added"
	KindEnumValueRemoved      = "enum_value_removed"
	KindEnumWireValueChanged  = "enum_wire_value_changed"
	KindVariantAdded          = "union_variant_added"
	KindVariantRemoved        = "union_variant_removed"
	KindVariantTypeChanged    = "union_variant_type_changed"
	KindOperationAdded        = "operation_added"
	KindOperationRemoved      = "operation_removed"
	KindOperationInputChanged = "operation_input_changed"
	KindOutcomeAdded          = "operation_outcome_added"
	KindOutcomeRemoved        = "operation_outcome_removed"
	KindOutcomeTypeChanged    = "operation_outcome_type_changed"
)

// manifestIndex resolves named types and operations of one manifest.
type manifestIndex struct {
	byAddress map[string]graph.Resource
	ordered   []graph.Resource
}

func newManifestIndex(manifest *graph.Manifest) manifestIndex {
	idx := manifestIndex{byAddress: map[string]graph.Resource{}}
	if manifest == nil {
		return idx
	}
	for _, resource := range manifest.Resources {
		idx.byAddress[resource.Address] = resource
		idx.ordered = append(idx.ordered, resource)
	}
	sort.Slice(idx.ordered, func(i, j int) bool { return idx.ordered[i].Address < idx.ordered[j].Address })
	return idx
}

func isNamedTypeKind(kind string) bool {
	return kind == "scenery.record" || kind == "scenery.enum" || kind == "scenery.union"
}

// resolveNamed resolves a bare named type reference (record.x, enum.x,
// union.x, module.m.record.x or a full address) written in module.
func (idx manifestIndex) resolveNamed(module, ref string) (graph.Resource, bool) {
	ref = strings.TrimSpace(ref)
	if res, ok := idx.byAddress[ref]; ok && isNamedTypeKind(res.Kind) {
		return res, true
	}
	parts := strings.Split(ref, ".")
	var candidates []string
	switch {
	case len(parts) == 2:
		candidates = []string{graph.ResourceAddress(module, parts[0], parts[1]), graph.ResourceAddress("app", parts[0], parts[1])}
	case len(parts) == 4 && parts[0] == "module":
		candidates = []string{parts[1] + "/" + parts[2] + "/" + parts[3]}
	}
	for _, candidate := range candidates {
		if res, ok := idx.byAddress[candidate]; ok && isNamedTypeKind(res.Kind) {
			return res, true
		}
	}
	return graph.Resource{}, false
}

// TypeText renders a manifest type expression ({"$ref"}, {"$expression"} or
// a plain string) as its source text.
func TypeText(value any) string {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case map[string]any:
		if ref, ok := typed["$ref"].(string); ok {
			return strings.TrimSpace(ref)
		}
		if expr, ok := typed["$expression"].(string); ok {
			return strings.TrimSpace(expr)
		}
	}
	if value == nil {
		return ""
	}
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

// splitTypeExpr splits "name(a, b(c))" into ("name", ["a", "b(c)"]). A bare
// name returns no arguments.
func splitTypeExpr(expr string) (string, []string) {
	expr = strings.TrimSpace(expr)
	open := strings.IndexByte(expr, '(')
	if open <= 0 || !strings.HasSuffix(expr, ")") {
		return expr, nil
	}
	inner := expr[open+1 : len(expr)-1]
	var args []string
	depth, start := 0, 0
	for i := 0; i < len(inner); i++ {
		switch inner[i] {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				args = append(args, strings.TrimSpace(inner[start:i]))
				start = i + 1
			}
		}
	}
	args = append(args, strings.TrimSpace(inner[start:]))
	return strings.TrimSpace(expr[:open]), args
}

func children(spec map[string]any, name string) []map[string]any {
	return cp.OrderedChildren(spec, name)
}

func stringField(m map[string]any, key string) string {
	value, _ := m[key].(string)
	return value
}

func shortKind(kind string) string {
	return strings.TrimPrefix(kind, "scenery.")
}
