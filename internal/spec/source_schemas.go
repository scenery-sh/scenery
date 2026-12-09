package spec

import (
	"maps"
	"slices"
)

const (
	semanticLabelPattern   = "^[a-z][a-z0-9_]*$"
	httpHeaderLabelPattern = "^[!#$%&'*+.^_`|~0-9a-z-]+$"
	httpQueryLabelPattern  = "^[^\\x00-\\x20\\x7f&=#]+$"
	httpCookieLabelPattern = "^[!#$%&'*+.^_`|~0-9A-Za-z-]+$"
	multipartLabelPattern  = "^[^\\x00-\\x1f\\x7f]+$"
)

type authoredBlockSchema struct {
	Revision               string
	Labels                 int
	LabelPattern           string
	LabelPolicy            string
	Attributes             map[string]authoredAttributeSchema
	Required               map[string]bool
	Children               map[string]authoredChildSchema
	AllowUnknownAttributes bool
	DynamicAttribute       *authoredAttributeSchema
}

type authoredChildSchema struct {
	Schema     *authoredBlockSchema
	Repeatable bool
	Ordered    bool
}

func sourceSchema(revision string, labels int, attributes, required []string, children map[string]authoredChildSchema) *authoredBlockSchema {
	schema := &authoredBlockSchema{Revision: revision, Labels: labels, Attributes: map[string]authoredAttributeSchema{}, Required: map[string]bool{}, Children: children}
	if labels > 0 {
		schema.LabelPattern = semanticLabelPattern
		schema.LabelPolicy = "semantic_name"
	}
	for _, name := range attributes {
		schema.Attributes[name] = authoredAttributeDefinition(revision, name)
	}
	for _, name := range required {
		schema.Required[name] = true
	}
	if schema.Children == nil {
		schema.Children = map[string]authoredChildSchema{}
	}
	return schema
}

func wireLabelSchema(schema *authoredBlockSchema, pattern, policy string) *authoredBlockSchema {
	schema.LabelPattern = pattern
	schema.LabelPolicy = policy
	return schema
}

func repeated(schema *authoredBlockSchema) authoredChildSchema {
	return authoredChildSchema{Schema: schema, Repeatable: true}
}

func singleton(schema *authoredBlockSchema) authoredChildSchema {
	return authoredChildSchema{Schema: schema}
}

func ordered(schema *authoredBlockSchema) authoredChildSchema {
	return authoredChildSchema{Schema: schema, Repeatable: true, Ordered: true}
}

var (
	goContractSourceSchema         = sourceSchema("scenery.source.go-contract", 0, []string{"import_path"}, nil, nil)
	implementationRootSourceSchema = sourceSchema("scenery.source.workspace.implementation-root", 1,
		[]string{"path", "revision_include", "revision_exclude"}, []string{"path", "revision_include"}, nil)
	revisionInputSourceSchema = sourceSchema("scenery.source.workspace.revision-input", 1,
		[]string{"paths", "optional"}, []string{"paths"}, nil)

	authorizationRuleSourceSchema  = sourceSchema("scenery.authorization.rule", 1, []string{"allow", "deny"}, nil, nil)
	authorizationCheckSourceSchema = sourceSchema("scenery.authorization.check", 0,
		[]string{"operation", "resource_key", "action", "cache_ttl", "invalidate_on"},
		[]string{"operation", "resource_key"}, nil)
	pipelineStepSourceSchema = sourceSchema("scenery.pipeline.step", 1, []string{"use"}, []string{"use"}, nil)
	goTargetTestSourceSchema = sourceSchema("scenery.go-target.test", 0, []string{"additional_build_tags", "packages"}, nil, nil)

	httpFrontendCSPAttributes = []string{
		"report_only",
		"nonce",
		"directives",
		"default_src",
		"script_src",
		"style_src",
		"img_src",
		"connect_src",
		"font_src",
		"media_src",
		"object_src",
		"frame_src",
		"child_src",
		"worker_src",
		"manifest_src",
		"base_uri",
		"form_action",
		"frame_ancestors",
		"upgrade_insecure_requests",
	}
	httpFrontendCSPDevSourceSchema = sourceSchema("scenery.http-gateway.frontend-csp.dev", 0, httpFrontendCSPAttributes, nil, nil)
	httpFrontendCSPSourceSchema    = sourceSchema("scenery.http-gateway.frontend-csp", 0, httpFrontendCSPAttributes, nil,
		map[string]authoredChildSchema{"dev": singleton(httpFrontendCSPDevSourceSchema)})

	typescriptRetrySourceSchema = sourceSchema("scenery.typescript-client.retry", 0,
		[]string{"policy", "maximum_attempts", "maximum_delay_milliseconds", "statuses"}, []string{"policy", "maximum_attempts"}, nil)
	typescriptReactSourceSchema = sourceSchema("scenery.typescript-client.react", 0,
		[]string{"tsconfig"}, []string{"tsconfig"}, nil)

	serviceImplementationSourceSchema = sourceSchema("scenery.service.implementation", 0,
		[]string{"constructor"}, nil, nil)
	serviceDependencySourceSchema = sourceSchema("scenery.service.dependency", 1,
		[]string{"instance", "requires"}, []string{"instance"}, nil)
	serviceConfigSourceSchema       = serviceConfigSchema()
	servicePublisherSourceSchema    = sourceSchema("scenery.service.publisher", 1, []string{"event"}, []string{"event"}, nil)
	eventIdempotencySourceSchema    = sourceSchema("scenery.event.idempotency", 0, []string{"mode", "key"}, []string{"mode"}, nil)
	subscriptionInvokeSourceSchema  = sourceSchema("scenery.subscription.invoke", 0, []string{"operation", "execution", "authorization", "pipeline"}, []string{"operation", "execution", "authorization", "pipeline"}, nil)
	serviceClientSourceSchema       = sourceSchema("scenery.service.client", 1, []string{"binding"}, []string{"binding"}, nil)
	serviceLifecycleSourceSchema    = sourceSchema("scenery.service.lifecycle", 0, []string{"start", "stop"}, nil, nil)
	serviceHTTPDefaultsSourceSchema = sourceSchema("scenery.service.http-defaults", 0,
		[]string{"gateway", "authentication", "authorization", "pipeline", "codec_profile", "exposure", "timeout", "auto_bind", "tenant_param"}, nil,
		map[string]authoredChildSchema{"rate_limit": singleton(httpRateLimitSourceSchema)})
	serviceEgressSourceSchema = sourceSchema("scenery.service.egress", 0,
		[]string{"allowed_hosts", "allow_http", "max_response_bytes", "max_redirects", "timeout"}, nil, nil)

	recordFieldSourceSchema = sourceSchema("scenery.record.field", 1,
		[]string{"type", "wire_name", "default", "minimum", "maximum", "min_length", "max_length", "pattern", "format", "min_items", "max_items", "unique_items", "sensitive", "immutable", "deprecated", "replacement", "description", "examples"}, []string{"type"}, nil)
	enumValueSourceSchema    = sourceSchema("scenery.enum.value", 1, []string{"wire_value"}, nil, nil)
	unionVariantSourceSchema = sourceSchema("scenery.union.variant", 1, []string{"type", "wire_tag"}, []string{"type"}, nil)

	operationHandlerSourceSchema = sourceSchema("scenery.operation.handler", 0,
		[]string{"method"}, nil, nil)
	operationInlineInputSourceSchema = sourceSchema("scenery.operation.input", 0,
		nil, nil, map[string]authoredChildSchema{"field": repeated(recordFieldSourceSchema)})
	eventInlinePayloadSourceSchema = sourceSchema("scenery.event.payload", 0,
		nil, nil, map[string]authoredChildSchema{"field": repeated(recordFieldSourceSchema)})
	operationDurableSourceSchema = sourceSchema("scenery.operation.durable", 0,
		[]string{"name", "engine", "external_name", "revision", "timeout", "lease", "attempts", "dedicated_worker"},
		[]string{"external_name"},
		map[string]authoredChildSchema{
			"retry":         singleton(executionRetrySourceSchema),
			"concurrency":   singleton(executionConcurrencySourceSchema),
			"retention":     singleton(executionRetentionSourceSchema),
			"deduplication": singleton(executionDeduplicationSourceSchema),
			"on_failure":    singleton(executionOnFailureSourceSchema),
		})
	operationOnSourceSchema = sourceSchema("scenery.operation.on", 0,
		[]string{"name", "event", "execution", "authorization", "pipeline"},
		[]string{"event"}, nil)
	operationScheduleSourceSchema = sourceSchema("scenery.operation.schedule", 0,
		[]string{"name", "every", "overlap", "execution", "identity", "authorization", "pipeline", "input", "timeout"},
		[]string{"every"},
		map[string]authoredChildSchema{"catchup": singleton(scheduleCatchupSourceSchema)})
	operationOutcomeSourceSchema = sourceSchema("scenery.operation.outcome", 1,
		[]string{"type", "description"}, nil, map[string]authoredChildSchema{"field": repeated(recordFieldSourceSchema)})
	operationIdempotencySourceSchema = sourceSchema("scenery.operation.idempotency", 0, []string{"mode", "key"}, []string{"mode"}, nil)
	cacheUpdatesSourceSchema         = sourceSchema("scenery.cache.updates", 1, []string{"operation", "mode", "key", "list_field"}, []string{"operation", "mode"}, nil)

	// MCP is a binding protocol rather than a parallel tool declaration. The
	// child schemas below keep the authored source shape explicit while the
	// parent binding/server/assistant resources remain ordinary graph records.
	mcpBindingSourceSchema = sourceSchema("scenery.binding.mcp", 0,
		[]string{"name", "title", "description", "read_only", "destructive", "idempotent", "open_world", "allow_sensitive_output"},
		[]string{"name", "read_only", "destructive", "idempotent", "open_world"},
		map[string]authoredChildSchema{"rate_limit": singleton(httpRateLimitSourceSchema)})
	mcpServerCapabilitySourceSchema = sourceSchema("scenery.mcp-server.capability", 1,
		[]string{"binding", "name", "approval"}, []string{"binding", "name", "approval"}, nil)
	assistantImplementationSourceSchema = sourceSchema("scenery.assistant.implementation", 0,
		[]string{"adapter", "source", "package", "package_lock"}, []string{"adapter", "source", "package", "package_lock"}, nil)
	assistantSurfaceSourceSchema = sourceSchema("scenery.assistant.surface", 0,
		[]string{"gateway", "path", "authentication", "authorization", "pipeline", "session_access", "client"},
		[]string{"gateway", "path", "authentication", "authorization", "pipeline", "session_access", "client"}, nil)

	executionRetrySourceSchema = sourceSchema("scenery.execution.retry", 0,
		[]string{"strategy", "initial", "factor", "maximum", "jitter", "on_timeout"}, []string{"strategy"}, nil)
	executionConcurrencySourceSchema   = sourceSchema("scenery.execution.concurrency", 0, []string{"key", "limit", "per_key_limit", "fairness"}, []string{"key", "limit"}, nil)
	executionRetentionSourceSchema     = sourceSchema("scenery.execution.retention", 0, []string{"success", "failure"}, []string{"success", "failure"}, nil)
	executionDeduplicationSourceSchema = sourceSchema("scenery.execution.deduplication", 0, []string{"retention", "conflict"}, []string{"retention", "conflict"}, nil)
	executionOnFailureSourceSchema     = sourceSchema("scenery.execution.on-failure", 0, []string{"execution"}, []string{"execution"}, nil)

	httpPathParameterSourceSchema  = sourceSchema("scenery.binding.http.path-parameter", 1, []string{"to"}, []string{"to"}, nil)
	httpPathTailSourceSchema       = sourceSchema("scenery.binding.http.path-tail", 1, []string{"to"}, []string{"to"}, nil)
	httpQueryParameterSourceSchema = wireLabelSchema(sourceSchema("scenery.binding.http.query-parameter", 1, []string{"to", "encoding"}, []string{"to"}, nil), httpQueryLabelPattern, "http_query_name")
	httpHeaderSourceSchema         = wireLabelSchema(sourceSchema("scenery.binding.http.request-header", 1, []string{"to", "encoding"}, []string{"to"}, nil), httpHeaderLabelPattern, "http_field_name")
	httpCookieSourceSchema         = wireLabelSchema(sourceSchema("scenery.binding.http.request-cookie", 1, []string{"to", "encoding"}, []string{"to"}, nil), httpCookieLabelPattern, "cookie_name")
	httpContextSourceSchema        = sourceSchema("scenery.binding.http.context", 1, []string{"from", "to"}, []string{"from", "to"}, nil)
	httpMultipartPartSourceSchema  = wireLabelSchema(sourceSchema("scenery.binding.http.multipart-part", 1,
		[]string{"to", "kind", "media_types", "max_bytes", "multiple", "retain_filename"}, []string{"to", "kind"}, nil), multipartLabelPattern, "multipart_field_name")
	httpBodySourceSchema = sourceSchema("scenery.binding.http.body", 0,
		[]string{"codec", "to", "from", "include", "except", "accepted_media_types", "produced_media_types", "content_encodings", "max_compressed_bytes", "max_decompressed_bytes", "max_parts", "staged"}, []string{"codec"},
		map[string]authoredChildSchema{"part": repeated(httpMultipartPartSourceSchema)})
	httpResponseBodySourceSchema = sourceSchema("scenery.binding.http.response-body", 0,
		[]string{"codec", "from", "produced_media_types", "content_encodings", "max_compressed_bytes", "max_decompressed_bytes"}, []string{"codec", "from"}, nil)
	httpResponseHeaderSourceSchema = wireLabelSchema(sourceSchema("scenery.binding.http.response-header", 1,
		[]string{"from", "encoding"}, []string{"from"}, nil), httpHeaderLabelPattern, "http_field_name")
	httpResponseCookieSourceSchema = wireLabelSchema(sourceSchema("scenery.binding.http.response-cookie", 1,
		[]string{"from", "path", "domain", "max_age", "expires", "secure", "http_only", "same_site"}, []string{"from"}, nil), httpCookieLabelPattern, "cookie_name")
	httpResponseSourceSchema = sourceSchema("scenery.binding.http.response", 1,
		[]string{"when", "status"}, []string{"when", "status"}, map[string]authoredChildSchema{"header": repeated(httpResponseHeaderSourceSchema), "cookie": repeated(httpResponseCookieSourceSchema), "body": singleton(httpResponseBodySourceSchema)})
	httpRateLimitSourceSchema = sourceSchema("scenery.binding.http.rate-limit", 0,
		[]string{"per_minute", "per_hour", "burst", "key", "bucket"}, nil, nil)
	httpSourceSchema = sourceSchema("scenery.binding.http", 0,
		[]string{"method", "path", "codec_profile", "guarantee", "request_limit", "response_limit", "timeouts", "auto_bind", "tenant_param"}, []string{"method", "path"},
		map[string]authoredChildSchema{
			"path_parameter": repeated(httpPathParameterSourceSchema), "path_tail": repeated(httpPathTailSourceSchema), "query_parameter": repeated(httpQueryParameterSourceSchema),
			"header": repeated(httpHeaderSourceSchema), "cookie": repeated(httpCookieSourceSchema),
			"context": repeated(httpContextSourceSchema), "body": singleton(httpBodySourceSchema), "response": repeated(httpResponseSourceSchema),
			"rate_limit": singleton(httpRateLimitSourceSchema),
		})
	operationHTTPSourceSchema = sourceSchema("scenery.operation.http", 0,
		[]string{"name", "method", "path", "gateway", "authentication", "authorization", "pipeline", "exposure", "delivery", "execution", "timeout", "codec_profile", "guarantee", "request_limit", "response_limit", "timeouts", "auto_bind", "tenant_param"},
		[]string{"method", "path"},
		map[string]authoredChildSchema{
			"path_parameter": repeated(httpPathParameterSourceSchema), "path_tail": repeated(httpPathTailSourceSchema), "query_parameter": repeated(httpQueryParameterSourceSchema),
			"header": repeated(httpHeaderSourceSchema), "cookie": repeated(httpCookieSourceSchema),
			"context": repeated(httpContextSourceSchema), "body": singleton(httpBodySourceSchema), "response": repeated(httpResponseSourceSchema),
			"rate_limit": singleton(httpRateLimitSourceSchema),
		})
	internalSourceSchema = sourceSchema("scenery.binding.internal", 0, []string{"visibility", "principal"}, []string{"visibility", "principal"}, nil)

	scheduleTriggerSourceSchema = sourceSchema("scenery.schedule.trigger", 0, []string{"every"}, nil, nil)
	scheduleInvokeSourceSchema  = sourceSchema("scenery.schedule.invoke", 0,
		[]string{"operation", "execution", "identity", "authorization", "pipeline", "input"}, []string{"operation", "execution", "identity", "authorization", "pipeline", "input"}, nil)
	scheduleCatchupSourceSchema = sourceSchema("scenery.schedule.catchup", 0, []string{"maximum_age"}, []string{"maximum_age"}, nil)
)

func serviceConfigSchema() *authoredBlockSchema {
	schema := sourceSchema("scenery.service.config", 0, nil, nil, nil)
	schema.AllowUnknownAttributes = true
	schema.DynamicAttribute = &authoredAttributeSchema{
		Type: map[string]any{"$ref": "scenery.value", "type_source": "package_input"}, Phase: "compile", InputPhaseSource: "package_input", RevisionSource: "package_input",
		SensitivitySource: "package_input", DefaultSource: "none", Constraints: map[string]any{"name_pattern": "^[a-z][a-z0-9_]*$"}, MetadataStatus: "dynamic",
	}
	return schema
}

var authoredResourceChildren = map[string]map[string]authoredChildSchema{
	"go_target":         {"test": singleton(goTargetTestSourceSchema)},
	"http_gateway":      {"frontend_csp": singleton(httpFrontendCSPSourceSchema)},
	"authorization":     {"rule": ordered(authorizationRuleSourceSchema), "check": singleton(authorizationCheckSourceSchema)},
	"pipeline":          {"step": ordered(pipelineStepSourceSchema)},
	"typescript_client": {"retry": singleton(typescriptRetrySourceSchema), "react": singleton(typescriptReactSourceSchema)},
	"service":           {"implementation": singleton(serviceImplementationSourceSchema), "dependency": repeated(serviceDependencySourceSchema), "config": singleton(serviceConfigSourceSchema), "client": repeated(serviceClientSourceSchema), "publisher": repeated(servicePublisherSourceSchema), "lifecycle": singleton(serviceLifecycleSourceSchema), "http_defaults": singleton(serviceHTTPDefaultsSourceSchema), "egress": singleton(serviceEgressSourceSchema)},
	"record":            {"field": repeated(recordFieldSourceSchema)},
	"enum":              {"value": repeated(enumValueSourceSchema)},
	"union":             {"variant": repeated(unionVariantSourceSchema)},
	"operation":         {"handler": singleton(operationHandlerSourceSchema), "input": singleton(operationInlineInputSourceSchema), "result": repeated(operationOutcomeSourceSchema), "error": repeated(operationOutcomeSourceSchema), "idempotency": singleton(operationIdempotencySourceSchema), "http": singleton(operationHTTPSourceSchema), "durable": singleton(operationDurableSourceSchema), "on": repeated(operationOnSourceSchema), "schedule": repeated(operationScheduleSourceSchema), "updates": repeated(cacheUpdatesSourceSchema)},
	"execution":         {"retry": singleton(executionRetrySourceSchema), "concurrency": singleton(executionConcurrencySourceSchema), "retention": singleton(executionRetentionSourceSchema), "deduplication": singleton(executionDeduplicationSourceSchema), "on_failure": singleton(executionOnFailureSourceSchema)},
	"binding":           {"http": singleton(httpSourceSchema), "internal": singleton(internalSourceSchema), "mcp": singleton(mcpBindingSourceSchema)},
	"event":             {"payload": singleton(eventInlinePayloadSourceSchema), "idempotency": singleton(eventIdempotencySourceSchema), "updates": repeated(cacheUpdatesSourceSchema)},
	"subscription":      {"invoke": singleton(subscriptionInvokeSourceSchema)},
	"schedule":          {"trigger": singleton(scheduleTriggerSourceSchema), "invoke": singleton(scheduleInvokeSourceSchema), "catchup": singleton(scheduleCatchupSourceSchema)},
	"mcp_server":        {"capability": repeated(mcpServerCapabilitySourceSchema)},
	"assistant":         {"implementation": singleton(assistantImplementationSourceSchema), "surface": singleton(assistantSurfaceSourceSchema)},
}

var authoredStructuralSchemas = map[string]*authoredBlockSchema{
	"workspace": sourceSchema("scenery.source.workspace", 0, []string{"managed_generated_roots"}, nil,
		map[string]authoredChildSchema{"implementation_root": repeated(implementationRootSourceSchema), "revision_input": repeated(revisionInputSourceSchema)}),
	"module_defaults": sourceSchema("scenery.source.module_defaults", 0, []string{"inputs", "database_provider"}, nil, nil),
	"application":     sourceSchema("scenery.source.application", 1, nil, nil, map[string]authoredChildSchema{"go_contract": singleton(goContractSourceSchema)}),
	"module":          sourceSchema("scenery.source.module", 1, []string{"source", "inputs"}, []string{"source"}, nil),
	"package": sourceSchema("scenery.source.package", 1, nil, nil, map[string]authoredChildSchema{
		"go_contract":     singleton(goContractSourceSchema),
		"js_contract":     singleton(sourceSchema("scenery.source.package.js_contract", 0, []string{"entry"}, nil, nil)),
		"python_contract": singleton(sourceSchema("scenery.source.package.python_contract", 0, []string{"entry"}, nil, nil)),
		"rust_contract":   singleton(sourceSchema("scenery.source.package.rust_contract", 0, []string{"crate"}, nil, nil)),
	}),
	"input": sourceSchema("scenery.source.input", 1,
		[]string{"type", "phase", "default", "minimum", "maximum", "min_length", "max_length", "pattern", "format", "min_items", "max_items", "unique_items", "sensitive", "optional", "requires", "public"}, []string{"type"}, nil),
	"export": sourceSchema("scenery.source.export", 1, []string{"value"}, []string{"value"}, nil),
}

var authoredResourceSchemas = buildAuthoredResourceSchemas()

func buildAuthoredResourceSchemas() map[string]*authoredBlockSchema {
	schemas := make(map[string]*authoredBlockSchema, len(resourceSchemas))
	for kind, resource := range resourceSchemas {
		blockType := blockTypeForKind(kind)
		required := resource.Required
		// Authored declarations may omit safe defaults, inferred handler/constructor
		// coordinates, inline event payloads, and implicit direct executions;
		// canonical resource validation still requires the full effective shape.
		switch kind {
		case "scenery.operation":
			required = nil
		case "scenery.event":
			required = nil
		case "scenery.service":
			required = []string{"runtime"}
		case "scenery.binding":
			required = []string{"operation"}
		case "scenery.go-target":
			required = []string{"role", "toolchain", "module"}
		case "scenery.data-source":
			required = []string{"provider"}
		case "scenery.http-gateway":
			required = []string{"exposure"}
		case "scenery.typescript-client":
			required = []string{"package", "output_root"}
		}
		schemas[blockType] = sourceSchema(
			"scenery.source."+blockType,
			1,
			resource.Attributes,
			required,
			authoredResourceChildren[blockType],
		)
	}
	return schemas
}

func authoredResourceSourceSchema(blockType string) (*authoredBlockSchema, bool) {
	schema, ok := authoredResourceSchemas[blockType]
	return schema, ok
}

type SourceBlockSchema = authoredBlockSchema
type SourceAttributeSchema = authoredAttributeSchema
type SourceChildSchema = authoredChildSchema

// ResourceSourceSchemas returns one detached resource-schema catalog. Shared
// child schemas remain shared within the returned catalog, while no pointer or
// nested value aliases the canonical specification storage.
func ResourceSourceSchemas() map[string]*SourceBlockSchema {
	result := make(map[string]*SourceBlockSchema, len(authoredResourceSchemas))
	cloned := map[*authoredBlockSchema]*authoredBlockSchema{}
	for blockType, schema := range authoredResourceSchemas {
		result[blockType] = cloneSourceBlockSchema(schema, cloned)
	}
	return result
}

func StructuralSourceSchemas() map[string]*SourceBlockSchema {
	result := make(map[string]*SourceBlockSchema, len(authoredStructuralSchemas))
	cloned := map[*authoredBlockSchema]*authoredBlockSchema{}
	for name, schema := range authoredStructuralSchemas {
		result[name] = cloneSourceBlockSchema(schema, cloned)
	}
	return result
}

func ResourceSourceChildren() map[string]map[string]SourceChildSchema {
	result := make(map[string]map[string]SourceChildSchema, len(authoredResourceChildren))
	cloned := map[*authoredBlockSchema]*authoredBlockSchema{}
	for blockType, children := range authoredResourceChildren {
		childCopies := make(map[string]SourceChildSchema, len(children))
		for name, child := range children {
			child.Schema = cloneSourceBlockSchema(child.Schema, cloned)
			childCopies[name] = child
		}
		result[blockType] = childCopies
	}
	return result
}

func AuthoredEnumAllows(field SourceAttributeSchema, value string) bool {
	values, constrained := field.Constraints["enum"].([]string)
	if !constrained {
		return true
	}
	return slices.Contains(values, value)
}

func NamedSourceSchemas() map[string]*SourceBlockSchema {
	live := map[string]*SourceBlockSchema{
		"http":                     httpSourceSchema,
		"http_cookie":              httpCookieSourceSchema,
		"http_header":              httpHeaderSourceSchema,
		"http_multipart_part":      httpMultipartPartSourceSchema,
		"http_path_parameter":      httpPathParameterSourceSchema,
		"http_path_tail":           httpPathTailSourceSchema,
		"http_query_parameter":     httpQueryParameterSourceSchema,
		"http_response_cookie":     httpResponseCookieSourceSchema,
		"http_response_header":     httpResponseHeaderSourceSchema,
		"mcp":                      mcpBindingSourceSchema,
		"mcp_server_capability":    mcpServerCapabilitySourceSchema,
		"assistant_implementation": assistantImplementationSourceSchema,
		"assistant_surface":        assistantSurfaceSourceSchema,
		"operation_idempotency":    operationIdempotencySourceSchema,
	}
	result := make(map[string]*SourceBlockSchema, len(live))
	cloned := map[*authoredBlockSchema]*authoredBlockSchema{}
	for name, schema := range live {
		result[name] = cloneSourceBlockSchema(schema, cloned)
	}
	return result
}

func cloneSourceBlockSchema(schema *authoredBlockSchema, cloned map[*authoredBlockSchema]*authoredBlockSchema) *authoredBlockSchema {
	if schema == nil {
		return nil
	}
	if existing := cloned[schema]; existing != nil {
		return existing
	}
	copy := &authoredBlockSchema{
		Revision: schema.Revision, Labels: schema.Labels, LabelPattern: schema.LabelPattern, LabelPolicy: schema.LabelPolicy,
		Attributes: make(map[string]authoredAttributeSchema, len(schema.Attributes)), Required: make(map[string]bool, len(schema.Required)),
		Children: make(map[string]authoredChildSchema, len(schema.Children)), AllowUnknownAttributes: schema.AllowUnknownAttributes,
	}
	cloned[schema] = copy
	for name, attribute := range schema.Attributes {
		copy.Attributes[name] = cloneAuthoredAttributeSchema(attribute)
	}
	maps.Copy(copy.Required, schema.Required)
	for name, child := range schema.Children {
		child.Schema = cloneSourceBlockSchema(child.Schema, cloned)
		copy.Children[name] = child
	}
	if schema.DynamicAttribute != nil {
		dynamic := cloneAuthoredAttributeSchema(*schema.DynamicAttribute)
		copy.DynamicAttribute = &dynamic
	}
	return copy
}

func cloneAuthoredAttributeSchema(attribute authoredAttributeSchema) authoredAttributeSchema {
	attribute.Type = cloneMapValue(attribute.Type)
	attribute.Default = cloneSemanticValue(attribute.Default)
	attribute.Constraints = cloneMapValue(attribute.Constraints)
	return attribute
}
