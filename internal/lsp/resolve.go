package lsp

import (
	"encoding/json"
	"net/url"
	"path/filepath"
	"strings"

	"scenery.sh/internal/graph"
	"scenery.sh/internal/scn"
)

func uriToPath(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "file" {
		return raw
	}
	return filepath.Clean(u.Path)
}

func pathToURI(path string) string {
	abs, err := filepath.Abs(path)
	if err == nil {
		path = abs
	}
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(path)}).String()
}

func scnRangeToLSP(r *scn.Range) Range {
	if r == nil {
		return Range{}
	}
	return Range{
		Start: Position{Line: max(0, r.Start.Line), Character: max(0, r.Start.Column)},
		End:   Position{Line: max(0, r.End.Line), Character: max(0, r.End.Column)},
	}
}

func lspSeverity(sev string) int {
	switch strings.ToLower(strings.TrimSpace(sev)) {
	case "warning":
		return 2
	case "info":
		return 3
	default:
		return 1
	}
}

func symbolKindForBlock(blockType string) int {
	switch blockType {
	case "service", "module":
		return 2 // Module
	case "operation":
		return 12 // Function
	case "record", "union":
		return 23 // Struct
	case "enum":
		return 10 // Enum
	case "event":
		return 24 // Event
	default:
		return 5 // Class
	}
}

func tokenAtPosition(text string, pos Position) string {
	lines := strings.Split(text, "\n")
	if pos.Line < 0 || pos.Line >= len(lines) {
		return ""
	}
	line := lines[pos.Line]
	if len(line) == 0 {
		return ""
	}
	col := min(max(pos.Character, 0), len(line)-1)
	if !isTokenChar(line[col]) && col > 0 && isTokenChar(line[col-1]) {
		col--
	}
	if !isTokenChar(line[col]) {
		return ""
	}
	start := col
	for start > 0 && isTokenChar(line[start-1]) {
		start--
	}
	end := col + 1
	for end < len(line) && isTokenChar(line[end]) {
		end++
	}
	return line[start:end]
}

func prefixBeforePosition(text string, pos Position) string {
	lines := strings.Split(text, "\n")
	if pos.Line < 0 || pos.Line >= len(lines) {
		return ""
	}
	line := lines[pos.Line]
	col := min(max(pos.Character, 0), len(line))
	start := col
	for start > 0 && isTokenChar(line[start-1]) {
		start--
	}
	return line[start:col]
}

func isTokenChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '.'
}

func moduleForFile(appRoot, filePath string, manifest *graph.Manifest) string {
	if appRoot == "" {
		return "app"
	}
	rel, err := filepath.Rel(appRoot, filePath)
	if err != nil {
		return "app"
	}
	rel = filepath.ToSlash(rel)
	if rel == scn.AppFilename {
		return "app"
	}
	dir := filepath.ToSlash(filepath.Dir(rel))
	for _, res := range manifest.Resources {
		if res.Kind == "scenery.module" {
			if pkgRoot, _ := res.Spec["workspace_package_root"].(string); filepath.ToSlash(pkgRoot) == dir {
				return res.Name
			}
		}
	}
	return "app"
}

func moduleDirectory(appRoot, moduleName string, manifest *graph.Manifest) string {
	if appRoot == "" || moduleName == "" || moduleName == "app" {
		return appRoot
	}
	for _, res := range manifest.Resources {
		if res.Kind == "scenery.module" && res.Name == moduleName {
			if pkgRoot, _ := res.Spec["workspace_package_root"].(string); pkgRoot != "" {
				return filepath.Join(appRoot, filepath.FromSlash(pkgRoot))
			}
		}
	}
	return filepath.Join(appRoot, filepath.FromSlash(moduleName))
}

func resolveTokenResource(token, currentModule string, manifest *graph.Manifest) (graph.Resource, bool) {
	byAddr := make(map[string]graph.Resource, len(manifest.Resources))
	for _, res := range manifest.Resources {
		byAddr[res.Address] = res
	}
	parts := strings.Split(token, ".")
	if len(parts) >= 3 && parts[0] == "module" {
		modName, expName := parts[1], parts[2]
		if modRes, ok := byAddr[graph.ResourceAddress("app", "module", modName)]; ok {
			if exports, ok := modRes.Spec["exports"].(map[string]any); ok {
				if ref := refStringFromAny(exports[expName]); ref != "" {
					if target, exists := byAddr[ref]; exists {
						return target, true
					}
				}
			}
		}
	}
	if len(parts) == 2 {
		kind, name := parts[0], parts[1]
		if target, ok := byAddr[graph.ResourceAddress(currentModule, kind, name)]; ok {
			return target, true
		}
		if target, ok := byAddr[graph.ResourceAddress("app", kind, name)]; ok {
			return target, true
		}
	}
	return graph.Resource{}, false
}

func resourceLocation(appRoot string, res graph.Resource, manifest *graph.Manifest) (Location, bool) {
	srcID := res.Origin.SourceID
	if srcID == "" && res.Origin.DeclarationRange != nil {
		srcID = res.Origin.DeclarationRange.SourceID
	}
	rec, ok := manifest.SourceMap[srcID]
	if !ok || rec.URI == "" {
		return Location{}, false
	}
	return Location{
		URI:   pathToURI(filepath.Join(appRoot, filepath.FromSlash(rec.URI))),
		Range: scnRangeToLSP(res.Origin.DeclarationRange),
	}, true
}

func refStringFromAny(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	s, _ := m["$ref"].(string)
	return s
}

func qualifyAddress(module, ref, defaultKind string) string {
	if strings.Contains(ref, "/") {
		return ref
	}
	if kind, name, ok := strings.Cut(ref, "."); ok {
		return graph.ResourceAddress(module, kind, name)
	}
	if ref != "" && defaultKind != "" {
		return graph.ResourceAddress(module, defaultKind, ref)
	}
	return ref
}

func specNamedChildren(spec map[string]any, key string) []map[string]any {
	switch v := spec[key].(type) {
	case map[string]any:
		return []map[string]any{v}
	case []any:
		var out []map[string]any
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	default:
		return nil
	}
}

func formatTypeValue(v any) string {
	if ref := refStringFromAny(v); ref != "" {
		return ref
	}
	if s, ok := v.(string); ok {
		return s
	}
	if m, ok := v.(map[string]any); ok {
		if expr, _ := m["$expression"].(string); expr != "" {
			return expr
		}
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}
