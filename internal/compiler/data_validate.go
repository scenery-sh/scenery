package compiler

import (
	"maps"
	"slices"
	"sort"
	"strings"
)

func validateDataSemantics(resources []Resource) []Diagnostic {
	byAddress := resourcesByAddress(&Manifest{Resources: resources})
	var diagnostics []Diagnostic
	for _, resource := range resources {
		switch resource.Kind {
		case "scenery.data-source":
			provider := byAddress[resolveResourceRef(resource, refString(resource.Spec["provider"]), "provider")]
			if provider.Kind != "scenery.provider" || !dataLifecycleAllowed(stringValue(resource.Spec["lifecycle"])) {
				diagnostics = append(diagnostics, dataDiagnostic("SCN2505", "data source requires a typed provider and managed, external, attached, or ephemeral lifecycle", resource))
			}
			if duplicate := duplicateStrings(stringValues(resource.Spec["require_capabilities"])); duplicate != "" {
				diagnostics = append(diagnostics, dataDiagnostic("SCN2505", "data source repeats required capability "+duplicate, resource))
			}
			diagnostics = append(diagnostics, validateObjectDataSourceQuotas(resource)...)
		}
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

func unwrapCRUDListType(value string) string {
	for {
		unwrapped := false
		for _, wrapper := range []string{"optional", "nullable"} {
			if inner, ok := wrappedFixtureType(value, wrapper); ok {
				value, unwrapped = inner, true
				break
			}
		}
		if !unwrapped {
			return strings.TrimSpace(value)
		}
	}
}

func containsDataString(values []string, target string) bool {
	return slices.Contains(values, target)
}

func dataLifecycleAllowed(value string) bool {
	return value == "managed" || value == "external" || value == "attached" || value == "ephemeral"
}

func duplicateStrings(values []string) string {
	seen := map[string]bool{}
	for _, value := range values {
		if seen[value] {
			return value
		}
		seen[value] = true
	}
	return ""
}

func dataDiagnostic(code, message string, resource Resource) Diagnostic {
	return Diagnostic{Code: code, Severity: "error", Message: message, Address: resource.Address}
}

func validateObjectDataSourceQuotas(resource Resource) []Diagnostic {
	capabilities := stringListSet(resource.Spec["require_capabilities"])
	if !hasCapabilityPrefix(capabilities, "object.") {
		return nil
	}
	config, _ := resource.Spec["config"].(map[string]any)
	if len(config) == 0 {
		return nil
	}
	var diagnostics []Diagnostic
	hasPositiveQuota := false
	for _, field := range []string{"max_tenant_bytes", "max_tenant_objects"} {
		raw, present := config[field]
		if !present || raw == nil {
			continue
		}
		value, ok := integerValue(raw)
		if !ok || value < 0 {
			diagnostics = append(diagnostics, dataDiagnostic("SCN2505", "object data source config."+field+" must be a non-negative integer", resource))
		} else if value > 0 {
			hasPositiveQuota = true
		}
	}
	if hasPositiveQuota {
		if rawScoped, present := config["tenant_scoped"]; present {
			if scoped, ok := rawScoped.(bool); ok && !scoped {
				diagnostics = append(diagnostics, dataDiagnostic("SCN2505", "object data source per-tenant storage quotas require tenant_scoped = true", resource))
			}
		}
	}
	return diagnostics
}

func cloneMapValue(value any) map[string]any {
	source, _ := value.(map[string]any)
	if len(source) == 0 {
		return map[string]any{}
	}
	result := make(map[string]any, len(source))
	maps.Copy(result, source)
	return result
}
