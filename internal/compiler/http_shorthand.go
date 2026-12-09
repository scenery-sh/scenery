package compiler

import (
	"fmt"
	"sort"

	"scenery.sh/internal/spec"
)

const defaultDirectExecutionTimeout = "30s"

// expandHTTPDefaultsAndShorthands lowers authored `.scn` HTTP shorthands into
// the canonical graph before scalar contextualization, HTTP effective defaults,
// and directory grouping run:
//   - defaults omitted `operation.service` when a module declares one service,
//   - expands `operation.problems` into canonical `std.type.problem` errors,
//   - expands inline `operation.http` blocks into canonical `binding` (and
//     direct `execution`) resources,
//   - applies `service.http_defaults`, default `protocol`/`delivery`/`codec_profile`,
//     and implicit direct executions to HTTP bindings.
func expandHTTPDefaultsAndShorthands(resources []Resource) ([]Resource, []Diagnostic) {
	result := append([]Resource(nil), resources...)
	var diagnostics []Diagnostic

	occupied := make(map[string]bool, len(result))
	byAddress := make(map[string]Resource, len(result))
	moduleServices := map[string][]Resource{}
	servicesByAddress := map[string]Resource{}
	for _, resource := range result {
		occupied[resource.Address] = true
		byAddress[resource.Address] = resource
		if resource.Kind == "scenery.service" {
			moduleServices[resource.Module] = append(moduleServices[resource.Module], resource)
			servicesByAddress[resource.Address] = resource
		}
	}

	// Pass 1: default single-service owner and expand `operation.problems`.
	operationsByAddress := map[string]Resource{}
	for index := range result {
		resource := &result[index]
		if resource.Kind != "scenery.operation" {
			continue
		}
		if resource.Spec["service"] == nil && len(moduleServices[resource.Module]) == 1 {
			owner := moduleServices[resource.Module][0]
			resource.Spec["service"] = map[string]any{"$ref": "service." + owner.Name}
			setFieldProvenance(&resource.Origin, "/spec/service", resource.Spec["service"], FieldProvenance{
				Kind:            "default",
				ProvidedBy:      owner.Address,
				SourceAddress:   owner.Address,
				Transformations: []string{"single_service_default"},
			})
		}
		diagnostics = append(diagnostics, expandOperationProblems(resource)...)
		operationsByAddress[resource.Address] = *resource
	}

	// Pass 2: expand inline `operation.http` blocks into canonical bindings
	// (and implicit direct executions when no explicit execution is given).
	var expanded []Resource
	for index := range result {
		operation := &result[index]
		if operation.Kind != "scenery.operation" {
			continue
		}
		rawHTTP, ok := operation.Spec["http"].(map[string]any)
		if !ok {
			continue
		}
		delete(operation.Spec, "http")
		generated, opDiagnostics := expandOperationHTTP(operation, rawHTTP, servicesByAddress, byAddress, occupied)
		diagnostics = append(diagnostics, opDiagnostics...)
		expanded = append(expanded, generated...)
		operationsByAddress[operation.Address] = *operation
	}
	if len(expanded) > 0 {
		result = append(result, expanded...)
	}

	// Pass 3: apply `service.http_defaults`, HTTP defaults, and implicit direct
	// executions to every HTTP binding (both standalone and operation-expanded).
	var implicitExecutions []Resource
	for index := range result {
		binding := &result[index]
		if binding.Kind != "scenery.binding" {
			continue
		}
		httpSpec, hasHTTP := binding.Spec["http"].(map[string]any)
		if !hasHTTP {
			continue
		}
		if binding.Spec["protocol"] == nil {
			binding.Spec["protocol"] = "http"
			setFieldProvenance(&binding.Origin, "/spec/protocol", binding.Spec["protocol"], httpDefaultField())
		}
		if stringValue(binding.Spec["protocol"]) != "http" {
			continue
		}
		if binding.Spec["delivery"] == nil {
			binding.Spec["delivery"] = "call"
			setFieldProvenance(&binding.Origin, "/spec/delivery", binding.Spec["delivery"], httpDefaultField())
		}

		var ownerService *Resource
		if op, ok := operationsByAddress[resolveResourceRef(*binding, refString(binding.Spec["operation"]), "operation")]; ok {
			if svc, ok := servicesByAddress[resolveResourceRef(op, refString(op.Spec["service"]), "service")]; ok {
				ownerService = &svc
			}
		}
		var defaults map[string]any
		if ownerService != nil {
			defaults, _ = ownerService.Spec["http_defaults"].(map[string]any)
		}
		if defaults != nil {
			for _, field := range []string{"gateway", "authentication", "authorization", "pipeline", "exposure"} {
				if binding.Spec[field] == nil && defaults[field] != nil {
					binding.Spec[field] = cloneSemanticValue(defaults[field])
					setFieldProvenance(&binding.Origin, "/spec/"+field, binding.Spec[field], inheritedServiceHTTPField(ownerService, "/spec/http_defaults/"+field))
				}
			}
			if httpSpec["codec_profile"] == nil && defaults["codec_profile"] != nil {
				httpSpec["codec_profile"] = cloneSemanticValue(defaults["codec_profile"])
				setFieldProvenance(&binding.Origin, "/spec/http/codec_profile", httpSpec["codec_profile"], inheritedServiceHTTPField(ownerService, "/spec/http_defaults/codec_profile"))
			}
			if httpSpec["auto_bind"] == nil && defaults["auto_bind"] != nil {
				httpSpec["auto_bind"] = cloneSemanticValue(defaults["auto_bind"])
				setFieldProvenance(&binding.Origin, "/spec/http/auto_bind", httpSpec["auto_bind"], inheritedServiceHTTPField(ownerService, "/spec/http_defaults/auto_bind"))
			}
			if httpSpec["tenant_param"] == nil && defaults["tenant_param"] != nil {
				if param := stringValue(defaults["tenant_param"]); param != "" && httpPathContainsParameter(stringValue(httpSpec["path"]), param) {
					httpSpec["tenant_param"] = param
					setFieldProvenance(&binding.Origin, "/spec/http/tenant_param", httpSpec["tenant_param"], inheritedServiceHTTPField(ownerService, "/spec/http_defaults/tenant_param"))
				}
			}
			if httpSpec["rate_limit"] == nil && defaults["rate_limit"] != nil {
				httpSpec["rate_limit"] = cloneSemanticValue(defaults["rate_limit"])
				setFieldProvenance(&binding.Origin, "/spec/http/rate_limit", httpSpec["rate_limit"], inheritedServiceHTTPField(ownerService, "/spec/http_defaults/rate_limit"))
			}
		}
		if httpSpec["codec_profile"] == nil {
			httpSpec["codec_profile"] = map[string]any{"$ref": "std.codec.http_json_v1"}
			setFieldProvenance(&binding.Origin, "/spec/http/codec_profile", httpSpec["codec_profile"], httpDefaultField())
		}

		delivery := stringValue(binding.Spec["delivery"])
		if binding.Spec["execution"] == nil && supportsImplicitDirectExecution(delivery) {
			opRef := refString(binding.Spec["operation"])
			if opRef != "" {
				execName := binding.Name + "_direct"
				execAddress := resourceAddress(binding.Module, "execution", execName)
				if occupied[execAddress] {
					diagnostics = append(diagnostics, Diagnostic{
						Code:     "SCN1104",
						Severity: "error",
						Message:  "implicit direct execution address collides with " + execAddress,
						Address:  binding.Address,
						Related:  []Related{{Address: execAddress}},
					})
					continue
				}
				timeout := any(defaultDirectExecutionTimeout)
				if defaults != nil && defaults["timeout"] != nil {
					timeout = cloneSemanticValue(defaults["timeout"])
				}
				execution := Resource{
					Address: execAddress,
					Module:  binding.Module,
					Name:    execName,
					Kind:    "scenery.execution",
					Origin: Origin{
						Kind:             "expanded",
						SourceID:         binding.Origin.SourceID,
						DeclarationRange: binding.Origin.DeclarationRange,
						ModuleChain:      append([]string(nil), binding.Origin.ModuleChain...),
						ExpansionLineage: []ExpansionStep{{
							Generator:               binding.Address,
							GeneratorSchemaRevision: "scenery.binding",
							Key:                     "direct_execution",
							SourceRange:             binding.Origin.DeclarationRange,
							ParentAddress:           binding.Address,
							Output:                  execAddress,
						}},
					},
					Spec: map[string]any{
						"operation": cloneSemanticValue(binding.Spec["operation"]),
						"mode":      "direct",
						"timeout":   timeout,
					},
				}
				markExpansionFieldProvenance(&execution, *binding)
				occupied[execAddress] = true
				implicitExecutions = append(implicitExecutions, execution)
				binding.Spec["execution"] = map[string]any{"$ref": "execution." + execName}
				setFieldProvenance(&binding.Origin, "/spec/execution", binding.Spec["execution"], FieldProvenance{
					Kind:            "derived",
					ProvidedBy:      execAddress,
					SourceAddress:   binding.Address,
					Transformations: []string{"implicit_direct_execution"},
				})
			}
		}
	}
	if len(implicitExecutions) > 0 {
		result = append(result, implicitExecutions...)
	}
	if len(expanded) > 0 || len(implicitExecutions) > 0 {
		sort.Slice(result, func(i, j int) bool { return result[i].Address < result[j].Address })
	}
	return result, diagnostics
}

func expandOperationProblems(operation *Resource) []Diagnostic {
	raw, present := operation.Spec["problems"]
	if !present {
		return nil
	}
	delete(operation.Spec, "problems")
	items, ok := raw.([]any)
	if !ok {
		return []Diagnostic{resourceDiagnostic("SCN2005", "operation problems must be a list of standard problem names", *operation)}
	}
	seen := map[string]bool{}
	for _, existing := range namedChildren(operation.Spec, "error") {
		if name := stringValue(existing["name"]); name != "" {
			seen[name] = true
		}
	}
	var diagnostics []Diagnostic
	for _, item := range items {
		name, ok := item.(string)
		if !ok {
			diagnostics = append(diagnostics, resourceDiagnostic("SCN2005", "operation problems entries must be standard problem name strings", *operation))
			continue
		}
		if _, known := spec.StandardProblemHTTPStatus(name); !known {
			diagnostics = append(diagnostics, resourceDiagnostic("SCN2005", fmt.Sprintf("operation problems entry %q is not a standard problem name", name), *operation))
			continue
		}
		if seen[name] {
			diagnostics = append(diagnostics, resourceDiagnostic("SCN2005", fmt.Sprintf("duplicate operation problem %q", name), *operation))
			continue
		}
		seen[name] = true
		entry := map[string]any{
			"name": name,
			"type": map[string]any{"$ref": "std.type.problem"},
		}
		appendOperationError(operation, entry)
	}
	return diagnostics
}

func appendOperationError(operation *Resource, entry map[string]any) {
	existing := operation.Spec["error"]
	var targetPath string
	switch typed := existing.(type) {
	case nil:
		operation.Spec["error"] = entry
		targetPath = "/spec/error"
	case map[string]any:
		rebaseFieldProvenance(&operation.Origin, "/spec/error", "/spec/error/0")
		operation.Spec["error"] = []any{typed, entry}
		targetPath = "/spec/error/1"
	case []any:
		operation.Spec["error"] = append(typed, entry)
		targetPath = fmt.Sprintf("/spec/error/%d", len(typed))
	default:
		return
	}
	setFieldProvenance(&operation.Origin, targetPath, entry, FieldProvenance{
		Kind:            "derived",
		ProvidedBy:      operation.Address,
		SourceAddress:   operation.Address,
		Transformations: []string{"operation_problems_shorthand"},
	})
}

func expandOperationHTTP(operation *Resource, rawHTTP map[string]any, servicesByAddress, byAddress map[string]Resource, occupied map[string]bool) ([]Resource, []Diagnostic) {
	var diagnostics []Diagnostic

	bindingName := operation.Name + "_http"
	if customName := stringValue(rawHTTP["name"]); customName != "" {
		if !validSemanticName(customName) {
			return nil, []Diagnostic{resourceDiagnostic("SCN1013", fmt.Sprintf("operation http name %q must be lower_snake_case", customName), *operation)}
		}
		bindingName = customName
	}
	bindingAddress := resourceAddress(operation.Module, "binding", bindingName)
	if occupied[bindingAddress] {
		return nil, []Diagnostic{{
			Code:     "SCN1104",
			Severity: "error",
			Message:  "operation http shorthand binding address collides with " + bindingAddress,
			Address:  operation.Address,
			Related:  []Related{{Address: bindingAddress}},
		}}
	}

	if rawHTTP["execution"] != nil && rawHTTP["timeout"] != nil {
		diagnostics = append(diagnostics, resourceDiagnostic("SCN2001", "operation http shorthand cannot specify both execution and timeout", *operation))
	}

	delivery := defaultString(stringValue(rawHTTP["delivery"]), "call")
	bindingSpec := map[string]any{
		"operation": map[string]any{"$ref": "operation." + operation.Name},
		"protocol":  "http",
		"delivery":  delivery,
	}
	for _, field := range []string{"gateway", "authentication", "authorization", "pipeline", "exposure", "execution"} {
		if value := rawHTTP[field]; value != nil {
			bindingSpec[field] = cloneSemanticValue(value)
		}
	}

	httpSpec := map[string]any{}
	for _, field := range []string{
		"method", "path", "codec_profile", "guarantee", "request_limit", "response_limit", "timeouts", "auto_bind", "tenant_param",
		"path_parameter", "path_tail", "query_parameter", "header", "cookie", "context", "body", "response", "rate_limit",
	} {
		if value := rawHTTP[field]; value != nil {
			httpSpec[field] = cloneSemanticValue(value)
		}
	}
	bindingSpec["http"] = httpSpec

	lineage := func(output, key string) Origin {
		return Origin{
			Kind:             "expanded",
			SourceID:         operation.Origin.SourceID,
			DeclarationRange: operation.Origin.DeclarationRange,
			ModuleChain:      append([]string(nil), operation.Origin.ModuleChain...),
			ExpansionLineage: []ExpansionStep{{
				Generator:               operation.Address,
				GeneratorSchemaRevision: "scenery.operation",
				Key:                     key,
				SourceRange:             operation.Origin.DeclarationRange,
				ParentAddress:           operation.Address,
				Output:                  output,
			}},
		}
	}

	var generated []Resource
	if bindingSpec["execution"] == nil && supportsImplicitDirectExecution(delivery) {
		execName := operation.Name + "_direct"
		if bindingName != operation.Name+"_http" {
			execName = bindingName + "_direct"
		}
		execAddress := resourceAddress(operation.Module, "execution", execName)
		if existing, exists := byAddress[execAddress]; exists && existing.Kind == "scenery.execution" && existing.Origin.Kind == "expanded" && stringValue(existing.Spec["mode"]) == "direct" && resolveResourceRef(existing, refString(existing.Spec["operation"]), "operation") == operation.Address {
			bindingSpec["execution"] = map[string]any{"$ref": "execution." + execName}
		} else if occupied[execAddress] {
			diagnostics = append(diagnostics, Diagnostic{
				Code:     "SCN1104",
				Severity: "error",
				Message:  "operation http shorthand execution address collides with " + execAddress,
				Address:  operation.Address,
				Related:  []Related{{Address: execAddress}},
			})
		} else {
			timeout := rawHTTP["timeout"]
			if timeout == nil {
				if svc, ok := servicesByAddress[resolveResourceRef(*operation, refString(operation.Spec["service"]), "service")]; ok {
					if defaults, ok := svc.Spec["http_defaults"].(map[string]any); ok && defaults["timeout"] != nil {
						timeout = cloneSemanticValue(defaults["timeout"])
					}
				}
			}
			if timeout == nil {
				timeout = defaultDirectExecutionTimeout
			} else {
				timeout = cloneSemanticValue(timeout)
			}
			execution := Resource{
				Address: execAddress,
				Module:  operation.Module,
				Name:    execName,
				Kind:    "scenery.execution",
				Origin:  lineage(execAddress, "http_execution"),
				Spec: map[string]any{
					"operation": map[string]any{"$ref": "operation." + operation.Name},
					"mode":      "direct",
					"timeout":   timeout,
				},
			}
			markExpansionFieldProvenance(&execution, *operation)
			occupied[execAddress] = true
			generated = append(generated, execution)
			bindingSpec["execution"] = map[string]any{"$ref": "execution." + execName}
		}
	}

	binding := Resource{
		Address: bindingAddress,
		Module:  operation.Module,
		Name:    bindingName,
		Kind:    "scenery.binding",
		Origin:  lineage(bindingAddress, "http"),
		Spec:    bindingSpec,
	}
	markExpansionFieldProvenance(&binding, *operation)
	occupied[bindingAddress] = true
	generated = append(generated, binding)
	return generated, diagnostics
}

func supportsImplicitDirectExecution(delivery string) bool {
	return delivery == "call" || delivery == "stream" || delivery == "stream_out"
}

func inheritedServiceHTTPField(service *Resource, path string) FieldProvenance {
	field := service.Origin.FieldProvenance[path]
	field.Kind = "inheritance"
	field.ProvidedBy = service.Address
	field.SourceAddress = service.Address
	field.Transformations = append(append([]string(nil), field.Transformations...), "service_http_defaults_inheritance")
	return field
}

// IsOperationExpandedHTTPBinding reports whether resource is an HTTP binding
// lowered from an inline `operation.http` block.
func IsOperationExpandedHTTPBinding(resource Resource) bool {
	if resource.Kind != "scenery.binding" || resource.Origin.Kind != "expanded" {
		return false
	}
	for _, step := range resource.Origin.ExpansionLineage {
		if step.GeneratorSchemaRevision == "scenery.operation" {
			return true
		}
	}
	return false
}
