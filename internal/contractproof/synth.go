package contractproof

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	cp "scenery.sh/internal/clientprojection"
	"scenery.sh/internal/graph"
)

var httpPathParamPattern = regexp.MustCompile(`\{([a-z][a-z0-9_]*)(\.\.\.)?\}`)

// HTTPBindingTarget describes one HTTP binding extracted from a compiled manifest.
type HTTPBindingTarget struct {
	Binding           graph.Resource
	Operation         graph.Resource
	Execution         graph.Resource
	Gateway           graph.Resource
	Method            string
	PathTemplate      string
	Access            string // "public", "auth", "private"
	Delivery          string // "call", "enqueue", "wait", "stream", "stream_out"
	TenantParam       string
	TenantScoped      bool
	IdempotencyKeyed  bool
	IdempotencyFields []string
}

// SynthesizedHTTPRequest is a concrete HTTP request synthesized from a binding's
// .scn contract schema.
type SynthesizedHTTPRequest struct {
	Method      string
	Path        string // concrete path including query string
	Headers     map[string]string
	Body        []byte
	ContentType string
}

// DiscoverHTTPTargets returns all HTTP bindings in manifest sorted by address.
func DiscoverHTTPTargets(manifest *graph.Manifest) []HTTPBindingTarget {
	if manifest == nil {
		return nil
	}
	byAddress := cp.ResourcesByAddress(manifest)
	var targets []HTTPBindingTarget

	for _, res := range manifest.Resources {
		if res.Kind != "scenery.binding" || cp.StringValue(res.Spec["protocol"]) != "http" {
			continue
		}
		httpSpec, _ := res.Spec["http"].(map[string]any)
		if httpSpec == nil {
			continue
		}
		method := strings.ToUpper(strings.TrimSpace(cp.StringValue(httpSpec["method"])))
		rawPath := strings.TrimSpace(cp.StringValue(httpSpec["path"]))
		if method == "" || rawPath == "" {
			continue
		}
		gwAddr := cp.ResolveResourceRef(res, cp.RefString(res.Spec["gateway"]), "http_gateway")
		gw := byAddress[gwAddr]
		opAddr := cp.ResolveResourceRef(res, cp.RefString(res.Spec["operation"]), "operation")
		op := byAddress[opAddr]
		execAddr := cp.ResolveResourceRef(res, cp.RefString(res.Spec["execution"]), "execution")
		execRes := byAddress[execAddr]

		basePath := strings.TrimRight(cp.StringValue(gw.Spec["base_path"]), "/")
		fullPath := basePath + rawPath
		if !strings.HasPrefix(fullPath, "/") {
			fullPath = "/" + fullPath
		}

		access := classifyBindingAccess(res)
		tenantParam := strings.TrimSpace(cp.StringValue(httpSpec["tenant_param"]))
		tenantScoped := isBindingTenantScoped(res, httpSpec, byAddress, tenantParam)

		var idemKeyed bool
		var idemFields []string
		if idem, ok := op.Spec["idempotency"].(map[string]any); ok && cp.StringValue(idem["mode"]) == "keyed" {
			idemKeyed = true
			if keys, ok := idem["key"].([]any); ok {
				for _, k := range keys {
					expr := strings.TrimSpace(cp.TypeExpression(k))
					if field, ok := strings.CutPrefix(expr, "input."); ok && field != "" {
						idemFields = append(idemFields, field)
					}
				}
			}
		}

		targets = append(targets, HTTPBindingTarget{
			Binding:           res,
			Operation:         op,
			Execution:         execRes,
			Gateway:           gw,
			Method:            method,
			PathTemplate:      fullPath,
			Access:            access,
			Delivery:          cp.StringValue(res.Spec["delivery"]),
			TenantParam:       tenantParam,
			TenantScoped:      tenantScoped,
			IdempotencyKeyed:  idemKeyed,
			IdempotencyFields: idemFields,
		})
	}

	sort.Slice(targets, func(i, j int) bool {
		return targets[i].Binding.Address < targets[j].Binding.Address
	})
	return targets
}

func classifyBindingAccess(binding graph.Resource) string {
	switch cp.StringValue(binding.Spec["exposure"]) {
	case "application", "local":
		return "private"
	default:
		if cp.RefString(binding.Spec["authentication"]) != "std.authentication.none" {
			return "auth"
		}
		if authz := cp.RefString(binding.Spec["authorization"]); authz != "" && authz != "std.authorization.public" {
			return "auth"
		}
		return "public"
	}
}

func isBindingTenantScoped(binding graph.Resource, httpSpec map[string]any, byAddress map[string]graph.Resource, tenantParam string) bool {
	if tenantParam != "" {
		return true
	}
	// Check path parameters for tenant_id / org_id.
	for _, pp := range cp.NamedChildren(httpSpec, "path_parameter") {
		name := strings.ToLower(cp.StringValue(pp["name"]))
		if name == "tenant_id" || name == "org_id" {
			return true
		}
	}
	// Check authorization policy for principal.tenant_id or authz check hooks.
	authzRef := cp.RefString(binding.Spec["authorization"])
	if authzRef != "" && authzRef != "std.authorization.public" && authzRef != "std.authorization.authenticated" {
		authzAddr := cp.ResolveResourceRef(binding, authzRef, "authorization")
		if authz, ok := byAddress[authzAddr]; ok {
			if authz.Spec["check"] != nil {
				return true
			}
			for _, rule := range cp.NamedChildren(authz.Spec, "rule") {
				expr := cp.TypeExpression(rule["allow"]) + " " + cp.StringValue(rule["allow"]) + " " + cp.TypeExpression(rule["when"]) + " " + cp.StringValue(rule["when"])
				if strings.Contains(expr, "tenant_id") {
					return true
				}
			}
		}
	}
	return false
}

// SynthesizeRequest builds a deterministic, schema-valid HTTP request for target.
func SynthesizeRequest(manifest *graph.Manifest, target HTTPBindingTarget, tenantOverride, uniqueTag string) (SynthesizedHTTPRequest, error) {
	byAddress := cp.ResourcesByAddress(manifest)
	httpSpec, _ := target.Binding.Spec["http"].(map[string]any)
	shape := cp.ResolveOperationInputShape(byAddress, target.Operation)

	idemSet := map[string]bool{}
	for _, f := range target.IdempotencyFields {
		idemSet[f] = true
	}

	// Build a full map of synthesized field values keyed by semantic field name.
	fieldValues := map[string]any{}
	if shape.Record != nil {
		for _, field := range cp.NamedChildren(shape.Record.Spec, "field") {
			name := cp.StringValue(field["name"])
			wire := cp.WireName(field, name)
			isTenantField := tenantOverride != "" && (name == target.TenantParam || wire == target.TenantParam || name == "tenant_id" || wire == "tenant_id")
			if isTenantField {
				fieldValues[name] = tenantOverride
				continue
			}
			val := synthFieldValue(field, shape.Record.Module, byAddress, uniqueTag, idemSet[name], map[string]int{})
			fieldValues[name] = val
		}
	}

	fieldTargetName := func(raw any) string {
		ref := cp.RefString(raw)
		if ref == "" {
			ref = cp.TypeExpression(raw)
		}
		if name, ok := strings.CutPrefix(ref, "operation."+target.Operation.Name+".input."); ok {
			return name
		}
		return ""
	}

	// Path parameter overrides from explicit path_parameter / path_tail blocks.
	pathValues := map[string]string{}
	for _, pp := range cp.NamedChildren(httpSpec, "path_parameter") {
		paramName := cp.StringValue(pp["name"])
		targetField := fieldTargetName(pp["to"])
		if tenantOverride != "" && (paramName == target.TenantParam || paramName == "tenant_id" || targetField == target.TenantParam) {
			pathValues[paramName] = tenantOverride
		} else if val, ok := fieldValues[targetField]; ok {
			pathValues[paramName] = stringifyScalar(val)
		}
	}
	for _, pt := range cp.NamedChildren(httpSpec, "path_tail") {
		paramName := cp.StringValue(pt["name"])
		targetField := fieldTargetName(pt["to"])
		if val, ok := fieldValues[targetField]; ok && stringifyScalar(val) != "" {
			pathValues[paramName] = stringifyScalar(val)
		} else {
			pathValues[paramName] = "item/segment"
		}
	}

	concretePath := httpPathParamPattern.ReplaceAllStringFunc(target.PathTemplate, func(match string) string {
		inner := match[1 : len(match)-1]
		isTail := strings.HasSuffix(inner, "...")
		paramName := strings.TrimSuffix(inner, "...")
		if v, ok := pathValues[paramName]; ok && v != "" {
			if isTail {
				return v
			}
			return url.PathEscape(v)
		}
		if tenantOverride != "" && (paramName == target.TenantParam || paramName == "tenant_id" || paramName == "org_id") {
			return url.PathEscape(tenantOverride)
		}
		if isTail {
			return "fuzz/segment"
		}
		if uniqueTag != "" {
			return url.PathEscape("fuzz-" + uniqueTag)
		}
		return "fuzz-id"
	})

	// Query parameters.
	query := url.Values{}
	for _, qp := range cp.NamedChildren(httpSpec, "query_parameter") {
		paramName := cp.StringValue(qp["name"])
		targetField := fieldTargetName(qp["to"])
		fieldInfo, hasField := shape.Fields[targetField]
		isRequired := !hasField || !fieldInfo.Optional
		if tenantOverride != "" && (paramName == target.TenantParam || targetField == target.TenantParam) {
			query.Set(paramName, tenantOverride)
			continue
		}
		if isRequired || idemSet[targetField] {
			val := stringifyScalar(fieldValues[targetField])
			if val == "" {
				val = "fuzz"
			}
			query.Set(paramName, val)
		}
	}
	if encoded := query.Encode(); encoded != "" {
		concretePath += "?" + encoded
	}

	// Headers & cookies.
	headers := map[string]string{}
	for _, hdr := range cp.NamedChildren(httpSpec, "header") {
		hdrName := cp.StringValue(hdr["name"])
		targetField := fieldTargetName(hdr["to"])
		fieldInfo, hasField := shape.Fields[targetField]
		if !hasField || !fieldInfo.Optional || idemSet[targetField] {
			val := stringifyScalar(fieldValues[targetField])
			if val == "" {
				val = "fuzz-" + uniqueTag
			}
			headers[hdrName] = val
		}
	}
	var cookies []string
	for _, ck := range cp.NamedChildren(httpSpec, "cookie") {
		ckName := cp.StringValue(ck["name"])
		targetField := fieldTargetName(ck["to"])
		fieldInfo, hasField := shape.Fields[targetField]
		if !hasField || !fieldInfo.Optional {
			val := stringifyScalar(fieldValues[targetField])
			if val == "" {
				val = "fuzz"
			}
			cookies = append(cookies, ckName+"="+val)
		}
	}
	if len(cookies) > 0 {
		headers["Cookie"] = strings.Join(cookies, "; ")
	}

	// Request body.
	var bodyBytes []byte
	var contentType string
	if bodySpec, ok := httpSpec["body"].(map[string]any); ok {
		codec := cp.StringValue(bodySpec["codec"])
		if codec == "" {
			codec = "json"
		}
		switch codec {
		case "json":
			contentType = "application/json"
			payload, err := buildJSONBodyPayload(bodySpec, target.Operation, shape, fieldValues, byAddress, uniqueTag)
			if err != nil {
				return SynthesizedHTTPRequest{}, err
			}
			encoded, err := json.Marshal(payload)
			if err != nil {
				return SynthesizedHTTPRequest{}, err
			}
			bodyBytes = encoded
		case "form":
			contentType = "application/x-www-form-urlencoded"
			form := url.Values{}
			includeSet, excludeSet := bodyFieldSelection(bodySpec, target.Operation.Name)
			if shape.Record != nil {
				for _, f := range cp.NamedChildren(shape.Record.Spec, "field") {
					name := cp.StringValue(f["name"])
					if !fieldIncluded(name, includeSet, excludeSet) {
						continue
					}
					wire := cp.WireName(f, name)
					form.Set(wire, stringifyScalar(fieldValues[name]))
				}
			}
			bodyBytes = []byte(form.Encode())
		case "text":
			contentType = "text/plain"
			bodyBytes = []byte("fuzz-" + uniqueTag)
		case "bytes":
			contentType = "application/octet-stream"
			bodyBytes = []byte("fuzz-" + uniqueTag)
		}
	}

	return SynthesizedHTTPRequest{
		Method:      target.Method,
		Path:        concretePath,
		Headers:     headers,
		Body:        bodyBytes,
		ContentType: contentType,
	}, nil
}

func buildJSONBodyPayload(
	bodySpec map[string]any,
	operation graph.Resource,
	shape cp.OperationInputShape,
	fieldValues map[string]any,
	byAddress map[string]graph.Resource,
	uniqueTag string,
) (any, error) {
	targetRef := cp.RefString(bodySpec["to"])
	if targetRef == "" {
		targetRef = cp.TypeExpression(bodySpec["to"])
	}
	wholeInputRef := "operation." + operation.Name + ".input"
	if targetRef != "" && targetRef != wholeInputRef {
		if fieldName, ok := strings.CutPrefix(targetRef, wholeInputRef+"."); ok {
			if val, exists := fieldValues[fieldName]; exists {
				return val, nil
			}
		}
	}

	if shape.Record == nil {
		expr := strings.TrimSpace(cp.TypeExpression(operation.Spec["input"]))
		if expr == "" || expr == "std.type.unit" {
			return map[string]any{}, nil
		}
		return synthTypeValue(expr, operation.Module, byAddress, nil, uniqueTag, false, map[string]int{}), nil
	}

	includeSet, excludeSet := bodyFieldSelection(bodySpec, operation.Name)
	payload := map[string]any{}
	for _, f := range cp.NamedChildren(shape.Record.Spec, "field") {
		name := cp.StringValue(f["name"])
		if !fieldIncluded(name, includeSet, excludeSet) {
			continue
		}
		wire := cp.WireName(f, name)
		if val, ok := fieldValues[name]; ok {
			payload[wire] = val
		}
	}
	return payload, nil
}

func bodyFieldSelection(bodySpec map[string]any, opName string) (include, exclude map[string]bool) {
	prefix := "operation." + opName + ".input."
	if items, ok := bodySpec["include"].([]any); ok && len(items) > 0 {
		include = map[string]bool{}
		for _, item := range items {
			name := strings.TrimPrefix(cp.RefString(item), prefix)
			if name == "" {
				name = strings.TrimPrefix(cp.TypeExpression(item), prefix)
			}
			if name != "" {
				include[name] = true
			}
		}
	}
	if items, ok := bodySpec["except"].([]any); ok && len(items) > 0 {
		exclude = map[string]bool{}
		for _, item := range items {
			name := strings.TrimPrefix(cp.RefString(item), prefix)
			if name == "" {
				name = strings.TrimPrefix(cp.TypeExpression(item), prefix)
			}
			if name != "" {
				exclude[name] = true
			}
		}
	}
	return include, exclude
}

func fieldIncluded(name string, include, exclude map[string]bool) bool {
	if exclude[name] {
		return false
	}
	if len(include) > 0 {
		return include[name]
	}
	return true
}

func synthFieldValue(field map[string]any, module string, byAddress map[string]graph.Resource, uniqueTag string, forceUnique bool, depth map[string]int) any {
	// Prefer authored examples or defaults when not forcing a fresh idempotency key.
	if !forceUnique {
		if examples, ok := field["examples"].([]any); ok && len(examples) > 0 {
			if raw := unwrapExampleValue(examples[0]); raw != nil {
				return raw
			}
		}
		if def := field["default"]; def != nil {
			if raw := unwrapExampleValue(def); raw != nil {
				return raw
			}
		}
	}
	expr := strings.TrimSpace(cp.TypeExpression(field["type"]))
	return synthTypeValue(expr, module, byAddress, field, uniqueTag, forceUnique, depth)
}

func unwrapExampleValue(v any) any {
	switch typed := v.(type) {
	case map[string]any:
		if _, isScalar := typed["$scalar"]; isScalar {
			return typed["value"]
		}
		if ref := cp.RefString(typed); ref != "" {
			if idx := strings.LastIndex(ref, "."); idx >= 0 {
				return ref[idx+1:]
			}
			return ref
		}
		return typed
	default:
		return v
	}
}

func synthTypeValue(expr, module string, byAddress map[string]graph.Resource, field map[string]any, uniqueTag string, forceUnique bool, depth map[string]int) any {
	expr = strings.TrimSpace(expr)
	if inner, ok := unwrapType(expr, "optional"); ok {
		return synthTypeValue(inner, module, byAddress, field, uniqueTag, forceUnique, depth)
	}
	if inner, ok := unwrapType(expr, "nullable"); ok {
		return synthTypeValue(inner, module, byAddress, field, uniqueTag, forceUnique, depth)
	}
	for _, wrapper := range []string{"list", "set"} {
		if inner, ok := unwrapType(expr, wrapper); ok {
			minItems := 0
			if field != nil {
				if m, ok := cp.IntegerValue(field["min_items"]); ok && m > 0 {
					minItems = m
				}
			}
			if minItems == 0 {
				return []any{}
			}
			items := make([]any, 0, minItems)
			for i := 0; i < minItems; i++ {
				items = append(items, synthTypeValue(inner, module, byAddress, nil, fmt.Sprintf("%s-%d", uniqueTag, i), forceUnique, depth))
			}
			return items
		}
	}
	if _, ok := unwrapType(expr, "map"); ok {
		return map[string]any{}
	}
	if args, ok := unwrapTuple(expr); ok {
		items := make([]any, 0, len(args))
		for i, a := range args {
			items = append(items, synthTypeValue(a, module, byAddress, nil, fmt.Sprintf("%s-%d", uniqueTag, i), forceUnique, depth))
		}
		return items
	}

	// Named resources (record, enum, union).
	if addr := resolveSceneryTypeAddress(module, expr); addr != "" {
		if res, ok := byAddress[addr]; ok {
			if depth[addr] >= 2 {
				return map[string]any{}
			}
			depth[addr]++
			defer func() { depth[addr]-- }()

			switch res.Kind {
			case "scenery.record":
				obj := map[string]any{}
				for _, f := range cp.NamedChildren(res.Spec, "field") {
					name := cp.StringValue(f["name"])
					if cp.IsOptionalType(f["type"]) && !forceUnique {
						continue
					}
					wire := cp.WireName(f, name)
					obj[wire] = synthFieldValue(f, res.Module, byAddress, uniqueTag, forceUnique, depth)
				}
				return obj
			case "scenery.enum":
				vals := cp.NamedChildren(res.Spec, "value")
				if len(vals) > 0 {
					return cp.WireName(vals[0], cp.StringValue(vals[0]["name"]))
				}
				return "default"
			case "scenery.union":
				disc := cp.StringValue(res.Spec["discriminator"])
				variants := cp.NamedChildren(res.Spec, "variant")
				if len(variants) > 0 {
					v := variants[0]
					tag := cp.WireName(v, cp.StringValue(v["name"]))
					vExpr := strings.TrimSpace(cp.TypeExpression(v["type"]))
					payload, _ := synthTypeValue(vExpr, res.Module, byAddress, nil, uniqueTag, forceUnique, depth).(map[string]any)
					if payload == nil {
						payload = map[string]any{}
					}
					payload[disc] = tag
					return payload
				}
				return map[string]any{disc: "default"}
			}
		}
	}

	switch expr {
	case "std.type.unit":
		return map[string]any{}
	case "bool":
		return true
	case "int", "int32", "int64", "uint32", "uint64":
		return synthIntValue(field, uniqueTag, forceUnique)
	case "float32", "float64":
		return float64(synthIntValue(field, uniqueTag, forceUnique))
	case "decimal":
		return strconv.FormatInt(synthIntValue(field, uniqueTag, forceUnique), 10)
	case "uuid":
		return deterministicUUID(uniqueTag)
	case "date":
		return "2026-01-15"
	case "datetime":
		return "2026-01-15T12:00:00Z"
	case "duration":
		return "1s"
	case "size":
		return "1KB"
	case "url":
		return "https://example.test/" + safeSlug(uniqueTag)
	case "relative_path", "host_path":
		return "items/" + safeSlug(uniqueTag)
	case "bytes":
		return "ZnV6eg=="
	case "json", "exact_json":
		return map[string]any{"fuzz": safeSlug(uniqueTag)}
	default:
		return synthStringValue(field, uniqueTag, forceUnique)
	}
}

func synthIntValue(field map[string]any, uniqueTag string, forceUnique bool) int64 {
	val := int64(1)
	if forceUnique && uniqueTag != "" {
		var h int64 = 100
		for i := 0; i < len(uniqueTag); i++ {
			h = (h*31 + int64(uniqueTag[i])) % 100000
		}
		val = h + 1
	}
	if field != nil {
		if minRat, ok := parseRat(field["minimum"]); ok {
			f, _ := minRat.Float64()
			minInt := int64(math.Ceil(f))
			if val < minInt {
				val = minInt
			}
		}
		if maxRat, ok := parseRat(field["maximum"]); ok {
			f, _ := maxRat.Float64()
			maxInt := int64(math.Floor(f))
			if val > maxInt {
				val = maxInt
			}
		}
	}
	return val
}

func synthStringValue(field map[string]any, uniqueTag string, forceUnique bool) string {
	if field != nil {
		switch cp.StringValue(field["format"]) {
		case "uuid":
			return deterministicUUID(uniqueTag)
		case "date":
			return "2026-01-15"
		case "datetime":
			return "2026-01-15T12:00:00Z"
		case "duration":
			return "1s"
		case "url":
			return "https://example.test/" + safeSlug(uniqueTag)
		case "relative_path":
			return "items/" + safeSlug(uniqueTag)
		case "email":
			return "fuzz-" + safeSlug(uniqueTag) + "@example.test"
		}
	}
	base := "fuzz-" + safeSlug(uniqueTag)
	if !forceUnique && uniqueTag == "" {
		base = "fuzz-value"
	}
	if field != nil {
		if minLen, ok := cp.IntegerValue(field["min_length"]); ok && len(base) < minLen {
			base += strings.Repeat("a", minLen-len(base))
		}
		if maxLen, ok := cp.IntegerValue(field["max_length"]); ok && maxLen > 0 && len(base) > maxLen {
			base = base[:maxLen]
		}
	}
	return base
}

func deterministicUUID(tag string) string {
	var h uint64 = 0xcbf29ce484222325
	for i := 0; i < len(tag); i++ {
		h ^= uint64(tag[i])
		h *= 0x100000001b3
	}
	return fmt.Sprintf("%08x-%04x-4%03x-8%03x-%012x",
		uint32(h>>32), uint16(h>>16), uint16(h)&0x0fff, uint16(h>>4)&0x0fff, h&0xffffffffffff)
}

func safeSlug(tag string) string {
	if tag == "" {
		return "case"
	}
	var b strings.Builder
	for i := 0; i < len(tag); i++ {
		c := tag[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	if b.Len() == 0 {
		return "case"
	}
	return b.String()
}

func stringifyScalar(v any) string {
	if v == nil {
		return ""
	}
	switch typed := v.(type) {
	case string:
		return typed
	case bool:
		return strconv.FormatBool(typed)
	case int:
		return strconv.Itoa(typed)
	case int64:
		return strconv.FormatInt(typed, 10)
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	default:
		b, err := json.Marshal(typed)
		if err != nil {
			return fmt.Sprint(typed)
		}
		return string(bytes.TrimSpace(b))
	}
}
