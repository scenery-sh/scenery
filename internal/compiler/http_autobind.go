package compiler

import "strings"

func httpAutoBindField() FieldProvenance {
	return FieldProvenance{
		Kind:            "default",
		ProvidedBy:      "scenery.http-codec",
		Transformations: []string{"http_input_auto_binding"},
	}
}

// applyHTTPInputAutoBindings fills omitted HTTP input mappings from the target
// operation's input record when `auto_bind = true` is enabled on the HTTP
// binding (or inherited from `service.http_defaults`):
//   - unmapped `{param}` / `{tail...}` path segments bind to matching input fields,
//   - on POST/PUT/PATCH without an explicit `body`, remaining unmapped input
//     fields bind to a JSON body (`include = [...]` when other fields are mapped),
//   - on GET/DELETE/HEAD without an explicit `body`, remaining query-compatible
//     unmapped input fields bind to query parameters using their wire names.
//
// Bindings without `auto_bind = true` are left completely untouched so existing
// routes with unmapped optional fields keep their exact wire contract.
// Authored mappings always take precedence; idempotent across repeated passes.
func applyHTTPInputAutoBindings(binding *Resource, httpSpec map[string]any, byAddress map[string]*Resource) {
	enabled, _ := httpSpec["auto_bind"].(bool)
	if !enabled {
		return
	}
	operation := byAddress[resolveResourceRef(*binding, refString(binding.Spec["operation"]), "operation")]
	if operation == nil {
		return
	}
	resMap := pointerResourcesByAddress(byAddress)
	shape := resolveOperationInputShape(resMap, *operation)
	if shape.Record == nil || len(shape.Fields) == 0 {
		return
	}

	boundPathParams := map[string]bool{}
	boundQueryNames := map[string]bool{}
	boundFields := map[string]bool{}

	markBound := func(source string) {
		for _, mapping := range namedChildren(httpSpec, source) {
			name := stringValue(mapping["name"])
			if name != "" {
				switch source {
				case "path_parameter", "path_tail":
					boundPathParams[name] = true
				case "query_parameter":
					boundQueryNames[name] = true
				}
			}
			field, whole, ok := resolveOperationInputTarget(*operation, shape, refOrString(mapping["to"]))
			if ok && !whole {
				boundFields[field.Name] = true
			}
		}
	}
	for _, source := range []string{"path_parameter", "path_tail", "query_parameter", "header", "cookie", "context"} {
		markBound(source)
	}

	body, hasExplicitBody := httpSpec["body"].(map[string]any)
	if hasExplicitBody && body != nil {
		field, whole, ok := resolveOperationInputTarget(*operation, shape, refOrString(body["to"]))
		if ok {
			if !whole {
				boundFields[field.Name] = true
			} else {
				include := httpBodyFieldSelection(body, "include", *operation, shape)
				except := httpBodyFieldSelection(body, "except", *operation, shape)
				for name := range shape.Fields {
					selected := true
					if include.present {
						selected = include.fields[name]
					}
					if except.fields[name] {
						selected = false
					}
					if selected {
						boundFields[name] = true
					}
				}
			}
		}
	}

	if segments, err := parseHTTPPathTemplate(stringValue(httpSpec["path"])); err == nil {
		for _, segment := range segments {
			if boundPathParams[segment.name] {
				continue
			}
			field, exists := matchPathSegmentField(shape, segment.name)
			if !exists || boundFields[field.Name] {
				continue
			}
			switch segment.kind {
			case httpTemplateParameter:
				if !httpPathScalarType(field.Type, resMap, operation.Module) {
					continue
				}
				entry := map[string]any{
					"name": segment.name,
					"to":   map[string]any{"$ref": "operation." + operation.Name + ".input." + field.Name},
				}
				appendHTTPNamedChild(binding, httpSpec, "path_parameter", entry, httpAutoBindField())
				boundPathParams[segment.name] = true
				boundFields[field.Name] = true
			case httpTemplateTail:
				targetType := strings.TrimSpace(typeExpression(field.Type))
				if targetType != "string" && targetType != "relative_path" && targetType != "optional(relative_path)" {
					continue
				}
				entry := map[string]any{
					"name": segment.name,
					"to":   map[string]any{"$ref": "operation." + operation.Name + ".input." + field.Name},
				}
				appendHTTPNamedChild(binding, httpSpec, "path_tail", entry, httpAutoBindField())
				boundPathParams[segment.name] = true
				boundFields[field.Name] = true
			}
		}
	}

	if hasExplicitBody {
		return
	}

	var remaining []operationInputField
	for _, rawField := range namedChildren(shape.Record.Spec, "field") {
		name := stringValue(rawField["name"])
		if name == "" || boundFields[name] {
			continue
		}
		if field, ok := shape.Fields[name]; ok {
			remaining = append(remaining, field)
		}
	}
	if len(remaining) == 0 {
		return
	}

	switch strings.ToUpper(stringValue(httpSpec["method"])) {
	case "POST", "PUT", "PATCH":
		autoBody := map[string]any{
			"codec": "json",
			"to":    map[string]any{"$ref": "operation." + operation.Name + ".input"},
		}
		if len(boundFields) > 0 {
			include := make([]any, 0, len(remaining))
			for _, field := range remaining {
				include = append(include, map[string]any{"$ref": "operation." + operation.Name + ".input." + field.Name})
			}
			autoBody["include"] = include
		}
		httpSpec["body"] = autoBody
		setFieldProvenance(&binding.Origin, "/spec/http/body", autoBody, httpAutoBindField())
	case "GET", "DELETE", "HEAD":
		for _, field := range remaining {
			if !httpMappedTypeSupported(field.Type, "", resMap, operation.Module) {
				continue
			}
			queryName := field.WireName
			if queryName == "" || boundQueryNames[queryName] {
				continue
			}
			entry := map[string]any{
				"name": queryName,
				"to":   map[string]any{"$ref": "operation." + operation.Name + ".input." + field.Name},
			}
			appendHTTPNamedChild(binding, httpSpec, "query_parameter", entry, httpAutoBindField())
			boundQueryNames[queryName] = true
			boundFields[field.Name] = true
		}
	}
}

func matchPathSegmentField(shape operationInputShape, segmentName string) (operationInputField, bool) {
	if field, ok := shape.Fields[segmentName]; ok {
		return field, true
	}
	for _, field := range shape.Fields {
		if field.WireName == segmentName {
			return field, true
		}
	}
	return operationInputField{}, false
}

func appendHTTPNamedChild(binding *Resource, httpSpec map[string]any, key string, entry map[string]any, provenance FieldProvenance) {
	basePath := "/spec/http/" + key
	existing := httpSpec[key]
	switch typed := existing.(type) {
	case nil:
		httpSpec[key] = entry
	case map[string]any:
		if binding != nil {
			rebaseFieldProvenance(&binding.Origin, basePath, basePath+"/0")
		}
		httpSpec[key] = []any{typed, entry}
	case []any:
		httpSpec[key] = append(typed, entry)
	}
	if binding == nil {
		return
	}
	name := stringValue(entry["name"])
	for _, candidate := range provenanceNamedChildren(httpSpec, key, "/spec/http") {
		if stringValue(candidate.Value["name"]) == name {
			setFieldProvenance(&binding.Origin, candidate.Path, candidate.Value, provenance)
			break
		}
	}
}
