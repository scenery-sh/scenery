package compiler

import "testing"

func TestHTTPValidationRejectsUnsafeOrIncompleteBindings(t *testing.T) {
	resources := []Resource{
		{Address: "app/http_gateway/public", Kind: "scenery.http-gateway", Spec: map[string]any{"exposure": "internet", "base_path": "/api"}},
		{Address: "house/operation/get", Module: "house", Kind: "scenery.operation", Spec: map[string]any{"input": map[string]any{"$ref": "string"}}},
		{Address: "house/execution/get", Module: "house", Kind: "scenery.execution", Spec: map[string]any{"operation": map[string]any{"$ref": "operation.get"}, "mode": "direct"}},
		{Address: "house/binding/get", Module: "house", Kind: "scenery.binding", Spec: map[string]any{
			"gateway": map[string]any{"$ref": "app/http_gateway/public"}, "operation": map[string]any{"$ref": "operation.get"}, "execution": map[string]any{"$ref": "execution.get"}, "protocol": "http", "delivery": "call",
			"http": map[string]any{"method": "get", "path": "/files/*path", "codec_profile": map[string]any{"$ref": "std.codec.http_json_v1"}, "body": map[string]any{"codec": "raw"}},
		}},
	}
	diagnostics := validateHTTPResources(resources)
	for _, code := range []string{"SCN2101", "SCN2102", "SCN2103", "SCN2104"} {
		if !hasDiagnostic(diagnostics, code) {
			t.Errorf("missing %s in %#v", code, diagnostics)
		}
	}
}

func TestHTTPValidationAcceptsExplicitDenyAllAuthorization(t *testing.T) {
	resources := []Resource{
		{Address: "app/http_gateway/private", Kind: "scenery.http-gateway", Spec: map[string]any{"exposure": "internal", "base_path": "/"}},
		{Address: "house/binding/closed", Module: "house", Kind: "scenery.binding", Spec: map[string]any{
			"gateway": map[string]any{"$ref": "app/http_gateway/private"}, "protocol": "http", "delivery": "call",
			"authentication": map[string]any{"$ref": "std.authentication.none"}, "authorization": map[string]any{"$ref": "std.authorization.none"}, "pipeline": map[string]any{"$ref": "std.pipeline.empty"},
			"http": map[string]any{"method": "POST", "path": "/closed", "codec_profile": map[string]any{"$ref": "std.codec.http_json_v1"}},
		}},
	}
	diagnostics := validateHTTPResources(resources)
	if hasDiagnostic(diagnostics, "SCN2108") || hasDiagnostic(diagnostics, "SCN2109") {
		t.Fatalf("explicit deny-all binding was rejected: %#v", diagnostics)
	}
}

func TestHTTPValidationAcceptsDirectTypedByteStream(t *testing.T) {
	resources := []Resource{
		{Address: "app/http_gateway/public", Kind: "scenery.http-gateway", Spec: map[string]any{"exposure": "internet", "base_path": "/"}},
		{Address: "house/service/house", Module: "house", Kind: "scenery.service"},
		{Address: "house/record/download", Module: "house", Kind: "scenery.record", Spec: map[string]any{"field": []any{map[string]any{"name": "content", "type": map[string]any{"$ref": "bytes"}}}}},
		{Address: "house/operation/download", Module: "house", Kind: "scenery.operation", Spec: map[string]any{
			"service": map[string]any{"$ref": "service.house"}, "input": map[string]any{"$ref": "string"}, "handler": map[string]any{"method": "Download"},
			"result": map[string]any{"name": "success", "type": map[string]any{"$ref": "record.download"}},
		}},
		{Address: "house/execution/download", Module: "house", Kind: "scenery.execution", Spec: map[string]any{"operation": map[string]any{"$ref": "operation.download"}, "mode": "direct"}},
		{Address: "house/binding/download", Module: "house", Kind: "scenery.binding", Spec: map[string]any{
			"gateway": map[string]any{"$ref": "app/http_gateway/public"}, "operation": map[string]any{"$ref": "operation.download"}, "execution": map[string]any{"$ref": "execution.download"}, "protocol": "http", "delivery": "stream",
			"authentication": map[string]any{"$ref": "std.authentication.none"}, "authorization": map[string]any{"$ref": "std.authorization.public"}, "pipeline": map[string]any{"$ref": "std.pipeline.empty"},
			"http": map[string]any{"method": "GET", "path": "/download", "codec_profile": map[string]any{"$ref": "std.codec.http_json_v1"}, "response": map[string]any{"name": "success", "when": map[string]any{"$ref": "result.success"}, "status": "200", "body": map[string]any{"codec": "bytes", "from": map[string]any{"$ref": "result.success.content"}}}},
		}},
	}
	diagnostics := validateHTTPResources(resources)
	for _, diagnostic := range diagnostics {
		if diagnostic.Code == "SCN2111" || diagnostic.Code == "SCN2114" {
			t.Fatalf("typed byte stream was rejected: %#v", diagnostics)
		}
	}
	if diagnostics := validateExecutionBindings(resources, resourcesByAddress(&Manifest{Resources: resources})); hasDiagnostic(diagnostics, "SCN2404") {
		t.Fatalf("direct stream execution was rejected: %#v", diagnostics)
	}
}

func TestHTTPValidationRejectsMixedStreamHandlerABI(t *testing.T) {
	operation := Resource{Address: "house/operation/download", Module: "house", Kind: "scenery.operation"}
	binding := Resource{Address: "house/binding/download", Module: "house", Kind: "scenery.binding", Spec: map[string]any{"operation": map[string]any{"$ref": "operation.download"}, "protocol": "http", "delivery": "stream"}}
	internal := Resource{Address: "house/binding/download_internal", Module: "house", Kind: "scenery.binding", Spec: map[string]any{"operation": map[string]any{"$ref": "operation.download"}, "protocol": "internal", "delivery": "call"}}
	resources := []Resource{operation, binding, internal}
	diagnostics := validateHTTPByteStreamBinding(resources, resourcesByAddress(&Manifest{Resources: resources}), binding, operation, map[string]any{})
	if !hasDiagnostic(diagnostics, "SCN2404") {
		t.Fatalf("mixed streaming handler ABI was accepted: %#v", diagnostics)
	}
}

func TestHTTPValidationAllowsMCPCompatibilityBindingForStreamOperation(t *testing.T) {
	operation := Resource{Address: "house/operation/download", Module: "house", Kind: "scenery.operation"}
	binding := Resource{Address: "house/binding/download", Module: "house", Kind: "scenery.binding", Spec: map[string]any{"operation": map[string]any{"$ref": "operation.download"}, "protocol": "http", "delivery": "stream"}}
	mcp := Resource{Address: "house/binding/download_mcp", Module: "house", Kind: "scenery.binding", Spec: map[string]any{"operation": map[string]any{"$ref": "operation.download"}, "protocol": "mcp", "delivery": "call"}}
	resources := []Resource{operation, binding, mcp}
	diagnostics := validateHTTPByteStreamBinding(resources, resourcesByAddress(&Manifest{Resources: resources}), binding, operation, map[string]any{})
	if hasDiagnostic(diagnostics, "SCN2404") {
		t.Fatalf("MCP compatibility binding was rejected: %#v", diagnostics)
	}
}

func TestHTTPRouteKeyJoinsGatewayBasePath(t *testing.T) {
	resources := []Resource{
		{Address: "app/http_gateway/public", Kind: "scenery.http-gateway", Spec: map[string]any{"exposure": "internal", "base_path": "/api/"}},
		{Address: "house/binding/one", Module: "house", Kind: "scenery.binding", Spec: map[string]any{"gateway": map[string]any{"$ref": "app/http_gateway/public"}, "protocol": "http", "http": map[string]any{"method": "GET", "path": "/users/{id}"}}},
		{Address: "house/binding/two", Module: "house", Kind: "scenery.binding", Spec: map[string]any{"gateway": map[string]any{"$ref": "app/http_gateway/public"}, "protocol": "http", "http": map[string]any{"method": "GET", "path": "/users/{name}"}}},
	}
	diagnostics := validateHTTPResources(resources)
	if !hasDiagnostic(diagnostics, "SCN2002") {
		t.Fatalf("diagnostics: %#v", diagnostics)
	}
}

func TestHTTPValidationChecksCodecExposureAndForwardedTrust(t *testing.T) {
	resources := []Resource{
		{Address: "app/http_gateway/private", Kind: "scenery.http-gateway", Spec: map[string]any{
			"exposure": "private_network", "base_path": "/", "trusted_proxies": map[string]any{"$ref": "std.trusted_proxies.none"}, "forwarded": map[string]any{"$ref": "std.forwarded_headers.accept"},
		}},
		{Address: "house/binding/get", Module: "house", Kind: "scenery.binding", Spec: map[string]any{
			"gateway": map[string]any{"$ref": "app/http_gateway/private"}, "operation": map[string]any{"$ref": "operation.get"}, "execution": map[string]any{"$ref": "execution.get"},
			"protocol": "http", "delivery": "call", "exposure": "internet", "authentication": map[string]any{"$ref": "std.authentication.none"}, "authorization": map[string]any{"$ref": "std.authorization.public"}, "pipeline": map[string]any{"$ref": "std.pipeline.empty"},
			"http": map[string]any{"method": "GET", "path": "/items", "codec_profile": map[string]any{"$ref": "std.codec.unknown"}},
		}},
	}
	diagnostics := validateHTTPResources(resources)
	for _, code := range []string{"SCN2105", "SCN2106", "SCN2107"} {
		if !hasDiagnostic(diagnostics, code) {
			t.Errorf("missing %s in %#v", code, diagnostics)
		}
	}
}

func TestHTTPValidationChecksPathMappingsAndResponseCoverage(t *testing.T) {
	resources := []Resource{
		{Address: "app/http_gateway/public", Kind: "scenery.http-gateway", Spec: map[string]any{"exposure": "internet", "base_path": "/"}},
		{Address: "house/operation/get", Module: "house", Kind: "scenery.operation", Spec: map[string]any{
			"result": []any{map[string]any{"name": "found", "type": map[string]any{"$ref": "json"}}, map[string]any{"name": "empty", "type": map[string]any{"$ref": "json"}}},
			"error":  map[string]any{"name": "missing", "type": map[string]any{"$ref": "std.type.problem"}},
		}},
		{Address: "house/binding/get", Module: "house", Kind: "scenery.binding", Spec: map[string]any{
			"gateway": map[string]any{"$ref": "app/http_gateway/public"}, "operation": map[string]any{"$ref": "operation.get"}, "execution": map[string]any{"$ref": "execution.get"},
			"protocol": "http", "delivery": "call", "authentication": map[string]any{"$ref": "std.authentication.none"}, "authorization": map[string]any{"$ref": "std.authorization.public"}, "pipeline": map[string]any{"$ref": "std.pipeline.empty"},
			"http": map[string]any{
				"method": "GET", "path": "/items/{item_id}", "codec_profile": map[string]any{"$ref": "std.codec.http_json_v1"},
				"path_parameter": map[string]any{"name": "wrong", "to": map[string]any{"$ref": "operation.get.input.item_id"}},
				"response": []any{
					map[string]any{"name": "found", "when": map[string]any{"$ref": "result.found"}, "status": "204", "body": map[string]any{"codec": "json", "from": map[string]any{"$ref": "result.found"}}},
					map[string]any{"name": "missing", "when": map[string]any{"$ref": "error.missing"}, "status": "404"},
				},
			},
		}},
	}
	diagnostics := validateHTTPResources(resources)
	for _, code := range []string{"SCN2110", "SCN2111", "SCN2112"} {
		if !hasDiagnostic(diagnostics, code) {
			t.Errorf("missing %s in %#v", code, diagnostics)
		}
	}
}

func TestHTTPValidationRequiresCompleteTypedInputMapping(t *testing.T) {
	resources := []Resource{
		{Address: "app/http_gateway/public", Kind: "scenery.http-gateway", Spec: map[string]any{"exposure": "internet", "base_path": "/"}},
		{Address: "house/record/get_input", Module: "house", Kind: "scenery.record", Spec: map[string]any{"field": []any{
			map[string]any{"name": "item_id", "type": map[string]any{"$ref": "string"}},
			map[string]any{"name": "tags", "type": map[string]any{"$expression": "optional(list(string))"}},
			map[string]any{"name": "payload", "type": map[string]any{"$ref": "json"}},
		}}},
		{Address: "house/operation/get", Module: "house", Name: "get", Kind: "scenery.operation", Spec: map[string]any{
			"input": map[string]any{"$ref": "record.get_input"}, "result": map[string]any{"name": "ok", "type": map[string]any{"$ref": "json"}},
		}},
		{Address: "house/binding/get", Module: "house", Kind: "scenery.binding", Spec: map[string]any{
			"gateway": map[string]any{"$ref": "app/http_gateway/public"}, "operation": map[string]any{"$ref": "operation.get"}, "execution": map[string]any{"$ref": "execution.get"},
			"protocol": "http", "delivery": "call", "authentication": map[string]any{"$ref": "std.authentication.none"}, "authorization": map[string]any{"$ref": "std.authorization.public"}, "pipeline": map[string]any{"$ref": "std.pipeline.empty"},
			"http": map[string]any{
				"method": "POST", "path": "/items/{item_id}", "codec_profile": map[string]any{"$ref": "std.codec.http_json_v1"},
				"path_parameter":  map[string]any{"name": "item_id", "to": map[string]any{"$ref": "operation.get.input.item_id"}},
				"query_parameter": map[string]any{"name": "tag", "to": map[string]any{"$ref": "operation.get.input.tags"}, "encoding": "repeated"},
				"body":            map[string]any{"codec": "json", "to": map[string]any{"$ref": "operation.get.input.payload"}},
				"response":        map[string]any{"name": "ok", "when": map[string]any{"$ref": "result.ok"}, "status": "200", "body": map[string]any{"codec": "json", "from": map[string]any{"$ref": "result.ok"}}},
			},
		}},
	}
	if diagnostics := validateHTTPResources(resources); hasDiagnostic(diagnostics, "SCN2113") || hasDiagnostic(diagnostics, "SCN2114") || hasDiagnostic(diagnostics, "SCN2115") {
		t.Fatalf("valid mapping diagnostics: %#v", diagnostics)
	}

	httpSpec := resources[3].Spec["http"].(map[string]any)
	httpSpec["query_parameter"] = map[string]any{"name": "item", "to": map[string]any{"$ref": "operation.get.input.item_id"}}
	httpSpec["body"] = map[string]any{"codec": "json", "to": map[string]any{"$ref": "operation.get.input.unknown"}}
	diagnostics := validateHTTPResources(resources)
	if !hasDiagnostic(diagnostics, "SCN2113") {
		t.Fatalf("incomplete/duplicate mapping accepted: %#v", diagnostics)
	}
}

func TestHTTPValidationRejectsNonScalarPathAndConflictingBodySelection(t *testing.T) {
	resources := map[string]Resource{
		"house/record/input": {Address: "house/record/input", Module: "house", Kind: "scenery.record", Spec: map[string]any{"field": []any{
			map[string]any{"name": "tags", "type": map[string]any{"$expression": "list(string)"}},
			map[string]any{"name": "name", "type": map[string]any{"$ref": "string"}},
		}}},
	}
	operation := Resource{Address: "house/operation/search", Module: "house", Name: "search", Kind: "scenery.operation", Spec: map[string]any{"input": map[string]any{"$ref": "record.input"}}}
	resources[operation.Address] = operation
	binding := Resource{Address: "house/binding/search", Module: "house", Kind: "scenery.binding"}
	httpSpec := map[string]any{
		"path_parameter": map[string]any{"name": "tags", "to": map[string]any{"$ref": "operation.search.input.tags"}},
		"body": map[string]any{
			"codec": "json", "to": map[string]any{"$ref": "operation.search.input"},
			"include": []any{map[string]any{"$ref": "operation.search.input.name"}},
			"except":  []any{map[string]any{"$ref": "operation.search.input.tags"}},
		},
	}
	diagnostics := validateHTTPInputMappings(resources, binding, operation, httpSpec)
	for _, code := range []string{"SCN2113", "SCN2114"} {
		if !hasDiagnostic(diagnostics, code) {
			t.Fatalf("missing %s in %#v", code, diagnostics)
		}
	}
}

func TestHTTPResponseMappingsMustReconstructOneCompleteOutcome(t *testing.T) {
	resources := map[string]Resource{
		"house/record/output": {Address: "house/record/output", Module: "house", Kind: "scenery.record", Spec: map[string]any{"field": []any{
			map[string]any{"name": "status_message", "type": map[string]any{"$ref": "string"}},
			map[string]any{"name": "request_id", "type": map[string]any{"$ref": "uuid"}},
		}}},
	}
	operation := Resource{Address: "house/operation/process", Module: "house", Name: "process", Kind: "scenery.operation", Spec: map[string]any{
		"result": map[string]any{"name": "processed", "type": map[string]any{"$ref": "record.output"}},
	}}
	binding := Resource{Address: "house/binding/process", Module: "house", Kind: "scenery.binding", Spec: map[string]any{"delivery": "call"}}
	valid := map[string]any{"response": map[string]any{
		"name": "processed", "when": map[string]any{"$ref": "result.processed"}, "status": "200",
		"body":   map[string]any{"codec": "text", "from": map[string]any{"$ref": "result.processed.status_message"}},
		"header": map[string]any{"name": "x-request-id", "encoding": "repeated", "from": map[string]any{"$ref": "result.processed.request_id"}},
	}}
	if diagnostics := validateHTTPResponses(resources, binding, operation, valid); hasDiagnostic(diagnostics, "SCN2113") || hasDiagnostic(diagnostics, "SCN2114") || hasDiagnostic(diagnostics, "SCN2115") {
		t.Fatalf("valid split response was rejected: %#v", diagnostics)
	}

	response := valid["response"].(map[string]any)
	response["header"].(map[string]any)["from"] = map[string]any{"$ref": "result.processed.status_message"}
	if diagnostics := validateHTTPResponses(resources, binding, operation, valid); !hasDiagnostic(diagnostics, "SCN2113") {
		t.Fatalf("overlapping and incomplete response was accepted: %#v", diagnostics)
	}
}

func TestHTTPCommaEncodingRejectsValuesThatCanContainCommas(t *testing.T) {
	resources := map[string]Resource{}
	if httpMappedTypeSupported(map[string]any{"$expression": "list(string)"}, "comma", resources, "house") {
		t.Fatal("comma-delimited strings were accepted")
	}
	if !httpMappedTypeSupported(map[string]any{"$expression": "list(int64)"}, "comma", resources, "house") {
		t.Fatal("comma-delimited integers were rejected")
	}
}

func TestHTTPUnitInputRequiresNoTransportMapping(t *testing.T) {
	operation := Resource{Address: "house/operation/ping", Module: "house", Name: "ping", Kind: "scenery.operation", Spec: map[string]any{"input": map[string]any{"$ref": "std.type.unit"}}}
	binding := Resource{Address: "house/binding/ping", Module: "house", Kind: "scenery.binding"}
	if diagnostics := validateHTTPInputMappings(map[string]Resource{}, binding, operation, map[string]any{}); hasDiagnostic(diagnostics, "SCN2113") {
		t.Fatalf("unit input without mappings was rejected: %#v", diagnostics)
	}
	body := map[string]any{"body": map[string]any{"codec": "json", "to": map[string]any{"$ref": "operation.ping.input"}}}
	if diagnostics := validateHTTPInputMappings(map[string]Resource{}, binding, operation, body); !hasDiagnostic(diagnostics, "SCN2113") {
		t.Fatalf("unit body mapping was accepted: %#v", diagnostics)
	}
}

func TestHTTPMultipartFileRecordsRequireExactRetainedMetadata(t *testing.T) {
	file := Resource{Address: "house/record/file", Module: "house", Kind: "scenery.record", Name: "file", Spec: map[string]any{"field": []any{
		map[string]any{"name": "bytes", "type": map[string]any{"$ref": "bytes"}},
		map[string]any{"name": "filename", "type": map[string]any{"$ref": "string"}},
		map[string]any{"name": "media_type", "type": map[string]any{"$ref": "string"}},
	}}}
	input := Resource{Address: "house/record/input", Module: "house", Kind: "scenery.record", Name: "input", Spec: map[string]any{"field": map[string]any{"name": "asset", "type": map[string]any{"$ref": "record.file"}}}}
	operation := Resource{Address: "house/operation/upload", Module: "house", Kind: "scenery.operation", Name: "upload", Spec: map[string]any{"input": map[string]any{"$ref": "record.input"}}}
	binding := Resource{Address: "house/binding/upload", Module: "house", Kind: "scenery.binding"}
	resources := map[string]Resource{file.Address: file, input.Address: input, operation.Address: operation}
	body := map[string]any{"codec": "multipart", "to": map[string]any{"$ref": "operation.upload.input"}, "part": map[string]any{
		"name": "asset", "to": map[string]any{"$ref": "operation.upload.input.asset"}, "kind": "file", "media_types": []any{"image/*"}, "max_bytes": 1024, "retain_filename": true,
	}}
	if diagnostics := validateHTTPInputMappings(resources, binding, operation, map[string]any{"body": body}); hasDiagnostic(diagnostics, "SCN2119") {
		t.Fatalf("valid retained file record was rejected: %#v", diagnostics)
	}
	body["part"].(map[string]any)["retain_filename"] = false
	if diagnostics := validateHTTPInputMappings(resources, binding, operation, map[string]any{"body": body}); !hasDiagnostic(diagnostics, "SCN2119") {
		t.Fatalf("file record without retained metadata was accepted: %#v", diagnostics)
	}
}

func TestHTTPValidationTypedStreamOutSSE(t *testing.T) {
	baseResources := func(delivery string, execMode string, responses any) []Resource {
		return []Resource{
			{Address: "app/http_gateway/public", Kind: "scenery.http-gateway", Spec: map[string]any{"exposure": "internet", "base_path": "/"}},
			{Address: "house/service/ticker", Module: "house", Kind: "scenery.service"},
			{Address: "house/record/tick", Module: "house", Kind: "scenery.record", Spec: map[string]any{
				"field": []any{
					map[string]any{"name": "symbol", "type": map[string]any{"$ref": "string"}},
					map[string]any{"name": "seq", "type": map[string]any{"$ref": "int64"}},
				},
			}},
			{Address: "house/operation/watch", Module: "house", Name: "watch", Kind: "scenery.operation", Spec: map[string]any{
				"service": map[string]any{"$ref": "service.ticker"},
				"input":   map[string]any{"$ref": "std.type.unit"},
				"handler": map[string]any{"method": "Watch"},
				"result":  map[string]any{"name": "event", "type": map[string]any{"$ref": "record.tick"}},
				"error":   map[string]any{"name": "not_found", "type": map[string]any{"$ref": "std.type.problem"}},
			}},
			{Address: "house/execution/watch", Module: "house", Kind: "scenery.execution", Spec: map[string]any{"operation": map[string]any{"$ref": "operation.watch"}, "mode": execMode}},
			{Address: "house/binding/watch", Module: "house", Kind: "scenery.binding", Spec: map[string]any{
				"gateway": map[string]any{"$ref": "app/http_gateway/public"}, "operation": map[string]any{"$ref": "operation.watch"}, "execution": map[string]any{"$ref": "execution.watch"},
				"protocol": "http", "delivery": delivery,
				"authentication": map[string]any{"$ref": "std.authentication.none"}, "authorization": map[string]any{"$ref": "std.authorization.public"}, "pipeline": map[string]any{"$ref": "std.pipeline.empty"},
				"http": map[string]any{"method": "GET", "path": "/ticks", "codec_profile": map[string]any{"$ref": "std.codec.http_json_v1"}, "response": responses},
			}},
		}
	}

	validResponses := []any{
		map[string]any{"name": "event", "when": map[string]any{"$ref": "result.event"}, "status": "200", "body": map[string]any{"codec": "sse", "from": map[string]any{"$ref": "result.event"}}},
		map[string]any{"name": "not_found", "when": map[string]any{"$ref": "error.not_found"}, "status": "404", "body": map[string]any{"codec": "problem_json", "from": map[string]any{"$ref": "error.not_found"}}},
	}
	valid := baseResources("stream_out", "direct", validResponses)
	for _, d := range validateHTTPResources(valid) {
		if d.Code == "SCN2111" || d.Code == "SCN2113" || d.Code == "SCN2114" || d.Code == "SCN2115" || d.Code == "SCN2404" {
			t.Fatalf("valid stream_out SSE binding rejected: %#v", d)
		}
	}
	if d := validateExecutionBindings(valid, resourcesByAddress(&Manifest{Resources: valid})); hasDiagnostic(d, "SCN2404") {
		t.Fatalf("direct stream_out execution rejected: %#v", d)
	}

	durable := baseResources("stream_out", "durable", validResponses)
	if !hasDiagnostic(validateExecutionBindings(durable, resourcesByAddress(&Manifest{Resources: durable})), "SCN2404") {
		t.Fatal("durable stream_out execution was accepted")
	}

	mixed := append(baseResources("stream_out", "direct", validResponses), Resource{
		Address: "house/binding/watch_call", Module: "house", Kind: "scenery.binding",
		Spec: map[string]any{"operation": map[string]any{"$ref": "operation.watch"}, "protocol": "internal", "delivery": "call"},
	})
	if !hasDiagnostic(validateHTTPResources(mixed), "SCN2404") {
		t.Fatal("mixed stream_out and call bindings on same operation were accepted")
	}

	sseOnCall := baseResources("call", "direct", validResponses)
	if !hasDiagnostic(validateHTTPResources(sseOnCall), "SCN2114") {
		t.Fatal("sse codec on delivery = call binding was accepted")
	}

	withHeader := baseResources("stream_out", "direct", []any{
		map[string]any{
			"name": "event", "when": map[string]any{"$ref": "result.event"}, "status": "200",
			"body":   map[string]any{"codec": "sse", "from": map[string]any{"$ref": "result.event"}},
			"header": map[string]any{"name": "x-symbol", "encoding": "repeated", "from": map[string]any{"$ref": "result.event.symbol"}},
		},
		map[string]any{"name": "not_found", "when": map[string]any{"$ref": "error.not_found"}, "status": "404", "body": map[string]any{"codec": "problem_json", "from": map[string]any{"$ref": "error.not_found"}}},
	})
	if !hasDiagnostic(validateHTTPResources(withHeader), "SCN2115") {
		t.Fatal("stream_out SSE response with mapped header was accepted")
	}

	badMedia := baseResources("stream_out", "direct", []any{
		map[string]any{"name": "event", "when": map[string]any{"$ref": "result.event"}, "status": "200", "body": map[string]any{"codec": "sse", "from": map[string]any{"$ref": "result.event"}, "produced_media_types": []any{"application/json"}}},
		map[string]any{"name": "not_found", "when": map[string]any{"$ref": "error.not_found"}, "status": "404", "body": map[string]any{"codec": "problem_json", "from": map[string]any{"$ref": "error.not_found"}}},
	})
	if !hasDiagnostic(validateHTTPResources(badMedia), "SCN2114") {
		t.Fatal("stream_out SSE response with non-SSE media type was accepted")
	}
}

func TestHTTPValidationRejectsStreamBodyWithoutTypedFromWithoutPanicking(t *testing.T) {
	makeResources := func(delivery, codec string, body map[string]any) []Resource {
		return []Resource{
			{Address: "app/http_gateway/public", Kind: "scenery.http-gateway", Spec: map[string]any{"exposure": "internet", "base_path": "/"}},
			{Address: "house/service/house", Module: "house", Kind: "scenery.service"},
			{Address: "house/record/download", Module: "house", Kind: "scenery.record", Spec: map[string]any{"field": []any{map[string]any{"name": "content", "type": map[string]any{"$ref": "bytes"}}}}},
			{Address: "house/operation/download", Module: "house", Kind: "scenery.operation", Spec: map[string]any{
				"service": map[string]any{"$ref": "service.house"}, "input": map[string]any{"$ref": "string"}, "handler": map[string]any{"method": "Download"},
				"result": map[string]any{"name": "success", "type": map[string]any{"$ref": "record.download"}},
			}},
			{Address: "house/execution/download", Module: "house", Kind: "scenery.execution", Spec: map[string]any{"operation": map[string]any{"$ref": "operation.download"}, "mode": "direct"}},
			{Address: "house/binding/download", Module: "house", Kind: "scenery.binding", Spec: map[string]any{
				"gateway": map[string]any{"$ref": "app/http_gateway/public"}, "operation": map[string]any{"$ref": "operation.download"}, "execution": map[string]any{"$ref": "execution.download"}, "protocol": "http", "delivery": delivery,
				"authentication": map[string]any{"$ref": "std.authentication.none"}, "authorization": map[string]any{"$ref": "std.authorization.public"}, "pipeline": map[string]any{"$ref": "std.pipeline.empty"},
				"http": map[string]any{"method": "GET", "path": "/download", "codec_profile": map[string]any{"$ref": "std.codec.http_json_v1"}, "response": []any{
					map[string]any{"name": "success", "when": map[string]any{"$ref": "result.success"}, "status": "200", "body": body},
				}},
			}},
		}
	}
	cases := []struct {
		name     string
		delivery string
		body     map[string]any
	}{
		{name: "stream missing from", delivery: "stream", body: map[string]any{"codec": "bytes"}},
		{name: "stream one-segment from", delivery: "stream", body: map[string]any{"codec": "bytes", "from": map[string]any{"$ref": "result"}}},
		{name: "stream_out missing from", delivery: "stream_out", body: map[string]any{"codec": "sse"}},
		{name: "stream_out one-segment from", delivery: "stream_out", body: map[string]any{"codec": "sse", "from": map[string]any{"$ref": "result"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			diagnostics := validateHTTPResources(makeResources(tc.delivery, stringValue(tc.body["codec"]), tc.body))
			if !hasDiagnostic(diagnostics, "SCN2114") {
				t.Fatalf("expected SCN2114 diagnostic, got %#v", diagnostics)
			}
		})
	}
	// Also ensure same-status disjointness checks do not panic on malformed from references.
	resources := makeResources("call", "json", map[string]any{"codec": "json"})
	byAddress := resourcesByAddress(&Manifest{Resources: resources})
	op := byAddress["house/operation/download"]
	left := map[string]any{"when": map[string]any{"$ref": "result.success"}, "body": map[string]any{"codec": "json"}}
	right := map[string]any{"when": map[string]any{"$ref": "result.success"}, "body": map[string]any{"codec": "json", "from": map[string]any{"$ref": "result"}}}
	if httpResponseDecodersDisjoint(byAddress, op, left, right) {
		t.Fatal("malformed from references must not prove disjointness")
	}
}

func TestHTTPValidationRejectsNonStreamedBodyLimitsAboveWorkerEnvelope(t *testing.T) {
	makeBinding := func(gatewayLimit, bindingLimit string, body map[string]any) []Resource {
		httpSpec := map[string]any{
			"method":        "POST",
			"path":          "/upload",
			"codec_profile": map[string]any{"$ref": "std.codec.http_json_v1"},
			"request_limit": map[string]any{
				"body_bytes":              exactNumericScalar(bindingLimit),
				"decompressed_body_bytes": exactNumericScalar(bindingLimit),
				"multipart_body_bytes":    exactNumericScalar(bindingLimit),
			},
		}
		if body != nil {
			httpSpec["body"] = body
		}
		resources := []Resource{
			{Address: "app/http_gateway/public", Kind: "scenery.http-gateway", Spec: map[string]any{
				"exposure": "internet", "base_path": "/",
				"request_limit": map[string]any{
					"body_bytes":              exactNumericScalar(gatewayLimit),
					"decompressed_body_bytes": exactNumericScalar(gatewayLimit),
					"multipart_body_bytes":    exactNumericScalar(gatewayLimit),
				},
			}},
			{Address: "house/service/files", Module: "house", Kind: "scenery.service", Spec: map[string]any{"runtime": "go"}},
			{Address: "house/operation/upload", Module: "house", Kind: "scenery.operation", Spec: map[string]any{"service": map[string]any{"$ref": "house/service/files"}}},
			{Address: "house/binding/upload", Module: "house", Kind: "scenery.binding", Spec: map[string]any{
				"gateway": map[string]any{"$ref": "app/http_gateway/public"}, "protocol": "http", "delivery": "call",
				"operation":      map[string]any{"$ref": "house/operation/upload"},
				"authentication": map[string]any{"$ref": "std.authentication.none"},
				"authorization":  map[string]any{"$ref": "std.authorization.public"},
				"pipeline":       map[string]any{"$ref": "std.pipeline.empty"},
				"http":           httpSpec,
			}},
		}
		applyHTTPEffectiveDefaults(resources)
		return resources
	}

	// Streamed bytes body on Go and Rust workers allows 24 MiB and 200 MiB
	// (carried out-of-band as a worker stream), while limits above 2 GiB fail SCN2120.
	for _, limit := range []string{"25165824", "209715200"} {
		for _, rt := range []string{"go", "rust"} {
			res := makeBinding("209715200", limit, map[string]any{"codec": "bytes"})
			res[1].Spec["runtime"] = rt
			if hasDiagnostic(validateHTTPResources(res), "SCN2120") {
				t.Fatalf("streamed bytes body limit %s should pass for %s worker", limit, rt)
			}
		}
		// Other runtimes do not support streamed Worker ABI frames yet and
		// must stay capped at the 32 MiB JSON envelope limit.
		for _, rt := range []string{"js", "python"} {
			nonStreamed := makeBinding("209715200", limit, map[string]any{"codec": "bytes"})
			nonStreamed[1].Spec["runtime"] = rt
			if !hasDiagnostic(validateHTTPResources(nonStreamed), "SCN2120") {
				t.Fatalf("expected SCN2120 for %s worker bytes limit %s", rt, limit)
			}
		}
	}
	if !hasDiagnostic(validateHTTPResources(makeBinding("3221225472", "3221225472", map[string]any{"codec": "bytes"})), "SCN2120") {
		t.Fatal("expected SCN2120 for 3 GiB bytes body limit")
	}
	// bytes body with 16 MiB passes.
	if hasDiagnostic(validateHTTPResources(makeBinding("209715200", "16777216", map[string]any{"codec": "bytes"})), "SCN2120") {
		t.Fatal("16 MiB bytes body limit should pass")
	}

	// json body at 32 MiB (no envelope headroom) fails SCN2120; 16 MiB passes.
	if !hasDiagnostic(validateHTTPResources(makeBinding("33554432", "33554432", map[string]any{"codec": "json"})), "SCN2120") {
		t.Fatal("expected SCN2120 for 32 MiB json body limit")
	}
	if hasDiagnostic(validateHTTPResources(makeBinding("33554432", "16777216", map[string]any{"codec": "json"})), "SCN2120") {
		t.Fatal("16 MiB json body limit should pass")
	}

	// multipart with file part at 32 MiB fails SCN2120; 16 MiB passes.
	mpBody := map[string]any{"codec": "multipart", "part": map[string]any{"name": "upload", "kind": "file"}}
	if !hasDiagnostic(validateHTTPResources(makeBinding("33554432", "33554432", mpBody)), "SCN2120") {
		t.Fatal("expected SCN2120 for 32 MiB binary multipart limit")
	}
	if hasDiagnostic(validateHTTPResources(makeBinding("33554432", "16777216", mpBody)), "SCN2120") {
		t.Fatal("16 MiB binary multipart limit should pass")
	}

	// bytes body with 24 MiB compressed + 16 MiB decompressed passes (base64 applies to decompressed).
	gzBytes := map[string]any{
		"codec":                      "bytes",
		"supported_content_encoding": []any{"gzip"},
		"max_compressed_bytes":       exactNumericScalar("25165824"),
		"max_decompressed_bytes":     exactNumericScalar("16777216"),
	}
	if hasDiagnostic(validateHTTPResources(makeBinding("209715200", "25165824", gzBytes)), "SCN2120") {
		t.Fatal("bytes body with 24 MiB compressed and 16 MiB decompressed should pass")
	}

	// Explicit 0 body limits fall back to host defaults (8 MiB / 16 MiB), not gateway 200 MiB.
	zeroBytes := map[string]any{
		"codec":                  "bytes",
		"max_compressed_bytes":   exactNumericScalar("0"),
		"max_decompressed_bytes": exactNumericScalar("0"),
	}
	if hasDiagnostic(validateHTTPResources(makeBinding("209715200", "209715200", zeroBytes)), "SCN2120") {
		t.Fatal("explicit 0 body limits should use host defaults and pass")
	}

	// Binding with no request body is not rejected by request body envelope limit.
	if hasDiagnostic(validateHTTPResources(makeBinding("209715200", "209715200", nil)), "SCN2120") {
		t.Fatal("bodyless binding should not fail request body envelope check")
	}
}

func TestValidateHTTPStagedBody(t *testing.T) {
	makeResources := func(delivery, runtime string, authRes *Resource, body map[string]any) []Resource {
		httpSpec := map[string]any{
			"method": "POST",
			"path":   "/upload",
			"request_limit": map[string]any{
				"body_bytes":              exactNumericScalar("104857600"),
				"decompressed_body_bytes": exactNumericScalar("104857600"),
				"multipart_body_bytes":    exactNumericScalar("16777216"),
			},
			"response_limit": map[string]any{"body_bytes": exactNumericScalar("1048576")},
			"timeouts":       map[string]any{},
			"body":           body,
		}
		authRef := "std.authorization.public"
		if authRes != nil {
			authRef = "authorization." + authRes.Name
		}
		res := []Resource{
			{
				Address: "app/http_gateway/api",
				Kind:    "scenery.http-gateway",
				Name:    "api",
				Module:  "app",
				Spec: map[string]any{
					"base_path": "/api",
					"request_limit": map[string]any{
						"body_bytes":              exactNumericScalar("104857600"),
						"decompressed_body_bytes": exactNumericScalar("104857600"),
						"multipart_body_bytes":    exactNumericScalar("16777216"),
					},
					"response_limit": map[string]any{"body_bytes": exactNumericScalar("1048576")},
					"timeouts":       map[string]any{},
				},
			},
			{
				Address: "app/service/files",
				Kind:    "scenery.service",
				Name:    "files",
				Module:  "app",
				Spec:    map[string]any{"runtime": runtime},
			},
			{
				Address: "app/operation/upload",
				Kind:    "scenery.operation",
				Name:    "upload",
				Module:  "app",
				Spec: map[string]any{
					"service": map[string]any{"$ref": "service.files"},
					"input":   "bytes",
				},
			},
			{
				Address: "app/binding/upload",
				Kind:    "scenery.binding",
				Name:    "upload",
				Module:  "app",
				Spec: map[string]any{
					"protocol":      "http",
					"gateway":       map[string]any{"$ref": "http_gateway.api"},
					"operation":     map[string]any{"$ref": "operation.upload"},
					"delivery":      delivery,
					"authorization": map[string]any{"$ref": authRef},
					"http":          httpSpec,
				},
			},
		}
		if authRes != nil {
			res = append(res, *authRes)
		}
		return res
	}

	// Direct Go bytes route with staged = true passes cleanly.
	if diags := validateHTTPResources(makeResources("call", "go", nil, map[string]any{"codec": "bytes", "staged": true})); hasDiagnostic(diags, "SCN2120") {
		t.Fatalf("expected valid staged bytes route to pass, got %+v", diags)
	}
	// JSON codec with staged = true is rejected.
	if diags := validateHTTPResources(makeResources("call", "go", nil, map[string]any{"codec": "json", "staged": true})); !hasDiagnostic(diags, "SCN2120") {
		t.Fatal("expected SCN2120 for staged = true on json codec")
	}
	// Multipart codec with staged = true is rejected.
	if diags := validateHTTPResources(makeResources("call", "go", nil, map[string]any{"codec": "multipart", "staged": true})); !hasDiagnostic(diags, "SCN2120") {
		t.Fatal("expected SCN2120 for staged = true on multipart codec")
	}
	// Durable enqueue delivery with staged = true is rejected.
	if diags := validateHTTPResources(makeResources("enqueue", "go", nil, map[string]any{"codec": "bytes", "staged": true})); !hasDiagnostic(diags, "SCN2120") {
		t.Fatal("expected SCN2120 for staged = true on enqueue delivery")
	}
	// Body-dependent authorization rule with staged = true is rejected.
	bodyAuth := Resource{
		Address: "app/authorization/inspect_body",
		Kind:    "scenery.authorization",
		Name:    "inspect_body",
		Module:  "app",
		Spec: map[string]any{
			"rule": []any{
				map[string]any{
					"allow": map[string]any{"$expression": "input != \"\""},
				},
			},
		},
	}
	if diags := validateHTTPResources(makeResources("call", "go", &bodyAuth, map[string]any{"codec": "bytes", "staged": true})); !hasDiagnostic(diags, "SCN2120") {
		t.Fatal("expected SCN2120 for staged = true with body-dependent authorization")
	}
}
