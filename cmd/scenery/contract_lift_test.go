package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestContractLiftConvertsGoStructsAndAppendsIdempotently(t *testing.T) {
	dir := t.TempDir()
	goSource := `package notes

import (
	"encoding/json"
	"time"
)

type Service struct {
	client any
}

type NoteTag struct {
	Key   string ` + "`json:\"key\"`" + `
	Label string ` + "`json:\"label,omitempty\"`" + `
}

type ProjectNote struct {
	ID        string          ` + "`json:\"id\"`" + `
	ProjectID string          ` + "`json:\"project_id\"`" + `
	Body      string          ` + "`json:\"body\"`" + `
	Pinned    *bool           ` + "`json:\"pinned,omitempty\"`" + `
	Tags      []NoteTag       ` + "`json:\"tags\"`" + `
	Metadata  json.RawMessage ` + "`json:\"metadata,omitempty\"`" + `
	CreatedAt time.Time       ` + "`json:\"createdAt\"`" + `
	Internal  string          ` + "`json:\"-\"`" + `
}
`
	if err := os.WriteFile(filepath.Join(dir, "types.go"), []byte(goSource), 0o644); err != nil {
		t.Fatal(err)
	}
	initialSCN := "package \"notes\" {}\n"
	scnPath := filepath.Join(dir, "package.scn")
	if err := os.WriteFile(scnPath, []byte(initialSCN), 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := runContractCommand(&out, []string{"lift", dir, "--type", "ProjectNote"}); err != nil {
		t.Fatalf("contract lift failed: %v", err)
	}
	rendered := out.String()
	for _, want := range []string{
		`record "note_tag" {`,
		`field "label" { type = optional(string) }`,
		`record "project_note" {`,
		`field "id" { type = string }`,
		`field "project_id" { type = string }`,
		`field "pinned" { type = optional(nullable(bool)) }`,
		`field "tags" { type = list(record.note_tag) }`,
		`field "metadata" { type = optional(json) }`,
		`wire_name = "createdAt"`,
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("missing %q in lifted output:\n%s", want, rendered)
		}
	}
	if strings.Contains(rendered, "internal") || strings.Contains(rendered, `record "service"`) {
		t.Fatalf("skipped fields/structs leaked into lifted output:\n%s", rendered)
	}

	// Write twice to prove idempotency.
	out.Reset()
	if err := runContractCommand(&out, []string{"lift", dir, "--type", "ProjectNote", "--write"}); err != nil {
		t.Fatalf("first --write failed: %v", err)
	}
	if !strings.Contains(out.String(), "appended=2, skipped=0") {
		t.Fatalf("unexpected first write output: %s", out.String())
	}
	out.Reset()
	if err := runContractCommand(&out, []string{"lift", dir, "--type", "ProjectNote", "--write"}); err != nil {
		t.Fatalf("second --write failed: %v", err)
	}
	if !strings.Contains(out.String(), "appended=0, skipped=2") {
		t.Fatalf("expected idempotent second write, got: %s", out.String())
	}
}

func TestContractLiftAnonymousRecords(t *testing.T) {
	dir := t.TempDir()
	const source = "package pricing\n" +
		"type Currency struct { Code string }\n" +
		"type QuotePricing struct { Other bool }\n" +
		"type Quote struct {\n" +
		"  Pricing *struct {\n" +
		"    PricePerWatt float64 `json:\"price_per_watt\"`\n" +
		"    Rows []struct { Currency Currency; Values map[string]struct { Cost float32 } }\n" +
		"    Hidden struct { Secret string } `json:\"-\"`\n" +
		"  } `json:\"pricing,omitempty\"`\n" +
		"}\n"
	if err := os.WriteFile(filepath.Join(dir, "pricing.go"), []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, selection := range [][]string{{"Quote"}, nil} {
		records, err := liftGoStructsToRecords(dir, selection)
		if err != nil {
			t.Fatal(err)
		}
		byName := map[string]liftedRecord{}
		for _, record := range records {
			if _, duplicate := byName[record.Name]; duplicate {
				t.Fatalf("duplicate record %q", record.Name)
			}
			byName[record.Name] = record
		}
		for name, fields := range map[string][]liftedField{
			"quote":                       {{Name: "pricing", Type: "optional(nullable(record.quote_pricing_2))"}},
			"quote_pricing_2":             {{Name: "price_per_watt", Type: "float64"}, {Name: "rows", WireName: "Rows", Type: "list(record.quote_pricing_2_rows)"}},
			"quote_pricing_2_rows":        {{Name: "currency", WireName: "Currency", Type: "record.currency"}, {Name: "values", WireName: "Values", Type: "map(record.quote_pricing_2_rows_values)"}},
			"quote_pricing_2_rows_values": {{Name: "cost", WireName: "Cost", Type: "float32"}},
			"currency":                    {{Name: "code", WireName: "Code", Type: "string"}},
		} {
			if got := byName[name].Fields; !slices.Equal(got, fields) {
				t.Errorf("selection %v record %s fields = %+v, want %+v", selection, name, got, fields)
			}
		}
	}
}
