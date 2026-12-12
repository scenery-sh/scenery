package contractchange

import (
	"strings"
	"testing"

	"scenery.sh/internal/graph"
)

func ref(value string) map[string]any { return map[string]any{"$ref": value} }

func field(name, typ string) map[string]any {
	if strings.Contains(typ, "(") {
		return map[string]any{"name": name, "type": map[string]any{"$expression": typ}}
	}
	return map[string]any{"name": name, "type": ref(typ)}
}

// testManifest builds an items module with get_item returning record.item,
// which nests an optional record.detail and a list of record.tag.
func testManifest(idType, countType string) *graph.Manifest {
	res := func(kind, name string, spec map[string]any) graph.Resource {
		return graph.Resource{Address: "items/" + kind + "/" + name, Kind: "scenery." + kind, Name: name, Module: "items", Spec: spec}
	}
	return &graph.Manifest{Resources: []graph.Resource{
		res("record", "item", map[string]any{"field": []any{field("id", idType), field("note", "optional(string)"), field("detail", "optional(record.detail)"), field("tags", "list(record.tag)")}}),
		res("record", "detail", map[string]any{"field": []any{field("count", countType)}}),
		res("record", "tag", map[string]any{"field": field("name", "string")}),
		res("operation", "get_item", map[string]any{"input": ref("record.tag"), "result": map[string]any{"name": "ok", "type": ref("record.item")}}),
		res("binding", "get_item_http", map[string]any{
			"operation": ref("operation.get_item"),
			"http": map[string]any{"response": []any{
				map[string]any{"name": "ok", "body": map[string]any{"codec": "json", "from": ref("result.ok")}},
				map[string]any{"name": "internal", "body": map[string]any{"codec": "problem_json", "from": ref("system.problem")}},
			}},
		}),
	}}
}

func TestDiffReportsFieldRetypeWithOperationPath(t *testing.T) {
	changes := Diff(testManifest("string", "optional(string)"), testManifest("int32", "optional(uint32)"))
	if len(changes) != 2 {
		t.Fatalf("changes = %+v", changes)
	}
	got := map[string]Change{}
	for _, c := range changes {
		got[c.Resource+"."+c.Member] = c
	}
	id := got["items/record/item.id"]
	if id.Kind != KindFieldTypeChanged || id.Before != "string" || id.After != "int32" {
		t.Fatalf("id change = %+v", id)
	}
	if len(id.Operations) != 1 || id.Operations[0] != (OperationEffect{Operation: "items/operation/get_item", Role: "result", Variant: "ok", Path: "result.ok.id"}) {
		t.Fatalf("id effects = %+v", id.Operations)
	}
	if count := got["items/record/detail.count"]; len(count.Operations) != 1 || count.Operations[0].Path != "result.ok.detail.count" {
		t.Fatalf("nested effects = %+v", count.Operations)
	}
	if len(Diff(testManifest("string", "string"), testManifest("string", "string"))) != 0 {
		t.Fatal("identical manifests produced changes")
	}
}

func planOne(t *testing.T, body string) ([]Action, []Refusal) {
	t.Helper()
	base, curr := testManifest("string", "optional(string)"), testManifest("int32", "optional(uint32)")
	file := FixtureFile{Path: "fixtures/a" + FixtureSuffix, Bytes: []byte(body), Mode: 0o644}
	return PlanFixtureMigrations(base, curr, Diff(base, curr), []FixtureFile{file})
}

const header = `"scenery_fixture": {"binding": "items/binding/get_item_http", "response": "ok"}`

func TestFixtureRetypePreservesUnrelatedBytes(t *testing.T) {
	before := "{\n  " + header + ",\n  \"body\": {\"id\" :  \"-7\",\t\"note\": \"keep \\u0022 me\", \"detail\": {\"count\": \"4294967295\"}, \"tags\": []}\n}\n"
	actions, refusals := planOne(t, before)
	if len(refusals) != 0 || len(actions) != 1 {
		t.Fatalf("actions=%+v refusals=%+v", actions, refusals)
	}
	want := "{\n  " + header + ",\n  \"body\": {\"id\" :  -7,\t\"note\": \"keep \\u0022 me\", \"detail\": {\"count\": 4294967295}, \"tags\": []}\n}\n"
	if got := string(actions[0].After); got != want {
		t.Fatalf("after:\n%s\nwant:\n%s", got, want)
	}
	if actions[0].BeforeDigest != DigestBytes([]byte(before)) || len(actions[0].Edits) != 2 || actions[0].Edits[1].Pointer != "/body/detail/count" {
		t.Fatalf("action = %+v", actions[0])
	}
	// Already-migrated fixtures and null optionals are left untouched.
	actions, refusals = planOne(t, `{`+header+`, "body": {"id": 5, "detail": {"count": null}}}`)
	if len(actions) != 0 || len(refusals) != 0 {
		t.Fatalf("idempotent run: actions=%+v refusals=%+v", actions, refusals)
	}
}

func TestFixtureRetypeRefusesDoubtfulInput(t *testing.T) {
	cases := map[string]struct{ body, rule string }{
		"int32 overflow":      {`{` + header + `, "body": {"id": "2147483648"}}`, "overflow"},
		"negative uint32":     {`{` + header + `, "body": {"id": "1", "detail": {"count": "-1"}}}`, "overflow"},
		"leading zero":        {`{` + header + `, "body": {"id": "042"}}`, "invalid_value"},
		"fraction":            {`{` + header + `, "body": {"id": "1.0"}}`, "invalid_value"},
		"negative zero":       {`{` + header + `, "body": {"id": "-0"}}`, "invalid_value"},
		"json fraction":       {`{` + header + `, "body": {"id": 1.5}}`, "invalid_value"},
		"boolean":             {`{` + header + `, "body": {"id": true}}`, "invalid_value"},
		"missing required":    {`{` + header + `, "body": {}}`, "missing_value"},
		"duplicate key":       {`{` + header + `, "body": {"id": "1", "id": "2"}}`, "invalid_json"},
		"invalid json":        {`{` + header + `, "body": {"id": "1"}`, "invalid_json"},
		"no header":           {`{"body": {"id": "1"}}`, "unknown_source"},
		"extra top-level key": {`{` + header + `, "body": {"id": "1"}, "status": 200}`, "unknown_source"},
		"extra header key":    {`{"scenery_fixture": {"binding": "items/binding/get_item_http", "response": "ok", "x": "y"}, "body": {}}`, "unknown_source"},
		"unknown binding":     {`{"scenery_fixture": {"binding": "items/binding/nope", "response": "ok"}, "body": {}}`, "unknown_binding"},
		"problem response":    {`{"scenery_fixture": {"binding": "items/binding/get_item_http", "response": "internal"}, "body": {}}`, "unsupported_response"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			actions, refusals := planOne(t, tc.body)
			if len(actions) != 0 || len(refusals) == 0 || refusals[0].Rule != tc.rule {
				t.Fatalf("actions=%+v refusals=%+v, want rule %s", actions, refusals, tc.rule)
			}
		})
	}
}

func TestFixtureRefusesUnsupportedChangesItActuallyHolds(t *testing.T) {
	base := testManifest("string", "optional(string)")
	curr := testManifest("string", "optional(string)")
	// tag.name becomes int32: reachable only through list(record.tag).
	curr.Resources[2].Spec = map[string]any{"field": field("name", "int32")}
	// item.id becomes a bool: no provable conversion.
	curr.Resources[0].Spec["field"].([]any)[0] = field("id", "bool")
	changes := Diff(base, curr)
	file := func(body string) []FixtureFile {
		return []FixtureFile{{Path: "f" + FixtureSuffix, Bytes: []byte(`{` + header + `, "body": ` + body + `}`)}}
	}
	_, refusals := PlanFixtureMigrations(base, curr, changes, file(`{"id": "x", "tags": [{"name": "1"}]}`))
	rules := map[string]bool{}
	for _, r := range refusals {
		rules[r.Rule+" "+r.Pointer] = true
	}
	if !rules["unsupported_change /body/id"] || !rules["unsupported_path /body/tags"] {
		t.Fatalf("refusals = %+v", refusals)
	}
}

// A binding whose result moves from record.item to record.account while
// account.id is retyped must not convert values written for record.item.
func TestFixtureRefusesRetypeAcrossBindingRemap(t *testing.T) {
	account := func(idType string) graph.Resource {
		return graph.Resource{Address: "items/record/account", Kind: "scenery.record", Name: "account", Module: "items",
			Spec: map[string]any{"field": []any{field("id", idType), field("detail", "optional(record.detail)")}}}
	}
	base := testManifest("string", "optional(string)")
	base.Resources = append(base.Resources, account("string"))
	curr := testManifest("string", "optional(uint32)")
	curr.Resources = append(curr.Resources, account("int32"))
	curr.Resources[3].Spec["result"] = map[string]any{"name": "ok", "type": ref("record.account")}
	changes := Diff(base, curr)
	plan := func(body string) ([]Action, []Refusal) {
		file := FixtureFile{Path: "f" + FixtureSuffix, Bytes: []byte(`{` + header + `, "body": ` + body + `}`)}
		return PlanFixtureMigrations(base, curr, changes, []FixtureFile{file})
	}
	actions, refusals := plan(`{"id": "42", "detail": {"count": "4"}}`)
	got := map[string]bool{}
	for _, r := range refusals {
		got[r.Rule+" "+r.Pointer] = true
	}
	if len(actions) != 0 || len(refusals) != 2 || !got["ambiguous_mapping /body/id"] || !got["ambiguous_mapping /body/detail/count"] {
		t.Fatalf("actions=%+v refusals=%+v", actions, refusals)
	}
	// Values already in the current wire form need no proof.
	if actions, refusals := plan(`{"id": 42, "detail": {"count": 4}}`); len(actions) != 0 || len(refusals) != 0 {
		t.Fatalf("migrated body: actions=%+v refusals=%+v", actions, refusals)
	}
}

// The rewritten body is checked against the current response schema,
// including field constraints, before it is planned.
func TestFixtureRetypeValidatesConstraints(t *testing.T) {
	base := testManifest("string", "optional(string)")
	curr := testManifest("int32", "optional(string)")
	id := field("id", "int32")
	id["minimum"] = map[string]any{"$scalar": "int", "value": "100"}
	curr.Resources[0].Spec["field"].([]any)[0] = id
	changes := Diff(base, curr)
	plan := func(body string) ([]Action, []Refusal) {
		file := FixtureFile{Path: "f" + FixtureSuffix, Bytes: []byte(`{` + header + `, "body": ` + body + `}`)}
		return PlanFixtureMigrations(base, curr, changes, []FixtureFile{file})
	}
	actions, refusals := plan(`{"id": "42", "tags": []}`)
	if len(actions) != 0 || len(refusals) != 1 || refusals[0].Rule != "schema_violation" || !strings.Contains(refusals[0].Message, "minimum 100") {
		t.Fatalf("actions=%+v refusals=%+v", actions, refusals)
	}
	if actions, refusals := plan(`{"id": "100", "tags": []}`); len(refusals) != 0 || len(actions) != 1 || string(actions[0].After) != `{`+header+`, "body": {"id": 100, "tags": []}}` {
		t.Fatalf("actions=%+v refusals=%+v", actions, refusals)
	}
}
