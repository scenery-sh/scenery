package compiler

import (
	"fmt"
	"strings"
)

type canonicalRateLimit struct {
	limit         int
	windowSeconds int
	burst         int
	key           string
	bucket        string
}

func parseBindingRateLimit(protocol string, rl map[string]any, authentication string) (canonicalRateLimit, bool) {
	var parsed canonicalRateLimit
	hasPerMinute := rl["per_minute"] != nil
	hasPerHour := rl["per_hour"] != nil
	if hasPerMinute == hasPerHour {
		return canonicalRateLimit{}, false
	}
	if hasPerMinute {
		v, ok := integerValue(rl["per_minute"])
		if !ok || v <= 0 || v > 1_000_000 {
			return canonicalRateLimit{}, false
		}
		parsed.limit = v
		parsed.windowSeconds = 60
	} else {
		v, ok := integerValue(rl["per_hour"])
		if !ok || v <= 0 || v > 10_000_000 {
			return canonicalRateLimit{}, false
		}
		parsed.limit = v
		parsed.windowSeconds = 3600
	}
	if rl["burst"] != nil {
		b, ok := integerValue(rl["burst"])
		if !ok || b <= 0 || b > 1_000_000 {
			return canonicalRateLimit{}, false
		}
		parsed.burst = b
	} else {
		parsed.burst = min(parsed.limit, 1_000_000)
	}
	key := stringValue(rl["key"])
	if key == "" {
		if protocol == "http" && authentication == "std.authentication.none" {
			key = "ip"
		} else {
			key = "user"
		}
	}
	parsed.key = key
	parsed.bucket = strings.TrimSpace(stringValue(rl["bucket"]))
	return parsed, true
}

func validRateLimitBucketName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	if name[0] < 'a' || name[0] > 'z' {
		return false
	}
	for i := 1; i < len(name); i++ {
		c := name[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

func validateBindingRateLimit(binding Resource, protocol string, container map[string]any, authentication string) []Diagnostic {
	raw, exists := container["rate_limit"]
	if !exists || raw == nil {
		return nil
	}
	rl, ok := raw.(map[string]any)
	if !ok {
		return []Diagnostic{{Code: "SCN2115", Severity: "error", Message: "rate_limit must be a block", Address: binding.Address}}
	}
	var diagnostics []Diagnostic
	hasPerMinute := rl["per_minute"] != nil
	hasPerHour := rl["per_hour"] != nil
	switch {
	case !hasPerMinute && !hasPerHour:
		diagnostics = append(diagnostics, Diagnostic{Code: "SCN2115", Severity: "error", Message: "rate_limit must specify per_minute or per_hour", Address: binding.Address})
	case hasPerMinute && hasPerHour:
		diagnostics = append(diagnostics, Diagnostic{Code: "SCN2115", Severity: "error", Message: "rate_limit cannot specify both per_minute and per_hour", Address: binding.Address})
	case hasPerMinute:
		perMinute, ok := integerValue(rl["per_minute"])
		if !ok || perMinute <= 0 || perMinute > 1_000_000 {
			diagnostics = append(diagnostics, Diagnostic{Code: "SCN2115", Severity: "error", Message: "rate_limit per_minute must be an integer between 1 and 1000000", Address: binding.Address})
		}
	default:
		perHour, ok := integerValue(rl["per_hour"])
		if !ok || perHour <= 0 || perHour > 10_000_000 {
			diagnostics = append(diagnostics, Diagnostic{Code: "SCN2115", Severity: "error", Message: "rate_limit per_hour must be an integer between 1 and 10000000", Address: binding.Address})
		}
	}
	if rl["burst"] != nil {
		burst, ok := integerValue(rl["burst"])
		if !ok || burst <= 0 || burst > 1_000_000 {
			diagnostics = append(diagnostics, Diagnostic{Code: "SCN2115", Severity: "error", Message: "rate_limit burst must be an integer between 1 and 1000000", Address: binding.Address})
		}
	}
	key := stringValue(rl["key"])
	if key != "" && key != "user" && key != "tenant" && key != "api_key" && key != "ip" && key != "global" {
		diagnostics = append(diagnostics, Diagnostic{Code: "SCN2115", Severity: "error", Message: "rate_limit key must be one of user, tenant, api_key, ip, or global", Address: binding.Address})
	}
	if protocol == "http" && authentication == "std.authentication.none" && key != "" && key != "ip" && key != "global" {
		diagnostics = append(diagnostics, Diagnostic{Code: "SCN2115", Severity: "error", Message: "anonymous HTTP bindings only support rate_limit key = \"ip\" or \"global\"", Address: binding.Address})
	}
	if protocol == "mcp" && key == "ip" {
		diagnostics = append(diagnostics, Diagnostic{Code: "SCN2115", Severity: "error", Message: "MCP bindings do not support rate_limit key = \"ip\"", Address: binding.Address})
	}
	if rl["bucket"] != nil {
		bucket := stringValue(rl["bucket"])
		if bucket == "" || bucket != strings.TrimSpace(bucket) || !validRateLimitBucketName(bucket) {
			diagnostics = append(diagnostics, Diagnostic{Code: "SCN2115", Severity: "error", Message: "rate_limit bucket must match ^[a-z][a-z0-9._-]{0,63}$", Address: binding.Address})
		}
	}
	return diagnostics
}

func validateRateLimitBuckets(resources []Resource) []Diagnostic {
	type bucketOwner struct {
		address string
		spec    canonicalRateLimit
	}
	owners := map[string]bucketOwner{}
	var diagnostics []Diagnostic
	for _, resource := range resources {
		if resource.Kind != "scenery.binding" {
			continue
		}
		protocol := stringValue(resource.Spec["protocol"])
		var container map[string]any
		switch protocol {
		case "http":
			container, _ = resource.Spec["http"].(map[string]any)
		case "mcp":
			container, _ = resource.Spec["mcp"].(map[string]any)
		default:
			continue
		}
		if container == nil {
			continue
		}
		rl, ok := container["rate_limit"].(map[string]any)
		if !ok || rl == nil {
			continue
		}
		parsed, ok := parseBindingRateLimit(protocol, rl, refOrString(resource.Spec["authentication"]))
		if !ok || parsed.bucket == "" || !validRateLimitBucketName(parsed.bucket) {
			continue
		}
		existing, seen := owners[parsed.bucket]
		if !seen {
			owners[parsed.bucket] = bucketOwner{address: resource.Address, spec: parsed}
			continue
		}
		if existing.spec != parsed {
			diagnostics = append(diagnostics, Diagnostic{
				Code:     "SCN2115",
				Severity: "error",
				Message:  fmt.Sprintf("rate_limit bucket %q conflicts with %s: shared buckets must declare identical rate, burst, and key", parsed.bucket, existing.address),
				Address:  resource.Address,
				Related:  []Related{{Address: existing.address}},
			})
		}
	}
	return diagnostics
}
