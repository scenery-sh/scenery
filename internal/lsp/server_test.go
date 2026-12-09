package lsp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func encodeFrame(t *testing.T, v any) []byte {
	t.Helper()
	body, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Appendf(nil, "Content-Length: %d\r\n\r\n%s", len(body), body)
}

func readAllFrames(t *testing.T, raw []byte) []rpcMessage {
	t.Helper()
	r := bufio.NewReader(bytes.NewReader(raw))
	var msgs []rpcMessage
	for {
		payload, err := readMessage(r)
		if err != nil {
			break
		}
		var m rpcMessage
		if err := json.Unmarshal(payload, &m); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		msgs = append(msgs, m)
	}
	return msgs
}

func TestLSPCrossLanguageDefinitionHoverCompletionAndFormatOnShortlink(t *testing.T) {
	shortlinkRoot, err := filepath.Abs(filepath.Join("..", "..", "examples", "shortlink"))
	if err != nil {
		t.Fatal(err)
	}
	linksPkg := filepath.Join(shortlinkRoot, "links", "package.scn")
	linksBytes, err := os.ReadFile(linksPkg)
	if err != nil {
		t.Fatal(err)
	}
	linksText := string(linksBytes)

	guardPkg := filepath.Join(shortlinkRoot, "guard", "package.scn")
	guardBytes, err := os.ReadFile(guardPkg)
	if err != nil {
		t.Fatal(err)
	}
	guardText := string(guardBytes)

	analyticsPkg := filepath.Join(shortlinkRoot, "analytics", "package.scn")
	analyticsBytes, err := os.ReadFile(analyticsPkg)
	if err != nil {
		t.Fatal(err)
	}
	analyticsText := string(analyticsBytes)

	findLine := func(text, substr string) (int, int) {
		for idx, line := range strings.Split(text, "\n") {
			if col := strings.Index(line, substr); col >= 0 {
				return idx, col
			}
		}
		t.Fatalf("substring %q not found", substr)
		return 0, 0
	}

	opLine, opCol := findLine(linksText, `operation "create_link"`)
	siblingLine, siblingCol := findLine(linksText, `module.guard.validate_internal`)
	guardOpLine, guardOpCol := findLine(guardText, `operation "validate_and_slug"`)
	pyOpLine, pyOpCol := findLine(analyticsText, `operation "record_click"`)

	var input bytes.Buffer
	input.Write(encodeFrame(t, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"rootUri": pathToURI(shortlinkRoot)},
	}))
	input.Write(encodeFrame(t, map[string]any{
		"jsonrpc": "2.0", "method": "textDocument/didOpen",
		"params": map[string]any{"textDocument": map[string]any{"uri": pathToURI(linksPkg), "text": linksText}},
	}))
	// Cross-language jump: Go operation -> links/service.go CreateLink
	input.Write(encodeFrame(t, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "textDocument/definition",
		"params": map[string]any{"textDocument": map[string]any{"uri": pathToURI(linksPkg)}, "position": Position{Line: opLine, Character: opCol + 2}},
	}))
	// .scn -> .scn jump via sibling module export: module.guard.validate_internal
	input.Write(encodeFrame(t, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "textDocument/definition",
		"params": map[string]any{"textDocument": map[string]any{"uri": pathToURI(linksPkg)}, "position": Position{Line: siblingLine, Character: siblingCol + 15}},
	}))
	// Cross-language jump: Rust operation -> guard/src/lib.rs validate_and_slug
	input.Write(encodeFrame(t, map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "textDocument/definition",
		"params": map[string]any{"textDocument": map[string]any{"uri": pathToURI(guardPkg)}, "position": Position{Line: guardOpLine, Character: guardOpCol + 2}},
	}))
	// Cross-language jump: Python operation -> analytics/service.py record_click
	input.Write(encodeFrame(t, map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "textDocument/definition",
		"params": map[string]any{"textDocument": map[string]any{"uri": pathToURI(analyticsPkg)}, "position": Position{Line: pyOpLine, Character: pyOpCol + 2}},
	}))
	// Hover on sibling module reference
	input.Write(encodeFrame(t, map[string]any{
		"jsonrpc": "2.0", "id": 6, "method": "textDocument/hover",
		"params": map[string]any{"textDocument": map[string]any{"uri": pathToURI(linksPkg)}, "position": Position{Line: siblingLine, Character: siblingCol + 15}},
	}))
	// Completion for `module.guard.`
	input.Write(encodeFrame(t, map[string]any{
		"jsonrpc": "2.0", "id": 7, "method": "textDocument/completion",
		"params": map[string]any{"textDocument": map[string]any{"uri": pathToURI(linksPkg)}, "position": Position{Line: siblingLine, Character: siblingCol + len("module.guard.")}},
	}))
	// Document symbols
	input.Write(encodeFrame(t, map[string]any{
		"jsonrpc": "2.0", "id": 8, "method": "textDocument/documentSymbol",
		"params": map[string]any{"textDocument": map[string]any{"uri": pathToURI(linksPkg)}},
	}))
	input.Write(encodeFrame(t, map[string]any{"jsonrpc": "2.0", "id": 9, "method": "shutdown"}))
	input.Write(encodeFrame(t, map[string]any{"jsonrpc": "2.0", "method": "exit"}))

	var output bytes.Buffer
	srv := NewServer(shortlinkRoot)
	if err := srv.Serve(context.Background(), &input, &output); err != nil {
		t.Fatalf("Serve: %v", err)
	}

	byID := map[string]rpcMessage{}
	var diagnosticsCount int
	for _, msg := range readAllFrames(t, output.Bytes()) {
		if len(msg.ID) > 0 {
			byID[string(msg.ID)] = msg
		}
		if msg.Method == "textDocument/publishDiagnostics" {
			diagnosticsCount++
		}
	}
	if diagnosticsCount == 0 {
		t.Fatal("expected publishDiagnostics notification on didOpen")
	}

	assertResultContains := func(id, want string) {
		t.Helper()
		msg, ok := byID[id]
		if !ok {
			t.Fatalf("missing response id %s", id)
		}
		raw, _ := json.Marshal(msg.Result)
		if !strings.Contains(string(raw), want) {
			t.Fatalf("response %s = %s, want substring %q", id, raw, want)
		}
	}

	assertResultContains("1", `"definitionProvider":true`)
	assertResultContains("2", `/links/service.go`)
	assertResultContains("3", `/guard/package.scn`)
	assertResultContains("4", `/guard/src/`)
	assertResultContains("5", `/analytics/service.py`)
	assertResultContains("6", `guard/binding/validate_and_slug_internal`)
	assertResultContains("7", `validate_internal`)
	assertResultContains("8", `operation create_link`)
}

func TestLSPFormattingAndSyntaxDiagnostics(t *testing.T) {
	root := t.TempDir()
	appPath := filepath.Join(root, "app.scn")
	unformatted := "application \"demo\" {}\nhttp_gateway \"api\" {\nexposure=\"internet\"\n}\n"
	if err := os.WriteFile(appPath, []byte(unformatted), 0o644); err != nil {
		t.Fatal(err)
	}

	var input bytes.Buffer
	input.Write(encodeFrame(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"rootUri": pathToURI(root)}}))
	input.Write(encodeFrame(t, map[string]any{"jsonrpc": "2.0", "method": "textDocument/didOpen", "params": map[string]any{"textDocument": map[string]any{"uri": pathToURI(appPath), "text": unformatted}}}))
	input.Write(encodeFrame(t, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "textDocument/formatting", "params": map[string]any{"textDocument": map[string]any{"uri": pathToURI(appPath)}}}))
	// Introduce broken syntax via didChange and confirm syntax diagnostic is published.
	input.Write(encodeFrame(t, map[string]any{
		"jsonrpc": "2.0", "method": "textDocument/didChange",
		"params": map[string]any{
			"textDocument":   map[string]any{"uri": pathToURI(appPath)},
			"contentChanges": []map[string]any{{"text": `application "broken" {`}},
		},
	}))
	input.Write(encodeFrame(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "shutdown"}))
	input.Write(encodeFrame(t, map[string]any{"jsonrpc": "2.0", "method": "exit"}))

	var output bytes.Buffer
	if err := NewServer(root).Serve(context.Background(), &input, &output); err != nil {
		t.Fatalf("Serve: %v", err)
	}

	msgs := readAllFrames(t, output.Bytes())
	var sawFormatEdit, sawSyntaxError bool
	for _, msg := range msgs {
		if string(msg.ID) == "2" {
			raw, _ := json.Marshal(msg.Result)
			var edits []textEdit
			if json.Unmarshal(raw, &edits) == nil && len(edits) == 1 && strings.Contains(edits[0].NewText, `exposure = "internet"`) {
				sawFormatEdit = true
			}
		}
		if msg.Method == "textDocument/publishDiagnostics" && strings.Contains(string(msg.Params), `"severity":1`) {
			sawSyntaxError = true
		}
	}
	if !sawFormatEdit {
		t.Fatal("expected formatting edit aligning exposure = \"internet\"")
	}
	if !sawSyntaxError {
		t.Fatal("expected syntax error diagnostic after invalid didChange")
	}
}
