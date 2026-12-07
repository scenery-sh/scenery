package agent

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"scenery.sh/internal/workerplan"
)

const frontendCSPTextLimit = 32 << 20

func cloneFrontendCSP(src *workerplan.FrontendCSP) *workerplan.FrontendCSP {
	if src == nil {
		return nil
	}
	out := &workerplan.FrontendCSP{
		Prod: cloneFrontendCSPPolicy(src.Prod),
	}
	if src.Dev != nil {
		dev := cloneFrontendCSPPolicy(*src.Dev)
		out.Dev = &dev
	}
	return out
}

func cloneFrontendCSPPolicy(src workerplan.FrontendCSPPolicy) workerplan.FrontendCSPPolicy {
	var directives map[string][]string
	if len(src.Directives) > 0 {
		directives = make(map[string][]string, len(src.Directives))
		for k, v := range src.Directives {
			directives[k] = slices.Clone(v)
		}
	}
	return workerplan.FrontendCSPPolicy{
		Directives: directives,
		ReportOnly: src.ReportOnly,
		Nonce:      src.Nonce,
	}
}

// ActiveDevFrontendCSP returns the active development CSP policy for a session,
// falling back to Prod when no Dev override is configured.
func ActiveDevFrontendCSP(csp *workerplan.FrontendCSP) *workerplan.FrontendCSPPolicy {
	if csp == nil {
		return nil
	}
	if csp.Dev != nil {
		return csp.Dev
	}
	return &csp.Prod
}

// PrepareFrontendCSPRequest disables upstream response compression and strips
// conditional/range headers on non-upgrade requests when per-request nonce
// injection is enabled so any HTML response arrives as a complete, uncached
// representation that can be rewritten.
func PrepareFrontendCSPRequest(in, out *http.Request, policy *workerplan.FrontendCSPPolicy) {
	if out == nil || policy == nil || !policy.Nonce || isUpgradeRequest(in) {
		return
	}
	// Explicitly request identity so Go's http.Transport does not auto-add
	// Accept-Encoding: gzip and upstream does not serve brotli/deflate HTML.
	out.Header.Set("Accept-Encoding", "identity")
	out.Header.Del("If-None-Match")
	out.Header.Del("If-Modified-Since")
	out.Header.Del("Range")
}

func isUpgradeRequest(req *http.Request) bool {
	return req != nil && strings.TrimSpace(req.Header.Get("Upgrade")) != ""
}

func frontendCSPHeaderName(policy *workerplan.FrontendCSPPolicy) string {
	if policy != nil && policy.ReportOnly {
		return "Content-Security-Policy-Report-Only"
	}
	return "Content-Security-Policy"
}

func cspTokensContainNonce(tokens []string) bool {
	for _, tok := range tokens {
		if strings.EqualFold(tok, "'nonce'") {
			return true
		}
	}
	return false
}

func effectiveCSPScriptDirective(directives map[string][]string) ([]string, bool) {
	for _, name := range []string{"script-src-elem", "script-src", "default-src"} {
		if tokens, ok := directives[name]; ok {
			return tokens, true
		}
	}
	return nil, false
}

func effectiveCSPStyleDirective(directives map[string][]string) ([]string, bool) {
	for _, name := range []string{"style-src-elem", "style-src", "default-src"} {
		if tokens, ok := directives[name]; ok {
			return tokens, true
		}
	}
	return nil, false
}

// frontendCSPNeedsStyleNonce reports whether the effective style-element
// directive explicitly declares the `'nonce'` placeholder.
func frontendCSPNeedsStyleNonce(policy *workerplan.FrontendCSPPolicy) bool {
	if policy == nil || !policy.Nonce {
		return false
	}
	tokens, ok := effectiveCSPStyleDirective(policy.Directives)
	return ok && cspTokensContainNonce(tokens)
}

// frontendCSPHeaderValue serializes policy into an HTTP header value, matching
// the Rust host's effective script-element directive and placeholder rules.
func frontendCSPHeaderValue(policy *workerplan.FrontendCSPPolicy, nonce string) string {
	if policy == nil {
		return ""
	}
	directives := make(map[string][]string, len(policy.Directives)+1)
	for k, v := range policy.Directives {
		directives[k] = slices.Clone(v)
	}
	if policy.Nonce && nonce != "" {
		nonceToken := "'nonce-" + nonce + "'"
		effectiveScriptTokens, hasEffectiveScript := effectiveCSPScriptDirective(policy.Directives)
		effectiveScriptHasPlaceholder := hasEffectiveScript && cspTokensContainNonce(effectiveScriptTokens)
		for name, tokens := range directives {
			for i, tok := range tokens {
				if strings.EqualFold(tok, "'nonce'") {
					tokens[i] = nonceToken
				}
			}
			directives[name] = tokens
		}
		if !effectiveScriptHasPlaceholder {
			if tokens, ok := directives["script-src-elem"]; ok {
				directives["script-src-elem"] = append(tokens, nonceToken)
			} else if tokens, ok := directives["script-src"]; ok {
				directives["script-src"] = append(tokens, nonceToken)
			} else {
				var inherited []string
				for _, tok := range directives["default-src"] {
					if !strings.EqualFold(tok, "'none'") {
						inherited = append(inherited, tok)
					}
				}
				inherited = append(inherited, nonceToken)
				directives["script-src"] = inherited
			}
		}
	}
	names := make([]string, 0, len(directives))
	for name := range directives {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		tokens := directives[name]
		if len(tokens) == 0 {
			parts = append(parts, name)
		} else {
			parts = append(parts, name+" "+strings.Join(tokens, " "))
		}
	}
	return strings.Join(parts, "; ")
}

// generateFrontendCSPNonce generates a 144-bit CSPRNG standard base64 nonce
// (24 characters without padding), matching the Rust kernel format.
func generateFrontendCSPNonce() (string, error) {
	var raw [18]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate CSP nonce: %w", err)
	}
	return base64.StdEncoding.EncodeToString(raw[:]), nil
}

func responseMediaType(header http.Header) string {
	ct := header.Get("Content-Type")
	if semi := strings.IndexByte(ct, ';'); semi >= 0 {
		ct = ct[:semi]
	}
	return strings.ToLower(strings.TrimSpace(ct))
}

// ApplyFrontendCSPResponse attaches the configured frontend CSP header to HTML
// responses and, when nonce injection is enabled, injects a fresh per-request
// CSPRNG nonce into trusted 2xx HTML shell documents (served from the managed
// Vite dev server or static frontend bundle).
//
// Non-2xx HTML error responses never receive automatic nonce injection so
// untrusted or reflected `<script>` tags in error bodies remain blocked by the
// CSP header rather than being authorized.
func ApplyFrontendCSPResponse(resp *http.Response, policy *workerplan.FrontendCSPPolicy, rewriteHTML func([]byte) []byte) error {
	if policy == nil {
		return nil
	}
	media := responseMediaType(resp.Header)
	isXHTML := media == "application/xhtml+xml"
	isHTML := media == "text/html" || isXHTML
	isHead := resp.Request != nil && resp.Request.Method == http.MethodHead
	isSuccess := resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices
	if !isHead && policy.Nonce && resp.StatusCode == http.StatusNotModified && (isHTML || media == "") {
		return fmt.Errorf("refusing 304 Not Modified response when CSP nonce injection is enabled")
	}
	if !isHTML {
		return nil
	}

	resp.Header.Del("Content-Security-Policy")
	resp.Header.Del("Content-Security-Policy-Report-Only")

	if isHead {
		if policy.Nonce {
			nonce, err := generateFrontendCSPNonce()
			if err != nil {
				return err
			}
			resp.Header.Del("ETag")
			resp.Header.Del("Last-Modified")
			resp.Header.Del("Content-Length")
			resp.Header.Del("Content-Encoding")
			resp.Header.Set("Cache-Control", "no-store")
			resp.Header.Set(frontendCSPHeaderName(policy), frontendCSPHeaderValue(policy, nonce))
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
			resp.Body = io.NopCloser(bytes.NewReader(nil))
			resp.ContentLength = 0
			resp.TransferEncoding = nil
		} else {
			resp.Header.Set(frontendCSPHeaderName(policy), frontendCSPHeaderValue(policy, ""))
		}
		return nil
	}

	// Non-2xx HTML responses (e.g. 4xx/5xx error pages, redirects) must never
	// have nonces injected into their body; attach the CSP header (with a fresh
	// unused nonce when nonce mode is enabled) so any scripts in the body stay blocked.
	if !isSuccess {
		if policy.Nonce {
			nonce, err := generateFrontendCSPNonce()
			if err != nil {
				return err
			}
			resp.Header.Del("ETag")
			resp.Header.Del("Last-Modified")
			resp.Header.Set("Cache-Control", "no-store")
			resp.Header.Set(frontendCSPHeaderName(policy), frontendCSPHeaderValue(policy, nonce))
		} else {
			resp.Header.Set(frontendCSPHeaderName(policy), frontendCSPHeaderValue(policy, ""))
		}
		return nil
	}

	if !policy.Nonce {
		if rewriteHTML != nil && media == "text/html" && resp.StatusCode != http.StatusNoContent {
			enc := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
			if enc == "" || enc == "identity" {
				body, err := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if err != nil {
					return err
				}
				body = rewriteHTML(body)
				resp.Body = io.NopCloser(bytes.NewReader(body))
				resp.ContentLength = int64(len(body))
				resp.TransferEncoding = nil
				resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
			}
		}
		resp.Header.Set(frontendCSPHeaderName(policy), frontendCSPHeaderValue(policy, ""))
		return nil
	}

	if resp.StatusCode == http.StatusPartialContent || resp.Header.Get("Content-Range") != "" {
		return fmt.Errorf("refusing partial HTML response when CSP nonce injection is enabled")
	}

	encodingValues := resp.Header.Values("Content-Encoding")
	decompressGzip := false
	switch len(encodingValues) {
	case 0:
	case 1:
		enc := strings.ToLower(strings.TrimSpace(encodingValues[0]))
		switch enc {
		case "", "identity":
		case "gzip":
			decompressGzip = true
		default:
			return fmt.Errorf("refusing unsupported content-encoding %q for nonced HTML response", enc)
		}
	default:
		return fmt.Errorf("refusing stacked content-encoding for nonced HTML response")
	}

	raw, err := readBoundedBody(resp.Body, frontendCSPTextLimit)
	if err != nil {
		return err
	}
	if decompressGzip {
		gz, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return fmt.Errorf("decode gzip HTML response: %w", err)
		}
		decoded, readErr := readBoundedBody(gz, frontendCSPTextLimit)
		if readErr != nil {
			return readErr
		}
		raw = decoded
		resp.Header.Del("Content-Encoding")
	}
	if !utf8.Valid(raw) {
		return fmt.Errorf("refusing non-UTF-8 HTML response when CSP nonce injection is enabled")
	}
	if rewriteHTML != nil && media == "text/html" {
		raw = rewriteHTML(raw)
	}
	nonce, err := generateFrontendCSPNonce()
	if err != nil {
		return err
	}
	rewritten := []byte(injectHTMLNonce(string(raw), nonce, frontendCSPNeedsStyleNonce(policy), isXHTML))
	resp.Body = io.NopCloser(bytes.NewReader(rewritten))
	resp.ContentLength = int64(len(rewritten))
	resp.TransferEncoding = nil
	resp.Header.Del("ETag")
	resp.Header.Del("Last-Modified")
	resp.Header.Set("Cache-Control", "no-store")
	if resp.StatusCode != http.StatusNoContent {
		resp.Header.Set("Content-Length", strconv.Itoa(len(rewritten)))
	} else {
		resp.Header.Del("Content-Length")
	}
	resp.Header.Set(frontendCSPHeaderName(policy), frontendCSPHeaderValue(policy, nonce))
	return nil
}

func readBoundedBody(rc io.ReadCloser, limit int) ([]byte, error) {
	if rc == nil {
		return nil, nil
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(io.LimitReader(rc, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, fmt.Errorf("HTML response exceeds %d byte rewrite limit", limit)
	}
	return data, nil
}

type byteSpan struct {
	start int
	end   int
}

// injectHTMLNonce mirrors the Rust kernel's HTML5/XHTML-aware nonce injector.
// When isXHTML is true (application/xhtml+xml, XML 1.0), it honors `/>`
// self-closing on `<script/>` and `<style/>` anywhere, skips XML comments
// (`<!--...-->`), CDATA (`<![CDATA[...]]>`), and PIs (`<?...?>`), and never
// enters HTML raw-text skipping. When isXHTML is false (HTML5), it skips
// raw-text bodies of `script`, `style`, `textarea`, `title`, `iframe`,
// `noembed`, `noframes`, and `xmp` until their matching close tag, and honors
// `/>` self-closing only inside `<svg>`/`<math>` foreign content.
func injectHTMLNonce(htmlText, nonce string, injectStyles, isXHTML bool) string {
	n := len(htmlText)
	var out strings.Builder
	out.Grow(n + 64)
	lastCopied := 0
	i := 0
	foreignDepth := 0
	var xmlNSStack [][]xmlNSBinding
	var nonceSpans []byteSpan
	var tagNSBindings []xmlNSBinding

	for i < n {
		rel := strings.IndexByte(htmlText[i:], '<')
		if rel < 0 {
			break
		}
		lt := i + rel

		// 1. Comments (`<!-- ... -->`; HTML5 also allows abrupt `<!-->` and `<!--->`).
		if strings.HasPrefix(htmlText[lt:], "<!--") {
			afterOpen := lt + 4
			if !isXHTML && strings.HasPrefix(htmlText[afterOpen:], ">") {
				i = afterOpen + 1
			} else if !isXHTML && strings.HasPrefix(htmlText[afterOpen:], "->") {
				i = afterOpen + 2
			} else if end := strings.Index(htmlText[afterOpen:], "-->"); end >= 0 {
				i = afterOpen + end + 3
			} else {
				i = n
			}
			continue
		}

		// 2. CDATA sections (`<![CDATA[ ... ]]>`).
		if strings.HasPrefix(htmlText[lt:], "<![CDATA[") {
			afterOpen := lt + 9
			if end := strings.Index(htmlText[afterOpen:], "]]>"); end >= 0 {
				i = afterOpen + end + 3
			} else {
				i = n
			}
			continue
		}

		afterLT := lt + 1
		if afterLT >= n {
			break
		}

		// 3. Processing instructions (`<?...?>` in XML, `<?...>` in HTML5) and declarations (`<!...>`).
		if htmlText[afterLT] == '?' {
			if isXHTML {
				if end := strings.Index(htmlText[afterLT+1:], "?>"); end >= 0 {
					i = afterLT + 1 + end + 2
				} else {
					i = n
				}
			} else if gt := strings.IndexByte(htmlText[afterLT:], '>'); gt >= 0 {
				i = afterLT + gt + 1
			} else {
				i = n
			}
			continue
		}
		if htmlText[afterLT] == '!' {
			if gt := strings.IndexByte(htmlText[afterLT:], '>'); gt >= 0 {
				i = afterLT + gt + 1
			} else {
				i = n
			}
			continue
		}

		// 4. End tags (`</...>`) and leaving foreign content in HTML5.
		if htmlText[afterLT] == '/' {
			nameStart := afterLT + 1
			nameEnd := nameStart
			for nameEnd < n && !isHTMLTagNameDelimiter(htmlText[nameEnd]) {
				nameEnd++
			}
			if isXHTML {
				if len(xmlNSStack) > 0 {
					xmlNSStack = xmlNSStack[:len(xmlNSStack)-1]
				}
			} else {
				closeName := htmlText[nameStart:nameEnd]
				if (strings.EqualFold(closeName, "svg") || strings.EqualFold(closeName, "math")) && foreignDepth > 0 {
					foreignDepth--
				}
			}
			if gt := strings.IndexByte(htmlText[nameEnd:], '>'); gt >= 0 {
				i = nameEnd + gt + 1
			} else {
				i = n
			}
			continue
		}

		// 5. Opening tags (`<[a-zA-Z]...`).
		if !isASCIIAlpha(htmlText[afterLT]) {
			i = afterLT
			continue
		}

		nameEnd := afterLT + 1
		for nameEnd < n && !isHTMLTagNameDelimiter(htmlText[nameEnd]) {
			nameEnd++
		}
		tagName := htmlText[afterLT:nameEnd]
		var isScriptCandidate, isStyleCandidate bool
		if isXHTML {
			local := xmlLocalName(tagName)
			isScriptCandidate = local == "script"
			isStyleCandidate = local == "style"
		} else {
			isScriptCandidate = strings.EqualFold(tagName, "script")
			isStyleCandidate = strings.EqualFold(tagName, "style")
		}
		collectNonces := isScriptCandidate || (isStyleCandidate && injectStyles)
		isHTMLRawText := !isXHTML && (isScriptCandidate || isStyleCandidate || isHTMLRawTextElement(tagName))

		nonceSpans = nonceSpans[:0]
		tagNSBindings = tagNSBindings[:0]
		var targetSpans *[]byteSpan
		if collectNonces {
			targetSpans = &nonceSpans
		}
		var targetNS *[]xmlNSBinding
		if isXHTML {
			targetNS = &tagNSBindings
		}
		tagEnd, selfClosing, ok := scanHTMLOpenTag(htmlText, nameEnd, targetSpans, targetNS)
		if !ok {
			break
		}

		var shouldInject bool
		if isXHTML {
			shouldInject = collectNonces && isXHTMLOrSVGNamespace(tagName, tagNSBindings, xmlNSStack)
			if !selfClosing {
				frame := make([]xmlNSBinding, len(tagNSBindings))
				copy(frame, tagNSBindings)
				xmlNSStack = append(xmlNSStack, frame)
			}
		} else {
			if (strings.EqualFold(tagName, "svg") || strings.EqualFold(tagName, "math")) && !selfClosing {
				foreignDepth++
			}
			shouldInject = collectNonces
		}

		if shouldInject {
			out.WriteString(htmlText[lastCopied:nameEnd])
			out.WriteString(` nonce="`)
			out.WriteString(nonce)
			out.WriteByte('"')
			cursor := nameEnd
			for idx, span := range nonceSpans {
				if span.start > cursor {
					out.WriteString(htmlText[cursor:span.start])
				}
				nextMatches := idx+1 < len(nonceSpans) && nonceSpans[idx+1].start == span.end
				if !nextMatches &&
					span.end < tagEnd &&
					!isHTMLSpace(htmlText[span.end]) &&
					htmlText[span.end] != '>' &&
					htmlText[span.end] != '/' &&
					!builderEndsWithSep(&out) {
					out.WriteByte(' ')
				}
				cursor = span.end
			}
			lastCopied = cursor
		}

		i = tagEnd + 1
		if isHTMLRawText && (!selfClosing || foreignDepth <= 0) {
			i = skipUntilHTMLCloseTag(htmlText, i, tagName)
		}
	}

	out.WriteString(htmlText[lastCopied:])
	return out.String()
}

func isHTMLRawTextElement(tagName string) bool {
	return strings.EqualFold(tagName, "textarea") ||
		strings.EqualFold(tagName, "title") ||
		strings.EqualFold(tagName, "iframe") ||
		strings.EqualFold(tagName, "noembed") ||
		strings.EqualFold(tagName, "noframes") ||
		strings.EqualFold(tagName, "xmp")
}

func builderEndsWithSep(b *strings.Builder) bool {
	s := b.String()
	if len(s) == 0 {
		return false
	}
	last := s[len(s)-1]
	return isHTMLSpace(last) || last == '/'
}

const (
	xhtmlNamespace = "http://www.w3.org/1999/xhtml"
	svgNamespace   = "http://www.w3.org/2000/svg"
)

type xmlNSBinding struct {
	hasPrefix bool
	prefix    string
	uri       string
}

func xmlSplitQName(tagName string) (bool, string, string) {
	if prefix, local, ok := strings.Cut(tagName, ":"); ok {
		return true, prefix, local
	}
	return false, "", tagName
}

func xmlLocalName(tagName string) string {
	_, _, local := xmlSplitQName(tagName)
	return local
}

func isXHTMLOrSVGNamespace(tagName string, current []xmlNSBinding, stack [][]xmlNSBinding) bool {
	hasPrefix, prefix, _ := xmlSplitQName(tagName)
	findIn := func(bindings []xmlNSBinding) (string, bool) {
		for idx := len(bindings) - 1; idx >= 0; idx-- {
			if bindings[idx].hasPrefix == hasPrefix && bindings[idx].prefix == prefix {
				return bindings[idx].uri, true
			}
		}
		return "", false
	}
	if uri, ok := findIn(current); ok {
		return uri == xhtmlNamespace || uri == svgNamespace
	}
	for idx := len(stack) - 1; idx >= 0; idx-- {
		if uri, ok := findIn(stack[idx]); ok {
			return uri == xhtmlNamespace || uri == svgNamespace
		}
	}
	return !hasPrefix
}

func scanHTMLOpenTag(s string, i int, nonceSpans *[]byteSpan, nsBindings *[]xmlNSBinding) (int, bool, bool) {
	n := len(s)
	selfClosing := false
	for i < n {
		wsStart := i
		for i < n && isHTMLSpace(s[i]) {
			i++
		}
		if i >= n {
			return 0, false, false
		}
		if s[i] == '>' {
			return i, selfClosing, true
		}
		if s[i] == '/' {
			selfClosing = true
			i++
			continue
		}
		selfClosing = false

		attrStart := i
		for i < n && !isHTMLSpace(s[i]) && s[i] != '=' && s[i] != '>' && s[i] != '/' {
			i++
		}
		attrName := s[attrStart:i]
		isNonce := strings.EqualFold(attrName, "nonce")
		attrEnd := i
		hasValue := false
		valStart, valEnd := 0, 0

		afterName := i
		for i < n && isHTMLSpace(s[i]) {
			i++
		}
		if i < n && s[i] == '=' {
			i++
			for i < n && isHTMLSpace(s[i]) {
				i++
			}
			if i >= n {
				return 0, false, false
			}
			if s[i] == '"' || s[i] == '\'' {
				quote := s[i]
				i++
				valStart = i
				for i < n && s[i] != quote {
					i++
				}
				if i >= n {
					return 0, false, false
				}
				valEnd = i
				hasValue = true
				i++
			} else {
				valStart = i
				for i < n && !isHTMLSpace(s[i]) && s[i] != '>' {
					i++
				}
				valEnd = i
				hasValue = true
			}
			attrEnd = i
		} else {
			i = afterName
		}

		if isNonce && nonceSpans != nil {
			*nonceSpans = append(*nonceSpans, byteSpan{start: wsStart, end: attrEnd})
		}
		if nsBindings != nil && hasValue {
			if attrName == "xmlns" {
				*nsBindings = append(*nsBindings, xmlNSBinding{uri: s[valStart:valEnd]})
			} else if prefix, ok := strings.CutPrefix(attrName, "xmlns:"); ok && prefix != "" {
				*nsBindings = append(*nsBindings, xmlNSBinding{hasPrefix: true, prefix: prefix, uri: s[valStart:valEnd]})
			}
		}
	}
	return 0, false, false
}

func skipUntilHTMLCloseTag(s string, i int, tagName string) int {
	n := len(s)
	nameLen := len(tagName)
	for i < n {
		rel := strings.IndexByte(s[i:], '<')
		if rel < 0 {
			return n
		}
		lt := i + rel
		closeStart := lt + 2
		if lt+1 < n && s[lt+1] == '/' && closeStart+nameLen < n &&
			strings.EqualFold(s[closeStart:closeStart+nameLen], tagName) &&
			isHTMLTagNameDelimiter(s[closeStart+nameLen]) {
			afterName := closeStart + nameLen
			if gt := strings.IndexByte(s[afterName:], '>'); gt >= 0 {
				return afterName + gt + 1
			}
			return n
		}
		i = lt + 1
	}
	return n
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isHTMLSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == 0x0c
}

func isHTMLTagNameDelimiter(b byte) bool {
	return isHTMLSpace(b) || b == '>' || b == '/'
}
