package compiler

import (
	"strings"

	scenery "scenery.sh/internal/contract"
)

func validateResourceSemantics(resources []Resource) []Diagnostic {
	byAddress := resourcesByAddress(&Manifest{Resources: resources})
	var diagnostics []Diagnostic
	for _, resource := range resources {
		switch resource.Kind {
		case "scenery.service":
			diagnostics = append(diagnostics, validateService(resource)...)
		case "scenery.operation":
			diagnostics = append(diagnostics, validateOperation(resource, byAddress)...)
		case "scenery.execution":
			diagnostics = append(diagnostics, validateExecution(resource)...)
		case "scenery.binding":
			diagnostics = append(diagnostics, validateBinding(resource)...)
			diagnostics = append(diagnostics, validateMCPBinding(resource, byAddress)...)
		case "scenery.mcp-server", "scenery.assistant":
			diagnostics = append(diagnostics, validateMCPResource(resource, byAddress)...)
		case "scenery.schedule":
			diagnostics = append(diagnostics, validateSchedule(resource)...)
		case "scenery.data-source":
			if missingAny(resource.Spec, "provider", "lifecycle") {
				diagnostics = append(diagnostics, resourceDiagnostic("SCN2505", "data source requires provider and lifecycle", resource))
			}
		}
	}
	diagnostics = append(diagnostics, validateExecutionBindings(resources, byAddress)...)
	diagnostics = append(diagnostics, validateDurableExecutions(resources, byAddress)...)
	diagnostics = append(diagnostics, validateDomainEvents(resources, byAddress)...)
	diagnostics = append(diagnostics, validateSyncContracts(resources, byAddress)...)
	diagnostics = append(diagnostics, validateSchedulesSemantics(resources, byAddress)...)
	diagnostics = append(diagnostics, validateMCPGraph(resources, byAddress)...)
	diagnostics = append(diagnostics, validateRateLimitBuckets(resources)...)
	return diagnostics
}

func validateService(resource Resource) []Diagnostic {
	var diagnostics []Diagnostic
	runtime := strings.TrimSpace(stringValue(resource.Spec["runtime"]))
	group := strings.TrimSpace(stringValue(resource.Spec["worker_group"]))
	if group != "" {
		if runtime != "" && runtime != "go" {
			diagnostics = append(diagnostics, resourceDiagnostic("SCN2012", "worker_group is supported only for Go runtime services", resource))
		}
		if len(group) > 48 || group[0] < 'a' || group[0] > 'z' {
			diagnostics = append(diagnostics, resourceDiagnostic("SCN2012", "worker_group must start with a lowercase letter and be at most 48 characters", resource))
		} else {
			for i := 0; i < len(group); i++ {
				c := group[i]
				if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' && c != '-' {
					diagnostics = append(diagnostics, resourceDiagnostic("SCN2012", "worker_group may contain only lowercase letters, digits, hyphens, and underscores", resource))
					break
				}
			}
		}
	}
	if isolation := strings.TrimSpace(stringValue(resource.Spec["isolation"])); isolation != "" {
		if runtime != "" && runtime != "go" {
			diagnostics = append(diagnostics, resourceDiagnostic("SCN2012", "isolation is supported only for Go runtime services", resource))
		} else if isolation != "shared" && isolation != "process" {
			diagnostics = append(diagnostics, resourceDiagnostic("SCN2012", "isolation must be \"shared\" or \"process\"", resource))
		} else if isolation == "process" && group != "" {
			diagnostics = append(diagnostics, resourceDiagnostic("SCN2012", "isolation = \"process\" cannot be combined with worker_group", resource))
		}
	}
	if rawEgress, exists := resource.Spec["egress"]; exists && rawEgress != nil {
		diagnostics = append(diagnostics, validateServiceEgress(resource, rawEgress)...)
	}
	return diagnostics
}

const (
	maxEgressResponseBytes = 16 << 20
	maxEgressRedirects     = 10
)

func validateServiceEgress(resource Resource, raw any) []Diagnostic {
	egress, ok := raw.(map[string]any)
	if !ok {
		return []Diagnostic{resourceDiagnostic("SCN2013", "service egress must be a singleton block", resource)}
	}
	var diagnostics []Diagnostic
	if rawHosts, present := egress["allowed_hosts"]; present && rawHosts != nil {
		items, ok := rawHosts.([]any)
		if !ok {
			diagnostics = append(diagnostics, resourceDiagnostic("SCN2013", "egress allowed_hosts must be a list of host patterns", resource))
		} else {
			for _, item := range items {
				pattern, ok := item.(string)
				if !ok || !validEgressHostPattern(pattern) {
					diagnostics = append(diagnostics, resourceDiagnostic("SCN2013", "egress allowed_hosts entries must be hostnames or leading wildcard subdomains like *.example.com", resource))
					break
				}
			}
		}
	}
	if rawAllowHTTP, present := egress["allow_http"]; present && rawAllowHTTP != nil {
		if _, ok := rawAllowHTTP.(bool); !ok {
			diagnostics = append(diagnostics, resourceDiagnostic("SCN2013", "egress allow_http must be a boolean", resource))
		}
	}
	if rawMaxBytes, present := egress["max_response_bytes"]; present && rawMaxBytes != nil {
		maxBytes, ok := integerValue(rawMaxBytes)
		if !ok || maxBytes <= 0 || maxBytes > maxEgressResponseBytes {
			diagnostics = append(diagnostics, resourceDiagnostic("SCN2013", "egress max_response_bytes must be between 1 and 16777216 bytes", resource))
		}
	}
	if rawMaxRedirects, present := egress["max_redirects"]; present && rawMaxRedirects != nil {
		maxRedirects, ok := integerValue(rawMaxRedirects)
		if !ok || maxRedirects < 0 || maxRedirects > maxEgressRedirects {
			diagnostics = append(diagnostics, resourceDiagnostic("SCN2013", "egress max_redirects must be between 0 and 10", resource))
		}
	}
	if rawTimeout, present := egress["timeout"]; present && rawTimeout != nil {
		timeout, err := scenery.ParseDuration(stringValue(rawTimeout))
		maxTimeout, _ := scenery.ParseDuration("60s")
		if err != nil || timeout.Nanoseconds().Sign() <= 0 || timeout.Nanoseconds().Cmp(maxTimeout.Nanoseconds()) > 0 {
			diagnostics = append(diagnostics, resourceDiagnostic("SCN2013", "egress timeout must be a positive duration of at most 60s", resource))
		}
	}
	return diagnostics
}

func validEgressHostPattern(raw string) bool {
	pattern := strings.TrimSpace(raw)
	if pattern == "" || len(pattern) > 253 {
		return false
	}
	if strings.ContainsAny(pattern, ":/?#@ \t\r\n") {
		return false
	}
	host := strings.TrimSuffix(pattern, ".")
	if after, wildcard := strings.CutPrefix(host, "*."); wildcard {
		host = after
		if !strings.Contains(host, ".") {
			return false
		}
	}
	if host == "" || strings.Contains(host, "*") {
		return false
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

func validateOperation(resource Resource, resources map[string]Resource) []Diagnostic {
	var diagnostics []Diagnostic
	if refString(resource.Spec["service"]) == "" {
		diagnostics = append(diagnostics, resourceDiagnostic("SCN2004", "operation requires a service owner", resource))
	}
	if rawAudit, present := resource.Spec["audit"]; present && rawAudit != nil {
		if _, ok := rawAudit.(bool); !ok {
			diagnostics = append(diagnostics, resourceDiagnostic("SCN2006", "operation audit must be a boolean", resource))
		}
	}
	raw, present := resource.Spec["idempotency"]
	if !present {
		return diagnostics
	}
	idempotency, valid := raw.(map[string]any)
	if !valid {
		return append(diagnostics, resourceDiagnostic("SCN2003", "operation idempotency must be a singleton block", resource))
	}
	mode := stringValue(idempotency["mode"])
	if (mode == "keyed" && validKeyedIdempotency(resource, resources)) || (mode == "none" && idempotency["key"] == nil) {
		return diagnostics
	}
	return append(diagnostics, resourceDiagnostic("SCN2003", "operation idempotency must be none without a key or keyed with a non-empty ordered list of direct input-record field references", resource))
}

func validKeyedIdempotency(operation Resource, resources map[string]Resource) bool {
	idempotency, _ := operation.Spec["idempotency"].(map[string]any)
	if stringValue(idempotency["mode"]) != "keyed" {
		return false
	}
	components, ok := idempotency["key"].([]any)
	if !ok || len(components) == 0 {
		return false
	}
	shape := resolveOperationInputShape(resources, operation)
	if shape.Record == nil {
		return false
	}
	for _, component := range components {
		name, ok := inputKeyFieldName(component)
		if !ok {
			return false
		}
		if _, exists := shape.Fields[name]; !exists {
			return false
		}
	}
	return true
}

func inputKeyFieldName(value any) (string, bool) {
	reference, ok := value.(map[string]any)
	if !ok {
		return "", false
	}
	expression := strings.TrimSpace(stringValue(reference["$expression"]))
	if expression == "" {
		expression = strings.TrimSpace(stringValue(reference["$ref"]))
	}
	name, found := strings.CutPrefix(expression, "input.")
	if !found || !validSemanticName(name) {
		return "", false
	}
	return name, true
}

func validateExecution(resource Resource) []Diagnostic {
	mode, _ := resource.Spec["mode"].(string)
	if mode == "" || resource.Spec["operation"] == nil {
		return []Diagnostic{resourceDiagnostic("SCN2200", "execution requires operation and mode", resource)}
	}
	if mode != "durable" {
		if resource.Spec["on_failure"] != nil {
			return []Diagnostic{resourceDiagnostic("SCN2211", "on_failure is only supported on durable executions", resource)}
		}
		return nil
	}
	var diagnostics []Diagnostic
	if resource.Spec["engine"] == nil {
		diagnostics = append(diagnostics, resourceDiagnostic("SCN2201", "durable execution requires an engine", resource))
	}
	if !positiveInteger(resource.Spec["revision"]) {
		diagnostics = append(diagnostics, resourceDiagnostic("SCN2202", "durable execution requires a positive revision", resource))
	}
	if missingAny(resource.Spec, "timeout", "lease", "attempts", "retry", "retention") {
		diagnostics = append(diagnostics, resourceDiagnostic("SCN2203", "durable execution requires timeout, lease, attempts, retry, and retention", resource))
	}
	return diagnostics
}

func validateExecutionBindings(resources []Resource, byAddress map[string]Resource) []Diagnostic {
	var diagnostics []Diagnostic
	for _, binding := range resources {
		if binding.Kind != "scenery.binding" {
			continue
		}
		executionAddress := resolveResourceRef(binding, refString(binding.Spec["execution"]), "execution")
		execution, ok := byAddress[executionAddress]
		if !ok || execution.Kind != "scenery.execution" {
			continue
		}
		bindingOperation := resolveResourceRef(binding, refString(binding.Spec["operation"]), "operation")
		executionOperation := resolveResourceRef(execution, refString(execution.Spec["operation"]), "operation")
		if bindingOperation == "" || executionOperation == "" || bindingOperation != executionOperation {
			diagnostics = append(diagnostics, resourceDiagnostic("SCN2403", "binding operation must match its selected execution operation", binding))
		}
		delivery, mode := stringValue(binding.Spec["delivery"]), stringValue(execution.Spec["mode"])
		protocol := stringValue(binding.Spec["protocol"])
		compatible := mode == "direct" && (delivery == "call" || (delivery == "stream" || delivery == "stream_out") && protocol == "http") || mode == "durable" && (delivery == "enqueue" || delivery == "wait")
		// MCP keeps one synchronous tool-call surface even when the selected
		// execution is durable; the gateway projects the resulting receipt and
		// status/cancel capabilities instead of exposing enqueue/wait spellings.
		if protocol == "mcp" && mode == "durable" && delivery == "call" {
			compatible = true
		}
		if !compatible {
			diagnostics = append(diagnostics, resourceDiagnostic("SCN2404", "binding delivery is not supported by its selected execution", binding))
		}
	}
	return diagnostics
}

func validateDurableExecutions(resources []Resource, byAddress map[string]Resource) []Diagnostic {
	var diagnostics []Diagnostic
	externalNames := map[string]Resource{}
	for _, execution := range resources {
		if execution.Kind != "scenery.execution" || stringValue(execution.Spec["mode"]) != "durable" {
			continue
		}
		engineAddress := resolveResourceRef(execution, refString(execution.Spec["engine"]), "execution_engine")
		engine, engineOK := byAddress[engineAddress]
		if !engineOK || engine.Kind != "scenery.execution-engine" {
			diagnostics = append(diagnostics, resourceDiagnostic("SCN2206", "durable execution engine must reference an execution_engine", execution))
		}
		if externalName := strings.TrimSpace(stringValue(execution.Spec["external_name"])); externalName != "" {
			key := engineAddress + "\x00" + externalName
			if previous, exists := externalNames[key]; exists {
				diagnostics = append(diagnostics, Diagnostic{Code: "SCN2210", Severity: "error", Message: "durable external_name must be unique within its execution engine", Address: execution.Address, Related: []Related{{Address: previous.Address}}})
			} else {
				externalNames[key] = execution
			}
		}
		timeout, timeoutErr := scenery.ParseDuration(stringValue(execution.Spec["timeout"]))
		lease, leaseErr := scenery.ParseDuration(stringValue(execution.Spec["lease"]))
		attempts, attemptsOK := integerValue(execution.Spec["attempts"])
		if timeoutErr != nil || leaseErr != nil || timeout.Sign() <= 0 || lease.Sign() <= 0 || lease.Cmp(timeout) > 0 || !timeout.Nanoseconds().IsInt64() || !lease.Nanoseconds().IsInt64() || !attemptsOK || attempts <= 0 {
			diagnostics = append(diagnostics, resourceDiagnostic("SCN2207", "durable execution requires positive timeout, lease not exceeding timeout, and positive attempts", execution))
		}
		retry, _ := execution.Spec["retry"].(map[string]any)
		retention, _ := execution.Spec["retention"].(map[string]any)
		validRetry := validDurableRetry(retry)
		success, successErr := scenery.ParseDuration(stringValue(retention["success"]))
		failure, failureErr := scenery.ParseDuration(stringValue(retention["failure"]))
		if !validRetry || successErr != nil || failureErr != nil || success.Sign() <= 0 || failure.Sign() <= 0 || !success.Nanoseconds().IsInt64() || !failure.Nanoseconds().IsInt64() {
			diagnostics = append(diagnostics, resourceDiagnostic("SCN2208", "durable execution retry and retention policies are invalid", execution))
		}
		operationAddress := resolveResourceRef(execution, refString(execution.Spec["operation"]), "operation")
		operation := byAddress[operationAddress]
		idempotency, _ := operation.Spec["idempotency"].(map[string]any)
		if stringValue(idempotency["mode"]) == "keyed" {
			deduplication, _ := execution.Spec["deduplication"].(map[string]any)
			retentionValue, retentionErr := scenery.ParseDuration(stringValue(deduplication["retention"]))
			if retentionErr != nil || retentionValue.Sign() <= 0 || !retentionValue.Nanoseconds().IsInt64() || stringValue(deduplication["conflict"]) != "return_existing" {
				diagnostics = append(diagnostics, resourceDiagnostic("SCN2205", "keyed-idempotent durable execution requires positive return_existing deduplication", execution))
			}
		}
		if concurrency, ok := execution.Spec["concurrency"].(map[string]any); ok {
			key := expressionText(concurrency["key"])
			limit, limitOK := integerValue(concurrency["limit"])
			if !strings.HasPrefix(key, "input.") || strings.ContainsAny(strings.TrimPrefix(key, "input."), " []()") || !limitOK || limit <= 0 {
				diagnostics = append(diagnostics, resourceDiagnostic("SCN2209", "durable concurrency requires an input field key and positive limit", execution))
			}
			if rawPerKey, hasPerKey := concurrency["per_key_limit"]; hasPerKey && rawPerKey != nil {
				perKey, perKeyOK := integerValue(rawPerKey)
				if !perKeyOK || perKey <= 0 || (limitOK && limit > 0 && perKey > limit) {
					diagnostics = append(diagnostics, resourceDiagnostic("SCN2209", "durable concurrency per_key_limit must be a positive integer <= limit", execution))
				}
			}
		}
		if onFailure, ok := execution.Spec["on_failure"].(map[string]any); ok {
			diagnostics = append(diagnostics, validateDurableOnFailure(execution, operation, onFailure, byAddress)...)
		}
	}
	return diagnostics
}

func validateDurableOnFailure(execution, operation Resource, onFailure map[string]any, byAddress map[string]Resource) []Diagnostic {
	targetAddress := resolveResourceRef(execution, refString(onFailure["execution"]), "execution")
	target, ok := byAddress[targetAddress]
	if !ok || target.Kind != "scenery.execution" || stringValue(target.Spec["mode"]) != "durable" || target.Module != execution.Module {
		return []Diagnostic{resourceDiagnostic("SCN2211", "on_failure must reference a durable execution in the same module", execution)}
	}
	if target.Address == execution.Address {
		return []Diagnostic{resourceDiagnostic("SCN2211", "on_failure cannot target the same execution", execution)}
	}
	if target.Spec["on_failure"] != nil {
		return []Diagnostic{resourceDiagnostic("SCN2211", "on_failure target execution cannot declare its own on_failure hook", execution)}
	}
	targetOp := byAddress[resolveResourceRef(target, refString(target.Spec["operation"]), "operation")]
	if targetOp.Kind != "scenery.operation" {
		return []Diagnostic{resourceDiagnostic("SCN2211", "on_failure target execution must reference a declared operation", execution)}
	}
	opService := resolveResourceRef(operation, refString(operation.Spec["service"]), "service")
	targetService := resolveResourceRef(targetOp, refString(targetOp.Spec["service"]), "service")
	if opService == "" || opService != targetService {
		return []Diagnostic{resourceDiagnostic("SCN2211", "on_failure target execution must belong to the same service", execution)}
	}
	if !validDurableFailureRecord(byAddress, operation, targetOp) {
		return []Diagnostic{resourceDiagnostic("SCN2211", "on_failure target operation input must be a closed record with fields job_id (string), task_name (string), attempt (int32), reason (string), error (string), and input matching the failed operation input", execution)}
	}
	return nil
}

func validDurableFailureRecord(resources map[string]Resource, failedOp, targetOp Resource) bool {
	targetRecord := resources[resolveResourceRef(targetOp, typeExpression(targetOp.Spec["input"]), "")]
	if targetRecord.Kind != "scenery.record" || targetRecord.Spec["open"] == true {
		return false
	}
	if defaultString(stringValue(targetRecord.Spec["unknown_fields"]), "reject") != "reject" {
		return false
	}
	fields := namedChildren(targetRecord.Spec, "field")
	if len(fields) != 6 {
		return false
	}
	byWire := make(map[string]map[string]any, len(fields))
	for _, field := range fields {
		wire := stringValue(field["name"])
		if custom, ok := field["wire_name"].(string); ok {
			wire = custom
		}
		byWire[wire] = field
	}
	expectedScalars := map[string]string{
		"job_id":    "string",
		"task_name": "string",
		"attempt":   "int32",
		"reason":    "string",
		"error":     "string",
	}
	for name, wantType := range expectedScalars {
		field := byWire[name]
		if field == nil || strings.TrimSpace(typeExpression(field["type"])) != wantType {
			return false
		}
	}
	inputField := byWire["input"]
	if inputField == nil {
		return false
	}
	return matchingEventWireType(resources, failedOp, typeExpression(failedOp.Spec["input"]), targetRecord, typeExpression(inputField["type"]), map[[2]string]bool{})
}

func validDurableRetry(retry map[string]any) bool {
	if raw, present := retry["on_timeout"]; present {
		if _, ok := raw.(bool); !ok {
			return false
		}
	}
	strategy := stringValue(retry["strategy"])
	switch strategy {
	case "none":
		return retry["initial"] == nil && retry["maximum"] == nil && retry["factor"] == nil && retry["jitter"] == nil && retry["on_timeout"] != true
	case "exponential":
		initial, initialErr := scenery.ParseDuration(stringValue(retry["initial"]))
		maximum, maximumErr := scenery.ParseDuration(stringValue(retry["maximum"]))
		factor, jitter := numericValue(retry["factor"]), numericValue(retry["jitter"])
		return initialErr == nil && maximumErr == nil && initial.Sign() > 0 && maximum.Cmp(initial) >= 0 && initial.Nanoseconds().IsInt64() && maximum.Nanoseconds().IsInt64() && factor > 1 && jitter >= 0 && jitter <= 1
	default:
		return false
	}
}

func expressionText(value any) string {
	if expression, ok := value.(map[string]any); ok {
		return strings.TrimSpace(stringValue(expression["$expression"]))
	}
	return strings.TrimSpace(stringValue(value))
}

func validateBinding(resource Resource) []Diagnostic {
	var diagnostics []Diagnostic
	if missingAny(resource.Spec, "operation", "execution", "protocol", "delivery", "authentication", "authorization", "pipeline") {
		diagnostics = append(diagnostics, resourceDiagnostic("SCN2401", "binding requires operation, execution, protocol, delivery, authentication, authorization, and pipeline", resource))
	}
	protocol, _ := resource.Spec["protocol"].(string)
	if protocol == "internal" {
		internal, _ := resource.Spec["internal"].(map[string]any)
		if internal == nil || internal["principal"] != "inherit" {
			diagnostics = append(diagnostics, resourceDiagnostic("SCN2402", "internal binding requires principal = inherit", resource))
		}
		visibility := stringValue(internal["visibility"])
		if visibility != "package" && visibility != "application" {
			diagnostics = append(diagnostics, resourceDiagnostic("SCN2405", "internal binding visibility must be package or application", resource))
		}
		exposure := stringValue(resource.Spec["exposure"])
		if visibility == "package" && exposure != "local" || visibility == "application" && exposure != "application" {
			diagnostics = append(diagnostics, resourceDiagnostic("SCN2406", "internal binding exposure must match its package/application visibility", resource))
		}
	}
	return diagnostics
}

func validateSchedule(resource Resource) []Diagnostic {
	var diagnostics []Diagnostic
	trigger, _ := resource.Spec["trigger"].(map[string]any)
	if trigger == nil || trigger["every"] == nil {
		diagnostics = append(diagnostics, resourceDiagnostic("SCN2301", "schedule trigger requires every", resource))
	}
	invoke, _ := resource.Spec["invoke"].(map[string]any)
	if invoke == nil || missingAny(invoke, "operation", "execution", "identity", "authorization", "pipeline", "input") {
		diagnostics = append(diagnostics, resourceDiagnostic("SCN2302", "schedule invoke requires operation, execution, identity, authorization, pipeline, and complete input", resource))
	}
	return diagnostics
}

func missingAny(values map[string]any, names ...string) bool {
	for _, name := range names {
		if values[name] == nil {
			return true
		}
	}
	return false
}

func positiveInteger(value any) bool {
	integer, ok := integerValue(value)
	return ok && integer > 0
}

func resourceDiagnostic(code, message string, resource Resource) Diagnostic {
	return Diagnostic{Code: code, Severity: "error", Message: message, Address: resource.Address}
}
