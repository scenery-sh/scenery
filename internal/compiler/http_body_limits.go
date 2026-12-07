package compiler

import (
	"fmt"
	"strings"
)

// Non-streamed HTTP request bodies travel inside the 32 MiB Worker ABI JSON
// invocation envelope (workerabi.MaxMetadataBytes). Reserve headroom for the
// envelope wrapper/headers and account for 4/3 base64 expansion on raw bytes.
const (
	maxWorkerEnvelopeBytes     int64 = 32 << 20
	maxWorkerEnvelopeBodyBytes int64 = maxWorkerEnvelopeBytes - (256 << 10)
	maxWorkerEnvelopeRawBytes  int64 = (maxWorkerEnvelopeBodyBytes / 4) * 3
	maxStreamedRequestBytes    int64 = 2 << 30
)

func authorizationInspectsStreamedField(byAddress map[string]Resource, binding, op Resource, body map[string]any) bool {
	authRef := refString(binding.Spec["authorization"])
	if authRef == "" || strings.HasPrefix(authRef, "std.authorization.") {
		return false
	}
	authAddress := resolveResourceRef(binding, authRef, "authorization")
	auth, ok := byAddress[authAddress]
	if !ok || auth.Kind != "scenery.authorization" {
		return false
	}
	target := strings.TrimSpace(stringValue(body["target"]))
	whole := false
	if to := refOrString(body["to"]); to != "" {
		shape := resolveOperationInputShape(byAddress, op)
		if field, isWhole, ok := resolveOperationInputTarget(op, shape, to); ok {
			if isWhole {
				target = ""
				whole = true
			} else {
				target = field.Name
			}
		} else {
			// Conservative fallback if target expression couldn't be resolved.
			whole = true
		}
	} else if target == "" {
		whole = true
	}
	for _, rule := range orderedChildren(auth.Spec, "rule") {
		for _, field := range []string{"allow", "deny"} {
			expr, _ := rule[field].(map[string]any)
			src := stringValue(expr["$expression"])
			if src == "" {
				continue
			}
			if whole {
				if strings.Contains(src, "input") {
					return true
				}
			} else if strings.Contains(src, "input."+target) {
				return true
			}
		}
	}
	if check, _ := auth.Spec["check"].(map[string]any); check != nil {
		resourceKey := strings.TrimSpace(stringValue(check["resource_key"]))
		if whole && resourceKey != "" {
			return true
		}
		if !whole && (resourceKey == target || strings.HasPrefix(resourceKey, target+".")) {
			return true
		}
	}
	return false
}

func validateHTTPStagedBody(byAddress map[string]Resource, binding Resource, body map[string]any) []Diagnostic {
	raw, present := body["staged"]
	if !present || raw == nil {
		return nil
	}
	staged, ok := raw.(bool)
	if !ok {
		return []Diagnostic{{
			Code:     "SCN2120",
			Severity: "error",
			Message:  "HTTP request body staged must be a boolean",
			Address:  binding.Address,
		}}
	}
	if !staged {
		return nil
	}
	codec := stringValue(body["codec"])
	if codec != "bytes" {
		return []Diagnostic{{
			Code:     "SCN2120",
			Severity: "error",
			Message:  fmt.Sprintf("HTTP request body staged = true is only supported for codec = \"bytes\" (got %q)", codec),
			Address:  binding.Address,
		}}
	}
	if !bindingSupportsStreamedBytesRequest(byAddress, binding, body) {
		return []Diagnostic{{
			Code:     "SCN2120",
			Severity: "error",
			Message:  "HTTP request body staged = true requires a direct Go or Rust binding without durable delivery or body-dependent authorization",
			Address:  binding.Address,
		}}
	}
	return nil
}

func bindingSupportsStreamedBytesRequest(byAddress map[string]Resource, binding Resource, body map[string]any) bool {
	if execRef := refOrString(binding.Spec["execution"]); execRef != "" {
		execAddr := resolveResourceRef(binding, execRef, "execution")
		execRes, ok := byAddress[execAddr]
		if !ok || stringValue(execRes.Spec["mode"]) != "direct" {
			return false
		}
	}
	delivery := stringValue(binding.Spec["delivery"])
	if delivery != "" && delivery != "call" && delivery != "sync" && delivery != "direct" && delivery != "stream" && delivery != "stream_out" {
		return false
	}
	opRef := resolveResourceRef(binding, refString(binding.Spec["operation"]), "operation")
	op, ok := byAddress[opRef]
	if !ok {
		return false
	}
	if authorizationInspectsStreamedField(byAddress, binding, op, body) {
		return false
	}
	svcRef := resolveResourceRef(op, refString(op.Spec["service"]), "service")
	svc, ok := byAddress[svcRef]
	if !ok {
		return false
	}
	runtime := strings.TrimSpace(stringValue(svc.Spec["runtime"]))
	return runtime == "" || runtime == "go" || runtime == "rust"
}

func validateHTTPRequestBodyEnvelopeLimit(byAddress map[string]Resource, binding Resource, httpSpec, body map[string]any) []Diagnostic {
	requestLimits, _ := httpSpec["request_limit"].(map[string]any)
	codec := stringValue(body["codec"])
	if codec == "bytes" && bindingSupportsStreamedBytesRequest(byAddress, binding, body) {
		compressed := effectiveBodyLimit(body, requestLimits, "max_compressed_bytes", "body_bytes", 8<<20)
		decompressed := effectiveBodyLimit(body, requestLimits, "max_decompressed_bytes", "decompressed_body_bytes", 16<<20)
		if decompressed > maxStreamedRequestBytes || compressed > maxStreamedRequestBytes {
			return []Diagnostic{{
				Code:     "SCN2120",
				Severity: "error",
				Message:  fmt.Sprintf("HTTP bytes request body limit exceeds the 2 GiB streamed request limit (maximum %d bytes)", maxStreamedRequestBytes),
				Address:  binding.Address,
			}}
		}
		return nil
	}
	envelopeMax := maxWorkerEnvelopeBodyBytes
	if codec == "bytes" || (codec == "multipart" && multipartBodyHasBinaryPart(body)) {
		envelopeMax = maxWorkerEnvelopeRawBytes
	}
	var compressed, decompressed int64
	if codec == "multipart" {
		compressed = effectiveBodyLimit(body, requestLimits, "max_compressed_bytes", "multipart_body_bytes", 8<<20)
		decompressed = effectiveBodyLimit(body, requestLimits, "max_decompressed_bytes", "multipart_body_bytes", 16<<20)
	} else {
		compressed = effectiveBodyLimit(body, requestLimits, "max_compressed_bytes", "body_bytes", 8<<20)
		decompressed = effectiveBodyLimit(body, requestLimits, "max_decompressed_bytes", "decompressed_body_bytes", 16<<20)
	}
	if decompressed > envelopeMax || compressed > maxWorkerEnvelopeBodyBytes {
		return []Diagnostic{{
			Code:     "SCN2120",
			Severity: "error",
			Message:  fmt.Sprintf("HTTP non-streamed %s request body limit exceeds the 32 MiB worker invocation envelope (maximum %d bytes)", codec, envelopeMax),
			Address:  binding.Address,
		}}
	}
	return nil
}

func effectiveBodyLimit(body, requestLimits map[string]any, bodyKey, requestKey string, hostDefault int64) int64 {
	var raw int64
	if value, ok := integerValue(body[bodyKey]); ok {
		raw = int64(value)
	} else if value, ok := integerValue(requestLimits[requestKey]); ok {
		raw = int64(value)
	}
	if raw <= 0 {
		return hostDefault
	}
	return raw
}

func multipartBodyHasBinaryPart(body map[string]any) bool {
	for _, part := range namedChildren(body, "part") {
		if kind := stringValue(part["kind"]); kind == "file" || kind == "bytes" {
			return true
		}
	}
	return false
}
