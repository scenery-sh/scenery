package compiler

import (
	"fmt"
	"strings"
)

// expandInlineOperationRecords lowers inline `input { field ... }` and
// `result|error "<name>" { field ... }` blocks inside `scenery.operation`
// resources into canonical module-scoped `scenery.record` resources before
// type canonicalization, HTTP shorthand expansion, and code generation run.
func expandInlineOperationRecords(resources []Resource) ([]Resource, []Diagnostic) {
	result := append([]Resource(nil), resources...)
	var diagnostics []Diagnostic

	occupied := make(map[string]bool, len(result))
	for _, resource := range result {
		occupied[resource.Address] = true
	}

	var generated []Resource
	for index := range result {
		op := &result[index]
		if op.Kind == "scenery.event" {
			if rawKey, exists := op.Spec["idempotency_key"]; exists {
				delete(op.Spec, "idempotency_key")
				diagnostics = append(diagnostics, expandIdempotencyKeyShorthand(op, rawKey, "SCN2312")...)
			}
			if rawPayload, exists := op.Spec["payload"]; exists {
				if block, isInline := isInlineRecordBlock(rawPayload); isInline {
					recordName := op.Name + "_payload"
					recordAddr := resourceAddress(op.Module, "record", recordName)
					if occupied[recordAddr] {
						diagnostics = append(diagnostics, Diagnostic{
							Code:     "SCN1104",
							Severity: "error",
							Message:  "inline event payload record address collides with " + recordAddr,
							Address:  op.Address,
							Related:  []Related{{Address: recordAddr}},
						})
					} else {
						occupied[recordAddr] = true
						recordSpec := map[string]any{}
						if fields := block["field"]; fields != nil {
							recordSpec["field"] = cloneSemanticValue(fields)
						}
						generated = append(generated, Resource{
							Address: recordAddr,
							Module:  op.Module,
							Kind:    "scenery.record",
							Name:    recordName,
							Spec:    recordSpec,
							Origin:  inlineRecordLineage(op, "record."+recordName, "payload"),
						})
						op.Spec["payload"] = map[string]any{"$ref": "record." + recordName}
					}
				}
			}
			continue
		}
		if op.Kind != "scenery.operation" {
			continue
		}

		if rawKey, exists := op.Spec["idempotency_key"]; exists {
			delete(op.Spec, "idempotency_key")
			diagnostics = append(diagnostics, expandIdempotencyKeyShorthand(op, rawKey, "SCN2003")...)
		}

		// 1. Inline operation input block: `input { field ... }`
		if rawInput, exists := op.Spec["input"]; exists {
			if block, isInline := isInlineRecordBlock(rawInput); isInline {
				recordName := op.Name + "_input"
				recordAddr := resourceAddress(op.Module, "record", recordName)
				if occupied[recordAddr] {
					diagnostics = append(diagnostics, Diagnostic{
						Code:     "SCN1104",
						Severity: "error",
						Message:  "inline operation input record address collides with " + recordAddr,
						Address:  op.Address,
						Related:  []Related{{Address: recordAddr}},
					})
				} else {
					occupied[recordAddr] = true
					recordSpec := map[string]any{}
					if fields := block["field"]; fields != nil {
						recordSpec["field"] = cloneSemanticValue(fields)
					}
					generated = append(generated, Resource{
						Address: recordAddr,
						Module:  op.Module,
						Kind:    "scenery.record",
						Name:    recordName,
						Spec:    recordSpec,
						Origin:  inlineRecordLineage(op, "record."+recordName, "input"),
					})
					op.Spec["input"] = map[string]any{"$ref": "record." + recordName}
				}
			}
		}

		// 2. Inline result / error blocks: `result "ok" { field ... }`
		for _, outcomeKind := range []string{"result", "error"} {
			rawOutcome, exists := op.Spec[outcomeKind]
			if !exists || rawOutcome == nil {
				continue
			}
			var children []map[string]any
			switch v := rawOutcome.(type) {
			case map[string]any:
				children = []map[string]any{v}
			case []any:
				for _, item := range v {
					if m, ok := item.(map[string]any); ok {
						children = append(children, m)
					}
				}
			}
			for _, child := range children {
				variantName := strings.TrimSpace(stringValue(child["name"]))
				hasType := child["type"] != nil
				_, hasFields := child["field"]
				if hasType && hasFields {
					diagnostics = append(diagnostics, resourceDiagnostic(
						"SCN2001",
						fmt.Sprintf("operation %s %s %q cannot specify both type and inline field blocks", op.Name, outcomeKind, variantName),
						*op,
					))
					continue
				}
				if !hasType && !hasFields {
					diagnostics = append(diagnostics, resourceDiagnostic(
						"SCN2001",
						fmt.Sprintf("operation %s %s %q requires either a type attribute or inline field blocks", op.Name, outcomeKind, variantName),
						*op,
					))
					continue
				}
				if !hasFields {
					continue
				}
				recordName := fmt.Sprintf("%s_%s_%s", op.Name, variantName, outcomeKind)
				recordAddr := resourceAddress(op.Module, "record", recordName)
				if occupied[recordAddr] {
					diagnostics = append(diagnostics, Diagnostic{
						Code:     "SCN1104",
						Severity: "error",
						Message:  "inline operation outcome record address collides with " + recordAddr,
						Address:  op.Address,
						Related:  []Related{{Address: recordAddr}},
					})
					continue
				}
				occupied[recordAddr] = true
				recordSpec := map[string]any{
					"field": cloneSemanticValue(child["field"]),
				}
				generated = append(generated, Resource{
					Address: recordAddr,
					Module:  op.Module,
					Kind:    "scenery.record",
					Name:    recordName,
					Spec:    recordSpec,
					Origin:  inlineRecordLineage(op, "record."+recordName, outcomeKind+"."+variantName),
				})
				delete(child, "field")
				child["type"] = map[string]any{"$ref": "record." + recordName}
			}
		}
	}

	if len(generated) > 0 {
		result = append(result, generated...)
	}
	return result, diagnostics
}

func isInlineRecordBlock(raw any) (map[string]any, bool) {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, false
	}
	if _, hasRef := m["$ref"]; hasRef {
		return nil, false
	}
	if _, hasExpr := m["$expression"]; hasExpr {
		return nil, false
	}
	return m, true
}

func inlineRecordLineage(operation *Resource, output, key string) Origin {
	return Origin{
		Kind:             "expanded",
		SourceID:         operation.Origin.SourceID,
		DeclarationRange: operation.Origin.DeclarationRange,
		ModuleChain:      append([]string(nil), operation.Origin.ModuleChain...),
		ExpansionLineage: []ExpansionStep{{
			Generator:               operation.Address,
			GeneratorSchemaRevision: operation.Kind,
			Key:                     key,
			SourceRange:             operation.Origin.DeclarationRange,
			ParentAddress:           operation.Address,
			Output:                  output,
		}},
	}
}

func expandIdempotencyKeyShorthand(resource *Resource, rawKey any, conflictCode string) []Diagnostic {
	if resource.Spec["idempotency"] != nil {
		return []Diagnostic{resourceDiagnostic(
			conflictCode,
			fmt.Sprintf("%s %s cannot specify both idempotency block and idempotency_key shorthand", resource.Kind, resource.Name),
			*resource,
		)}
	}
	var keys []any
	switch v := rawKey.(type) {
	case []any:
		keys = make([]any, len(v))
		for i, item := range v {
			keys[i] = cloneSemanticValue(item)
		}
	default:
		keys = []any{cloneSemanticValue(v)}
	}
	resource.Spec["idempotency"] = map[string]any{
		"mode": "keyed",
		"key":  keys,
	}
	return nil
}
