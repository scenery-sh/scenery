package compiler

import "strings"

func validateSyncContracts(resources []Resource, byAddress map[string]Resource) []Diagnostic {
	var diagnostics []Diagnostic
	for _, resource := range resources {
		switch resource.Kind {
		case "scenery.event":
			diagnostics = append(diagnostics, validateEventSyncContract(resource, byAddress)...)
		case "scenery.operation":
			diagnostics = append(diagnostics, validateOperationSyncContract(resource, byAddress)...)
		}
	}
	return diagnostics
}

func validateEventSyncContract(event Resource, byAddress map[string]Resource) []Diagnostic {
	rawInvalidates, hasInvalidates := event.Spec["invalidates"]
	rawEntities, hasEntities := event.Spec["invalidates_entities"]
	updates := namedChildren(event.Spec, "updates")
	if (!hasInvalidates || rawInvalidates == nil) && (!hasEntities || rawEntities == nil) && len(updates) == 0 {
		return nil
	}

	var diagnostics []Diagnostic
	hasAnyRule := false
	if list, ok := rawInvalidates.([]any); ok && len(list) > 0 {
		hasAnyRule = true
	} else if hasInvalidates && rawInvalidates != nil {
		hasAnyRule = true
	}
	if list, ok := rawEntities.([]any); ok && len(list) > 0 {
		hasAnyRule = true
	} else if hasEntities && rawEntities != nil {
		hasAnyRule = true
	}
	if len(updates) > 0 {
		hasAnyRule = true
	}

	visible, _ := event.Spec["client_visible"].(bool)
	if hasAnyRule && !visible {
		diagnostics = append(diagnostics, resourceDiagnostic("SCN2317", "event invalidates/updates declarations require client_visible = true", event))
	}

	if hasInvalidates && rawInvalidates != nil {
		diagnostics = append(diagnostics, validateInvalidatesOperations(event, rawInvalidates, byAddress, "SCN2317", false)...)
	}
	if hasEntities && rawEntities != nil {
		diagnostics = append(diagnostics, validateSyncEntityList(event, rawEntities, "invalidates_entities", "SCN2317")...)
	}

	visibleFields := map[string]bool{}
	if rawFields, ok := event.Spec["client_visible_fields"].([]any); ok {
		for _, item := range rawFields {
			if name := strings.TrimSpace(stringValue(item)); name != "" {
				visibleFields[name] = true
			}
		}
	}
	for _, update := range updates {
		diagnostics = append(diagnostics, validateCacheUpdateRule(event, update, byAddress, "SCN2317", true, visibleFields)...)
	}
	return diagnostics
}

func validateOperationSyncContract(operation Resource, byAddress map[string]Resource) []Diagnostic {
	var diagnostics []Diagnostic
	if raw, exists := operation.Spec["entities"]; exists && raw != nil {
		diagnostics = append(diagnostics, validateSyncEntityList(operation, raw, "entities", "SCN2318")...)
	}
	if raw, exists := operation.Spec["invalidates"]; exists && raw != nil {
		diagnostics = append(diagnostics, validateInvalidatesOperations(operation, raw, byAddress, "SCN2318", true)...)
	}
	if raw, exists := operation.Spec["invalidates_entities"]; exists && raw != nil {
		diagnostics = append(diagnostics, validateSyncEntityList(operation, raw, "invalidates_entities", "SCN2318")...)
	}
	for _, update := range namedChildren(operation.Spec, "updates") {
		diagnostics = append(diagnostics, validateCacheUpdateRule(operation, update, byAddress, "SCN2318", false, nil)...)
	}
	return diagnostics
}

func validateInvalidatesOperations(owner Resource, raw any, byAddress map[string]Resource, code string, disallowSelf bool) []Diagnostic {
	items, ok := raw.([]any)
	if !ok {
		return []Diagnostic{resourceDiagnostic(code, "invalidates must be a list of operation references", owner)}
	}
	seen := map[string]bool{}
	var diagnostics []Diagnostic
	for _, item := range items {
		ref := refString(item)
		if ref == "" {
			diagnostics = append(diagnostics, resourceDiagnostic(code, "invalidates entry must reference an operation", owner))
			continue
		}
		targetAddr := resolveResourceRef(owner, ref, "operation")
		target := byAddress[targetAddr]
		if target.Kind != "scenery.operation" {
			diagnostics = append(diagnostics, resourceDiagnostic(code, "invalidates entry "+ref+" must resolve to a declared operation", owner))
			continue
		}
		if disallowSelf && target.Address == owner.Address {
			diagnostics = append(diagnostics, resourceDiagnostic(code, "operation cannot invalidate itself", owner))
			continue
		}
		if seen[target.Address] {
			diagnostics = append(diagnostics, resourceDiagnostic(code, "duplicate invalidates entry "+ref, owner))
			continue
		}
		seen[target.Address] = true
	}
	return diagnostics
}

func validateSyncEntityList(owner Resource, raw any, fieldName, code string) []Diagnostic {
	items, ok := raw.([]any)
	if !ok {
		return []Diagnostic{resourceDiagnostic(code, fieldName+" must be a list of entity names", owner)}
	}
	seen := map[string]bool{}
	var diagnostics []Diagnostic
	for _, item := range items {
		name := strings.TrimSpace(stringValue(item))
		if !validSyncEntityName(name) {
			diagnostics = append(diagnostics, resourceDiagnostic(code, fieldName+" entry "+name+" must be a lowercase entity name", owner))
			continue
		}
		if seen[name] {
			diagnostics = append(diagnostics, resourceDiagnostic(code, "duplicate "+fieldName+" entry "+name, owner))
			continue
		}
		seen[name] = true
	}
	return diagnostics
}

func validateCacheUpdateRule(
	owner Resource,
	update map[string]any,
	byAddress map[string]Resource,
	code string,
	isEvent bool,
	eventVisibleFields map[string]bool,
) []Diagnostic {
	var diagnostics []Diagnostic
	name := stringValue(update["name"])
	opRef := refString(update["operation"])
	target := byAddress[resolveResourceRef(owner, opRef, "operation")]
	if target.Kind != "scenery.operation" {
		diagnostics = append(diagnostics, resourceDiagnostic(code, "updates "+name+" must reference a declared operation", owner))
		return diagnostics
	}
	mode := strings.TrimSpace(stringValue(update["mode"]))
	isListMode := false
	switch mode {
	case "replace", "merge":
	case "upsert_item", "merge_item", "remove_item":
		isListMode = true
	default:
		diagnostics = append(diagnostics, resourceDiagnostic(code, "updates "+name+" has unsupported mode "+mode, owner))
		return diagnostics
	}

	if isEvent && len(eventVisibleFields) == 0 {
		diagnostics = append(diagnostics, resourceDiagnostic(code, "event updates "+name+" requires non-empty client_visible_fields", owner))
	}

	rawKey := strings.TrimSpace(stringValue(update["key"]))
	if isListMode && rawKey == "" {
		diagnostics = append(diagnostics, resourceDiagnostic(code, "updates "+name+" with mode "+mode+" requires key", owner))
	}
	if rawKey != "" {
		_, sourceField, ok := parseSyncUpdateKey(rawKey)
		if !ok {
			diagnostics = append(diagnostics, resourceDiagnostic(code, "updates "+name+" key "+rawKey+" must be <field> or <target_field>=<source_field>", owner))
		} else if isEvent {
			if len(eventVisibleFields) > 0 && !eventVisibleFields[sourceField] {
				diagnostics = append(diagnostics, resourceDiagnostic(code, "event updates "+name+" key source field "+sourceField+" must be listed in client_visible_fields", owner))
			}
		} else if !operationHasSourceField(owner, sourceField, byAddress) {
			diagnostics = append(diagnostics, resourceDiagnostic(code, "operation updates "+name+" key source field "+sourceField+" must exist on operation input or result record", owner))
		}
	}

	listField := strings.TrimSpace(stringValue(update["list_field"]))
	if listField != "" {
		if !isListMode {
			diagnostics = append(diagnostics, resourceDiagnostic(code, "updates "+name+" list_field is only valid for list update modes", owner))
		} else if !validSemanticName(listField) {
			diagnostics = append(diagnostics, resourceDiagnostic(code, "updates "+name+" list_field "+listField+" must be a valid field name", owner))
		} else if !targetOperationHasListField(target, listField, byAddress) {
			diagnostics = append(diagnostics, resourceDiagnostic(code, "updates "+name+" list_field "+listField+" must reference a list field on target operation result record", owner))
		}
	}
	return diagnostics
}

func validSyncEntityName(name string) bool {
	if name == "" || len(name) > 64 || name[0] < 'a' || name[0] > 'z' {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

// parseSyncUpdateKey parses either "<field>" or "<target_field>=<source_field>".
func parseSyncUpdateKey(raw string) (targetField, sourceField string, ok bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", true
	}
	left, right, hasEq := strings.Cut(raw, "=")
	if !hasEq {
		if !validSemanticName(raw) {
			return "", "", false
		}
		return raw, raw, true
	}
	if strings.Contains(right, "=") {
		return "", "", false
	}
	left = strings.TrimSpace(left)
	right = strings.TrimSpace(right)
	if !validSemanticName(left) || !validSemanticName(right) {
		return "", "", false
	}
	return left, right, true
}

func operationHasSourceField(operation Resource, field string, byAddress map[string]Resource) bool {
	if recordFieldType(byAddress, operation.Module, operation.Spec["input"], []string{field}) != nil {
		return true
	}
	for _, result := range namedChildren(operation.Spec, "result") {
		if recordFieldType(byAddress, operation.Module, result["type"], []string{field}) != nil {
			return true
		}
	}
	return false
}

func targetOperationHasListField(target Resource, field string, byAddress map[string]Resource) bool {
	results := namedChildren(target.Spec, "result")
	if len(results) == 0 {
		return false
	}
	for _, result := range results {
		fieldType := recordFieldType(byAddress, target.Module, result["type"], []string{field})
		if fieldType == nil {
			continue
		}
		expr := strings.TrimSpace(typeExpression(fieldType))
		for {
			if strings.HasPrefix(expr, "optional(") && strings.HasSuffix(expr, ")") {
				expr = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(expr, "optional("), ")"))
				continue
			}
			if strings.HasPrefix(expr, "nullable(") && strings.HasSuffix(expr, ")") {
				expr = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(expr, "nullable("), ")"))
				continue
			}
			break
		}
		if strings.HasPrefix(expr, "list(") && strings.HasSuffix(expr, ")") {
			return true
		}
	}
	return false
}
