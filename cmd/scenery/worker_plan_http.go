package main

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"

	cp "scenery.sh/internal/clientprojection"
	"scenery.sh/internal/compiler"
	"scenery.sh/internal/graph"
	"scenery.sh/internal/workerplan"
)

var workerPathParameter = regexp.MustCompile(`\{([a-z][a-z0-9_]*)(\.\.\.)?\}`)

func (p workerPlanProjection) httpBinding(binding, operation graph.Resource, policy *workerplan.ContractHTTPPolicy) (workerplan.WorkerHTTPPlan, error) {
	spec, _ := binding.Spec["http"].(map[string]any)
	gateway := p.resources[workerReference(binding, binding.Spec["gateway"], "http_gateway")]
	if gateway.Address == "" {
		return workerplan.WorkerHTTPPlan{}, fmt.Errorf("HTTP gateway is unavailable")
	}
	path := strings.TrimRight(cp.StringValue(gateway.Spec["base_path"]), "/") + cp.StringValue(spec["path"])
	plan := workerplan.WorkerHTTPPlan{
		Method: cp.StringValue(spec["method"]), Access: workerplan.Public, TenantParam: strings.TrimSpace(cp.StringValue(spec["tenant_param"])), Responses: make(map[string]workerplan.WorkerResponsePlan),
		Path: workerPathParameter.ReplaceAllStringFunc(path, func(match string) string {
			if name, tail := strings.CutSuffix(match[1:len(match)-1], "..."); tail {
				return "*" + name
			}
			return ":" + match[1:len(match)-1]
		}),
	}
	switch cp.StringValue(binding.Spec["exposure"]) {
	case "application", "local":
		plan.Access = workerplan.Private
	default:
		if workerRefText(binding.Spec["authentication"]) != "std.authentication.none" {
			plan.Access = workerplan.Auth
		}
	}
	if tails := cp.NamedChildren(spec, "path_tail"); len(tails) == 1 {
		tail := tails[0]
		minimum, _ := cp.IntegerValue(tail["minimum_segments"])
		plan.PathTail = &workerplan.ContractPathTail{
			CanonicalTemplate: path, Name: cp.StringValue(tail["name"]), Target: workerRefText(tail["to"]),
			Type: cp.StringValue(tail["target_type"]), EmptyCapture: cp.StringValue(tail["empty_capture"]),
			MinimumSegments: minimum, Decoding: cp.StringValue(tail["decoding"]), Guarantee: cp.StringValue(tail["guarantee"]),
			Precedence: []string{"literal", "parameter", "exact_end", "path_tail"},
		}
	}
	populateWorkerGatewayHTTPPolicy(policy, gateway, spec)
	request, err := p.httpRequest(spec, operation)
	if err != nil {
		return plan, err
	}
	request.TransportStatuses = policy.TransportStatuses
	plan.Request = request
	for _, response := range cp.NamedChildren(spec, "response") {
		outcome := workerRefText(response["when"])
		status := int(workerInt(response["status"]))
		if !strings.HasPrefix(outcome, "result.") && !strings.HasPrefix(outcome, "error.") && outcome != "dispatch.enqueued" {
			policy.TransportStatuses[outcome] = status
			continue
		}
		mapped, err := p.httpResponse(response, outcome, operation, policy, cp.StringValue(binding.Spec["delivery"]))
		if err != nil {
			return plan, err
		}
		plan.Responses[outcome] = mapped
	}
	return plan, nil
}

func (p workerPlanProjection) httpRequest(spec map[string]any, operation graph.Resource) (workerplan.ContractRequestSchema, error) {
	var request workerplan.ContractRequestSchema
	shape := cp.ResolveOperationInputShape(p.resources, operation)
	fieldTarget := func(raw any) (cp.OperationInputField, bool) {
		field, ok := strings.CutPrefix(workerRefText(raw), "operation."+operation.Name+".input.")
		target, present := shape.Fields[field]
		return target, ok && present
	}
	for _, source := range []struct{ block, input string }{
		{"path_parameter", workerplan.ContractSourcePath}, {"path_tail", workerplan.ContractSourcePathTail},
		{"query_parameter", workerplan.ContractSourceQuery}, {"header", workerplan.ContractSourceHeader}, {"cookie", workerplan.ContractSourceCookie},
	} {
		for _, mapping := range cp.NamedChildren(spec, source.block) {
			field, ok := fieldTarget(mapping["to"])
			if !ok {
				return request, fmt.Errorf("invalid %s mapping", source.block)
			}
			input := workerInputField(field)
			input.Source, input.Name, input.Encoding = source.input, cp.StringValue(mapping["name"]), cp.StringValue(mapping["encoding"])
			request.Mappings = append(request.Mappings, input)
		}
	}
	for _, mapping := range cp.NamedChildren(spec, "context") {
		field, ok := fieldTarget(mapping["to"])
		if !ok {
			return request, fmt.Errorf("invalid context mapping")
		}
		request.ContextMappings = append(request.ContextMappings, workerplan.ContractContextMapping{Source: workerRefText(mapping["from"]), Target: field.WireName})
	}
	body, _ := spec["body"].(map[string]any)
	if body == nil {
		return request, nil
	}
	requestLimits, _ := spec["request_limit"].(map[string]any)
	mapping := &workerplan.ContractBodyMapping{
		Codec: cp.StringValue(body["codec"]), Type: cp.TypeExpression(operation.Spec["input"]),
		AcceptedMediaTypes: workerStrings(body["accepted_media_types"]), SupportedContentEncoding: workerStrings(body["content_encodings"]),
		Staged: body["staged"] == true,
	}
	if workerRefText(body["to"]) != "operation."+operation.Name+".input" {
		field, ok := fieldTarget(body["to"])
		if !ok {
			return request, fmt.Errorf("invalid body mapping")
		}
		mapping.Target, mapping.Type = field.WireName, cp.TypeExpression(field.Type)
	}
	mapping.Include = workerBodySelection(body["include"], operation, shape)
	mapping.Except = workerBodySelection(body["except"], operation, shape)
	mapping.MaxCompressedBytes = workerBodyLimit(body, requestLimits, "max_compressed_bytes", "body_bytes")
	mapping.MaxDecompressedBytes = workerBodyLimit(body, requestLimits, "max_decompressed_bytes", "decompressed_body_bytes")
	switch mapping.Codec {
	case "form":
		for _, field := range shape.Fields {
			if includesWorkerField(field.WireName, mapping.Include, mapping.Except) {
				mapping.Fields = append(mapping.Fields, workerInputField(field))
			}
		}
	case "multipart":
		mapping.MaxCompressedBytes = workerBodyLimit(body, requestLimits, "max_compressed_bytes", "multipart_body_bytes")
		mapping.MaxDecompressedBytes = workerBodyLimit(body, requestLimits, "max_decompressed_bytes", "multipart_body_bytes")
		mapping.MaxMultipartParts = int(workerBodyLimit(body, requestLimits, "max_parts", "multipart_parts"))
		for _, part := range cp.NamedChildren(body, "part") {
			field, ok := fieldTarget(part["to"])
			if !ok {
				return request, fmt.Errorf("invalid multipart mapping")
			}
			kind := cp.StringValue(part["kind"])
			limit := "multipart_non_file_part_bytes"
			if kind == "file" {
				limit = "multipart_file_part_bytes"
			}
			mapping.MultipartParts = append(mapping.MultipartParts, workerplan.ContractMultipartPart{
				Name: cp.StringValue(part["name"]), Target: field.WireName, Type: workerInputField(field).Type, Kind: kind,
				MediaTypes: workerStrings(part["media_types"]), MaxBytes: workerBodyLimit(part, requestLimits, "max_bytes", limit),
				Multiple: part["multiple"] == true, Optional: field.Optional, RetainFilename: part["retain_filename"] == true,
			})
		}
	}
	request.Body = mapping
	return request, nil
}

// workerInputField maps one input field for the HTTP parameter decoder. Every
// enum travels as its string wire form; EnumValues constrains a closed enum
// and stays empty for an open one, which accepts any string.
func workerInputField(field cp.OperationInputField) workerplan.ContractInputMapping {
	expression := workerEnumType.ReplaceAllString(cp.TypeExpression(field.Type), "string")
	return workerplan.ContractInputMapping{Name: field.WireName, Target: field.WireName, Type: expression, Optional: field.Optional, EnumValues: field.EnumValues}
}

var workerEnumType = regexp.MustCompile(`enum\.[a-z][a-z0-9_]*`)

func workerBodySelection(value any, operation graph.Resource, shape cp.OperationInputShape) []string {
	var result []string
	items, _ := value.([]any)
	for _, item := range items {
		field := strings.TrimPrefix(workerRefText(item), "operation."+operation.Name+".input.")
		if found, ok := shape.Fields[field]; ok {
			result = append(result, found.WireName)
		}
	}
	return result
}

func includesWorkerField(field string, include, exclude []string) bool {
	for _, candidate := range exclude {
		if candidate == field {
			return false
		}
	}
	for _, candidate := range include {
		if candidate == field {
			return true
		}
	}
	return len(include) == 0
}

func workerInt(value any) int64 {
	integer, _ := cp.IntegerValue(value)
	return int64(integer)
}

func workerBodyLimit(specific, defaults map[string]any, key, fallback string) int64 {
	if value, ok := cp.IntegerValue(specific[key]); ok {
		return int64(value)
	}
	return workerInt(defaults[fallback])
}

func workerStrings(value any) []string {
	items, _ := value.([]any)
	var result []string
	for _, item := range items {
		if text := cp.StringValue(item); text != "" {
			result = append(result, text)
		}
	}
	return result
}

func (p workerPlanProjection) httpResponse(spec map[string]any, outcome string, operation graph.Resource, policy *workerplan.ContractHTTPPolicy, delivery string) (workerplan.WorkerResponsePlan, error) {
	result := workerplan.WorkerResponsePlan{
		Status: int(workerInt(spec["status"])),
		Options: workerplan.ContractResponseOptions{
			MaxBytes: policy.MaxResponseBytes, CompressionAlgorithms: policy.CompressionAlgorithms, CompressionThreshold: policy.CompressionThreshold,
		},
	}
	if result.Status < http.StatusContinue || result.Status > 599 {
		return result, fmt.Errorf("outcome %s has no valid HTTP status", outcome)
	}
	for _, header := range cp.NamedChildren(spec, "header") {
		value, err := p.httpResponseValue(operation, outcome, workerRefText(header["from"]))
		if err != nil {
			return result, err
		}
		result.Headers = append(result.Headers, workerplan.WorkerResponseHeader{
			Name: cp.StringValue(header["name"]), Encoding: cp.StringValue(header["encoding"]), Value: value,
		})
	}
	for _, cookie := range cp.NamedChildren(spec, "cookie") {
		value, err := p.httpResponseValue(operation, outcome, workerRefText(cookie["from"]))
		if err != nil {
			return result, err
		}
		result.Cookies = append(result.Cookies, workerplan.WorkerResponseCookie{Cookie: workerResponseCookie(cookie), Value: value})
	}
	body, _ := spec["body"].(map[string]any)
	if body == nil {
		return result, nil
	}
	result.Codec = cp.StringValue(body["codec"])
	result.Media = workerStrings(body["produced_media_types"])
	result.Stream = delivery == "stream" && strings.HasPrefix(outcome, "result.") && result.Codec == "bytes"
	result.Events = delivery == "stream_out" && strings.HasPrefix(outcome, "result.") && result.Codec == "sse"
	if len(result.Media) == 0 {
		defaults := map[string]string{"problem_json": "application/problem+json", "text": "text/plain", "bytes": "application/octet-stream", "sse": "text/event-stream", "json": "application/json"}
		result.Media = []string{defaults[result.Codec]}
	}
	var err error
	result.Body, err = p.httpResponseValue(operation, outcome, workerRefText(body["from"]))
	result.Body.Optional = false
	return result, err
}

func workerResponseCookie(spec map[string]any) workerplan.ContractResponseCookie {
	secure, secureSet := spec["secure"].(bool)
	httpOnly, httpOnlySet := spec["http_only"].(bool)
	sameSite := http.SameSiteLaxMode
	switch cp.StringValue(spec["same_site"]) {
	case "strict":
		sameSite = http.SameSiteStrictMode
	case "none":
		sameSite = http.SameSiteNoneMode
	}
	return workerplan.ContractResponseCookie{
		Name: cp.StringValue(spec["name"]), Path: cp.StringValue(spec["path"]), Domain: cp.StringValue(spec["domain"]),
		MaxAge: int(workerInt(spec["max_age"])), Expires: cp.StringValue(spec["expires"]),
		Secure: secure || !secureSet, HTTPOnly: httpOnly || !httpOnlySet, SameSite: sameSite,
	}
}

func (p workerPlanProjection) httpResponseValue(operation graph.Resource, outcome, target string) (workerplan.WorkerResponseValue, error) {
	var result workerplan.WorkerResponseValue
	root := outcome
	if outcome == "dispatch.enqueued" {
		root = "dispatch.receipt"
	}
	var path string
	if target != root {
		var valid bool
		path, valid = strings.CutPrefix(target, root+".")
		if !valid {
			return result, fmt.Errorf("response value %s does not select outcome %s", target, outcome)
		}
	}
	if outcome == "dispatch.enqueued" {
		switch path {
		case "":
			return result, nil
		case "durable_identity", "execution_id", "accepted_revision", "status_url":
			return workerplan.WorkerResponseValue{Path: []string{path}, DefaultEmpty: path == "status_url"}, nil
		}
		return result, fmt.Errorf("response value %s has no receipt wire mapping", target)
	}
	kind, name, _ := strings.Cut(outcome, ".")
	var typeExpression string
	for _, variant := range cp.NamedChildren(operation.Spec, kind) {
		if cp.StringValue(variant["name"]) == name {
			typeExpression = workerplan.TypeExpression(p.resources, operation.Module, variant["type"])
			break
		}
	}
	if path == "" {
		result.Optional = strings.HasPrefix(strings.TrimSpace(typeExpression), "optional(")
		return result, nil
	}
	if typeExpression == "std.type.problem" {
		switch path {
		case "code", "message", "path":
			return workerplan.WorkerResponseValue{Path: []string{path}, DefaultEmpty: path == "path"}, nil
		}
	}
	for field := range strings.SplitSeq(path, ".") {
		record := p.resources[typeExpression]
		found := false
		for _, declaration := range cp.NamedChildren(record.Spec, "field") {
			if cp.StringValue(declaration["name"]) == field {
				result.Path = append(result.Path, cp.WireName(declaration, field))
				typeExpression = workerplan.TypeExpression(p.resources, record.Module, declaration["type"])
				found = true
				break
			}
		}
		if !found {
			return result, fmt.Errorf("response field %s has no wire mapping", field)
		}
	}
	result.Optional = strings.HasPrefix(strings.TrimSpace(typeExpression), "optional(")
	return result, nil
}

func populateWorkerGatewayHTTPPolicy(policy *workerplan.ContractHTTPPolicy, gateway graph.Resource, spec map[string]any) {
	requestLimits, _ := spec["request_limit"].(map[string]any)
	responseLimits, _ := spec["response_limit"].(map[string]any)
	timeouts, _ := spec["timeouts"].(map[string]any)
	policy.GatewayAddress = gateway.Address
	policy.CORS = cp.LastRef(workerRefText(gateway.Spec["cors"]))
	policy.Forwarded = cp.LastRef(workerRefText(gateway.Spec["forwarded"]))
	if value, ok := gateway.Spec["cors"].(map[string]any); ok {
		policy.AllowedOrigins = workerStrings(value["origins"])
	}
	policy.TrustedProxyPrefixes = workerStrings(gateway.Spec["trusted_proxies"])
	if value, ok := gateway.Spec["trusted_proxies"].(map[string]any); ok {
		policy.TrustedProxyPrefixes = workerStrings(value["prefixes"])
	}
	policy.MaxRequestHeaderBytes = workerInt(requestLimits["header_bytes"])
	policy.MaxResponseBytes = workerInt(responseLimits["body_bytes"])
	policy.CompressionAlgorithms = workerStrings(responseLimits["compression_algorithms"])
	policy.CompressionThreshold = workerInt(responseLimits["compression_threshold_bytes"])
	if timeout := workerDuration(timeouts["total_invocation"]); timeout > 0 && (policy.TotalInvocationTimeoutNanos == 0 || timeout < policy.TotalInvocationTimeoutNanos) {
		policy.TotalInvocationTimeoutNanos = timeout
	}
	policy.ReadTimeoutNanos = workerDuration(timeouts["read"])
	policy.WriteTimeoutNanos = workerDuration(timeouts["write"])
	policy.IdleTimeoutNanos = workerDuration(timeouts["idle"])
	policy.FrameworkGuarantee = cp.StringValue(spec["guarantee"])
	if rawHeaders, ok := gateway.Spec["security_headers"].(map[string]any); ok && len(rawHeaders) > 0 {
		headers := make(map[string]string, len(rawHeaders))
		for k, v := range rawHeaders {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				headers[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(s)
			}
		}
		if len(headers) > 0 {
			policy.SecurityHeaders = headers
		}
	}
	defaultKey := "user"
	if policy.AuthorizationStrategy == "public" {
		defaultKey = "ip"
	}
	policy.RateLimit = projectRateLimit(spec, defaultKey)
	if policy.TransportStatuses == nil {
		policy.TransportStatuses = make(map[string]int)
	}
}

func projectRateLimit(spec map[string]any, defaultKey string) *workerplan.ContractRateLimit {
	rl, ok := spec["rate_limit"].(map[string]any)
	if !ok || rl == nil {
		return nil
	}
	perMinute := min(workerInt(rl["per_minute"]), 1_000_000)
	perHour := min(workerInt(rl["per_hour"]), 10_000_000)
	var limit, windowSeconds uint32
	switch {
	case perMinute > 0:
		limit = uint32(perMinute)
		windowSeconds = 60
	case perHour > 0:
		limit = uint32(perHour)
		windowSeconds = 3600
	default:
		return nil
	}
	burst := min(workerInt(rl["burst"]), 1_000_000)
	if burst <= 0 {
		burst = min(int64(limit), int64(1_000_000))
	}
	key := cp.StringValue(rl["key"])
	if key == "" {
		key = defaultKey
	}
	out := &workerplan.ContractRateLimit{
		Bucket:        strings.TrimSpace(cp.StringValue(rl["bucket"])),
		Limit:         limit,
		WindowSeconds: windowSeconds,
		Burst:         uint32(burst),
		Key:           key,
	}
	if windowSeconds == 60 {
		out.PerMinute = limit
	}
	return out
}

func projectWorkerFrontendCSP(manifest *graph.Manifest) (*workerplan.FrontendCSP, error) {
	if manifest == nil {
		return nil, nil
	}
	resolved, err := compiler.ResolveFrontendCSP(manifest.Resources)
	if err != nil || resolved == nil {
		return nil, err
	}
	out := &workerplan.FrontendCSP{
		Prod: workerplan.FrontendCSPPolicy{
			Directives: resolved.Prod.Directives,
			ReportOnly: resolved.Prod.ReportOnly,
			Nonce:      resolved.Prod.Nonce,
		},
	}
	if resolved.Dev != nil {
		out.Dev = &workerplan.FrontendCSPPolicy{
			Directives: resolved.Dev.Directives,
			ReportOnly: resolved.Dev.ReportOnly,
			Nonce:      resolved.Dev.Nonce,
		}
	}
	return out, nil
}
