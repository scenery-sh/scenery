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

func activeDevFrontendCSP(csp *workerplan.FrontendCSP) *workerplan.FrontendCSPPolicy {
	if csp == nil {
		return nil
	}
	if csp.Dev != nil {
		return csp.Dev
	}
	return &csp.Prod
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

func applyFrontendCSPResponse(resp *http.Response, policy *workerplan.FrontendCSPPolicy, htmlPrefix string) error {
	media := responseMediaType(resp.Header)
	isHTML := media == "text/html" || media == "application/xhtml+xml"
	isHead := resp.Request != nil && resp.Request.Method == http.MethodHead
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

	if !policy.Nonce {
		if htmlPrefix != "" && media == "text/html" && resp.StatusCode != http.StatusNotModified && resp.StatusCode != http.StatusNoContent {
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				return err
			}
			body = rewriteHTMLRootRefs(body, htmlPrefix)
			resp.Body = io.NopCloser(bytes.NewReader(body))
			resp.ContentLength = int64(len(body))
			resp.TransferEncoding = nil
			resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
		}
		resp.Header.Set(frontendCSPHeaderName(policy), frontendCSPHeaderValue(policy, ""))
		return nil
	}

	if resp.StatusCode == http.StatusNotModified {
		return fmt.Errorf("refusing 304 Not Modified HTML response when CSP nonce injection is enabled")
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
	if htmlPrefix != "" && media == "text/html" {
		raw = rewriteHTMLRootRefs(raw, htmlPrefix)
	}
	nonce, err := generateFrontendCSPNonce()
	if err != nil {
		return err
	}
	rewritten := []byte(injectHTMLNonce(string(raw), nonce, frontendCSPNeedsStyleNonce(policy)))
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

// injectHTMLNonce mirrors the Rust kernel's HTML5-aware nonce injector: it
// skips comments, CDATA, declarations, and quoted attributes on all opening
// tags, tracks `<svg>`/`<math>` foreign-content depth for `/` self-closing
// behavior, and replaces any stale/empty/duplicate `nonce` attributes on
// targeted `<script>` (and `<style>` when injectStyles is true) tags.
func injectHTMLNonce(htmlText, nonce string, injectStyles bool) string {
	n := len(htmlText)
	var out strings.Builder
	out.Grow(n + 64)
	lastCopied := 0
	i := 0
	foreignDepth := 0
	var nonceSpans []byteSpan

	for i < n {
		rel := strings.IndexByte(htmlText[i:], '<')
		if rel < 0 {
			break
		}
		lt := i + rel

		// 1. HTML comments (`<!-- ... -->`, including abrupt `<!-->` and `<!--->`).
		if strings.HasPrefix(htmlText[lt:], "<!--") {
			afterOpen := lt + 4
			if strings.HasPrefix(htmlText[afterOpen:], ">") {
				i = afterOpen + 1
			} else if strings.HasPrefix(htmlText[afterOpen:], "->") {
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

		// 3. Declarations and processing instructions (`<!...>`, `<?...>`).
		if htmlText[afterLT] == '!' || htmlText[afterLT] == '?' {
			if gt := strings.IndexByte(htmlText[afterLT:], '>'); gt >= 0 {
				i = afterLT + gt + 1
			} else {
				i = n
			}
			continue
		}

		// 4. End tags (`</...>`) and leaving foreign content.
		if htmlText[afterLT] == '/' {
			nameStart := afterLT + 1
			nameEnd := nameStart
			for nameEnd < n && !isHTMLTagNameDelimiter(htmlText[nameEnd]) {
				nameEnd++
			}
			closeName := htmlText[nameStart:nameEnd]
			if (strings.EqualFold(closeName, "svg") || strings.EqualFold(closeName, "math")) && foreignDepth > 0 {
				foreignDepth--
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
		isScript := strings.EqualFold(tagName, "script")
		isStyle := strings.EqualFold(tagName, "style")
		isTextarea := strings.EqualFold(tagName, "textarea")
		isTitle := strings.EqualFold(tagName, "title")
		shouldInject := isScript || (isStyle && injectStyles)
		isRawText := isScript || isStyle || isTextarea || isTitle

		nonceSpans = nonceSpans[:0]
		var targetSpans *[]byteSpan
		if shouldInject {
			targetSpans = &nonceSpans
		}
		tagEnd, selfClosing, ok := scanHTMLOpenTag(htmlText, nameEnd, targetSpans)
		if !ok {
			break
		}

		if (strings.EqualFold(tagName, "svg") || strings.EqualFold(tagName, "math")) && !selfClosing {
			foreignDepth++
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
		if isRawText && !(selfClosing && foreignDepth > 0) {
			i = skipUntilHTMLCloseTag(htmlText, i, tagName)
		}
	}

	out.WriteString(htmlText[lastCopied:])
	return out.String()
}

func builderEndsWithSep(b *strings.Builder) bool {
	s := b.String()
	if len(s) == 0 {
		return false
	}
	last := s[len(s)-1]
	return isHTMLSpace(last) || last == '/'
}

func scanHTMLOpenTag(s string, i int, nonceSpans *[]byteSpan) (int, bool, bool) {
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
		isNonce := strings.EqualFold(s[attrStart:i], "nonce")
		attrEnd := i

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
				for i < n && s[i] != quote {
					i++
				}
				if i >= n {
					return 0, false, false
				}
				i++
			} else {
				for i < n && !isHTMLSpace(s[i]) && s[i] != '>' {
					i++
				}
			}
			attrEnd = i
		} else {
			i = afterName
		}

		if isNonce && nonceSpans != nil {
			*nonceSpans = append(*nonceSpans, byteSpan{start: wsStart, end: attrEnd})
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
