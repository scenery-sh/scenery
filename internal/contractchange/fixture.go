package contractchange

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"scenery.sh/internal/graph"
)

// Schema-bound HTTP response fixtures are the only user files `scenery change
// --fix` rewrites. A fixture opts in explicitly through its file suffix and a
// header naming the HTTP binding response whose JSON body it holds:
//
//	{
//	  "scenery_fixture": {"binding": "items/binding/create_item_http", "response": "ok"},
//	  "body": {"id": "42"}
//	}
//
// The response must be a `codec = "json"` body taken from a whole operation
// result (`from = result.<name>`), so the body schema is exactly that result
// type in the current effective contract.
const (
	FixtureSuffix    = ".scenery-fixture.json"
	FixtureHeaderKey = "scenery_fixture"
	FixtureBodyKey   = "body"
	maxFixtureBytes  = 8 << 20
)

// Action kinds and statuses reported by `scenery change`.
const (
	ActionRegenerate    = "regenerate"
	ActionFixtureRetype = "fixture_json_retype"

	StatusPlanned = "planned"
	StatusApplied = "applied"
)

// FixtureFile is one discovered fixture candidate.
type FixtureFile struct {
	Path    string // slash-separated, relative to the application root
	Bytes   []byte
	Mode    fs.FileMode
	Symlink bool
	TooBig  bool
}

// Action is one mechanical edit `scenery change --fix` performs.
type Action struct {
	Kind         string      `json:"kind"`
	Path         string      `json:"path"`
	Status       string      `json:"status"`
	Binding      string      `json:"binding,omitempty"`
	Response     string      `json:"response,omitempty"`
	Edits        []ValueEdit `json:"edits,omitempty"`
	BeforeDigest string      `json:"-"`
	After        []byte      `json:"-"`
	Mode         uint32      `json:"-"`
}

// ValueEdit is one JSON value rewritten inside a fixture.
type ValueEdit struct {
	Pointer string `json:"pointer"` // RFC 6901 pointer inside the file
	Field   string `json:"field"`   // record address + "." + field name
	Before  string `json:"before"`
	After   string `json:"after"`
}

// Refusal is a fixture `scenery change --fix` will not touch. Any refusal
// blocks the whole --fix run before it writes anything.
type Refusal struct {
	Path    string `json:"path"`
	Rule    string `json:"rule"`
	Pointer string `json:"pointer,omitempty"`
	Message string `json:"message"`
}

// DigestBytes is the content digest used to guard planned edits against
// concurrent modification.
func DigestBytes(value []byte) string {
	sum := sha256.Sum256(value)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// DiscoverFixtures finds every *.scenery-fixture.json file under root,
// skipping hidden directories and dependency trees. Symlinks are reported, not
// followed, so the planner can refuse them.
func DiscoverFixtures(root string) ([]FixtureFile, error) {
	var out []FixtureFile
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := entry.Name()
		if entry.IsDir() {
			if path != root && (strings.HasPrefix(name, ".") || name == "node_modules" || name == "vendor" || name == "target") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, FixtureSuffix) {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		file := FixtureFile{Path: filepath.ToSlash(rel)}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		file.Mode = info.Mode()
		switch {
		case info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsRegular():
			file.Symlink = true
		case info.Size() > maxFixtureBytes:
			file.TooBig = true
		default:
			if file.Bytes, err = os.ReadFile(path); err != nil {
				return err
			}
		}
		out = append(out, file)
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, err
}

// retypeRule is a field change with a provable value conversion.
type retypeRule struct {
	target   string // int32 | uint32
	optional bool
}

// fieldKey identifies a record field across baseline and current.
func fieldKey(record, field string) string { return record + "\x00" + field }

// supportedRetype reports whether a JSON string holding a canonical decimal
// integer converts losslessly to the new wire type. int64/uint64 stay JSON
// strings on the wire, so only 32-bit targets need a migration.
func supportedRetype(before, after string) (retypeRule, bool) {
	for _, target := range []string{"int32", "uint32"} {
		if before == "string" && after == target {
			return retypeRule{target: target}, true
		}
		if before == "optional(string)" && after == "optional("+target+")" {
			return retypeRule{target: target, optional: true}, true
		}
	}
	return retypeRule{}, false
}

type fixturePlanner struct {
	base, curr manifestIndex
	validator  *wireValidator
	retype     map[string]retypeRule
	// unsupported holds field-level changes no fixture rewrite can prove.
	unsupported map[string]Change
	// requiredAdded holds new non-optional fields a fixture cannot invent.
	requiredAdded map[string]Change
	affected      map[string]bool // record/union/enum addresses with any field change
}

// PlanFixtureMigrations plans byte-preserving rewrites of bound HTTP response
// fixtures for supported field retypes in changes. Files with any doubt are
// refused instead of edited.
func PlanFixtureMigrations(baseline, current *graph.Manifest, changes []Change, files []FixtureFile) ([]Action, []Refusal) {
	p := fixturePlanner{
		base: newManifestIndex(baseline), curr: newManifestIndex(current),
		retype: map[string]retypeRule{}, unsupported: map[string]Change{}, requiredAdded: map[string]Change{}, affected: map[string]bool{},
	}
	p.validator = newWireValidator(current, p.curr)
	for _, c := range changes {
		if c.ResourceKind == "operation" {
			continue
		}
		p.affected[c.Resource] = true
		key := fieldKey(c.Resource, c.Member)
		switch c.Kind {
		case KindFieldTypeChanged:
			if rule, ok := supportedRetype(c.Before, c.After); ok {
				p.retype[key] = rule
			} else {
				p.unsupported[key] = c
			}
		case KindFieldRemoved, KindFieldWireNameChanged:
			p.unsupported[key] = c
		case KindFieldAdded:
			if head, _ := splitTypeExpr(c.After); head != "optional" {
				p.requiredAdded[key] = c
			}
		}
	}
	actions, refusals := []Action{}, []Refusal{}
	for _, file := range files {
		action, fileRefusals := p.planFile(file)
		if len(fileRefusals) > 0 {
			refusals = append(refusals, fileRefusals...)
			continue
		}
		if action != nil {
			actions = append(actions, *action)
		}
	}
	return actions, refusals
}

type fixtureEdit struct {
	node *jsonNode
	edit ValueEdit
}

type fixtureWalk struct {
	file     FixtureFile
	edits    []fixtureEdit
	refusals []Refusal
}

func (w *fixtureWalk) refuse(rule, pointer, format string, args ...any) {
	w.refusals = append(w.refusals, Refusal{Path: w.file.Path, Rule: rule, Pointer: pointer, Message: fmt.Sprintf(format, args...)})
}

func (p fixturePlanner) planFile(file FixtureFile) (*Action, []Refusal) {
	w := &fixtureWalk{file: file}
	switch {
	case file.Symlink:
		w.refuse("unsupported_file", "", "fixture is a symlink or not a regular file")
		return nil, w.refusals
	case file.TooBig:
		w.refuse("unsupported_file", "", "fixture exceeds %d bytes", maxFixtureBytes)
		return nil, w.refusals
	}
	root, err := parseJSONSpans(file.Bytes)
	if err != nil {
		w.refuse("invalid_json", "", "fixture is not unambiguous JSON: %v", err)
		return nil, w.refusals
	}
	binding, response, ok := p.readHeader(w, root)
	if !ok {
		return nil, w.refusals
	}
	resultType, module, failure := responseType(p.curr, binding, response)
	if failure != nil {
		w.refuse(failure.rule, failure.pointer, "%s in the current contract", failure.message)
		return nil, w.refusals
	}
	// The same binding response resolved in the baseline gives the body's
	// previous type; when it cannot be resolved, no conversion is proven.
	base := typeSide{}
	if baseType, baseModule, failure := responseType(p.base, binding, response); failure == nil {
		base = typeSide{baseModule, baseType, true}
	}
	body := root.member(FixtureBodyKey)
	p.walkValue(w, base, typeSide{module, resultType, true}, body, "/"+FixtureBodyKey)
	if len(w.refusals) > 0 {
		return nil, w.refusals
	}
	if len(w.edits) == 0 {
		return nil, nil
	}
	sort.Slice(w.edits, func(i, j int) bool { return w.edits[i].node.Start < w.edits[j].node.Start })
	after := make([]byte, 0, len(file.Bytes))
	cursor := 0
	edits := make([]ValueEdit, 0, len(w.edits))
	for _, e := range w.edits {
		after = append(after, file.Bytes[cursor:e.node.Start]...)
		after = append(after, e.edit.After...)
		cursor = e.node.End
		edits = append(edits, e.edit)
	}
	after = append(after, file.Bytes[cursor:]...)
	rewritten, err := parseJSONSpans(after)
	if err != nil {
		w.refuse("internal", "", "rewritten fixture is not valid JSON: %v", err)
		return nil, w.refusals
	}
	// The whole rewritten body must satisfy the current response schema,
	// including constraints, before anything is published.
	newBody := rewritten.member(FixtureBodyKey)
	if err := p.validator.validate(module, resultType, after[newBody.Start:newBody.End]); err != nil {
		w.refuse("schema_violation", "/"+FixtureBodyKey, "rewritten body does not satisfy the current %s response schema: %v", resultType, err)
		return nil, w.refusals
	}
	return &Action{
		Kind: ActionFixtureRetype, Path: file.Path, Status: StatusPlanned, Binding: binding, Response: response,
		Edits: edits, BeforeDigest: DigestBytes(file.Bytes), After: after, Mode: uint32(file.Mode.Perm()),
	}, nil
}

func (p fixturePlanner) readHeader(w *fixtureWalk, root *jsonNode) (binding, response string, ok bool) {
	if root.Kind != 'o' {
		w.refuse("unknown_source", "", "fixture must be an object with %q and %q", FixtureHeaderKey, FixtureBodyKey)
		return "", "", false
	}
	for _, m := range root.Members {
		if m.Key != FixtureHeaderKey && m.Key != FixtureBodyKey {
			w.refuse("unknown_source", "/"+escapePointer(m.Key), "unexpected top-level key %q", m.Key)
		}
	}
	header := root.member(FixtureHeaderKey)
	if header == nil || header.Kind != 'o' || root.member(FixtureBodyKey) == nil {
		w.refuse("unknown_source", "", "fixture must declare %q {binding, response} and %q", FixtureHeaderKey, FixtureBodyKey)
		return "", "", false
	}
	values := map[string]string{}
	for _, m := range header.Members {
		if m.Key != "binding" && m.Key != "response" {
			w.refuse("unknown_source", "/"+FixtureHeaderKey+"/"+escapePointer(m.Key), "unexpected header key %q", m.Key)
			continue
		}
		var text string
		if m.Value.Kind != 's' || json.Unmarshal(w.file.Bytes[m.Value.Start:m.Value.End], &text) != nil || strings.TrimSpace(text) == "" {
			w.refuse("unknown_source", "/"+FixtureHeaderKey+"/"+m.Key, "header %q must be a non-empty string", m.Key)
			continue
		}
		values[m.Key] = text
	}
	if len(w.refusals) > 0 {
		return "", "", false
	}
	if values["binding"] == "" || values["response"] == "" {
		w.refuse("unknown_source", "/"+FixtureHeaderKey, "header must name both binding and response")
		return "", "", false
	}
	return values["binding"], values["response"], true
}

// responseFailure explains why a binding response cannot carry a fixture.
type responseFailure struct {
	rule, pointer, message string
}

// responseType resolves binding+response in one revision to the operation
// result type that the HTTP JSON body carries verbatim.
func responseType(idx manifestIndex, bindingAddr, responseName string) (string, string, *responseFailure) {
	pointer := "/" + FixtureHeaderKey
	binding, ok := idx.byAddress[bindingAddr]
	if !ok || binding.Kind != "scenery.binding" {
		return "", "", &responseFailure{"unknown_binding", pointer + "/binding", fmt.Sprintf("binding %q does not exist", bindingAddr)}
	}
	httpSpec, _ := binding.Spec["http"].(map[string]any)
	var response map[string]any
	for _, item := range children(httpSpec, "response") {
		if stringField(item, "name") == responseName {
			response = item
		}
	}
	if response == nil {
		return "", "", &responseFailure{"unknown_binding", pointer + "/response", fmt.Sprintf("binding %q has no HTTP response %q", bindingAddr, responseName)}
	}
	body, _ := response["body"].(map[string]any)
	from := TypeText(body["from"])
	variant, isResult := strings.CutPrefix(from, "result.")
	if stringField(body, "codec") != "json" || !isResult || strings.Contains(variant, ".") {
		return "", "", &responseFailure{"unsupported_response", pointer + "/response",
			fmt.Sprintf("response %q body is not a whole JSON operation result (codec %q, from %q)", responseName, stringField(body, "codec"), from)}
	}
	opRef := TypeText(binding.Spec["operation"])
	opName, _ := strings.CutPrefix(opRef, "operation.")
	operation, ok := idx.byAddress[graph.ResourceAddress(binding.Module, "operation", opName)]
	if !ok || operation.Kind != "scenery.operation" {
		return "", "", &responseFailure{"unknown_binding", pointer + "/binding", fmt.Sprintf("binding %q operation %q cannot be resolved", bindingAddr, opRef)}
	}
	for _, item := range children(operation.Spec, "result") {
		if stringField(item, "name") == variant {
			return TypeText(item["type"]), operation.Module, nil
		}
	}
	return "", "", &responseFailure{"unknown_binding", pointer + "/response", fmt.Sprintf("operation %s has no result %q", operation.Address, variant)}
}

// typeSide is one revision's view of the value at a fixture position. A side
// with known == false has no proven baseline identity for that position.
type typeSide struct {
	module, expr string
	known        bool
}

// reachesChange reports whether a type expression can reach any changed type.
func (p fixturePlanner) reachesChange(idx manifestIndex, side typeSide) bool {
	if !side.known {
		return false
	}
	found := false
	idx.walkType(side.module, side.expr, "", map[string]bool{}, func(addr, _ string) {
		if p.affected[addr] {
			found = true
		}
	})
	return found
}

// walkValue walks a fixture value with its baseline and current types side by
// side. A conversion is planned only where both revisions name the same record
// field (address, name and wire name); elsewhere a pending conversion is
// refused rather than guessed.
func (p fixturePlanner) walkValue(w *fixtureWalk, base, curr typeSide, node *jsonNode, pointer string) {
	if node == nil || !p.reachesChange(p.curr, curr) && !p.reachesChange(p.base, base) {
		return
	}
	head, args := splitTypeExpr(curr.expr)
	if base.known {
		if baseHead, baseArgs := splitTypeExpr(base.expr); baseHead == "optional" && len(baseArgs) == 1 {
			base.expr = baseArgs[0]
		}
	}
	if head == "optional" && len(args) == 1 {
		if node.Kind == 'l' && string(w.file.Bytes[node.Start:node.End]) == "null" {
			return
		}
		p.walkValue(w, base, typeSide{curr.module, args[0], true}, node, pointer)
		return
	}
	if len(args) > 0 {
		w.refuse("unsupported_path", pointer, "changed fields are reachable through %s; only records and optional records are migrated", curr.expr)
		return
	}
	res, ok := p.curr.resolveNamed(curr.module, head)
	if !ok {
		return
	}
	if res.Kind != "scenery.record" {
		w.refuse("unsupported_path", pointer, "changed %s %s is not migrated automatically", shortKind(res.Kind), res.Address)
		return
	}
	if node.Kind != 'o' {
		w.refuse("invalid_value", pointer, "expected a JSON object for %s", res.Address)
		return
	}
	// The baseline record must be the very same record for its fields to keep
	// their identity; a binding or field that now points at another record is
	// a remap no fixture rewrite can prove.
	var baseFields map[string]map[string]any
	if base.known {
		if baseHead, baseArgs := splitTypeExpr(base.expr); len(baseArgs) == 0 {
			if old, ok := p.base.resolveNamed(base.module, baseHead); ok && old.Address == res.Address && old.Kind == res.Kind {
				baseFields = map[string]map[string]any{}
				for _, field := range children(old.Spec, "field") {
					baseFields[stringField(field, "name")] = field
				}
			}
		}
	}
	known := map[string]bool{}
	for _, field := range children(res.Spec, "field") {
		name := stringField(field, "name")
		wire := wireName(field)
		known[wire] = true
		childPointer := pointer + "/" + escapePointer(wire)
		child := node.member(wire)
		key := fieldKey(res.Address, name)
		currChild := typeSide{res.Module, TypeText(field["type"]), true}
		baseChild := typeSide{}
		if old := baseFields[name]; old != nil && wireName(old) == wire {
			baseChild = typeSide{res.Module, TypeText(old["type"]), true}
		}
		if rule, ok := p.retype[key]; ok {
			proven := false
			if baseChild.known {
				pair, ok := supportedRetype(baseChild.expr, currChild.expr)
				proven = ok && pair == rule
			}
			p.retypeValue(w, res.Address+"."+name, rule, proven, child, childPointer)
			continue
		}
		if c, ok := p.requiredAdded[key]; ok && child == nil {
			w.refuse("missing_value", childPointer, "%s; a fixture value cannot be invented", c.Summary)
			continue
		}
		if c, ok := p.unsupported[key]; ok && child != nil {
			w.refuse("unsupported_change", childPointer, "%s; no provable value migration", c.Summary)
			continue
		}
		p.walkValue(w, baseChild, currChild, child, childPointer)
	}
	// Members of fields that no longer exist under their baseline wire name.
	if old, ok := p.base.byAddress[res.Address]; ok {
		for _, field := range children(old.Spec, "field") {
			wire := wireName(field)
			if known[wire] || node.member(wire) == nil {
				continue
			}
			if c, ok := p.unsupported[fieldKey(res.Address, stringField(field, "name"))]; ok {
				w.refuse("unsupported_change", pointer+"/"+escapePointer(wire), "%s; no provable value migration", c.Summary)
			}
		}
	}
}

var canonicalInteger = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)

// retypeValue plans one string-to-integer conversion. Without proven field
// identity (proven == false) only already-migrated values are accepted.
func (p fixturePlanner) retypeValue(w *fixtureWalk, field string, rule retypeRule, proven bool, node *jsonNode, pointer string) {
	if node == nil {
		if !rule.optional {
			w.refuse("missing_value", pointer, "required field %s is missing", field)
		}
		return
	}
	raw := string(w.file.Bytes[node.Start:node.End])
	switch node.Kind {
	case 'l':
		if rule.optional && raw == "null" {
			return
		}
		w.refuse("invalid_value", pointer, "%s must be %s, found %s", field, rule.target, raw)
	case 'n':
		// Already migrated: accept only a canonical in-range integer.
		if _, err := parseTarget(raw, rule.target); err != nil {
			w.refuse("invalid_value", pointer, "%s value %s is not a valid %s: %v", field, raw, rule.target, err)
		}
	case 's':
		if !proven {
			w.refuse("ambiguous_mapping", pointer, "%s value %s cannot be converted: the field has no proven baseline identity at this position (binding, response or enclosing record changed)", field, raw)
			return
		}
		var text string
		if err := json.Unmarshal([]byte(raw), &text); err != nil {
			w.refuse("invalid_value", pointer, "%s string cannot be decoded", field)
			return
		}
		digits, err := parseTarget(text, rule.target)
		if err != nil {
			w.refuse(errorRule(err), pointer, "%s value %s cannot become %s: %v", field, raw, rule.target, err)
			return
		}
		w.edits = append(w.edits, fixtureEdit{node: node, edit: ValueEdit{Pointer: pointer, Field: field, Before: raw, After: digits}})
	default:
		w.refuse("invalid_value", pointer, "%s must be a string-encoded or JSON %s, found %s", field, rule.target, raw)
	}
}

type overflowError struct{ target string }

func (e overflowError) Error() string { return "out of range for " + e.target }

func errorRule(err error) string {
	if _, ok := errors.AsType[overflowError](err); ok {
		return "overflow"
	}
	return "invalid_value"
}

// parseTarget accepts only canonical decimal integers ("-0", "+1", "01",
// "1.0" and exponents are refused) and checks the target range.
func parseTarget(text, target string) (string, error) {
	if !canonicalInteger.MatchString(text) || text == "-0" {
		return "", fmt.Errorf("not a canonical decimal integer")
	}
	switch target {
	case "int32":
		if _, err := strconv.ParseInt(text, 10, 32); err != nil {
			return "", overflowError{target}
		}
	case "uint32":
		if strings.HasPrefix(text, "-") {
			return "", overflowError{target}
		}
		if _, err := strconv.ParseUint(text, 10, 32); err != nil {
			return "", overflowError{target}
		}
	default:
		return "", fmt.Errorf("unsupported target %s", target)
	}
	return text, nil
}

func wireName(field map[string]any) string {
	if name := stringField(field, "wire_name"); name != "" {
		return name
	}
	return stringField(field, "name")
}

func escapePointer(token string) string {
	return strings.ReplaceAll(strings.ReplaceAll(token, "~", "~0"), "/", "~1")
}
