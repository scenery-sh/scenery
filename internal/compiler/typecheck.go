package compiler

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

var primitiveTypes = map[string]bool{
	"bool": true, "int": true, "int32": true, "int64": true,
	"uint32": true, "uint64": true, "decimal": true, "float32": true,
	"float64": true, "string": true, "bytes": true, "uuid": true,
	"date": true, "datetime": true, "duration": true, "size": true,
	"url": true, "relative_path": true, "json": true, "exact_json": true,
}

// deploymentOnlyTypes are scalars that only deployment-phase package inputs
// may declare. They describe the execution target, so they never enter a wire
// contract, a structural position or a build input.
var deploymentOnlyTypes = map[string]bool{"host_path": true}

func validateTypeSystem(resources []Resource) []Diagnostic {
	types := map[string]bool{}
	byAddress := map[string]Resource{}
	for _, resource := range resources {
		byAddress[resource.Address] = resource
		switch resource.Kind {
		case "scenery.record", "scenery.enum", "scenery.union":
			types[resource.Module+"/"+strings.TrimPrefix(resource.Kind, "scenery.")+"/"+resource.Name] = true
		}
	}
	var diagnostics []Diagnostic
	for _, resource := range resources {
		switch resource.Kind {
		case "scenery.record":
			diagnostics = append(diagnostics, validateRecord(resource, types)...)
		case "scenery.enum":
			diagnostics = append(diagnostics, validateNamedWireChildren(resource, "value")...)
		case "scenery.union":
			diagnostics = append(diagnostics, validateNamedWireChildren(resource, "variant")...)
			for _, variant := range namedChildren(resource.Spec, "variant") {
				diagnostics = append(diagnostics, validateTypeValue(resource, variant["type"], types)...)
			}
			diagnostics = append(diagnostics, validateUnion(resource, byAddress)...)
		case "scenery.event":
			for _, diagnostic := range validateTypeValue(resource, resource.Spec["payload"], types) {
				diagnostic.Code = "SCN2310"
				diagnostics = append(diagnostics, diagnostic)
			}
		case "scenery.operation":
			diagnostics = append(diagnostics, validateTypeValue(resource, resource.Spec["input"], types)...)
			for _, kind := range []string{"result", "error"} {
				for _, child := range namedChildren(resource.Spec, kind) {
					diagnostics = append(diagnostics, validateTypeValue(resource, child["type"], types)...)
				}
			}
		}
	}
	return diagnostics
}

func validateUnion(resource Resource, resources map[string]Resource) []Diagnostic {
	discriminator, _ := resource.Spec["discriminator"].(string)
	var diagnostics []Diagnostic
	if strings.TrimSpace(discriminator) == "" {
		diagnostics = append(diagnostics, Diagnostic{Code: "SCN1208", Severity: "error", Message: "tagged union requires a non-empty discriminator", Address: resource.Address})
		return diagnostics
	}
	if resource.Spec["open"] == true && resource.Spec["unknown_variant"] == nil {
		diagnostics = append(diagnostics, Diagnostic{Code: "SCN1209", Severity: "error", Message: "open union requires an unknown_variant preservation declaration", Address: resource.Address})
	}
	for _, variant := range namedChildren(resource.Spec, "variant") {
		reference := refString(variant["type"])
		address := resolveNamedTypeAddress(resource.Module, reference, resources)
		record, ok := resources[address]
		if !ok || record.Kind != "scenery.record" {
			parts := strings.Split(reference, ".")
			isRecordRef := (len(parts) == 2 && parts[0] == "record") ||
				strings.Contains(reference, "/record/") ||
				(len(parts) == 4 && parts[0] == "module" && parts[2] == "record")
			if !isRecordRef {
				diagnostics = append(diagnostics, Diagnostic{Code: "SCN1210", Severity: "error", Message: "union variants must use record payloads", Address: resource.Address})
			}
			continue
		}
		for _, field := range namedChildren(record.Spec, "field") {
			name := stringValue(field["name"])
			if wireName(field, name) == discriminator {
				diagnostics = append(diagnostics, Diagnostic{Code: "SCN1211", Severity: "error", Message: "union discriminator collides with payload field " + name, Address: resource.Address})
			}
		}
	}
	return diagnostics
}

func validateReferences(resources []Resource) []Diagnostic {
	known := map[string]bool{}
	moduleInputs := map[string]map[string]bool{}
	for _, resource := range resources {
		known[resource.Address] = true
		if resource.Kind == "scenery.module" {
			inputs, _ := resource.Spec["inputs"].(map[string]any)
			instance := moduleInstancePath(resource)
			moduleInputs[instance] = map[string]bool{}
			for name := range inputs {
				moduleInputs[instance][name] = true
			}
		}
	}
	reserved := map[string]bool{"std": true, "module": true, "principal": true, "context": true, "result": true, "error": true, "transport": true, "admission": true, "dispatch": true, "system": true}
	var diagnostics []Diagnostic
	for _, resource := range resources {
		walkRefs(resource.Spec, "/spec", func(path, reference string) {
			referenceModule := resource.Module
			if resource.Kind == "scenery.module" && (strings.HasPrefix(path, "/spec/exports") || strings.HasPrefix(path, "/spec/export_metadata")) {
				referenceModule = moduleInstancePath(resource)
			}
			if resource.Kind == "scenery.event" && strings.HasPrefix(path, "/spec/idempotency/key/") {
				return
			}
			if primitiveTypes[reference] || deploymentOnlyTypes[reference] || strings.HasPrefix(reference, "std.") {
				return
			}
			parts := strings.Split(reference, ".")
			if len(parts) > 0 && parts[0] == "var" {
				if len(parts) != 2 || !moduleInputs[resource.Module][parts[1]] {
					diagnostics = append(diagnostics, Diagnostic{Code: "SCN1207", Severity: "error", Message: "unknown module input reference " + reference, Address: resource.Address, Path: path})
				}
				return
			}
			if len(parts) >= 3 && parts[0] == "operation" {
				if !known[resourceAddress(referenceModule, "operation", parts[1])] {
					diagnostics = append(diagnostics, Diagnostic{Code: "SCN1207", Severity: "error", Message: "unknown operation reference " + reference, Address: resource.Address, Path: path})
				}
				return
			}
			if len(parts) > 0 && reserved[parts[0]] {
				return
			}
			if known[reference] {
				return
			}
			if len(parts) == 2 {
				local := resourceAddress(referenceModule, parts[0], parts[1])
				global := resourceAddress("app", parts[0], parts[1])
				if known[local] || known[global] {
					return
				}
			}
			diagnostics = append(diagnostics, Diagnostic{Code: "SCN1207", Severity: "error", Message: "unknown resource reference " + reference, Address: resource.Address, Path: path})
		})
	}
	sort.Slice(diagnostics, func(i, j int) bool {
		if diagnostics[i].Address != diagnostics[j].Address {
			return diagnostics[i].Address < diagnostics[j].Address
		}
		if diagnostics[i].Path != diagnostics[j].Path {
			return diagnostics[i].Path < diagnostics[j].Path
		}
		return diagnostics[i].Message < diagnostics[j].Message
	})
	return diagnostics
}

func validateRecord(resource Resource, types map[string]bool) []Diagnostic {
	var diagnostics []Diagnostic
	wires := map[string]string{}
	fieldTypes := map[string]string{}
	for _, field := range namedChildren(resource.Spec, "field") {
		name, _ := field["name"].(string)
		fieldTypes[name] = typeExpression(field["type"])
		wire := wireName(field, name)
		if previous, exists := wires[wire]; exists {
			diagnostics = append(diagnostics, Diagnostic{Code: "SCN1204", Severity: "error", Message: fmt.Sprintf("record fields %s and %s use duplicate wire name %q", previous, name, wire), Address: resource.Address})
		} else {
			wires[wire] = name
		}
		diagnostics = append(diagnostics, validateTypeValue(resource, field["type"], types)...)
	}
	return diagnostics
}

func validateNamedWireChildren(resource Resource, childKind string) []Diagnostic {
	seenNames, seenWires := map[string]bool{}, map[string]string{}
	var diagnostics []Diagnostic
	for _, child := range namedChildren(resource.Spec, childKind) {
		name, _ := child["name"].(string)
		if seenNames[name] {
			diagnostics = append(diagnostics, Diagnostic{Code: "SCN1205", Severity: "error", Message: "duplicate " + childKind + " " + name, Address: resource.Address})
		}
		seenNames[name] = true
		wire := wireName(child, name)
		if previous, exists := seenWires[wire]; exists {
			diagnostics = append(diagnostics, Diagnostic{Code: "SCN1206", Severity: "error", Message: fmt.Sprintf("%s %s and %s use duplicate wire value %q", childKind, previous, name, wire), Address: resource.Address})
		}
		seenWires[wire] = name
	}
	return diagnostics
}

func validateTypeValue(resource Resource, value any, types map[string]bool) []Diagnostic {
	if value == nil {
		return []Diagnostic{{Code: "SCN1201", Severity: "error", Message: "missing type", Address: resource.Address}}
	}
	if _, literalString := value.(string); literalString {
		return []Diagnostic{{Code: "SCN1202", Severity: "error", Message: "type references are expressions, not strings", Address: resource.Address}}
	}
	var names []string
	if ref := refString(value); ref != "" {
		names = []string{ref}
	} else if expression, ok := value.(map[string]any); ok {
		if raw, ok := expression["$expression"].(string); ok {
			names = typeExpressionNames(raw)
		}
	}
	if len(names) == 0 {
		return []Diagnostic{{Code: "SCN1201", Severity: "error", Message: "invalid type expression", Address: resource.Address}}
	}
	var diagnostics []Diagnostic
	for _, name := range names {
		if primitiveTypes[name] || name == "std.type.problem" || name == "std.type.unit" {
			continue
		}
		if deploymentOnlyTypes[name] {
			diagnostics = append(diagnostics, Diagnostic{Code: "SCN1213", Severity: "error", Message: name + " is deployment-only and cannot appear in a wire contract", Address: resource.Address})
			continue
		}
		if strings.Contains(name, "/") && types[name] {
			continue
		}
		parts := strings.Split(name, ".")
		if len(parts) == 4 && parts[0] == "module" && (parts[2] == "record" || parts[2] == "enum" || parts[2] == "union") && types[parts[1]+"/"+parts[2]+"/"+parts[3]] {
			continue
		}
		if len(parts) == 2 && (parts[0] == "record" || parts[0] == "enum" || parts[0] == "union") &&
			(types[resource.Module+"/"+parts[0]+"/"+parts[1]] || types["app/"+parts[0]+"/"+parts[1]]) {
			continue
		}
		diagnostics = append(diagnostics, Diagnostic{Code: "SCN1203", Severity: "error", Message: "unknown type reference " + name, Address: resource.Address})
	}
	return diagnostics
}

func resolveNamedTypeAddress(module, reference string, resources map[string]Resource) string {
	if strings.Contains(reference, "/") {
		return reference
	}
	parts := strings.Split(reference, ".")
	if len(parts) == 4 && parts[0] == "module" && (parts[2] == "record" || parts[2] == "enum" || parts[2] == "union") {
		return resourceAddress(parts[1], parts[2], parts[3])
	}
	if len(parts) == 2 && (parts[0] == "record" || parts[0] == "enum" || parts[0] == "union") {
		local := resourceAddress(module, parts[0], parts[1])
		if _, ok := resources[local]; ok {
			return local
		}
		global := resourceAddress("app", parts[0], parts[1])
		if _, ok := resources[global]; ok {
			return global
		}
		return local
	}
	return reference
}

func moduleInstancePath(resource Resource) string {
	if resource.Module == "app" || resource.Module == "" {
		return resource.Name
	}
	return resource.Module + "/" + resource.Name
}

func typeExpressionNames(raw string) []string {
	raw = strings.TrimSpace(raw)
	for _, wrapper := range []string{"optional", "nullable", "list", "set", "map"} {
		prefix := wrapper + "("
		if strings.HasPrefix(raw, prefix) && strings.HasSuffix(raw, ")") {
			return typeExpressionNames(strings.TrimSpace(raw[len(prefix) : len(raw)-1]))
		}
	}
	if strings.HasPrefix(raw, "tuple(") && strings.HasSuffix(raw, ")") {
		var names []string
		for _, item := range splitTypeArguments(raw[len("tuple(") : len(raw)-1]) {
			names = append(names, typeExpressionNames(item)...)
		}
		return names
	}
	return []string{raw}
}

func splitTypeArguments(value string) []string {
	depth, start := 0, 0
	var parts []string
	for index, char := range value {
		switch char {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				parts = append(parts, strings.TrimSpace(value[start:index]))
				start = index + 1
			}
		}
	}
	parts = append(parts, strings.TrimSpace(value[start:]))
	return parts
}

func isSharedTypeKind(kind string) bool {
	return kind == "record" || kind == "enum" || kind == "union"
}

// canonicalizeSharedTypeReferences rewrites cross-module (`module.<m>.<kind>.<n>`)
// and app-shared (`<kind>.<n>` resolved to `app/<kind>/<n>`) type references into
// canonical `<module>/<kind>/<name>` resource addresses so downstream validators,
// HTTP/OpenAPI/MCP projections, code generators, and the runtime host resolve
// them uniformly without changing module-local references.
func canonicalizeSharedTypeReferences(resources []Resource) {
	knownTypes := make(map[string]bool, len(resources))
	for _, resource := range resources {
		switch resource.Kind {
		case "scenery.record", "scenery.enum", "scenery.union":
			knownTypes[resource.Address] = true
		}
	}
	if len(knownTypes) == 0 {
		return
	}
	for index := range resources {
		resource := &resources[index]
		switch resource.Kind {
		case "scenery.record":
			canonicalizeChildTypeAttr(resource, "field", "type", knownTypes)
		case "scenery.union":
			canonicalizeChildTypeAttr(resource, "variant", "type", knownTypes)
		case "scenery.event":
			canonicalizeMapTypeAttr(resource, resource.Spec, "/spec", "payload", knownTypes)
		case "scenery.operation":
			canonicalizeMapTypeAttr(resource, resource.Spec, "/spec", "input", knownTypes)
			canonicalizeChildTypeAttr(resource, "result", "type", knownTypes)
			canonicalizeChildTypeAttr(resource, "error", "type", knownTypes)
		case "scenery.service":
			canonicalizeChildTypeAttr(resource, "config_schema", "type", knownTypes)
		}
	}
}

func canonicalizeChildTypeAttr(resource *Resource, childKey, attrKey string, knownTypes map[string]bool) {
	basePath := provenanceChildPath("/spec", childKey)
	switch typed := resource.Spec[childKey].(type) {
	case map[string]any:
		canonicalizeMapTypeAttr(resource, typed, basePath, attrKey, knownTypes)
	case []any:
		for i, item := range typed {
			if child, ok := item.(map[string]any); ok {
				canonicalizeMapTypeAttr(resource, child, provenanceChildPath(basePath, strconv.Itoa(i)), attrKey, knownTypes)
			}
		}
	}
}

func canonicalizeMapTypeAttr(resource *Resource, container map[string]any, basePath, attrKey string, knownTypes map[string]bool) {
	before, exists := container[attrKey]
	if !exists || before == nil {
		return
	}
	after, changed := canonicalizeSharedTypeValue(resource.Module, before, knownTypes)
	if !changed {
		return
	}
	container[attrKey] = after
	attrPath := provenanceChildPath(basePath, attrKey)
	if refString(before) != "" {
		markResolvedReferenceProvenance(resource, before, after, attrPath, resource.Module, nil)
		return
	}
	field := nearestFieldProvenance(resource.Origin, attrPath)
	field.Kind = "reference"
	field.Transformations = appendUniqueString(field.Transformations, "reference_resolution")
	field.SourceAddress = resource.Address
	setFieldProvenance(&resource.Origin, attrPath, after, field)
}

func canonicalizeSharedTypeValue(module string, value any, knownTypes map[string]bool) (any, bool) {
	if reference := refString(value); reference != "" {
		if canonical, changed := canonicalizeSharedTypeName(module, reference, knownTypes); changed {
			return map[string]any{"$ref": canonical}, true
		}
		return value, false
	}
	if expression, ok := value.(map[string]any); ok {
		if raw, ok := expression["$expression"].(string); ok {
			if rewritten, changed := canonicalizeSharedTypeExpression(module, raw, knownTypes); changed {
				return map[string]any{"$expression": rewritten}, true
			}
		}
	}
	return value, false
}

func canonicalizeSharedTypeExpression(module, raw string, knownTypes map[string]bool) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	for _, wrapper := range []string{"optional", "nullable", "list", "set", "map"} {
		prefix := wrapper + "("
		if strings.HasPrefix(trimmed, prefix) && strings.HasSuffix(trimmed, ")") {
			inner := strings.TrimSpace(trimmed[len(prefix) : len(trimmed)-1])
			rewritten, changed := canonicalizeSharedTypeExpression(module, inner, knownTypes)
			if !changed {
				return raw, false
			}
			return prefix + rewritten + ")", true
		}
	}
	if strings.HasPrefix(trimmed, "tuple(") && strings.HasSuffix(trimmed, ")") {
		args := splitTypeArguments(trimmed[len("tuple(") : len(trimmed)-1])
		changed := false
		for i, arg := range args {
			if rewritten, ok := canonicalizeSharedTypeExpression(module, arg, knownTypes); ok {
				args[i] = rewritten
				changed = true
			}
		}
		if !changed {
			return raw, false
		}
		return "tuple(" + strings.Join(args, ", ") + ")", true
	}
	return canonicalizeSharedTypeName(module, trimmed, knownTypes)
}

func canonicalizeSharedTypeName(module, reference string, knownTypes map[string]bool) (string, bool) {
	if strings.Contains(reference, "/") {
		return reference, false
	}
	parts := strings.Split(reference, ".")
	if len(parts) == 4 && parts[0] == "module" && isSharedTypeKind(parts[2]) {
		target := resourceAddress(parts[1], parts[2], parts[3])
		if knownTypes[target] {
			return target, true
		}
		return reference, false
	}
	if len(parts) == 2 && isSharedTypeKind(parts[0]) {
		global := resourceAddress("app", parts[0], parts[1])
		if module == "app" {
			if knownTypes[global] {
				return global, true
			}
			return reference, false
		}
		local := resourceAddress(module, parts[0], parts[1])
		if !knownTypes[local] && knownTypes[global] {
			return global, true
		}
	}
	return reference, false
}
