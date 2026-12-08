package lsp

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

// locateHandlerDefinition resolves a handler method or constructor name to its
// implementing source file and 0-indexed LSP range across Go, Rust, TS/JS, and
// Python modules.
func locateHandlerDefinition(moduleDir, runtimeName, symbol string) (Location, bool) {
	symbol = strings.TrimSpace(symbol)
	if moduleDir == "" || symbol == "" {
		return Location{}, false
	}
	switch strings.ToLower(strings.TrimSpace(runtimeName)) {
	case "", "go":
		return locateGoSymbol(moduleDir, symbol)
	case "rust":
		return locateRustSymbol(moduleDir, symbol)
	case "ts", "js":
		return locateJSSymbol(moduleDir, symbol)
	case "python":
		return locatePythonSymbol(moduleDir, symbol)
	default:
		return Location{}, false
	}
}

func locateGoSymbol(dir, symbol string) (Location, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return Location{}, false
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		fullPath := filepath.Join(dir, name)
		file, err := parser.ParseFile(fset, fullPath, nil, 0)
		if err != nil {
			continue
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name == nil || fn.Name.Name != symbol {
				continue
			}
			start := fset.Position(fn.Name.Pos())
			end := fset.Position(fn.Name.End())
			return Location{
				URI: pathToURI(fullPath),
				Range: Range{
					Start: Position{Line: max(0, start.Line-1), Character: max(0, start.Column-1)},
					End:   Position{Line: max(0, end.Line-1), Character: max(0, end.Column-1)},
				},
			}, true
		}
	}
	return Location{}, false
}

func locateRustSymbol(dir, symbol string) (Location, bool) {
	candidates := []string{symbol}
	if snake := toSnakeCase(symbol); snake != symbol {
		candidates = append(candidates, snake)
	}
	var patterns []*regexp.Regexp
	for _, name := range candidates {
		patterns = append(patterns, regexp.MustCompile(`\b(?:pub(?:\([^)]*\))?\s+)?(?:async\s+)?fn\s+`+regexp.QuoteMeta(name)+`\b`))
	}
	return scanDirForPatterns(filepath.Join(dir, "src"), []string{".rs"}, patterns)
}

func locateJSSymbol(dir, symbol string) (Location, bool) {
	quoted := regexp.QuoteMeta(symbol)
	patterns := []*regexp.Regexp{
		regexp.MustCompile(`\b(?:export\s+)?(?:async\s+)?function\s+` + quoted + `\b`),
		regexp.MustCompile(`\b(?:export\s+)?(?:const|let|var)\s+` + quoted + `\s*=`),
		regexp.MustCompile(`^\s*(?:public\s+|private\s+|protected\s+)?(?:async\s+)?` + quoted + `\s*\(`),
	}
	return scanDirForPatterns(dir, []string{".ts", ".mts", ".js", ".mjs"}, patterns)
}

func locatePythonSymbol(dir, symbol string) (Location, bool) {
	candidates := []string{symbol}
	if snake := toSnakeCase(symbol); snake != symbol {
		candidates = append(candidates, snake)
	}
	var patterns []*regexp.Regexp
	for _, name := range candidates {
		patterns = append(patterns, regexp.MustCompile(`^\s*(?:async\s+)?def\s+`+regexp.QuoteMeta(name)+`\s*\(`))
	}
	return scanDirForPatterns(dir, []string{".py"}, patterns)
}

func scanDirForPatterns(dir string, exts []string, patterns []*regexp.Regexp) (Location, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return Location{}, false
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		matchedExt := false
		for _, ext := range exts {
			if strings.HasSuffix(name, ext) {
				matchedExt = true
				break
			}
		}
		if !matchedExt {
			continue
		}
		fullPath := filepath.Join(dir, name)
		raw, err := os.ReadFile(fullPath)
		if err != nil {
			continue
		}
		lines := strings.Split(string(raw), "\n")
		for lineIdx, line := range lines {
			for _, re := range patterns {
				if loc := re.FindStringIndex(line); loc != nil {
					return Location{
						URI: pathToURI(fullPath),
						Range: Range{
							Start: Position{Line: lineIdx, Character: loc[0]},
							End:   Position{Line: lineIdx, Character: loc[1]},
						},
					}, true
				}
			}
		}
	}
	return Location{}, false
}

func toSnakeCase(s string) string {
	var b strings.Builder
	for i, r := range s {
		if unicode.IsUpper(r) {
			if i > 0 {
				b.WriteByte('_')
			}
			b.WriteRune(unicode.ToLower(r))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}
