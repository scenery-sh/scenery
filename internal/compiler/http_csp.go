package compiler

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"scenery.sh/internal/graph"
)

// ResolvedFrontendCSPPolicy is a validated, canonicalized Content-Security-Policy
// ready to be projected into the runtime host bundle.
type ResolvedFrontendCSPPolicy struct {
	Directives map[string][]string
	ReportOnly bool
	Nonce      bool
}

// ResolvedFrontendCSP holds the validated production frontend CSP and optional
// development override policy.
type ResolvedFrontendCSP struct {
	Prod ResolvedFrontendCSPPolicy
	Dev  *ResolvedFrontendCSPPolicy
}

var cspTopLevelSourceListAttrs = map[string]string{
	"default_src":     "default-src",
	"script_src":      "script-src",
	"style_src":       "style-src",
	"img_src":         "img-src",
	"connect_src":     "connect-src",
	"font_src":        "font-src",
	"media_src":       "media-src",
	"object_src":      "object-src",
	"frame_src":       "frame-src",
	"child_src":       "child-src",
	"worker_src":      "worker-src",
	"manifest_src":    "manifest-src",
	"base_uri":        "base-uri",
	"form_action":     "form-action",
	"frame_ancestors": "frame-ancestors",
}

var cspValuelessDirectives = map[string]bool{
	"upgrade-insecure-requests": true,
	"block-all-mixed-content":   true,
}

var cspAllowedDirectives = map[string]bool{
	"default-src":               true,
	"script-src":                true,
	"script-src-elem":           true,
	"script-src-attr":           true,
	"style-src":                 true,
	"style-src-elem":            true,
	"style-src-attr":            true,
	"img-src":                   true,
	"connect-src":               true,
	"font-src":                  true,
	"media-src":                 true,
	"object-src":                true,
	"frame-src":                 true,
	"child-src":                 true,
	"worker-src":                true,
	"manifest-src":              true,
	"fenced-frame-src":          true,
	"base-uri":                  true,
	"sandbox":                   true,
	"form-action":               true,
	"frame-ancestors":           true,
	"report-uri":                true,
	"report-to":                 true,
	"upgrade-insecure-requests": true,
	"block-all-mixed-content":   true,
	"require-trusted-types-for": true,
	"trusted-types":             true,
}

type parsedCSPBlock struct {
	directives       map[string][]string
	removed          map[string]bool
	reportOnly       bool
	hasReportOnly    bool
	nonce            bool
	hasNonce         bool
	hasAnyDirectives bool
}

func validateHTTPFrontendCSPs(resources []Resource) []Diagnostic {
	var diagnostics []Diagnostic
	var owner string
	for _, res := range resources {
		if res.Kind != "scenery.http-gateway" {
			continue
		}
		raw, exists := res.Spec["frontend_csp"]
		if !exists || raw == nil {
			continue
		}
		if owner != "" {
			diagnostics = append(diagnostics, Diagnostic{
				Code:     "SCN2124",
				Severity: "error",
				Message:  "at most one HTTP gateway may declare frontend_csp",
				Address:  res.Address,
				Related:  []Related{{Address: owner}},
			})
			continue
		}
		owner = res.Address
		_, diags := parseHTTPFrontendCSP(res.Address, raw)
		diagnostics = append(diagnostics, diags...)
	}
	return diagnostics
}

// ResolveFrontendCSP extracts and resolves the declarative frontend CSP from
// compiled manifest resources. Returns nil when no gateway declares frontend_csp.
func ResolveFrontendCSP(resources []graph.Resource) (*ResolvedFrontendCSP, error) {
	var resolved *ResolvedFrontendCSP
	for _, res := range resources {
		if res.Kind != "scenery.http-gateway" {
			continue
		}
		raw, exists := res.Spec["frontend_csp"]
		if !exists || raw == nil {
			continue
		}
		if resolved != nil {
			return nil, fmt.Errorf("multiple HTTP gateways declare frontend_csp")
		}
		parsed, diags := parseHTTPFrontendCSP(res.Address, raw)
		if len(diags) > 0 {
			return nil, fmt.Errorf("invalid frontend_csp on %s: %s", res.Address, diags[0].Message)
		}
		resolved = parsed
	}
	return resolved, nil
}

func parseHTTPFrontendCSP(address string, raw any) (*ResolvedFrontendCSP, []Diagnostic) {
	block, ok := raw.(map[string]any)
	if !ok {
		return nil, []Diagnostic{{
			Code:     "SCN2124",
			Severity: "error",
			Message:  "frontend_csp must be a block",
			Address:  address,
		}}
	}

	prodParsed, diagnostics := parseCSPPolicyBlock(address, "frontend_csp", block)
	if !prodParsed.hasAnyDirectives {
		diagnostics = append(diagnostics, Diagnostic{
			Code:     "SCN2124",
			Severity: "error",
			Message:  "frontend_csp must declare at least one CSP directive",
			Address:  address,
		})
	}

	prod := ResolvedFrontendCSPPolicy{
		Directives: prodParsed.directives,
		ReportOnly: prodParsed.reportOnly,
		Nonce:      prodParsed.nonce,
	}
	diagnostics = append(diagnostics, validateResolvedCSPPolicy(address, "frontend_csp", prod)...)

	var dev *ResolvedFrontendCSPPolicy
	if rawDev, hasDev := block["dev"]; hasDev && rawDev != nil {
		devMap, ok := rawDev.(map[string]any)
		if !ok {
			diagnostics = append(diagnostics, Diagnostic{
				Code:     "SCN2124",
				Severity: "error",
				Message:  "frontend_csp.dev must be a block",
				Address:  address,
			})
		} else {
			devParsed, devDiags := parseCSPPolicyBlock(address, "frontend_csp.dev", devMap)
			diagnostics = append(diagnostics, devDiags...)
			mergedDirectives := make(map[string][]string, len(prod.Directives)+len(devParsed.directives))
			for k, v := range prod.Directives {
				mergedDirectives[k] = slices.Clone(v)
			}
			for k := range devParsed.removed {
				delete(mergedDirectives, k)
			}
			for k, v := range devParsed.directives {
				mergedDirectives[k] = slices.Clone(v)
			}
			merged := ResolvedFrontendCSPPolicy{
				Directives: mergedDirectives,
				ReportOnly: prod.ReportOnly,
				Nonce:      prod.Nonce,
			}
			if devParsed.hasReportOnly {
				merged.ReportOnly = devParsed.reportOnly
			}
			if devParsed.hasNonce {
				merged.Nonce = devParsed.nonce
			}
			if len(merged.Directives) == 0 {
				diagnostics = append(diagnostics, Diagnostic{
					Code:     "SCN2124",
					Severity: "error",
					Message:  "frontend_csp.dev must leave at least one CSP directive",
					Address:  address,
				})
			}
			diagnostics = append(diagnostics, validateResolvedCSPPolicy(address, "frontend_csp.dev", merged)...)
			dev = &merged
		}
	}

	if len(diagnostics) > 0 {
		return nil, diagnostics
	}
	return &ResolvedFrontendCSP{Prod: prod, Dev: dev}, nil
}

func parseCSPPolicyBlock(address, scope string, block map[string]any) (parsedCSPBlock, []Diagnostic) {
	parsed := parsedCSPBlock{
		directives: make(map[string][]string),
		removed:    make(map[string]bool),
	}
	var diagnostics []Diagnostic
	fromAttr := make(map[string]bool)

	addErr := func(msg string) {
		diagnostics = append(diagnostics, Diagnostic{
			Code:     "SCN2124",
			Severity: "error",
			Message:  msg,
			Address:  address,
		})
	}

	if rawReportOnly, exists := block["report_only"]; exists && rawReportOnly != nil {
		b, ok := rawReportOnly.(bool)
		if !ok {
			addErr(fmt.Sprintf("%s.report_only must be a boolean", scope))
		} else {
			parsed.reportOnly = b
			parsed.hasReportOnly = true
		}
	}

	if rawNonce, exists := block["nonce"]; exists && rawNonce != nil {
		b, ok := rawNonce.(bool)
		if !ok {
			addErr(fmt.Sprintf("%s.nonce must be a boolean", scope))
		} else {
			parsed.nonce = b
			parsed.hasNonce = true
		}
	}

	if rawUpgrade, exists := block["upgrade_insecure_requests"]; exists && rawUpgrade != nil {
		b, ok := rawUpgrade.(bool)
		if !ok {
			addErr(fmt.Sprintf("%s.upgrade_insecure_requests must be a boolean", scope))
		} else {
			fromAttr["upgrade-insecure-requests"] = true
			if b {
				parsed.directives["upgrade-insecure-requests"] = []string{}
				parsed.hasAnyDirectives = true
			} else {
				parsed.removed["upgrade-insecure-requests"] = true
			}
		}
	}

	attrNames := slices.Collect(maps.Keys(cspTopLevelSourceListAttrs))
	sort.Strings(attrNames)
	for _, attr := range attrNames {
		rawVal, exists := block[attr]
		if !exists || rawVal == nil {
			continue
		}
		directive := cspTopLevelSourceListAttrs[attr]
		fromAttr[directive] = true
		tokens, err := parseCSPDirectiveTokens(directive, rawVal, false)
		if err != nil {
			addErr(fmt.Sprintf("%s.%s: %s", scope, attr, err.Error()))
			continue
		}
		parsed.directives[directive] = tokens
		parsed.hasAnyDirectives = true
	}

	if rawDirectives, exists := block["directives"]; exists && rawDirectives != nil {
		dirMap, ok := rawDirectives.(map[string]any)
		if !ok {
			addErr(fmt.Sprintf("%s.directives must be an object mapping directive names to source values", scope))
		} else {
			keys := slices.Collect(maps.Keys(dirMap))
			sort.Strings(keys)
			for _, rawName := range keys {
				rawVal := dirMap[rawName]
				canonical, err := normalizeCSPDirectiveName(rawName)
				if err != nil {
					addErr(fmt.Sprintf("%s.directives.%s: %s", scope, rawName, err.Error()))
					continue
				}
				if fromAttr[canonical] {
					addErr(fmt.Sprintf("%s defines directive %q both as an attribute and in directives", scope, canonical))
					continue
				}
				if _, dup := parsed.directives[canonical]; dup || parsed.removed[canonical] {
					addErr(fmt.Sprintf("%s.directives contains duplicate directive %q", scope, canonical))
					continue
				}
				if cspValuelessDirectives[canonical] {
					enabled, err := parseValuelessCSPDirective(canonical, rawVal)
					if err != nil {
						addErr(fmt.Sprintf("%s.directives.%s: %s", scope, rawName, err.Error()))
						continue
					}
					if enabled {
						parsed.directives[canonical] = []string{}
						parsed.hasAnyDirectives = true
					} else {
						parsed.removed[canonical] = true
					}
					continue
				}
				tokens, err := parseCSPDirectiveTokens(canonical, rawVal, true)
				if err != nil {
					addErr(fmt.Sprintf("%s.directives.%s: %s", scope, rawName, err.Error()))
					continue
				}
				parsed.directives[canonical] = tokens
				parsed.hasAnyDirectives = true
			}
		}
	}

	return parsed, diagnostics
}

func normalizeCSPDirectiveName(raw string) (string, error) {
	if containsInvalidCSPHeaderChars(raw) {
		return "", fmt.Errorf("directive name %q contains invalid characters", raw)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed != raw {
		return "", fmt.Errorf("directive name %q must be a trimmed standard CSP directive", raw)
	}
	canonical := strings.ToLower(strings.ReplaceAll(trimmed, "_", "-"))
	if !cspAllowedDirectives[canonical] {
		return "", fmt.Errorf("unsupported CSP directive %q", raw)
	}
	return canonical, nil
}

func parseValuelessCSPDirective(directive string, raw any) (bool, error) {
	switch v := raw.(type) {
	case bool:
		return v, nil
	case string:
		if containsInvalidCSPHeaderChars(v) || strings.TrimSpace(v) != "" {
			return false, fmt.Errorf("valueless directive %q cannot have a value", directive)
		}
		return true, nil
	case []any:
		if len(v) > 0 {
			return false, fmt.Errorf("valueless directive %q cannot have values", directive)
		}
		return true, nil
	default:
		return false, fmt.Errorf("valueless directive %q must be a boolean or empty list", directive)
	}
}

func parseCSPDirectiveTokens(directive string, raw any, allowString bool) ([]string, error) {
	allowEmpty := directive == "sandbox"
	switch v := raw.(type) {
	case string:
		if !allowString {
			return nil, fmt.Errorf("must be a list of source strings")
		}
		if containsInvalidCSPHeaderChars(v) {
			return nil, fmt.Errorf("contains forbidden header or directive delimiter characters")
		}
		tokens := strings.Fields(v)
		if len(tokens) == 0 && !allowEmpty {
			return nil, fmt.Errorf("must specify at least one source value")
		}
		for _, tok := range tokens {
			if err := validateCSPToken(tok); err != nil {
				return nil, err
			}
		}
		return tokens, nil
	case []any:
		if len(v) == 0 && !allowEmpty {
			return nil, fmt.Errorf("must specify at least one source value")
		}
		tokens := make([]string, 0, len(v))
		for _, item := range v {
			str, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("source values must be strings")
			}
			if err := validateCSPToken(str); err != nil {
				return nil, err
			}
			tokens = append(tokens, str)
		}
		return tokens, nil
	default:
		if allowString {
			return nil, fmt.Errorf("must be a list of source strings or a space-separated string")
		}
		return nil, fmt.Errorf("must be a list of source strings")
	}
}

func validateCSPToken(token string) error {
	if token == "" {
		return fmt.Errorf("source value must not be empty")
	}
	if containsInvalidCSPHeaderChars(token) {
		return fmt.Errorf("source value %q contains forbidden header or directive delimiter characters", token)
	}
	for i := 0; i < len(token); i++ {
		if token[i] == ' ' || token[i] == '\t' {
			return fmt.Errorf("source value %q must be a single token without whitespace", token)
		}
	}
	return nil
}

func containsInvalidCSPHeaderChars(value string) bool {
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c == '\r' || c == '\n' || c == 0 || c == ';' || c == ',' || c == 0x7f || (c < 0x20 && c != '\t') {
			return true
		}
	}
	return false
}

var cspNoncePlaceholderDirectives = map[string]bool{
	"default-src":     true,
	"script-src":      true,
	"script-src-elem": true,
	"style-src":       true,
	"style-src-elem":  true,
}

func cspTokensContainNonce(tokens []string) bool {
	for _, tok := range tokens {
		if strings.EqualFold(tok, "'nonce'") {
			return true
		}
	}
	return false
}

func cspTokensAreNone(tokens []string) bool {
	return len(tokens) == 1 && strings.EqualFold(tokens[0], "'none'")
}

func effectiveCSPScriptDirective(directives map[string][]string) (string, []string, bool) {
	for _, name := range []string{"script-src-elem", "script-src", "default-src"} {
		if tokens, ok := directives[name]; ok {
			return name, tokens, true
		}
	}
	return "", nil, false
}

func validateResolvedCSPPolicy(address, scope string, policy ResolvedFrontendCSPPolicy) []Diagnostic {
	var diagnostics []Diagnostic
	addErr := func(msg string) {
		diagnostics = append(diagnostics, Diagnostic{
			Code:     "SCN2124",
			Severity: "error",
			Message:  msg,
			Address:  address,
		})
	}

	names := slices.Collect(maps.Keys(policy.Directives))
	sort.Strings(names)
	hasPlaceholder := false
	for _, name := range names {
		tokens := policy.Directives[name]
		if !cspTokensContainNonce(tokens) {
			continue
		}
		hasPlaceholder = true
		if !cspNoncePlaceholderDirectives[name] {
			addErr(fmt.Sprintf("%s cannot use 'nonce' placeholder in non-element directive %q", scope, name))
		}
	}
	if hasPlaceholder && !policy.Nonce {
		addErr(fmt.Sprintf("%s uses 'nonce' placeholder without nonce = true", scope))
	}

	scriptElem, hasScriptElem := policy.Directives["script-src-elem"]
	scriptSrc, hasScriptSrc := policy.Directives["script-src"]
	styleElem, hasStyleElem := policy.Directives["style-src-elem"]
	styleSrc, hasStyleSrc := policy.Directives["style-src"]
	defaultSrc, hasDefaultSrc := policy.Directives["default-src"]

	if hasScriptSrc && cspTokensContainNonce(scriptSrc) && hasScriptElem && !cspTokensContainNonce(scriptElem) {
		addErr(fmt.Sprintf("%s uses shadowed 'nonce' placeholder in script-src while script-src-elem overrides it without 'nonce'", scope))
	}
	if hasStyleSrc && cspTokensContainNonce(styleSrc) && hasStyleElem && !cspTokensContainNonce(styleElem) {
		addErr(fmt.Sprintf("%s uses shadowed 'nonce' placeholder in style-src while style-src-elem overrides it without 'nonce'", scope))
	}
	if hasDefaultSrc && cspTokensContainNonce(defaultSrc) && (hasScriptElem || hasScriptSrc) && (hasStyleElem || hasStyleSrc) {
		addErr(fmt.Sprintf("%s uses shadowed 'nonce' placeholder in default-src while both script and style directives override it", scope))
	}

	if policy.Nonce {
		if effectiveName, tokens, ok := effectiveCSPScriptDirective(policy.Directives); ok && cspTokensAreNone(tokens) {
			addErr(fmt.Sprintf("%s cannot enable nonce = true when effective script directive %s is ['none']", scope, effectiveName))
		}
	}
	return diagnostics
}
