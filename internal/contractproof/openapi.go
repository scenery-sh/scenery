package contractproof

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"scenery.sh/internal/openapiprojection"
)

type schemaDirection int

const (
	// directionRequest checks contravariant compatibility: every value accepted by
	// baseline must still be accepted by current.
	directionRequest schemaDirection = iota
	// directionResponse checks covariant compatibility: every value produced by
	// current must remain valid under baseline.
	directionResponse
)

func checkOpenAPIRollingUpgrade(baseline, current RollingUpgradeSnapshot) (int, int, []Finding, error) {
	baseDocs, err := openapiprojection.Project(
		baseline.Manifest, baseline.FrameworkResources, baseline.HTTPRevisions, baseline.OpenAPIRevisions,
		openapiprojection.Options{},
	)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("project baseline OpenAPI: %w", err)
	}
	currDocs, err := openapiprojection.Project(
		current.Manifest, current.FrameworkResources, current.HTTPRevisions, current.OpenAPIRevisions,
		openapiprojection.Options{},
	)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("project current OpenAPI: %w", err)
	}

	currByName := make(map[string]openapiprojection.DocumentResult, len(currDocs))
	for _, doc := range currDocs {
		currByName[doc.GatewayName] = doc
	}

	var findings []Finding
	opsChecked := 0

	for _, baseDoc := range baseDocs {
		currDoc, exists := currByName[baseDoc.GatewayName]
		if !exists {
			findings = append(findings, Finding{
				Category:   "openapi",
				Rule:       "openapi_gateway_removed",
				Code:       DiagnosticOpenAPIBreaking,
				Severity:   "error",
				Subject:    baseDoc.GatewayAddress,
				Message:    fmt.Sprintf("HTTP gateway %q (%s) was removed", baseDoc.GatewayName, baseDoc.BasePath),
				Suggestion: "Keep existing HTTP gateways available during rolling upgrades until clients migrate.",
			})
			continue
		}

		basePaths := asMap(baseDoc.Document["paths"])
		currPaths := asMap(currDoc.Document["paths"])
		baseSchemas := nestedMap(baseDoc.Document, "components", "schemas")
		currSchemas := nestedMap(currDoc.Document, "components", "schemas")

		for _, routePath := range sortedMapKeys(basePaths) {
			baseItem := asMap(basePaths[routePath])
			currItem := asMap(currPaths[routePath])

			for _, method := range sortedMapKeys(baseItem) {
				if !isOpenAPIHTTPMethod(method) {
					continue
				}
				opsChecked++
				opLabel := fmt.Sprintf("%s %s", strings.ToUpper(method), routePath)
				baseOp := asMap(baseItem[method])
				currOp := asMap(currItem[method])
				if currOp == nil {
					findings = append(findings, Finding{
						Category:   "openapi",
						Rule:       "openapi_operation_removed",
						Code:       DiagnosticOpenAPIBreaking,
						Severity:   "error",
						Subject:    opLabel,
						Message:    fmt.Sprintf("OpenAPI operation %s on gateway %q was removed", opLabel, baseDoc.GatewayName),
						Suggestion: "Keep existing HTTP endpoints active or deprecate them before removal.",
					})
					continue
				}

				findings = append(findings, compareOpenAPIOperation(opLabel, baseOp, currOp, baseSchemas, currSchemas)...)
			}
		}
	}

	return len(baseDocs), opsChecked, findings, nil
}

func compareOpenAPIOperation(opLabel string, baseOp, currOp, baseSchemas, currSchemas map[string]any) []Finding {
	var findings []Finding
	addErr := func(rule, msg, suggestion string) {
		findings = append(findings, Finding{
			Category:   "openapi",
			Rule:       rule,
			Code:       DiagnosticOpenAPIBreaking,
			Severity:   "error",
			Subject:    opLabel,
			Message:    msg,
			Suggestion: suggestion,
		})
	}

	// Authentication tightening (public -> authenticated breaks unauthenticated callers).
	baseSec := asSlice(baseOp["security"])
	currSec := asSlice(currOp["security"])
	if len(baseSec) == 0 && len(currSec) > 0 {
		addErr("openapi_auth_tightened",
			fmt.Sprintf("%s now requires authentication (previously public)", opLabel),
			"Introduce a new authenticated route or migrate clients before tightening authentication.")
	}

	// Parameters comparison (contravariant: request input).
	baseParams := indexOpenAPIParams(baseOp["parameters"])
	currParams := indexOpenAPIParams(currOp["parameters"])

	for _, key := range sortedMapKeys(currParams) {
		cp := currParams[key]
		bp, existed := baseParams[key]
		currReq := asBool(cp["required"])
		if !existed {
			if currReq {
				addErr("openapi_required_param_added",
					fmt.Sprintf("%s added required %s parameter %q", opLabel, asString(cp["in"]), asString(cp["name"])),
					"Make new request parameters optional or provide a server-side default.")
			}
			continue
		}
		if !asBool(bp["required"]) && currReq {
			addErr("openapi_param_became_required",
				fmt.Sprintf("%s changed %s parameter %q from optional to required", opLabel, asString(cp["in"]), asString(cp["name"])),
				"Keep existing optional parameters optional for backward compatibility.")
		}
		var issues []string
		compareOpenAPISchema(
			asMap(bp["schema"]), baseSchemas,
			asMap(cp["schema"]), currSchemas,
			directionRequest,
			fmt.Sprintf("param %s.%s", asString(cp["in"]), asString(cp["name"])),
			map[string]bool{}, &issues,
		)
		for _, issue := range issues {
			addErr("openapi_param_schema_breaking", fmt.Sprintf("%s: %s", opLabel, issue), "Keep request parameter schemas backward-compatible.")
		}
	}
	for _, key := range sortedMapKeys(baseParams) {
		if _, exists := currParams[key]; !exists {
			bp := baseParams[key]
			addErr("openapi_param_removed",
				fmt.Sprintf("%s removed %s parameter %q", opLabel, asString(bp["in"]), asString(bp["name"])),
				"Continue accepting previously declared parameters until clients stop sending them.")
		}
	}

	// Request body comparison (contravariant).
	baseBody := asMap(baseOp["requestBody"])
	currBody := asMap(currOp["requestBody"])
	if currBody != nil {
		if baseBody == nil {
			if asBool(currBody["required"]) {
				addErr("openapi_request_body_required",
					fmt.Sprintf("%s added a required request body", opLabel),
					"Make newly added request bodies optional.")
			}
		} else {
			if !asBool(baseBody["required"]) && asBool(currBody["required"]) {
				addErr("openapi_request_body_required",
					fmt.Sprintf("%s changed request body from optional to required", opLabel),
					"Keep previously optional request bodies optional.")
			}
			baseContent := asMap(baseBody["content"])
			currContent := asMap(currBody["content"])
			for _, media := range sortedMapKeys(baseContent) {
				currMedia := asMap(currContent[media])
				if currMedia == nil {
					addErr("openapi_request_media_removed",
						fmt.Sprintf("%s removed accepted request media type %q", opLabel, media),
						"Continue accepting existing request media types.")
					continue
				}
				var issues []string
				compareOpenAPISchema(
					asMap(asMap(baseContent[media])["schema"]), baseSchemas,
					asMap(currMedia["schema"]), currSchemas,
					directionRequest,
					fmt.Sprintf("requestBody[%s]", media),
					map[string]bool{}, &issues,
				)
				for _, issue := range issues {
					addErr("openapi_request_schema_breaking", fmt.Sprintf("%s: %s", opLabel, issue), "Keep request body changes additive and optional.")
				}
			}
		}
	}

	// Responses comparison (covariant: every new response must satisfy baseline clients).
	baseResps := asMap(baseOp["responses"])
	currResps := asMap(currOp["responses"])
	for _, status := range sortedMapKeys(baseResps) {
		if !isSuccessStatus(status) {
			continue
		}
		baseResp := asMap(baseResps[status])
		currResp := asMap(currResps[status])
		if currResp == nil {
			addErr("openapi_response_status_removed",
				fmt.Sprintf("%s removed success response status %s", opLabel, status),
				"Preserve existing success HTTP status codes.")
			continue
		}
		// Required response headers.
		baseHeaders := asMap(baseResp["headers"])
		currHeaders := asMap(currResp["headers"])
		for _, hdr := range sortedMapKeys(baseHeaders) {
			if asBool(asMap(baseHeaders[hdr])["required"]) && currHeaders[hdr] == nil {
				addErr("openapi_response_header_removed",
					fmt.Sprintf("%s response %s removed required header %q", opLabel, status, hdr),
					"Keep returning previously required response headers.")
			}
		}
		// Response media types & schemas.
		baseContent := asMap(baseResp["content"])
		currContent := asMap(currResp["content"])
		for _, media := range sortedMapKeys(baseContent) {
			currMedia := asMap(currContent[media])
			if currMedia == nil {
				addErr("openapi_response_media_removed",
					fmt.Sprintf("%s response %s removed media type %q", opLabel, status, media),
					"Keep producing previously declared response media types.")
				continue
			}
			var issues []string
			compareOpenAPISchema(
				asMap(asMap(baseContent[media])["schema"]), baseSchemas,
				asMap(currMedia["schema"]), currSchemas,
				directionResponse,
				fmt.Sprintf("response[%s][%s]", status, media),
				map[string]bool{}, &issues,
			)
			for _, issue := range issues {
				addErr("openapi_response_schema_breaking", fmt.Sprintf("%s: %s", opLabel, issue), "Keep response schema changes backward-compatible for existing clients.")
			}
		}
	}

	return findings
}

func compareOpenAPISchema(
	baseSchema, baseComponents map[string]any,
	currSchema, currComponents map[string]any,
	dir schemaDirection, path string, seen map[string]bool, issues *[]string,
) {
	if baseSchema == nil || currSchema == nil {
		return
	}
	baseRef := asString(baseSchema["$ref"])
	currRef := asString(currSchema["$ref"])
	if baseRef != "" || currRef != "" {
		pair := baseRef + "->" + currRef
		if baseRef != "" && currRef != "" {
			if seen[pair] {
				return
			}
			seen[pair] = true
		}
		if baseRef != "" {
			if resolved := resolveOpenAPIRef(baseRef, baseComponents); resolved != nil {
				baseSchema = resolved
			}
		}
		if currRef != "" {
			if resolved := resolveOpenAPIRef(currRef, currComponents); resolved != nil {
				currSchema = resolved
			}
		}
	}

	// Handle oneOf / discriminated unions.
	baseOneOf := asSlice(baseSchema["oneOf"])
	currOneOf := asSlice(currSchema["oneOf"])
	if len(baseOneOf) > 0 || len(currOneOf) > 0 {
		compareOpenAPIOneOf(baseSchema, baseOneOf, baseComponents, currSchema, currOneOf, currComponents, dir, path, seen, issues)
		return
	}

	// Type set comparison.
	baseTypes := schemaTypeSet(baseSchema["type"])
	currTypes := schemaTypeSet(currSchema["type"])
	if len(baseTypes) > 0 && len(currTypes) > 0 {
		if dir == directionRequest {
			// Request: every type accepted by baseline must still be accepted by current.
			for _, t := range sortedMapKeys(baseTypes) {
				if !typeAcceptedBy(t, currTypes) {
					*issues = append(*issues, fmt.Sprintf("%s narrowed type from %s to %s", path, formatTypeSet(baseTypes), formatTypeSet(currTypes)))
					return
				}
			}
		} else {
			// Response: every type produced by current must be accepted by baseline.
			for _, t := range sortedMapKeys(currTypes) {
				if !typeAcceptedBy(t, baseTypes) {
					*issues = append(*issues, fmt.Sprintf("%s changed response type from %s to %s", path, formatTypeSet(baseTypes), formatTypeSet(currTypes)))
					return
				}
			}
		}
	}

	// Enum comparison.
	baseEnum := stringSliceSet(baseSchema["enum"])
	currEnum := stringSliceSet(currSchema["enum"])
	if dir == directionRequest {
		if len(currEnum) > 0 {
			if len(baseEnum) == 0 {
				*issues = append(*issues, fmt.Sprintf("%s restricted open string/value to closed enum", path))
			} else {
				for _, val := range sortedMapKeys(baseEnum) {
					if !currEnum[val] {
						*issues = append(*issues, fmt.Sprintf("%s removed accepted enum value %q", path, val))
					}
				}
			}
		}
	} else {
		if len(baseEnum) > 0 {
			if len(currEnum) == 0 {
				*issues = append(*issues, fmt.Sprintf("%s widened closed response enum to arbitrary values", path))
			} else {
				for _, val := range sortedMapKeys(currEnum) {
					if !baseEnum[val] {
						*issues = append(*issues, fmt.Sprintf("%s added new value %q to closed response enum", path, val))
					}
				}
			}
		}
	}

	// Format & pattern constraints.
	if dir == directionRequest {
		baseFmt := asString(baseSchema["format"])
		currFmt := asString(currSchema["format"])
		if currFmt != "" && currFmt != baseFmt {
			*issues = append(*issues, fmt.Sprintf("%s tightened format constraint from %q to %q", path, baseFmt, currFmt))
		}
		basePat := asString(baseSchema["pattern"])
		currPat := asString(currSchema["pattern"])
		if currPat != "" && currPat != basePat {
			*issues = append(*issues, fmt.Sprintf("%s changed pattern constraint to %q", path, currPat))
		}
		compareRequestNumericBounds(baseSchema, currSchema, path, issues)
	}

	// Object properties.
	baseProps := asMap(baseSchema["properties"])
	currProps := asMap(currSchema["properties"])
	baseReq := stringSliceSet(baseSchema["required"])
	currReq := stringSliceSet(currSchema["required"])
	currRejectsAdditional := isFalse(currSchema["additionalProperties"])
	baseRejectsAdditional := isFalse(baseSchema["additionalProperties"])

	if dir == directionRequest {
		if !baseRejectsAdditional && currRejectsAdditional {
			*issues = append(*issues, fmt.Sprintf("%s began rejecting unknown properties (additionalProperties: false)", path))
		}
		for _, prop := range sortedMapKeys(currProps) {
			_, existed := baseProps[prop]
			if !existed && currReq[prop] {
				*issues = append(*issues, fmt.Sprintf("%s added required property %q", path, prop))
				continue
			}
			if existed && !baseReq[prop] && currReq[prop] {
				*issues = append(*issues, fmt.Sprintf("%s changed property %q from optional to required", path, prop))
			}
			if existed {
				compareOpenAPISchema(asMap(baseProps[prop]), baseComponents, asMap(currProps[prop]), currComponents, dir, path+"."+prop, seen, issues)
			}
		}
		for _, prop := range sortedMapKeys(baseProps) {
			if _, exists := currProps[prop]; !exists && currRejectsAdditional {
				*issues = append(*issues, fmt.Sprintf("%s removed accepted property %q while additionalProperties is false", path, prop))
			}
		}
	} else {
		// Response: every property previously guaranteed required must still be required.
		for _, prop := range sortedMapKeys(baseProps) {
			currProp := asMap(currProps[prop])
			if currProp == nil {
				if baseReq[prop] {
					*issues = append(*issues, fmt.Sprintf("%s removed required response property %q", path, prop))
				}
				continue
			}
			if baseReq[prop] && !currReq[prop] {
				*issues = append(*issues, fmt.Sprintf("%s changed response property %q from required to optional", path, prop))
			}
			compareOpenAPISchema(asMap(baseProps[prop]), baseComponents, currProp, currComponents, dir, path+"."+prop, seen, issues)
		}
	}

	// Map additionalProperties schema.
	if baseAdd := asMap(baseSchema["additionalProperties"]); baseAdd != nil {
		if currAdd := asMap(currSchema["additionalProperties"]); currAdd != nil {
			compareOpenAPISchema(baseAdd, baseComponents, currAdd, currComponents, dir, path+".*", seen, issues)
		}
	}

	// Array items / prefixItems.
	if baseItems := asMap(baseSchema["items"]); baseItems != nil {
		if currItems := asMap(currSchema["items"]); currItems != nil {
			compareOpenAPISchema(baseItems, baseComponents, currItems, currComponents, dir, path+"[]", seen, issues)
		}
	}
	basePrefix := asSlice(baseSchema["prefixItems"])
	currPrefix := asSlice(currSchema["prefixItems"])
	if len(basePrefix) > 0 || len(currPrefix) > 0 {
		if len(basePrefix) != len(currPrefix) {
			*issues = append(*issues, fmt.Sprintf("%s changed tuple length from %d to %d", path, len(basePrefix), len(currPrefix)))
		} else {
			for i := range basePrefix {
				compareOpenAPISchema(asMap(basePrefix[i]), baseComponents, asMap(currPrefix[i]), currComponents, dir, fmt.Sprintf("%s[%d]", path, i), seen, issues)
			}
		}
	}
}

func compareOpenAPIOneOf(
	baseSchema map[string]any, baseOneOf []any, baseComponents map[string]any,
	currSchema map[string]any, currOneOf []any, currComponents map[string]any,
	dir schemaDirection, path string, seen map[string]bool, issues *[]string,
) {
	baseDisc := asString(asMap(baseSchema["discriminator"])["propertyName"])
	currDisc := asString(asMap(currSchema["discriminator"])["propertyName"])
	if baseDisc != "" && currDisc != "" && baseDisc != currDisc {
		*issues = append(*issues, fmt.Sprintf("%s changed discriminator from %q to %q", path, baseDisc, currDisc))
		return
	}
	disc := baseDisc
	if disc == "" {
		disc = currDisc
	}
	if disc == "" {
		if len(baseOneOf) != len(currOneOf) {
			*issues = append(*issues, fmt.Sprintf("%s changed union branches from %d to %d", path, len(baseOneOf), len(currOneOf)))
		}
		return
	}

	baseVars, baseOpen := indexDiscriminatedOneOf(baseOneOf, disc)
	currVars, currOpen := indexDiscriminatedOneOf(currOneOf, disc)

	if dir == directionRequest {
		if baseOpen && !currOpen {
			*issues = append(*issues, fmt.Sprintf("%s closed an open request union", path))
		}
		for _, tag := range sortedMapKeys(baseVars) {
			currV, ok := currVars[tag]
			if !ok {
				if !currOpen {
					*issues = append(*issues, fmt.Sprintf("%s removed accepted union variant %q", path, tag))
				}
				continue
			}
			compareOpenAPISchema(baseVars[tag], baseComponents, currV, currComponents, dir, path+"<"+tag+">", seen, issues)
		}
	} else {
		if !baseOpen && currOpen {
			*issues = append(*issues, fmt.Sprintf("%s widened closed response union to open union", path))
		}
		for _, tag := range sortedMapKeys(currVars) {
			baseV, ok := baseVars[tag]
			if !ok {
				if !baseOpen {
					*issues = append(*issues, fmt.Sprintf("%s added new variant %q to closed response union", path, tag))
				}
				continue
			}
			compareOpenAPISchema(baseV, baseComponents, currVars[tag], currComponents, dir, path+"<"+tag+">", seen, issues)
		}
	}
}

func indexDiscriminatedOneOf(items []any, disc string) (map[string]map[string]any, bool) {
	variants := map[string]map[string]any{}
	isOpen := false
	for _, raw := range items {
		m := asMap(raw)
		if m == nil {
			continue
		}
		props := asMap(m["properties"])
		discSchema := asMap(props[disc])
		if discSchema == nil {
			continue
		}
		if tag := asString(discSchema["const"]); tag != "" {
			variants[tag] = m
		} else if discSchema["not"] != nil {
			isOpen = true
		}
	}
	return variants, isOpen
}

func compareRequestNumericBounds(baseSchema, currSchema map[string]any, path string, issues *[]string) {
	checkMin := func(key string) {
		if currVal, ok := asFloat(currSchema[key]); ok {
			baseVal, hadBase := asFloat(baseSchema[key])
			if !hadBase || currVal > baseVal {
				*issues = append(*issues, fmt.Sprintf("%s tightened %s to %v", path, key, currVal))
			}
		}
	}
	checkMax := func(key string) {
		if currVal, ok := asFloat(currSchema[key]); ok {
			baseVal, hadBase := asFloat(baseSchema[key])
			if !hadBase || currVal < baseVal {
				*issues = append(*issues, fmt.Sprintf("%s tightened %s to %v", path, key, currVal))
			}
		}
	}
	checkMin("minimum")
	checkMax("maximum")
	checkMin("minLength")
	checkMax("maxLength")
	checkMin("minItems")
	checkMax("maxItems")
	if asBool(currSchema["uniqueItems"]) && !asBool(baseSchema["uniqueItems"]) {
		*issues = append(*issues, fmt.Sprintf("%s enabled uniqueItems constraint", path))
	}
}

func resolveOpenAPIRef(ref string, components map[string]any) map[string]any {
	name, ok := strings.CutPrefix(ref, "#/components/schemas/")
	if !ok || components == nil {
		return nil
	}
	return asMap(components[name])
}

func indexOpenAPIParams(raw any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, item := range asSlice(raw) {
		m := asMap(item)
		if m == nil {
			continue
		}
		in := asString(m["in"])
		name := asString(m["name"])
		if in != "" && name != "" {
			out[in+":"+name] = m
		}
	}
	return out
}

func isOpenAPIHTTPMethod(method string) bool {
	switch strings.ToLower(method) {
	case "get", "post", "put", "patch", "delete", "head", "options":
		return true
	default:
		return false
	}
}

func isSuccessStatus(code string) bool {
	return len(code) == 3 && code[0] == '2'
}

func schemaTypeSet(raw any) map[string]bool {
	out := map[string]bool{}
	switch typed := raw.(type) {
	case string:
		if typed != "" {
			out[typed] = true
		}
	case []string:
		for _, s := range typed {
			if s != "" {
				out[s] = true
			}
		}
	case []any:
		for _, item := range typed {
			if s, ok := item.(string); ok && s != "" {
				out[s] = true
			}
		}
	}
	return out
}

func typeAcceptedBy(t string, allowed map[string]bool) bool {
	if allowed[t] {
		return true
	}
	// JSON number accepts integer values.
	if t == "integer" && allowed["number"] {
		return true
	}
	return false
}

func formatTypeSet(set map[string]bool) string {
	return strings.Join(sortedMapKeys(set), "|")
}

func stringSliceSet(raw any) map[string]bool {
	out := map[string]bool{}
	switch typed := raw.(type) {
	case []string:
		for _, s := range typed {
			out[s] = true
		}
	case []any:
		for _, item := range typed {
			if s, ok := item.(string); ok {
				out[s] = true
			}
		}
	}
	return out
}

func asMap(v any) map[string]any {
	if v == nil {
		return nil
	}
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}

func nestedMap(m map[string]any, keys ...string) map[string]any {
	curr := m
	for _, k := range keys {
		curr = asMap(curr[k])
		if curr == nil {
			return nil
		}
	}
	return curr
}

func asSlice(v any) []any {
	switch typed := v.(type) {
	case []any:
		return typed
	case []map[string]any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = item
		}
		return out
	case []string:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = item
		}
		return out
	default:
		return nil
	}
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asBool(v any) bool {
	b, _ := v.(bool)
	return b
}

func isFalse(v any) bool {
	b, ok := v.(bool)
	return ok && !b
}

func asFloat(v any) (float64, bool) {
	switch typed := v.(type) {
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case float64:
		if math.IsNaN(typed) || math.IsInf(typed, 0) {
			return 0, false
		}
		return typed, true
	case string:
		f, err := strconv.ParseFloat(typed, 64)
		if err != nil {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}
