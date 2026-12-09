package spec

import (
	"maps"
	"strings"
)

type authoredAttributeSchema struct {
	Type              map[string]any
	Phase             string
	InputPhaseSource  string
	RevisionDomain    string
	RevisionSource    string
	Sensitive         bool
	SensitivitySource string
	Ordered           bool
	Default           any
	Constraints       map[string]any
	MetadataStatus    string
	DefaultSource     string
}

type authoredFieldKey struct {
	Revision string
	Name     string
}

type authoredFieldOverride struct {
	Phase             string
	RevisionDomain    string
	Sensitive         bool
	SensitivitySource string
	Ordered           bool
	Default           any
	DefaultSource     string
	Constraints       map[string]any
}

type AuthoredFieldKey = authoredFieldKey
type AuthoredFieldOverride = authoredFieldOverride

var authoredFieldOverrides = map[authoredFieldKey]authoredFieldOverride{
	{Name: "config"}: {SensitivitySource: "provider_schema"},

	{Revision: "scenery.authorization.rule", Name: "allow"}:                           {Phase: "runtime"},
	{Revision: "scenery.authorization.rule", Name: "deny"}:                            {Phase: "runtime"},
	{Revision: "scenery.event.idempotency", Name: "key"}:                              {Phase: "runtime", Ordered: true, Constraints: map[string]any{"min_items": 1, "reference_root": "payload", "reference_shape": "direct_payload_field"}},
	{Revision: "scenery.operation.idempotency", Name: "key"}:                          {Phase: "runtime", Ordered: true, Constraints: map[string]any{"min_items": 1, "reference_root": "input", "reference_shape": "direct_input_field"}},
	{Revision: "scenery.source.event", Name: "idempotency_key"}:                       {Phase: "runtime", Ordered: true, Constraints: map[string]any{"min_items": 1, "reference_root": "payload", "reference_shape": "direct_payload_field"}},
	{Revision: "scenery.source.operation", Name: "idempotency_key"}:                   {Phase: "runtime", Ordered: true, Constraints: map[string]any{"min_items": 1, "reference_root": "input", "reference_shape": "direct_input_field"}},
	{Revision: "scenery.execution.concurrency", Name: "key"}:                          {Phase: "runtime"},
	{Revision: "scenery.binding.http.context", Name: "from"}:                          {Phase: "runtime"},
	{Revision: "scenery.binding.http.response", Name: "when"}:                         {Phase: "runtime"},
	{Revision: "scenery.binding.http.response-body", Name: "from"}:                    {Phase: "runtime"},
	{Revision: "scenery.binding.http.response-header", Name: "from"}:                  {Phase: "runtime"},
	{Revision: "scenery.binding.http.response-cookie", Name: "from"}:                  {Phase: "runtime"},
	{Revision: "scenery.source.authorization", Name: "strategy"}:                      {Default: "deny_unless_allowed", DefaultSource: "spec", Constraints: enumConstraint("all_must_allow", "deny_unless_allowed", "first_applicable")},
	{Revision: "scenery.source.record", Name: "unknown_fields"}:                       {Default: "reject", DefaultSource: "spec", Constraints: enumConstraint("preserve", "reject")},
	{Revision: "scenery.source.enum", Name: "open"}:                                   {Default: false, DefaultSource: "spec"},
	{Revision: "scenery.source.union", Name: "open"}:                                  {Default: false, DefaultSource: "spec"},
	{Revision: "scenery.binding.http.response-cookie", Name: "path"}:                  {Default: "/", DefaultSource: "http_profile"},
	{Revision: "scenery.binding.http.response-cookie", Name: "max_age"}:               {Default: 0, DefaultSource: "http_profile"},
	{Revision: "scenery.binding.http.response-cookie", Name: "secure"}:                {Default: true, DefaultSource: "http_profile"},
	{Revision: "scenery.binding.http.response-cookie", Name: "http_only"}:             {Default: true, DefaultSource: "http_profile"},
	{Revision: "scenery.binding.http.response-cookie", Name: "same_site"}:             {Default: "lax", DefaultSource: "http_profile", Constraints: enumConstraint("lax", "none", "strict")},
	{Revision: "scenery.binding.http", Name: "guarantee"}:                             {Default: "framework_enforced", DefaultSource: "http_profile"},
	{Revision: "scenery.operation.http", Name: "guarantee"}:                           {Default: "framework_enforced", DefaultSource: "http_profile"},
	{Revision: "scenery.binding.http.rate-limit", Name: "key"}:                        {Default: "user", DefaultSource: "spec", Constraints: enumConstraint("user", "tenant", "api_key", "ip", "global")},
	{Revision: "scenery.http-gateway.frontend-csp", Name: "report_only"}:              {Default: false, DefaultSource: "spec"},
	{Revision: "scenery.http-gateway.frontend-csp", Name: "nonce"}:                    {Default: false, DefaultSource: "spec"},
	{Revision: "scenery.operation.http", Name: "delivery"}:                            {Default: "call", DefaultSource: "spec", Constraints: enumConstraint("call", "enqueue", "stream", "stream_out", "wait")},
	{Revision: "scenery.operation.http", Name: "exposure"}:                            {Constraints: enumConstraint("application", "internet", "local", "package", "private_network")},
	{Revision: "scenery.service.http-defaults", Name: "exposure"}:                     {Constraints: enumConstraint("application", "internet", "local", "package", "private_network")},
	{Revision: "scenery.service.egress", Name: "allow_http"}:                          {Default: false, DefaultSource: "spec"},
	{Revision: "scenery.service.egress", Name: "max_response_bytes"}:                  {Constraints: map[string]any{"minimum": 1, "maximum": 16_777_216}},
	{Revision: "scenery.service.egress", Name: "max_redirects"}:                       {Constraints: map[string]any{"minimum": 0, "maximum": 10}},
	{Revision: "scenery.source.operation", Name: "problems"}:                          {Constraints: map[string]any{"unique_items": true}},
	{Revision: "scenery.source.operation", Name: "entities"}:                          {Constraints: map[string]any{"unique_items": true}},
	{Revision: "scenery.source.operation", Name: "invalidates_entities"}:              {Constraints: map[string]any{"unique_items": true}},
	{Revision: "scenery.source.event", Name: "invalidates_entities"}:                  {Constraints: map[string]any{"unique_items": true}},
	{Revision: "scenery.cache.updates", Name: "mode"}:                                 {Constraints: enumConstraint("replace", "merge", "upsert_item", "merge_item", "remove_item")},
	{Revision: "scenery.source.typescript_client", Name: "module"}:                    {Default: "esm", DefaultSource: "spec", Constraints: enumConstraint("esm")},
	{Revision: "scenery.source.typescript_client", Name: "runtime"}:                   {Default: "fetch", DefaultSource: "spec", Constraints: enumConstraint("fetch")},
	{Revision: "scenery.source.typescript_client", Name: "materialization"}:           {Default: "source", DefaultSource: "spec", Constraints: enumConstraint("cache", "source")},
	{Revision: "scenery.typescript-client.retry", Name: "policy"}:                     {Constraints: enumConstraint("scenery.retry.idempotent")},
	{Revision: "scenery.typescript-client.retry", Name: "maximum_attempts"}:           {Constraints: map[string]any{"minimum": 2, "maximum": 10}},
	{Revision: "scenery.typescript-client.retry", Name: "maximum_delay_milliseconds"}: {Constraints: map[string]any{"maximum": 86_400_000}},
	{Revision: "scenery.typescript-client.retry", Name: "statuses"}:                   {Constraints: map[string]any{"item_minimum": 400, "item_maximum": 599, "unique_items": true}},
	{Revision: "scenery.event.idempotency", Name: "mode"}:                             {Constraints: enumConstraint("keyed", "none")},
	{Revision: "scenery.operation.idempotency", Name: "mode"}:                         {Constraints: enumConstraint("keyed", "none")},
	{Revision: "scenery.source.execution", Name: "mode"}:                              {Constraints: enumConstraint("direct", "durable")},
	{Revision: "scenery.source.execution", Name: "dedicated_worker"}:                  {Default: false, DefaultSource: "spec"},
	{Revision: "scenery.execution.concurrency", Name: "fairness"}:                     {Default: "fifo", DefaultSource: "spec", Constraints: enumConstraint("fifo", "round_robin")},
	{Revision: "scenery.execution.retry", Name: "strategy"}:                           {Constraints: enumConstraint("exponential", "none")},
	{Revision: "scenery.execution.deduplication", Name: "conflict"}:                   {Constraints: enumConstraint("return_existing")},
	{Revision: "scenery.source.binding", Name: "delivery"}:                            {Constraints: enumConstraint("call", "enqueue", "stream", "stream_out", "wait")},
	{Revision: "scenery.source.binding", Name: "exposure"}:                            {Constraints: enumConstraint("application", "internet", "local", "package", "private_network")},
	{Revision: "scenery.source.binding", Name: "protocol"}:                            {Constraints: enumConstraint("http", "internal", "mcp")},
	{Revision: "scenery.binding.mcp", Name: "name"}:                                   {Constraints: map[string]any{"name_pattern": "^[a-z][a-z0-9_]{0,127}$"}},
	{Revision: "scenery.binding.mcp", Name: "allow_sensitive_output"}:                 {Default: false, DefaultSource: "spec"},
	{Revision: "scenery.mcp-server.capability", Name: "approval"}:                     {Constraints: enumConstraint("always", "never")},
	{Revision: "scenery.mcp-server.capability", Name: "name"}:                         {Constraints: map[string]any{"name_pattern": "^[a-z][a-z0-9_]{0,127}$"}},
	{Revision: "scenery.source.assistant", Name: "implementation"}:                    {RevisionDomain: "implementation"},
	{Revision: "scenery.assistant.surface", Name: "session_access"}:                   {Constraints: enumConstraint("initiator")},
	{Revision: "scenery.binding.internal", Name: "visibility"}:                        {Constraints: enumConstraint("application", "package")},
	{Revision: "scenery.binding.internal", Name: "principal"}:                         {Constraints: enumConstraint("inherit")},
	{Revision: "scenery.source.schedule", Name: "overlap"}:                            {Constraints: enumConstraint("allow", "queue", "replace", "skip")},
	{Revision: "scenery.operation.schedule", Name: "overlap"}:                         {Constraints: enumConstraint("allow", "queue", "replace", "skip")},
	{Revision: "scenery.operation.durable", Name: "dedicated_worker"}:                 {Default: false, DefaultSource: "spec"},

	{Revision: "scenery.source.service", Name: "runtime"}:         {RevisionDomain: "implementation", Constraints: enumConstraint("go", "js", "python", "rust", "ts")},
	{Revision: "scenery.source.service", Name: "isolation"}:       {RevisionDomain: "implementation", Constraints: enumConstraint("shared", "process")},
	{Revision: "scenery.source.package", Name: "js_contract"}:     {RevisionDomain: "implementation"},
	{Revision: "scenery.source.package", Name: "python_contract"}: {RevisionDomain: "implementation"},
	{Revision: "scenery.source.package", Name: "rust_contract"}:   {RevisionDomain: "implementation"},
	{Revision: "scenery.source.service", Name: "implementation"}:  {RevisionDomain: "implementation"},
	{Revision: "scenery.source.service", Name: "lifecycle"}:       {RevisionDomain: "implementation"},
	{Revision: "scenery.source.service", Name: "config"}:          {RevisionDomain: "implementation"},
	{Revision: "scenery.source.service", Name: "config_schema"}:   {RevisionDomain: "implementation"},
	{Revision: "scenery.source.operation", Name: "handler"}:       {RevisionDomain: "implementation"},
	{Revision: "scenery.source.provider", Name: "source"}:         {RevisionDomain: "implementation"},
	{Revision: "scenery.source.provider", Name: "config"}:         {RevisionDomain: "implementation"},
	{Revision: "scenery.source.data_source", Name: "config"}:      {RevisionDomain: "implementation"},
	{Revision: "scenery.source.execution_engine", Name: "config"}: {RevisionDomain: "implementation"},
	{Revision: "scenery.source.secret_store", Name: "config"}:     {RevisionDomain: "implementation"},
}

func authoredAttributeDefinition(revision, name string) authoredAttributeSchema {
	typeDefinition, status := authoredAttributeType(revision, name)
	definition := authoredAttributeSchema{
		Type: typeDefinition, Phase: "compile", RevisionDomain: authoredRevisionDomain(revision, name),
		DefaultSource: "none", Constraints: authoredPrimitiveConstraints(typeDefinition), MetadataStatus: status,
	}
	applyAuthoredFieldOverride(&definition, authoredFieldOverrides[authoredFieldKey{Name: name}])
	applyAuthoredFieldOverride(&definition, authoredFieldOverrides[authoredFieldKey{Revision: revision, Name: name}])
	return definition
}

func AuthoredFieldOverrides() map[AuthoredFieldKey]AuthoredFieldOverride {
	result := make(map[AuthoredFieldKey]AuthoredFieldOverride, len(authoredFieldOverrides))
	for key, override := range authoredFieldOverrides {
		override.Default = cloneSemanticValue(override.Default)
		override.Constraints = cloneMapValue(override.Constraints)
		result[key] = override
	}
	return result
}

func enumConstraint(values ...string) map[string]any {
	return map[string]any{"enum": values}
}

func authoredPrimitiveConstraints(typeDefinition map[string]any) map[string]any {
	constraints := map[string]any{}
	switch typeDefinition["primitive"] {
	case "non_negative_int":
		constraints["minimum"] = 0
	case "positive_int":
		constraints["minimum"] = 1
	case "tcp_port":
		constraints["minimum"], constraints["maximum"] = 1, 65535
	case "http_status":
		constraints["minimum"], constraints["maximum"] = 100, 599
	case "relative_path":
		constraints["format"] = "normalized_relative_path"
	case "route_path":
		constraints["format"] = "absolute_normalized_route"
	case "url":
		constraints["format"] = "absolute_url"
	}
	return constraints
}

func applyAuthoredFieldOverride(definition *authoredAttributeSchema, override authoredFieldOverride) {
	if override.Phase != "" {
		definition.Phase = override.Phase
	}
	if override.RevisionDomain != "" {
		definition.RevisionDomain = override.RevisionDomain
	}
	if override.DefaultSource != "" {
		definition.Default = override.Default
		definition.DefaultSource = override.DefaultSource
	}
	if override.Sensitive {
		definition.Sensitive = true
	}
	if override.SensitivitySource != "" {
		definition.SensitivitySource = override.SensitivitySource
	}
	if override.Ordered {
		definition.Ordered = true
	}
	maps.Copy(definition.Constraints, override.Constraints)
}

func authoredRevisionDomain(revision, name string) string {
	domain := authoredDefaultRevisionDomain(revision)
	if override := authoredFieldOverrides[authoredFieldKey{Revision: revision, Name: name}]; override.RevisionDomain != "" {
		domain = override.RevisionDomain
	}
	return domain
}

func authoredDefaultRevisionDomain(revision string) string {
	if revision == "scenery.source.secret" {
		return "deployment"
	}
	if revision == "scenery.source.module" || revision == "scenery.source.module_defaults" {
		return "workspace_only"
	}
	if strings.HasPrefix(revision, "scenery.source.go-") ||
		strings.HasPrefix(revision, "scenery.source.go_") ||
		strings.HasPrefix(revision, "scenery.source.rust_") ||
		strings.HasPrefix(revision, "scenery.source.js_") ||
		strings.HasPrefix(revision, "scenery.source.python_") ||
		strings.HasPrefix(revision, "scenery.source.package.") ||
		strings.HasPrefix(revision, "scenery.go-target.") ||
		revision == "scenery.source.typescript_client" ||
		revision == "scenery.assistant.implementation" {
		return "implementation"
	}
	if revision == "scenery.typescript-client.retry" || revision == "scenery.typescript-client.react" {
		return "implementation"
	}
	switch revision {
	case "scenery.service.implementation", "scenery.service.lifecycle", "scenery.service.config", "scenery.operation.handler":
		return "implementation"
	}
	return "contract"
}
