package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"scenery.sh/internal/graph"
)

type contractLiftOptions struct {
	ModulePath string
	Types      []string
	Write      bool
	AppRoot    string
	JSON       bool
}

type liftedRecord struct {
	GoName string        `json:"go_name"`
	Name   string        `json:"name"`
	Fields []liftedField `json:"fields"`
	SCN    string        `json:"scn"`
}

type liftedField struct {
	Name     string `json:"name"`
	WireName string `json:"wire_name,omitempty"`
	Type     string `json:"type"`
}

func contractCommand(args []string) error {
	return runContractCommand(os.Stdout, args)
}

func runContractCommand(stdout io.Writer, args []string) error {
	if len(args) == 0 {
		return usageErrorf("usage: scenery contract lift <module-dir> [--type <Name>] [--write] [--app-root <path>] [-o human|json]")
	}
	switch args[0] {
	case "lift":
		return runContractLift(stdout, args[1:])
	default:
		return usageErrorf("unknown contract subcommand %q; expected lift", args[0])
	}
}

type multiStringFlag []string

func (m *multiStringFlag) String() string { return strings.Join(*m, ",") }
func (m *multiStringFlag) Set(value string) error {
	for part := range strings.SplitSeq(value, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			*m = append(*m, trimmed)
		}
	}
	return nil
}

func parseContractLiftArgs(args []string) (contractLiftOptions, error) {
	var opts contractLiftOptions
	var types multiStringFlag
	flags := newCLIFlagSet("contract lift")
	flags.Var(&types, "type", "Exported Go struct name to lift (repeatable or comma-separated)")
	flags.BoolVar(&opts.Write, "write", false, "Append lifted records that are not yet declared to <module>/package.scn")
	flags.StringVar(&opts.AppRoot, "app-root", "", "Application root directory")
	registerJSONOutput(flags, &opts.JSON)
	positional, err := parseCLIFlags(flags, args)
	if err != nil {
		return opts, usageErrorf("%v", err)
	}
	if len(positional) != 1 {
		return opts, usageErrorf("scenery contract lift requires exactly one <module-dir> argument")
	}
	opts.ModulePath = positional[0]
	opts.Types = types
	return opts, nil
}

func runContractLift(stdout io.Writer, args []string) error {
	opts, err := parseContractLiftArgs(args)
	if err != nil {
		return err
	}
	dir := opts.ModulePath
	if !filepath.IsAbs(dir) && strings.TrimSpace(opts.AppRoot) != "" {
		dir = filepath.Join(opts.AppRoot, dir)
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return preconditionErrorf("module directory %q does not exist", opts.ModulePath)
	}

	records, err := liftGoStructsToRecords(dir, opts.Types)
	if err != nil {
		return err
	}

	var appended []string
	var skipped []string
	packagePath := filepath.Join(dir, "package.scn")
	if opts.Write {
		existing, readErr := os.ReadFile(packagePath)
		if readErr != nil && !os.IsNotExist(readErr) {
			return readErr
		}
		declared := declaredRecordNames(string(existing))
		var toAppend bytes.Buffer
		if len(existing) > 0 && !bytes.HasSuffix(existing, []byte("\n")) {
			toAppend.WriteByte('\n')
		}
		for _, rec := range records {
			if declared[rec.Name] {
				skipped = append(skipped, rec.Name)
				continue
			}
			appended = append(appended, rec.Name)
			toAppend.WriteByte('\n')
			toAppend.WriteString(rec.SCN)
			toAppend.WriteByte('\n')
		}
		if len(appended) > 0 {
			updated := append(existing, toAppend.Bytes()...)
			if err := os.WriteFile(packagePath, updated, 0o644); err != nil {
				return err
			}
		}
	}

	if opts.JSON {
		envelope := newCLIEnvelope(true, map[string]any{
			"module_path": opts.ModulePath,
			"records":     records,
			"written":     opts.Write,
			"appended":    appended,
			"skipped":     skipped,
		}, []graph.Diagnostic{})
		return json.NewEncoder(stdout).Encode(envelope)
	}

	if opts.Write {
		_, _ = fmt.Fprintf(stdout, "Lifted %d record(s) into %s (appended=%d, skipped=%d)\n", len(records), packagePath, len(appended), len(skipped))
		return nil
	}
	for i, rec := range records {
		if i > 0 {
			_, _ = fmt.Fprintln(stdout)
		}
		_, _ = fmt.Fprintln(stdout, rec.SCN)
	}
	return nil
}

var existingRecordPattern = regexp.MustCompile(`(?m)^record\s+"([a-z][a-z0-9_]*)"\s*\{`)

func declaredRecordNames(content string) map[string]bool {
	out := map[string]bool{}
	for _, match := range existingRecordPattern.FindAllStringSubmatch(content, -1) {
		out[match[1]] = true
	}
	return out
}

func liftGoStructsToRecords(dir string, selectedTypes []string) ([]liftedRecord, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	rawStructs := map[string]*ast.StructType{}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, parseErr := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if parseErr != nil {
			return nil, fmt.Errorf("parse %s: %w", name, parseErr)
		}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue
			}
			for _, spec := range gen.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok || ts.Name == nil || !ts.Name.IsExported() {
					continue
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok {
					continue
				}
				rawStructs[ts.Name.Name] = st
			}
		}
	}

	explicitFilter := map[string]bool{}
	for _, t := range selectedTypes {
		explicitFilter[t] = true
	}

	// Collect candidate struct names in deterministic order.
	var names []string
	for name, st := range rawStructs {
		if len(explicitFilter) > 0 {
			if explicitFilter[name] {
				names = append(names, name)
			}
			continue
		}
		if shouldSkipInferredStruct(name, st) {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)

	if len(explicitFilter) > 0 {
		for _, want := range selectedTypes {
			if _, ok := rawStructs[want]; !ok {
				return nil, preconditionErrorf("exported Go struct %q not found in %s", want, dir)
			}
		}
	}

	// Expand transitively referenced local structs when explicit --type is given.
	selectedSet := map[string]bool{}
	for _, n := range names {
		selectedSet[n] = true
	}
	if len(explicitFilter) > 0 {
		queue := append([]string(nil), names...)
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, ref := range referencedLocalIdents(rawStructs[cur]) {
				if _, exists := rawStructs[ref]; exists && !selectedSet[ref] {
					selectedSet[ref] = true
					names = append(names, ref)
					queue = append(queue, ref)
				}
			}
		}
		sort.Strings(names)
	}

	lift := goRecordLift{named: map[string]string{}, reserved: map[string]bool{}}
	for name := range rawStructs {
		lift.reserved[goStructToSnake(name)] = true
	}
	for _, name := range names {
		lift.named[name] = goStructToSnake(name)
	}

	for _, name := range names {
		rec := lift.record(name, lift.named[name], rawStructs[name])
		if len(rec.Fields) == 0 && len(explicitFilter) == 0 {
			continue
		}
		lift.records = append(lift.records, rec)
	}
	return lift.records, nil
}

func shouldSkipInferredStruct(name string, st *ast.StructType) bool {
	for _, suffix := range []string{"Service", "Server", "Client", "Store", "Handler", "Runtime", "Manager", "Worker"} {
		if name == suffix || strings.HasSuffix(name, suffix) {
			return true
		}
	}
	if st.Fields == nil {
		return true
	}
	exportedCount := 0
	for _, f := range st.Fields.List {
		if len(f.Names) == 0 {
			continue
		}
		for _, ident := range f.Names {
			if !ident.IsExported() {
				continue
			}
			if !isLiftableGoType(f.Type) {
				return true
			}
			exportedCount++
		}
	}
	return exportedCount == 0
}

func isLiftableGoType(expr ast.Expr) bool {
	switch t := expr.(type) {
	case *ast.Ident:
		return true
	case *ast.StarExpr:
		return isLiftableGoType(t.X)
	case *ast.ArrayType:
		return isLiftableGoType(t.Elt)
	case *ast.MapType:
		if keyIdent, ok := t.Key.(*ast.Ident); !ok || keyIdent.Name != "string" {
			return false
		}
		return isLiftableGoType(t.Value)
	case *ast.SelectorExpr:
		return true
	case *ast.StructType:
		for _, field := range t.Fields.List {
			_, _, skip := parseJSONStructTag(field.Tag)
			if !skip && slices.ContainsFunc(field.Names, (*ast.Ident).IsExported) && !isLiftableGoType(field.Type) {
				return false
			}
		}
		return true
	case *ast.ParenExpr:
		return isLiftableGoType(t.X)
	case *ast.InterfaceType:
		return t.Methods == nil || len(t.Methods.List) == 0
	default:
		return false
	}
}

func referencedLocalIdents(expr ast.Expr) []string {
	switch t := expr.(type) {
	case *ast.Ident:
		if t.IsExported() {
			return []string{t.Name}
		}
	case *ast.StarExpr:
		return referencedLocalIdents(t.X)
	case *ast.ArrayType:
		return referencedLocalIdents(t.Elt)
	case *ast.MapType:
		return referencedLocalIdents(t.Value)
	case *ast.ParenExpr:
		return referencedLocalIdents(t.X)
	case *ast.StructType:
		var refs []string
		for _, field := range t.Fields.List {
			_, _, skip := parseJSONStructTag(field.Tag)
			if !skip && slices.ContainsFunc(field.Names, (*ast.Ident).IsExported) {
				refs = append(refs, referencedLocalIdents(field.Type)...)
			}
		}
		return refs
	}
	return nil
}

type goRecordLift struct {
	named    map[string]string
	reserved map[string]bool
	records  []liftedRecord
}

func (lift *goRecordLift) record(goName, recName string, st *ast.StructType) liftedRecord {
	var fields []liftedField
	if st.Fields != nil {
		for _, f := range st.Fields.List {
			if len(f.Names) == 0 {
				continue
			}
			tagName, omitempty, skip := parseJSONStructTag(f.Tag)
			if skip {
				continue
			}
			for _, ident := range f.Names {
				if !ident.IsExported() {
					continue
				}
				fieldName := goStructToSnake(ident.Name)
				wireName := tagName
				if wireName == "" {
					wireName = ident.Name
				}
				if isValidSceneryFieldName(wireName) {
					fieldName, wireName = wireName, ""
				}
				scnType := lift.fieldType(f.Type, goName+"."+ident.Name, recName+"_"+fieldName)
				if omitempty && !strings.HasPrefix(scnType, "optional(") {
					scnType = "optional(" + scnType + ")"
				}
				fields = append(fields, liftedField{
					Name:     fieldName,
					WireName: wireName,
					Type:     scnType,
				})
			}
		}
	}
	return liftedRecord{
		GoName: goName,
		Name:   recName,
		Fields: fields,
		SCN:    renderLiftedRecordSCN(recName, fields),
	}
}

func parseJSONStructTag(tag *ast.BasicLit) (name string, omitempty, skip bool) {
	if tag == nil {
		return "", false, false
	}
	raw, err := strconv.Unquote(tag.Value)
	if err != nil {
		return "", false, false
	}
	jsonTag := reflect.StructTag(raw).Get("json")
	if jsonTag == "-" {
		return "", false, true
	}
	if jsonTag == "" {
		return "", false, false
	}
	parts := strings.Split(jsonTag, ",")
	name = strings.TrimSpace(parts[0])
	omitempty = slices.Contains(parts[1:], "omitempty")
	return name, omitempty, false
}

func (lift *goRecordLift) fieldType(expr ast.Expr, goPath, recordName string) string {
	switch t := expr.(type) {
	case *ast.ParenExpr:
		return lift.fieldType(t.X, goPath, recordName)
	case *ast.Ident:
		switch t.Name {
		case "string":
			return "string"
		case "bool":
			return "bool"
		case "int", "int64":
			return "int64"
		case "int32":
			return "int32"
		case "uint32":
			return "uint32"
		case "uint", "uint64":
			return "uint64"
		case "float32":
			return "float32"
		case "float64":
			return "float64"
		case "any":
			return "json"
		default:
			if rec, ok := lift.named[t.Name]; ok {
				return "record." + rec
			}
			return "json"
		}
	case *ast.StarExpr:
		inner := lift.fieldType(t.X, goPath, recordName)
		if strings.HasPrefix(inner, "nullable(") {
			return inner
		}
		return "nullable(" + inner + ")"
	case *ast.ArrayType:
		if ident, ok := t.Elt.(*ast.Ident); ok && ident.Name == "byte" {
			return "bytes"
		}
		return "list(" + lift.fieldType(t.Elt, goPath, recordName) + ")"
	case *ast.MapType:
		if keyIdent, ok := t.Key.(*ast.Ident); ok && keyIdent.Name == "string" {
			valType := lift.fieldType(t.Value, goPath, recordName)
			if valType == "json" {
				return "json"
			}
			return "map(" + valType + ")"
		}
		return "json"
	case *ast.StructType:
		// Embedded fields can change the set of JSON object keys through promotion.
		for _, field := range t.Fields.List {
			if _, _, skip := parseJSONStructTag(field.Tag); len(field.Names) == 0 && !skip {
				return "json"
			}
		}
		name := recordName
		for suffix := 2; lift.reserved[name]; suffix++ {
			name = fmt.Sprintf("%s_%d", recordName, suffix)
		}
		lift.reserved[name] = true
		rec := lift.record(goPath, name, t)
		lift.records = append(lift.records, rec)
		return "record." + name
	case *ast.SelectorExpr:
		if pkg, ok := t.X.(*ast.Ident); ok {
			full := pkg.Name + "." + t.Sel.Name
			switch full {
			case "time.Time":
				return "datetime"
			case "json.RawMessage":
				return "json"
			case "uuid.UUID":
				return "uuid"
			}
		}
		return "json"
	default:
		return "json"
	}
}

func renderLiftedRecordSCN(name string, fields []liftedField) string {
	var b strings.Builder
	fmt.Fprintf(&b, "record %q {\n", name)
	for _, field := range fields {
		if field.WireName != "" {
			fmt.Fprintf(&b, "  field %q {\n    type      = %s\n    wire_name = %q\n  }\n", field.Name, field.Type, field.WireName)
		} else {
			fmt.Fprintf(&b, "  field %q { type = %s }\n", field.Name, field.Type)
		}
	}
	b.WriteByte('}')
	return b.String()
}

func goStructToSnake(input string) string {
	runes := []rune(input)
	var out strings.Builder
	for i, r := range runes {
		if unicode.IsUpper(r) {
			if i > 0 {
				prev := runes[i-1]
				nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
				if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
					out.WriteByte('_')
				}
			}
			out.WriteRune(unicode.ToLower(r))
		} else if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			out.WriteRune(r)
		} else {
			out.WriteByte('_')
		}
	}
	result := strings.Trim(out.String(), "_")
	for strings.Contains(result, "__") {
		result = strings.ReplaceAll(result, "__", "_")
	}
	return result
}

func isValidSceneryFieldName(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if i == 0 && (r < 'a' || r > 'z') {
			return false
		}
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}
	return true
}
