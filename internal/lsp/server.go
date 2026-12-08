package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"scenery.sh/internal/compiler"
	"scenery.sh/internal/graph"
	"scenery.sh/internal/scn"
)

// Server implements a Language Server Protocol 3.17 server for `.scn` files
// over JSON-RPC 2.0 (stdio framing), providing live compiler diagnostics,
// cross-language go-to-definition (.scn -> .scn and .scn -> Go/Rust/TS/Python
// handlers), hover, completion, document symbols, and formatting.
type Server struct {
	rootDir  string
	mu       sync.Mutex
	docs     map[string]string
	compiled *compiler.Result
	pubURIs  map[string]bool
	shutdown bool
	writer   io.Writer
	writeMu  sync.Mutex
}

// NewServer constructs an LSP server optionally anchored at rootDir.
func NewServer(rootDir string) *Server {
	return &Server{
		rootDir: strings.TrimSpace(rootDir),
		docs:    map[string]string{},
		pubURIs: map[string]bool{},
	}
}

// Serve runs the JSON-RPC message loop until EOF or an exit notification.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	s.writer = w
	reader := bufio.NewReader(r)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		payload, err := readMessage(reader)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		var req rpcMessage
		if err := json.Unmarshal(payload, &req); err != nil {
			continue
		}
		if req.Method == "exit" {
			return nil
		}
		s.handleMessage(ctx, req)
	}
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type Position struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

type Range struct {
	Start Position `json:"start"`
	End   Position `json:"end"`
}

type Location struct {
	URI   string `json:"uri"`
	Range Range  `json:"range"`
}

type lspDiagnostic struct {
	Range    Range  `json:"range"`
	Severity int    `json:"severity"`
	Code     string `json:"code,omitempty"`
	Source   string `json:"source"`
	Message  string `json:"message"`
}

type completionItem struct {
	Label  string `json:"label"`
	Kind   int    `json:"kind"`
	Detail string `json:"detail,omitempty"`
}

type documentSymbol struct {
	Name           string `json:"name"`
	Detail         string `json:"detail,omitempty"`
	Kind           int    `json:"kind"`
	Range          Range  `json:"range"`
	SelectionRange Range  `json:"selectionRange"`
}

type textEdit struct {
	Range   Range  `json:"range"`
	NewText string `json:"newText"`
}

func (s *Server) handleMessage(ctx context.Context, msg rpcMessage) {
	hasID := len(msg.ID) > 0 && string(msg.ID) != "null"
	switch msg.Method {
	case "initialize":
		var params struct {
			RootURI  string `json:"rootUri"`
			RootPath string `json:"rootPath"`
		}
		_ = json.Unmarshal(msg.Params, &params)
		s.mu.Lock()
		if s.rootDir == "" {
			if params.RootURI != "" {
				s.rootDir = uriToPath(params.RootURI)
			} else if params.RootPath != "" {
				s.rootDir = params.RootPath
			}
		}
		s.mu.Unlock()
		s.reply(msg.ID, map[string]any{
			"capabilities": map[string]any{
				"textDocumentSync": map[string]any{
					"openClose": true,
					"change":    1,
					"save":      map[string]any{"includeText": true},
				},
				"definitionProvider":         true,
				"hoverProvider":              true,
				"documentSymbolProvider":     true,
				"documentFormattingProvider": true,
				"completionProvider": map[string]any{
					"triggerCharacters": []string{"."},
				},
			},
			"serverInfo": map[string]any{"name": "scenery-lsp"},
		})
	case "initialized":
		// Nothing required.
	case "shutdown":
		s.mu.Lock()
		s.shutdown = true
		s.mu.Unlock()
		s.reply(msg.ID, nil)
	case "textDocument/didOpen":
		var params struct {
			TextDocument struct {
				URI  string `json:"uri"`
				Text string `json:"text"`
			} `json:"textDocument"`
		}
		if json.Unmarshal(msg.Params, &params) == nil {
			path := uriToPath(params.TextDocument.URI)
			s.mu.Lock()
			s.docs[path] = params.TextDocument.Text
			s.mu.Unlock()
			s.refreshDiagnostics(ctx, path, true)
		}
	case "textDocument/didChange":
		var params struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
			ContentChanges []struct {
				Text string `json:"text"`
			} `json:"contentChanges"`
		}
		if json.Unmarshal(msg.Params, &params) == nil && len(params.ContentChanges) > 0 {
			path := uriToPath(params.TextDocument.URI)
			text := params.ContentChanges[len(params.ContentChanges)-1].Text
			s.mu.Lock()
			s.docs[path] = text
			s.mu.Unlock()
			s.refreshDiagnostics(ctx, path, false)
		}
	case "textDocument/didSave":
		var params struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
			Text *string `json:"text,omitempty"`
		}
		if json.Unmarshal(msg.Params, &params) == nil {
			path := uriToPath(params.TextDocument.URI)
			if params.Text != nil {
				s.mu.Lock()
				s.docs[path] = *params.Text
				s.mu.Unlock()
			}
			s.refreshDiagnostics(ctx, path, true)
		}
	case "textDocument/didClose":
		var params struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
		}
		if json.Unmarshal(msg.Params, &params) == nil {
			path := uriToPath(params.TextDocument.URI)
			s.mu.Lock()
			delete(s.docs, path)
			s.mu.Unlock()
		}
	case "textDocument/definition":
		var params struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
			Position Position `json:"position"`
		}
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			s.replyError(msg.ID, -32602, err.Error())
			return
		}
		loc, ok := s.definition(ctx, uriToPath(params.TextDocument.URI), params.Position)
		if !ok {
			s.reply(msg.ID, nil)
			return
		}
		s.reply(msg.ID, loc)
	case "textDocument/hover":
		var params struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
			Position Position `json:"position"`
		}
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			s.replyError(msg.ID, -32602, err.Error())
			return
		}
		markdown, ok := s.hover(ctx, uriToPath(params.TextDocument.URI), params.Position)
		if !ok {
			s.reply(msg.ID, nil)
			return
		}
		s.reply(msg.ID, map[string]any{
			"contents": map[string]any{
				"kind":  "markdown",
				"value": markdown,
			},
		})
	case "textDocument/completion":
		var params struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
			Position Position `json:"position"`
		}
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			s.replyError(msg.ID, -32602, err.Error())
			return
		}
		items := s.completions(ctx, uriToPath(params.TextDocument.URI), params.Position)
		s.reply(msg.ID, items)
	case "textDocument/documentSymbol":
		var params struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
		}
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			s.replyError(msg.ID, -32602, err.Error())
			return
		}
		s.reply(msg.ID, s.documentSymbols(uriToPath(params.TextDocument.URI)))
	case "textDocument/formatting":
		var params struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
		}
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			s.replyError(msg.ID, -32602, err.Error())
			return
		}
		s.reply(msg.ID, s.formatDocument(uriToPath(params.TextDocument.URI)))
	default:
		if hasID {
			s.replyError(msg.ID, -32601, "method not found: "+msg.Method)
		}
	}
}

func (s *Server) refreshDiagnostics(ctx context.Context, filePath string, fullCompile bool) {
	text := s.readDocument(filePath)
	appRoot := s.resolveAppRoot(filePath)
	rel := filepath.Base(filePath)
	if appRoot != "" {
		if r, err := filepath.Rel(appRoot, filePath); err == nil {
			rel = filepath.ToSlash(r)
		}
	}

	byURI := map[string][]lspDiagnostic{}
	_, syntaxDiags := scn.ParseBytes(filePath, rel, []byte(text))
	docURI := pathToURI(filePath)
	for _, d := range syntaxDiags {
		byURI[docURI] = append(byURI[docURI], lspDiagnostic{
			Range:    scnRangeToLSP(d.Range),
			Severity: lspSeverity(d.Severity),
			Code:     d.Code,
			Source:   "scenery",
			Message:  d.Message,
		})
	}

	if fullCompile && appRoot != "" {
		compiled, err := compiler.CompileDeclarationsUnvalidatedContext(ctx, appRoot)
		if err == nil && compiled != nil {
			s.mu.Lock()
			s.compiled = compiled
			s.mu.Unlock()
			for _, d := range compiled.Diagnostics {
				targetURI := docURI
				if d.Path != "" {
					targetURI = pathToURI(filepath.Join(appRoot, filepath.FromSlash(d.Path)))
				}
				// Avoid duplicating identical syntax errors already collected for the active file.
				if targetURI == docURI && len(syntaxDiags) > 0 && strings.HasPrefix(d.Code, "SCN100") {
					continue
				}
				byURI[targetURI] = append(byURI[targetURI], lspDiagnostic{
					Range:    scnRangeToLSP(d.Range),
					Severity: lspSeverity(d.Severity),
					Code:     d.Code,
					Source:   "scenery",
					Message:  d.Message,
				})
			}
		}
	}

	// Ensure active file and previously diagnosed files receive an explicit update (empty array clears stale diagnostics).
	if _, exists := byURI[docURI]; !exists {
		byURI[docURI] = []lspDiagnostic{}
	}
	s.mu.Lock()
	for prev := range s.pubURIs {
		if fullCompile || prev == docURI {
			if _, exists := byURI[prev]; !exists {
				byURI[prev] = []lspDiagnostic{}
			}
		}
	}
	for uri, list := range byURI {
		if len(list) > 0 {
			s.pubURIs[uri] = true
		} else {
			delete(s.pubURIs, uri)
		}
	}
	s.mu.Unlock()

	uris := make([]string, 0, len(byURI))
	for uri := range byURI {
		uris = append(uris, uri)
	}
	sort.Strings(uris)
	for _, uri := range uris {
		s.notify("textDocument/publishDiagnostics", map[string]any{
			"uri":         uri,
			"diagnostics": byURI[uri],
		})
	}
}

func (s *Server) ensureCompiled(ctx context.Context, filePath string) (*compiler.Result, string) {
	appRoot := s.resolveAppRoot(filePath)
	s.mu.Lock()
	cached := s.compiled
	s.mu.Unlock()
	if cached != nil && (appRoot == "" || cached.Root == appRoot) {
		return cached, cached.Root
	}
	if appRoot == "" {
		return nil, ""
	}
	compiled, err := compiler.CompileDeclarationsUnvalidatedContext(ctx, appRoot)
	if err != nil || compiled == nil {
		return nil, appRoot
	}
	s.mu.Lock()
	s.compiled = compiled
	s.mu.Unlock()
	return compiled, appRoot
}

func (s *Server) definition(ctx context.Context, filePath string, pos Position) (Location, bool) {
	compiled, appRoot := s.ensureCompiled(ctx, filePath)
	if compiled == nil || compiled.Manifest == nil {
		return Location{}, false
	}
	text := s.readDocument(filePath)
	currentModule := moduleForFile(appRoot, filePath, compiled.Manifest)

	// 1. Cross-language jump from operation/handler or service/constructor to implementation code.
	if loc, ok := s.crossLanguageDefinition(appRoot, filePath, text, pos, currentModule, compiled.Manifest); ok {
		return loc, true
	}

	// 2. `.scn` resource or sibling module export reference jump.
	token := tokenAtPosition(text, pos)
	if token == "" {
		return Location{}, false
	}
	res, ok := resolveTokenResource(token, currentModule, compiled.Manifest)
	if !ok {
		return Location{}, false
	}
	return resourceLocation(appRoot, res, compiled.Manifest)
}

func (s *Server) crossLanguageDefinition(appRoot, filePath, text string, pos Position, currentModule string, manifest *graph.Manifest) (Location, bool) {
	rel := filepath.Base(filePath)
	if appRoot != "" {
		if r, err := filepath.Rel(appRoot, filePath); err == nil {
			rel = filepath.ToSlash(r)
		}
	}
	src, _ := scn.ParseBytes(filePath, rel, []byte(text))
	if src == nil {
		return Location{}, false
	}
	line := pos.Line
	for _, block := range src.Blocks {
		if block.Range.Start.Line > line || block.Range.End.Line < line {
			continue
		}
		switch block.Type {
		case "service":
			if len(block.Labels) != 1 {
				continue
			}
			// Jump on constructor attribute or service header line.
			onHeader := line == block.Range.Start.Line
			onImpl := false
			for _, child := range block.Blocks {
				if child.Type == "implementation" && child.Range.Start.Line <= line && child.Range.End.Line >= line {
					onImpl = true
				}
			}
			if !onHeader && !onImpl {
				continue
			}
			svcAddr := graph.ResourceAddress(currentModule, "service", block.Labels[0])
			return jumpToServiceSymbol(appRoot, manifest, svcAddr, "")
		case "operation":
			if len(block.Labels) != 1 {
				continue
			}
			onHeader := line == block.Range.Start.Line
			onHandler := false
			for _, child := range block.Blocks {
				if child.Type == "handler" && child.Range.Start.Line <= line && child.Range.End.Line >= line {
					onHandler = true
				}
			}
			if !onHeader && !onHandler {
				continue
			}
			opAddr := graph.ResourceAddress(currentModule, "operation", block.Labels[0])
			for _, res := range manifest.Resources {
				if res.Address != opAddr {
					continue
				}
				svcRef := refStringFromAny(res.Spec["service"])
				svcAddr := qualifyAddress(currentModule, svcRef, "service")
				method := ""
				if h, ok := res.Spec["handler"].(map[string]any); ok {
					method, _ = h["method"].(string)
				}
				return jumpToServiceSymbol(appRoot, manifest, svcAddr, method)
			}
		}
	}
	return Location{}, false
}

func jumpToServiceSymbol(appRoot string, manifest *graph.Manifest, svcAddr, method string) (Location, bool) {
	var svc graph.Resource
	for _, res := range manifest.Resources {
		if res.Address == svcAddr {
			svc = res
			break
		}
	}
	if svc.Address == "" {
		return Location{}, false
	}
	runtimeName, _ := svc.Spec["runtime"].(string)
	symbol := method
	if symbol == "" {
		if impl, ok := svc.Spec["implementation"].(map[string]any); ok {
			symbol, _ = impl["constructor"].(string)
		}
	}
	modDir := moduleDirectory(appRoot, svc.Module, manifest)
	return locateHandlerDefinition(modDir, runtimeName, symbol)
}

func (s *Server) hover(ctx context.Context, filePath string, pos Position) (string, bool) {
	compiled, appRoot := s.ensureCompiled(ctx, filePath)
	if compiled == nil || compiled.Manifest == nil {
		return "", false
	}
	text := s.readDocument(filePath)
	token := tokenAtPosition(text, pos)
	if token == "" {
		return "", false
	}
	currentModule := moduleForFile(appRoot, filePath, compiled.Manifest)
	res, ok := resolveTokenResource(token, currentModule, compiled.Manifest)
	if !ok {
		return "", false
	}
	var b strings.Builder
	fmt.Fprintf(&b, "**`%s`** (`%s`)\n", res.Address, res.Kind)
	switch res.Kind {
	case "scenery.record":
		if fields := specNamedChildren(res.Spec, "field"); len(fields) > 0 {
			b.WriteString("\nFields:\n")
			for _, f := range fields {
				name, _ := f["name"].(string)
				fmt.Fprintf(&b, "- `%s`: `%s`\n", name, formatTypeValue(f["type"]))
			}
		}
	case "scenery.operation":
		if h, ok := res.Spec["handler"].(map[string]any); ok {
			if method, _ := h["method"].(string); method != "" {
				fmt.Fprintf(&b, "\nHandler: `%s`\n", method)
			}
		}
		if res.Spec["input"] != nil {
			fmt.Fprintf(&b, "Input: `%s`\n", formatTypeValue(res.Spec["input"]))
		}
		for _, binding := range compiled.Manifest.Resources {
			if binding.Kind != "scenery.binding" {
				continue
			}
			if qualifyAddress(binding.Module, refStringFromAny(binding.Spec["operation"]), "operation") != res.Address {
				continue
			}
			if httpSpec, ok := binding.Spec["http"].(map[string]any); ok {
				method, _ := httpSpec["method"].(string)
				path, _ := httpSpec["path"].(string)
				fmt.Fprintf(&b, "HTTP: `%s %s`\n", method, path)
			}
		}
	case "scenery.service":
		runtimeName, _ := res.Spec["runtime"].(string)
		fmt.Fprintf(&b, "\nRuntime: `%s`\n", runtimeName)
		if impl, ok := res.Spec["implementation"].(map[string]any); ok {
			if ctor, _ := impl["constructor"].(string); ctor != "" {
				fmt.Fprintf(&b, "Constructor: `%s`\n", ctor)
			}
		}
	case "scenery.event":
		if ext, _ := res.Spec["external_name"].(string); ext != "" {
			fmt.Fprintf(&b, "\nExternal name: `%s`\n", ext)
		}
		if res.Spec["payload"] != nil {
			fmt.Fprintf(&b, "Payload: `%s`\n", formatTypeValue(res.Spec["payload"]))
		}
	}
	return strings.TrimSpace(b.String()), true
}

func (s *Server) completions(ctx context.Context, filePath string, pos Position) []completionItem {
	compiled, appRoot := s.ensureCompiled(ctx, filePath)
	if compiled == nil || compiled.Manifest == nil {
		return []completionItem{}
	}
	text := s.readDocument(filePath)
	prefix := prefixBeforePosition(text, pos)
	currentModule := moduleForFile(appRoot, filePath, compiled.Manifest)

	var items []completionItem
	seen := map[string]bool{}
	add := func(label string, kind int, detail string) {
		if seen[label] {
			return
		}
		seen[label] = true
		items = append(items, completionItem{Label: label, Kind: kind, Detail: detail})
	}

	if strings.HasPrefix(prefix, "module.") {
		rest := strings.TrimPrefix(prefix, "module.")
		if modName, _, hasDot := strings.Cut(rest, "."); hasDot {
			for _, res := range compiled.Manifest.Resources {
				if res.Kind == "scenery.module" && res.Name == modName {
					if exports, ok := res.Spec["exports"].(map[string]any); ok {
						for expName := range exports {
							add(expName, 6, "module."+modName+"."+expName)
						}
					}
				}
			}
		} else {
			for _, res := range compiled.Manifest.Resources {
				if res.Kind == "scenery.module" && res.Name != currentModule {
					add(res.Name, 9, res.Address)
				}
			}
		}
	} else if kindPrefix, _, hasDot := strings.Cut(prefix, "."); hasDot {
		switch kindPrefix {
		case "std":
			for _, stdItem := range []string{
				"type.unit", "type.problem", "type.authenticated_principal",
				"authentication.none", "authentication.inherit",
				"authorization.public", "authorization.application", "authorization.scheduled",
				"pipeline.empty", "cors.none", "trusted_proxies.none", "forwarded_headers.reject",
				"codec.http_json_v1", "workload_identity.scheduler", "provider.standard_auth",
			} {
				add(stdItem, 12, "std."+stdItem)
			}
		case "provider":
			for _, builtin := range []string{"postgres", "storage", "durable"} {
				add(builtin, 9, "builtin provider")
			}
			for _, res := range compiled.Manifest.Resources {
				if res.Kind == "scenery.provider" {
					add(res.Name, 9, res.Address)
				}
			}
		default:
			wantKind := "scenery." + strings.ReplaceAll(kindPrefix, "_", "-")
			for _, res := range compiled.Manifest.Resources {
				if res.Kind != wantKind {
					continue
				}
				if res.Module == currentModule || res.Module == "app" {
					add(res.Name, 6, res.Address)
				}
			}
		}
	}

	sort.Slice(items, func(i, j int) bool { return items[i].Label < items[j].Label })
	return items
}

func (s *Server) documentSymbols(filePath string) []documentSymbol {
	text := s.readDocument(filePath)
	src, _ := scn.ParseBytes(filePath, filepath.Base(filePath), []byte(text))
	if src == nil {
		return []documentSymbol{}
	}
	symbols := make([]documentSymbol, 0, len(src.Blocks))
	for _, block := range src.Blocks {
		name := block.Type
		if len(block.Labels) > 0 {
			name = block.Type + " " + strings.Join(block.Labels, " ")
		}
		rng := scnRangeToLSP(&block.Range)
		sel := Range{Start: rng.Start, End: Position{Line: rng.Start.Line, Character: rng.Start.Character + len(block.Type)}}
		symbols = append(symbols, documentSymbol{
			Name:           name,
			Detail:         block.Type,
			Kind:           symbolKindForBlock(block.Type),
			Range:          rng,
			SelectionRange: sel,
		})
	}
	return symbols
}

func (s *Server) formatDocument(filePath string) []textEdit {
	text := s.readDocument(filePath)
	formatted, err := scn.CanonicalFormat([]byte(text), filepath.Base(filePath))
	if err != nil || string(formatted) == text {
		return []textEdit{}
	}
	lines := strings.Split(text, "\n")
	lastLine := max(0, len(lines)-1)
	lastChar := len(lines[lastLine])
	return []textEdit{{
		Range: Range{
			Start: Position{Line: 0, Character: 0},
			End:   Position{Line: lastLine, Character: lastChar},
		},
		NewText: string(formatted),
	}}
}

func (s *Server) readDocument(filePath string) string {
	s.mu.Lock()
	if content, ok := s.docs[filePath]; ok {
		s.mu.Unlock()
		return content
	}
	s.mu.Unlock()
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return ""
	}
	return string(raw)
}

func (s *Server) resolveAppRoot(filePath string) string {
	if s.rootDir != "" {
		if _, err := os.Stat(filepath.Join(s.rootDir, scn.AppFilename)); err == nil {
			return s.rootDir
		}
	}
	dir := filepath.Dir(filePath)
	for {
		if _, err := os.Stat(filepath.Join(dir, scn.AppFilename)); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return s.rootDir
		}
		dir = parent
	}
}

func (s *Server) reply(id json.RawMessage, result any) {
	if len(id) == 0 || string(id) == "null" {
		return
	}
	s.send(rpcMessage{JSONRPC: "2.0", ID: id, Result: result})
}

func (s *Server) replyError(id json.RawMessage, code int, message string) {
	if len(id) == 0 || string(id) == "null" {
		return
	}
	s.send(rpcMessage{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: message}})
}

func (s *Server) notify(method string, params any) {
	raw, err := json.Marshal(params)
	if err != nil {
		return
	}
	s.send(rpcMessage{JSONRPC: "2.0", Method: method, Params: raw})
}

func (s *Server) send(msg rpcMessage) {
	if s.writer == nil {
		return
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, _ = fmt.Fprintf(s.writer, "Content-Length: %d\r\n\r\n", len(body))
	_, _ = s.writer.Write(body)
}

func readMessage(r *bufio.Reader) ([]byte, error) {
	contentLength := -1
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			break
		}
		if key, val, ok := strings.Cut(trimmed, ":"); ok && strings.EqualFold(strings.TrimSpace(key), "Content-Length") {
			n, convErr := strconv.Atoi(strings.TrimSpace(val))
			if convErr == nil && n >= 0 {
				contentLength = n
			}
		}
	}
	if contentLength < 0 {
		return nil, errors.New("lsp: missing Content-Length header")
	}
	buf := make([]byte, contentLength)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}
