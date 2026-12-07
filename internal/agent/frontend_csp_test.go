package agent

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"scenery.sh/internal/workerplan"
)

func extractCSPNonce(t *testing.T, headerVal string) string {
	t.Helper()
	for _, field := range strings.FieldsFunc(headerVal, func(r rune) bool { return r == ' ' || r == ';' }) {
		if strings.HasPrefix(field, "'nonce-") && strings.HasSuffix(field, "'") {
			return strings.TrimSuffix(strings.TrimPrefix(field, "'nonce-"), "'")
		}
	}
	t.Fatalf("CSP header missing 'nonce-...': %q", headerVal)
	return ""
}

func TestNewSessionPreservesAndClearsFrontendCSP(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	csp := &workerplan.FrontendCSP{
		Prod: workerplan.FrontendCSPPolicy{
			Directives: map[string][]string{"default-src": {"'self'"}},
			Nonce:      true,
		},
		Dev: &workerplan.FrontendCSPPolicy{
			Directives: map[string][]string{
				"default-src": {"'self'"},
				"connect-src": {"'self'", "ws:"},
			},
			Nonce: true,
		},
	}

	first, err := NewSession(RegisterRequest{
		BaseAppID:   "demo",
		AppRoot:     root,
		SessionID:   "main",
		FrontendCSP: csp,
	}, "127.0.0.1:9440", "http", nil)
	if err != nil {
		t.Fatal(err)
	}
	if first.FrontendCSP == nil || first.FrontendCSP.Dev == nil {
		t.Fatalf("expected FrontendCSP on session, got %+v", first.FrontendCSP)
	}

	// Partial update omitting FrontendCSP preserves the existing policy.
	preserved, err := NewSession(RegisterRequest{
		BaseAppID: "demo",
		AppRoot:   root,
		SessionID: "main",
		Status:    "running",
	}, "127.0.0.1:9440", "http", &first)
	if err != nil {
		t.Fatal(err)
	}
	if preserved.FrontendCSP == nil || preserved.FrontendCSP.Dev == nil {
		t.Fatalf("expected FrontendCSP to be preserved, got %+v", preserved.FrontendCSP)
	}

	// Explicit ClearFrontendCSP drops it.
	cleared, err := NewSession(RegisterRequest{
		BaseAppID:        "demo",
		AppRoot:          root,
		SessionID:        "main",
		ClearFrontendCSP: true,
	}, "127.0.0.1:9440", "http", &preserved)
	if err != nil {
		t.Fatal(err)
	}
	if cleared.FrontendCSP != nil {
		t.Fatalf("expected FrontendCSP to be cleared, got %+v", cleared.FrontendCSP)
	}
}

func TestInjectHTMLNonceMatchesRustHTML5ScannerRules(t *testing.T) {
	t.Parallel()

	// Quoted attribute containing <script> must not be corrupted.
	got := injectHTMLNonce(`<div title="<script>x</script>"><script>real()</script></div>`, "N1", false, false)
	want := `<div title="<script>x</script>"><script nonce="N1">real()</script></div>`
	if got != want {
		t.Fatalf("attr scan:\ngot  %s\nwant %s", got, want)
	}

	// HTML namespace: <script src="a.js" /> is NOT self-closing.
	got = injectHTMLNonce(`<script src="a.js" /><script>inside()</script></script><script>after()</script>`, "N2", false, false)
	want = `<script nonce="N2" src="a.js" /><script>inside()</script></script><script nonce="N2">after()</script>`
	if got != want {
		t.Fatalf("html self-closing:\ngot  %s\nwant %s", got, want)
	}

	// SVG foreign content: <script href="a.js" /> IS self-closing, CDATA skipped.
	got = injectHTMLNonce(`<svg><![CDATA[<script>cdata()</script>]]><script href="a.js" /><script>ok()</script></svg>`, "N3", false, false)
	want = `<svg><![CDATA[<script>cdata()</script>]]><script nonce="N3" href="a.js" /><script nonce="N3">ok()</script></svg>`
	if got != want {
		t.Fatalf("svg foreign content:\ngot  %s\nwant %s", got, want)
	}

	// Stale, empty, duplicate, and valueless nonce attributes are replaced cleanly.
	got = injectHTMLNonce(`<script nonce="stale" defer nonce="" nonce='dup' nonce src="/v.js"></script><style nonce="old">.a{}</style>`, "FRESH", true, false)
	want = `<script nonce="FRESH" defer src="/v.js"></script><style nonce="FRESH">.a{}</style>`
	if got != want {
		t.Fatalf("stale nonce replacement:\ngot  %s\nwant %s", got, want)
	}

	// HTML5 raw-text elements (iframe, noembed, noframes, xmp) must be skipped intact.
	got = injectHTMLNonce(`<iframe><script>fallback</script></iframe><noembed><script>ne</script></noembed><noframes><script>nf</script></noframes><xmp><script>x</script></xmp><script>real()</script>`, "H1", false, false)
	want = `<iframe><script>fallback</script></iframe><noembed><script>ne</script></noembed><noframes><script>nf</script></noframes><xmp><script>x</script></xmp><script nonce="H1">real()</script>`
	if got != want {
		t.Fatalf("html5 raw-text elements:\ngot  %s\nwant %s", got, want)
	}

	// XHTML (XML 1.0): self-closing <script/> and <style/> work anywhere, XML comments/CDATA/PIs are skipped,
	// and HTML raw-text skipping is not entered for <iframe>/<textarea>.
	xhtmlIn := `<?xml version="1.0"?><?pi <script>ignored()</script> ?><!-- <script>c()</script> --><html xmlns="http://www.w3.org/1999/xhtml"><head><script src="/a.js" /><script>run()</script><style href="/s.css" /><style>body{}</style><script><![CDATA[const s = "</script><script>cdata()</script>";]]></script></head><body><iframe><script>inIframe()</script></iframe><textarea><script>inTextarea()</script></textarea></body></html>`
	got = injectHTMLNonce(xhtmlIn, "X1", true, true)
	for _, substr := range []string{
		`<?pi <script>ignored()</script> ?>`,
		`<!-- <script>c()</script> -->`,
		`<script nonce="X1" src="/a.js" /><script nonce="X1">run()</script>`,
		`<style nonce="X1" href="/s.css" /><style nonce="X1">body{}</style>`,
		`<script nonce="X1"><![CDATA[const s = "</script><script>cdata()</script>";]]></script>`,
		`<iframe><script nonce="X1">inIframe()</script></iframe>`,
		`<textarea><script nonce="X1">inTextarea()</script></textarea>`,
	} {
		if !strings.Contains(got, substr) {
			t.Fatalf("xhtml scan missing %q in:\n%s", substr, got)
		}
	}
}

func TestFrontendCSPHeaderValueEffectiveDirectives(t *testing.T) {
	t.Parallel()

	scriptElem := &workerplan.FrontendCSPPolicy{
		Directives: map[string][]string{
			"default-src":     {"'self'"},
			"script-src":      {"'none'"},
			"script-src-elem": {"'self'", "https://cdn.example"},
			"style-src-elem":  {"'self'", "'nonce'"},
		},
		Nonce: true,
	}
	if !frontendCSPNeedsStyleNonce(scriptElem) {
		t.Fatal("expected needsStyleNonce=true for style-src-elem with 'nonce'")
	}
	got := frontendCSPHeaderValue(scriptElem, "XYZ")
	want := "default-src 'self'; script-src 'none'; script-src-elem 'self' https://cdn.example 'nonce-XYZ'; style-src-elem 'self' 'nonce-XYZ'"
	if got != want {
		t.Fatalf("header value = %q, want %q", got, want)
	}
}

func TestLocalAgentFrontendRouterAppliesDevCSPAndPerRequestNonce(t *testing.T) {
	var gzipHTML bytes.Buffer
	gzw := gzip.NewWriter(&gzipHTML)
	_, _ = gzw.Write([]byte(`<!doctype html><html><head><script src="/gz.js"></script></head></html>`))
	_ = gzw.Close()

	vite := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		// Conditional and range headers must be stripped on non-upgrade requests.
		if req.Header.Get("If-None-Match") != "" || req.Header.Get("If-Modified-Since") != "" || req.Header.Get("Range") != "" {
			t.Errorf("conditional/range header leaked to upstream on %s: inm=%q ims=%q range=%q",
				req.URL.Path, req.Header.Get("If-None-Match"), req.Header.Get("If-Modified-Since"), req.Header.Get("Range"))
		}
		switch req.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Security-Policy", "default-src 'unsafe-inline'")
			w.Header().Set("ETag", `"vite-etag"`)
			w.Header().Set("Last-Modified", "Mon, 01 Jan 2024 00:00:00 GMT")
			if req.Method == http.MethodHead {
				w.Header().Set("Content-Encoding", "gzip")
				w.Header().Set("Content-Length", "512")
				w.WriteHeader(http.StatusOK)
				return
			}
			_, _ = io.WriteString(w, `<!doctype html><html><head><style nonce="old">body{}</style><script type="module" src="/@vite/client"></script><script nonce="stale">boot()</script></head><body><div title="<script>fake</script>">ok</div></body></html>`)
		case "/gzip":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("ETag", `"gz-etag"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(gzipHTML.Bytes())
		case "/partial":
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Content-Range", "bytes 0-19/100")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, `<script>part()</script>`)
		case "/not-modified":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusNotModified)
		case "/brotli":
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Content-Encoding", "br")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "fake-br")
		case "/bad-utf8":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte{'<', 's', 'c', 'r', 'i', 'p', 't', '>', 0xff, 0xfe})
		case "/error-404":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Security-Policy", "default-src 'unsafe-inline'")
			w.Header().Set("ETag", `"err-etag"`)
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `<!doctype html><html><body><script>alert(1)</script></body></html>`)
		case "/error-500":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `<!doctype html><html><body><script>alert(1)</script></body></html>`)
		case "/xhtml":
			w.Header().Set("Content-Type", "application/xhtml+xml; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `<?xml version="1.0"?><html xmlns="http://www.w3.org/1999/xhtml"><head><script src="/a.js" /><script>run()</script></head></html>`)
		case "/assets/app.js":
			w.Header().Set("Content-Type", "application/javascript")
			w.Header().Set("ETag", `"js-etag"`)
			_, _ = io.WriteString(w, "console.log('ok');")
		case "/icon.svg":
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = io.WriteString(w, "<svg></svg>")
		default:
			http.NotFound(w, req)
		}
	}))
	defer vite.Close()
	viteAddr := strings.TrimPrefix(vite.URL, "http://")

	server, err := NewServer(RunOptions{
		Home:       t.TempDir(),
		RouterAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatal(err)
	}
	server.edgeToken = "test-token"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- server.Run(ctx) }()
	defer stopTestAgent(t, cancel, done)

	client := NewClient(server.paths.SocketPath)
	if err := waitForAgentPing(ctx, client); err != nil {
		t.Fatal(err)
	}

	csp := &workerplan.FrontendCSP{
		Prod: workerplan.FrontendCSPPolicy{
			Directives: map[string][]string{
				"default-src": {"'self'"},
				"script-src":  {"'self'"},
			},
			Nonce: true,
		},
		Dev: &workerplan.FrontendCSPPolicy{
			Directives: map[string][]string{
				"default-src": {"'self'"},
				"script-src":  {"'self'", "'unsafe-eval'"},
				"style-src":   {"'self'", "'nonce'"},
				"connect-src": {"'self'", "ws:", "wss:"},
			},
			Nonce: true,
		},
	}

	// Register path-mode session (the default scenery up routing path).
	pathSession, err := client.Register(ctx, RegisterRequest{
		BaseAppID: "demo",
		AppRoot:   t.TempDir(),
		Branch:    "feature/dev-csp",
		OwnerPID:  os.Getpid(),
		Backends: map[string]Backend{
			"web": {Network: "tcp", Addr: viteAddr},
		},
		RouteManifest: RouteManifest{
			Mode:    RouteModePath,
			BaseURL: "http://localhost:4001",
			Routes: map[string]RouteRecord{
				"root": {Name: "root", Kind: "frontend", URL: "http://localhost:4001/", Path: "/", Backend: "web"},
			},
		},
		FrontendCSP: csp,
	})
	if err != nil {
		t.Fatal(err)
	}

	httpClient := &http.Client{
		Transport: &http.Transport{DisableCompression: true},
	}
	doPathReq := func(method, targetPath string, extraHeaders map[string]string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, "http://"+server.routerAddr+targetPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "localhost:4001"
		req.Header.Set("Accept", "text/html")
		req.Header.Set("X-Scenery-Session", pathSession.SessionID)
		req.Header.Set("X-Scenery-Local-Route-Mode", string(RouteModePath))
		req.Header.Set("X-Scenery-Edge-Token", "test-token")
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// 1. Path-mode GET /: applies dev CSP override, injects fresh nonces into script+style, replaces stale nonces.
	resp1 := doPathReq(http.MethodGet, "/", map[string]string{
		"If-None-Match":     `"vite-etag"`,
		"If-Modified-Since": "Mon, 01 Jan 2024 00:00:00 GMT",
		"Range":             "bytes=0-10",
		"Accept-Encoding":   "br, gzip",
	})
	body1Bytes, _ := io.ReadAll(resp1.Body)
	_ = resp1.Body.Close()
	body1 := string(body1Bytes)
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", resp1.StatusCode)
	}
	if resp1.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", resp1.Header.Get("Cache-Control"))
	}
	if resp1.Header.Get("ETag") != "" || resp1.Header.Get("Last-Modified") != "" {
		t.Fatalf("expected ETag/Last-Modified stripped, got etag=%q lm=%q", resp1.Header.Get("ETag"), resp1.Header.Get("Last-Modified"))
	}
	if resp1.Header.Get("Content-Length") != strconv.Itoa(len(body1Bytes)) {
		t.Fatalf("Content-Length = %q, want %d", resp1.Header.Get("Content-Length"), len(body1Bytes))
	}
	csp1 := resp1.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp1, "connect-src 'self' ws: wss:") || !strings.Contains(csp1, "'unsafe-eval'") {
		t.Fatalf("expected dev CSP override, got %q", csp1)
	}
	if strings.Contains(csp1, "'unsafe-inline'") {
		t.Fatalf("upstream CSP was not stripped: %q", csp1)
	}
	nonce1 := extractCSPNonce(t, csp1)
	if len(nonce1) != 24 {
		t.Fatalf("nonce length = %d (%q), want 24", len(nonce1), nonce1)
	}
	if !strings.Contains(body1, `<script nonce="`+nonce1+`" type="module" src="/@vite/client"></script>`) {
		t.Fatalf("missing nonced module script: %s", body1)
	}
	if !strings.Contains(body1, `<script nonce="`+nonce1+`">boot()</script>`) || strings.Contains(body1, "stale") {
		t.Fatalf("stale script nonce not replaced: %s", body1)
	}
	if !strings.Contains(body1, `<style nonce="`+nonce1+`">body{}</style>`) || strings.Contains(body1, `nonce="old"`) {
		t.Fatalf("stale style nonce not replaced: %s", body1)
	}
	if !strings.Contains(body1, `<div title="<script>fake</script>">ok</div>`) {
		t.Fatalf("attribute containing <script> was corrupted: %s", body1)
	}

	// 2. Second request must receive a distinct nonce.
	resp2 := doPathReq(http.MethodGet, "/", nil)
	_, _ = io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	nonce2 := extractCSPNonce(t, resp2.Header.Get("Content-Security-Policy"))
	if nonce1 == nonce2 {
		t.Fatalf("expected distinct nonces across requests, both were %q", nonce1)
	}

	// 3. Gzip GET /gzip decompresses and injects nonce cleanly.
	gzResp := doPathReq(http.MethodGet, "/gzip", nil)
	gzBodyBytes, _ := io.ReadAll(gzResp.Body)
	_ = gzResp.Body.Close()
	if gzResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /gzip status = %d, want 200", gzResp.StatusCode)
	}
	if gzResp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("expected Content-Encoding removed on rewritten gzip HTML, got %q", gzResp.Header.Get("Content-Encoding"))
	}
	gzNonce := extractCSPNonce(t, gzResp.Header.Get("Content-Security-Policy"))
	if !strings.Contains(string(gzBodyBytes), `<script nonce="`+gzNonce+`" src="/gz.js"></script>`) {
		t.Fatalf("gzip HTML missing nonce: %s", string(gzBodyBytes))
	}

	// 4. Gzip HEAD / succeeds without decoding body and strips ETag/Last-Modified/Content-Encoding/Content-Length.
	headResp := doPathReq(http.MethodHead, "/", nil)
	headBody, _ := io.ReadAll(headResp.Body)
	_ = headResp.Body.Close()
	if headResp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD / status = %d, want 200", headResp.StatusCode)
	}
	if len(headBody) != 0 {
		t.Fatalf("HEAD / body length = %d, want 0", len(headBody))
	}
	if headResp.Header.Get("Cache-Control") != "no-store" || headResp.Header.Get("Content-Encoding") != "" || headResp.Header.Get("ETag") != "" || headResp.Header.Get("Last-Modified") != "" {
		t.Fatalf("unexpected HEAD / headers: %+v", headResp.Header)
	}
	_ = extractCSPNonce(t, headResp.Header.Get("Content-Security-Policy"))

	// 5. Partial 206, 304, brotli, and invalid UTF-8 HTML fail closed with 502 and no CSP header.
	for _, failPath := range []string{"/partial", "/not-modified", "/brotli", "/bad-utf8"} {
		r := doPathReq(http.MethodGet, failPath, nil)
		_, _ = io.ReadAll(r.Body)
		_ = r.Body.Close()
		if r.StatusCode != http.StatusBadGateway {
			t.Fatalf("GET %s status = %d, want 502", failPath, r.StatusCode)
		}
		if r.Header.Get("Content-Security-Policy") != "" {
			t.Fatalf("GET %s must not emit CSP header on fail-closed 502: %q", failPath, r.Header.Get("Content-Security-Policy"))
		}
	}

	// 5b. Non-2xx error HTML responses receive strict CSP header (with unused nonce + no-store)
	// WITHOUT injecting nonces into `<script>` tags in the error body.
	for _, tc := range []struct {
		path   string
		status int
	}{
		{path: "/error-404", status: http.StatusNotFound},
		{path: "/error-500", status: http.StatusInternalServerError},
	} {
		// Use non-HTML Accept so SPA fallback doesn't rewrite 404 to /.
		errResp := doPathReq(http.MethodGet, tc.path, map[string]string{"Accept": "*/*"})
		errBodyBytes, _ := io.ReadAll(errResp.Body)
		_ = errResp.Body.Close()
		errBody := string(errBodyBytes)
		if errResp.StatusCode != tc.status {
			t.Fatalf("GET %s status = %d, want %d", tc.path, errResp.StatusCode, tc.status)
		}
		if errResp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("GET %s Cache-Control = %q, want no-store", tc.path, errResp.Header.Get("Cache-Control"))
		}
		if errResp.Header.Get("ETag") != "" {
			t.Fatalf("GET %s ETag should be stripped, got %q", tc.path, errResp.Header.Get("ETag"))
		}
		errCSP := errResp.Header.Get("Content-Security-Policy")
		if strings.Contains(errCSP, "'unsafe-inline'") {
			t.Fatalf("GET %s upstream CSP was not stripped: %q", tc.path, errCSP)
		}
		errNonce := extractCSPNonce(t, errCSP)
		if strings.Contains(errBody, "nonce=") || strings.Contains(errBody, errNonce) {
			t.Fatalf("GET %s must NOT inject nonce into error HTML body: %s", tc.path, errBody)
		}
		if !strings.Contains(errBody, `<script>alert(1)</script>`) {
			t.Fatalf("GET %s error HTML body unexpectedly modified: %s", tc.path, errBody)
		}
	}

	// 5c. 200 OK application/xhtml+xml uses XML tokenization for self-closing <script/>.
	xhtmlResp := doPathReq(http.MethodGet, "/xhtml", nil)
	xhtmlBodyBytes, _ := io.ReadAll(xhtmlResp.Body)
	_ = xhtmlResp.Body.Close()
	if xhtmlResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /xhtml status = %d, want 200", xhtmlResp.StatusCode)
	}
	xhtmlNonce := extractCSPNonce(t, xhtmlResp.Header.Get("Content-Security-Policy"))
	if !strings.Contains(string(xhtmlBodyBytes), `<script nonce="`+xhtmlNonce+`" src="/a.js" /><script nonce="`+xhtmlNonce+`">run()</script>`) {
		t.Fatalf("XHTML self-closing script nonce injection failed: %s", string(xhtmlBodyBytes))
	}

	// 6. Non-HTML assets do NOT receive HTML CSP rewriting.
	for _, assetPath := range []string{"/assets/app.js", "/icon.svg"} {
		r := doPathReq(http.MethodGet, assetPath, nil)
		_, _ = io.ReadAll(r.Body)
		_ = r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", assetPath, r.StatusCode)
		}
		if r.Header.Get("Content-Security-Policy") != "" {
			t.Fatalf("GET %s should not receive frontend HTML CSP: %q", assetPath, r.Header.Get("Content-Security-Policy"))
		}
	}

	// 7. Host-mode frontend route (handleFrontendRoute) also applies dev CSP and per-request nonce.
	hostSession, err := client.Register(ctx, RegisterRequest{
		BaseAppID: "demo-host",
		AppRoot:   t.TempDir(),
		Branch:    "feature/host-csp",
		OwnerPID:  os.Getpid(),
		Backends: map[string]Backend{
			"web": {Network: "tcp", Addr: viteAddr},
		},
		FrontendCSP: csp,
	})
	if err != nil {
		t.Fatal(err)
	}
	hostRoute := hostSession.RouteManifest.Routes["web"].URL
	req, err := http.NewRequest(http.MethodGet, "http://"+server.routerAddr+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = strings.TrimPrefix(strings.TrimSuffix(hostRoute, "/"), "http://")
	req.Header.Set("Accept", "text/html")
	hostResp, err := httpClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	hostBodyBytes, _ := io.ReadAll(hostResp.Body)
	_ = hostResp.Body.Close()
	if hostResp.StatusCode != http.StatusOK {
		t.Fatalf("host-mode GET / status = %d, want 200", hostResp.StatusCode)
	}
	hostNonce := extractCSPNonce(t, hostResp.Header.Get("Content-Security-Policy"))
	if !strings.Contains(string(hostBodyBytes), `<script nonce="`+hostNonce+`" type="module" src="/@vite/client"></script>`) {
		t.Fatalf("host-mode HTML missing nonce: %s", string(hostBodyBytes))
	}
}

func TestInjectHTMLNonceXHTMLPrefixedElements(t *testing.T) {
	doc := `<h:html xmlns:h="http://www.w3.org/1999/xhtml" xmlns:x="https://example.com/custom">` +
		`<h:head><h:style>body{}</h:style><h:script src="/a.js" /><h:script>boot()</h:script><x:script>skip()</x:script></h:head></h:html>`
	got := injectHTMLNonce(doc, "XHTML123", true, true)
	for _, want := range []string{
		`<h:style nonce="XHTML123">body{}</h:style>`,
		`<h:script nonce="XHTML123" src="/a.js" />`,
		`<h:script nonce="XHTML123">boot()</h:script>`,
		`<x:script>skip()</x:script>`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected %q in %q", want, got)
		}
	}
}
