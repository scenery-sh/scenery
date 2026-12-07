package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	localagent "scenery.sh/internal/agent"
	"scenery.sh/internal/app"
	"scenery.sh/internal/compiler"
	"scenery.sh/internal/workerplan"
)

func TestSelectWorkerFrontendProjectsDeclarativeCSP(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	// Resolve symlinks on macOS (/var -> /private/var) to match EvalSymlinks check.
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	appSCN := `
application "demo" {}
http_gateway "public_api" {
  exposure        = "internet"
  base_path       = "/"
  cors            = std.cors.application
  trusted_proxies = std.trusted_proxies.none
  forwarded       = std.forwarded_headers.reject
  frontend_csp {
    report_only     = false
    nonce           = true
    default_src     = ["'self'"]
    script_src      = ["'self'"]
    connect_src     = ["'self'"]
    frame_ancestors = ["'none'"]
    dev {
      report_only = true
      connect_src = ["'self'", "ws:", "wss:"]
    }
  }
}
`
	if err := os.WriteFile(filepath.Join(root, "app.scn"), []byte(appSCN), 0o600); err != nil {
		t.Fatal(err)
	}
	compiled, err := compiler.Compile(root)
	if err != nil {
		t.Fatal(err)
	}
	if !compiled.Valid() {
		t.Fatalf("unexpected compile diagnostics: %+v", compiled.Diagnostics)
	}

	cfg := app.Config{
		Name: "demo",
		Frontends: map[string]app.FrontendConfig{
			"web": {Root: "web", Adapter: "vite", Mode: "static"},
		},
	}
	frontend, err := selectWorkerFrontend(root, cfg, compiled)
	if err != nil {
		t.Fatalf("selectWorkerFrontend failed: %v", err)
	}
	if frontend == nil || frontend.CSP == nil {
		t.Fatalf("expected frontend with projected CSP, got %+v", frontend)
	}
	if !frontend.CSP.Prod.Nonce || frontend.CSP.Prod.ReportOnly {
		t.Fatalf("unexpected prod CSP flags: %+v", frontend.CSP.Prod)
	}
	if !slices.Equal(frontend.CSP.Prod.Directives["frame-ancestors"], []string{"'none'"}) {
		t.Fatalf("unexpected prod frame-ancestors: %v", frontend.CSP.Prod.Directives["frame-ancestors"])
	}
	if frontend.CSP.Dev == nil || !frontend.CSP.Dev.ReportOnly || !frontend.CSP.Dev.Nonce {
		t.Fatalf("unexpected dev CSP: %+v", frontend.CSP.Dev)
	}
	if !slices.Equal(frontend.CSP.Dev.Directives["connect-src"], []string{"'self'", "ws:", "wss:"}) {
		t.Fatalf("unexpected dev connect-src: %v", frontend.CSP.Dev.Directives["connect-src"])
	}

	raw, err := json.Marshal(frontend)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if _, ok := wire["csp"].(map[string]any); !ok {
		t.Fatalf("expected csp object in workerFrontend JSON, got %s", string(raw))
	}
}

func TestDevSupervisorPublishesFrontendCSPToLocalAgentRouter(t *testing.T) {
	root := t.TempDir()
	appSCN := `
application "demo" {}
http_gateway "public_api" {
  exposure        = "internet"
  base_path       = "/"
  cors            = std.cors.application
  trusted_proxies = std.trusted_proxies.none
  forwarded       = std.forwarded_headers.reject
  frontend_csp {
    nonce       = true
    default_src = ["'self'"]
    script_src  = ["'self'"]
    connect_src = ["'self'"]
    dev {
      script_src  = ["'self'", "'unsafe-eval'"]
      connect_src = ["'self'", "ws:", "wss:"]
    }
  }
}
`
	if err := os.WriteFile(filepath.Join(root, "app.scn"), []byte(appSCN), 0o600); err != nil {
		t.Fatal(err)
	}
	compiled, err := compiler.Compile(root)
	if err != nil {
		t.Fatal(err)
	}
	if !compiled.Valid() {
		t.Fatalf("unexpected compile diagnostics: %+v", compiled.Diagnostics)
	}
	csp, err := projectWorkerFrontendCSP(compiled.Manifest)
	if err != nil || csp == nil {
		t.Fatalf("projectWorkerFrontendCSP failed: csp=%+v err=%v", csp, err)
	}

	vite := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><head><script type="module" src="/@vite/client"></script></head><body>dev</body></html>`)
	}))
	defer vite.Close()

	home := t.TempDir()
	paths := localagent.PathsForHome(home)
	server, err := localagent.NewServer(localagent.RunOptions{
		Home:       home,
		RouterAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Run(ctx) }()
	defer func() {
		cancel()
		<-serverDone
	}()

	client := localagent.NewClient(paths.SocketPath)
	var health localagent.HealthResponse
	for range 200 {
		h, pingErr := client.Health(ctx)
		if pingErr == nil && h.RouterAddr != "" {
			health = h
			break
		}
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if health.RouterAddr == "" {
		t.Fatal("local agent server did not become healthy")
	}

	initialSession, err := client.Register(ctx, localagent.RegisterRequest{
		BaseAppID:   "demo",
		Environment: "local",
		AppRoot:     root,
		Branch:      "main",
		Status:      "starting",
		OwnerPID:    os.Getpid(),
		Backends: map[string]localagent.Backend{
			"web": {Network: "tcp", Addr: strings.TrimPrefix(vite.URL, "http://")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	supervisor := &devSupervisor{
		root:         root,
		cfg:          app.Config{Name: "demo"},
		env:          app.ResolvedEnv{Name: "local"},
		agent:        client,
		agentSession: &initialSession,
	}
	supervisor.setFrontendCSP(csp)
	supervisor.updateAgentSession(ctx, "running", "12345")

	updated := supervisor.currentAgentSession()
	if updated == nil || updated.FrontendCSP == nil || updated.FrontendCSP.Dev == nil {
		t.Fatalf("expected updated session to carry FrontendCSP, got %+v", updated)
	}

	webRoute := updated.RouteManifest.Routes["web"].URL
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+health.RouterAddr+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = strings.TrimPrefix(strings.TrimSuffix(webRoute, "/"), "http://")
	req.Header.Set("Accept", "text/html")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	cspHeader := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(cspHeader, "connect-src 'self' ws: wss:") || !strings.Contains(cspHeader, "'unsafe-eval'") {
		t.Fatalf("expected dev CSP override on scenery up frontend route, got %q", cspHeader)
	}
	var nonce string
	for _, field := range strings.FieldsFunc(cspHeader, func(r rune) bool { return r == ' ' || r == ';' }) {
		if strings.HasPrefix(field, "'nonce-") && strings.HasSuffix(field, "'") {
			nonce = strings.TrimSuffix(strings.TrimPrefix(field, "'nonce-"), "'")
			break
		}
	}
	if nonce == "" {
		t.Fatalf("missing per-request nonce in CSP header: %q", cspHeader)
	}
	if !strings.Contains(string(bodyBytes), `<script nonce="`+nonce+`" type="module" src="/@vite/client"></script>`) {
		t.Fatalf("expected nonced script tag in dev HTML response, got %s", string(bodyBytes))
	}
}

func TestLocalPathRouterAppliesDevCSPAndNonceToNamedFrontend(t *testing.T) {
	vite := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("If-None-Match") != "" || req.Header.Get("If-Modified-Since") != "" || req.Header.Get("Range") != "" {
			t.Errorf("conditional/range header leaked to named frontend on %s: inm=%q ims=%q range=%q",
				req.URL.Path, req.Header.Get("If-None-Match"), req.Header.Get("If-Modified-Since"), req.Header.Get("Range"))
		}
		if ae := req.Header.Get("Accept-Encoding"); ae != "" && ae != "identity" {
			t.Errorf("unexpected Accept-Encoding leaked to named frontend on %s: %q", req.URL.Path, ae)
		}
		switch req.URL.Path {
		case "/admin/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Security-Policy", "default-src 'unsafe-inline'")
			w.Header().Set("ETag", `"admin-etag"`)
			w.Header().Set("Last-Modified", "Mon, 01 Jan 2024 00:00:00 GMT")
			_, _ = io.WriteString(w, `<!doctype html><html><head><script type="module" src="/@vite/client"></script><script nonce="stale">boot()</script></head><body>admin</body></html>`)
		case "/admin/error":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `<!doctype html><html><body><script>alert(1)</script></body></html>`)
		case "/admin/src/main.tsx":
			w.Header().Set("Content-Type", "application/javascript")
			_, _ = io.WriteString(w, `import "/@vite/client";`)
		default:
			http.NotFound(w, req)
		}
	}))
	defer vite.Close()

	dashboard := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer dashboard.Close()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	baseURL := fmt.Sprintf("http://localhost:%d", port)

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
				"connect-src": {"'self'", "ws:", "wss:"},
			},
			Nonce: true,
		},
	}

	session := localagent.Session{
		SessionID: "wt-named-frontend",
		BaseAppID: "demo",
		AppRoot:   t.TempDir(),
		Status:    "running",
		Backends: map[string]localagent.Backend{
			"admin": {Network: "tcp", Addr: strings.TrimPrefix(vite.URL, "http://")},
		},
		RouteManifest: localagent.RouteManifest{
			Mode:    localagent.RouteModePath,
			BaseURL: baseURL,
			Routes: map[string]localagent.RouteRecord{
				"root": {Name: "root", Kind: "scenery-index", URL: baseURL + "/", Path: "/"},
				"admin": {
					Name:        "admin",
					Kind:        "frontend",
					URL:         baseURL + "/admin/",
					Path:        "/admin/",
					StripPrefix: "/admin",
					Backend:     "admin",
				},
			},
		},
		FrontendCSP: csp,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cleanup, err := startLocalPathRouter(ctx, localPathRouterOptions{
		Session:          session,
		PortLease:        localagent.PortLease{Port: port, URL: baseURL},
		EdgeToken:        "edge-token",
		UpstreamAddr:     strings.TrimPrefix(upstream.URL, "http://"),
		DashboardBackend: localagent.Backend{Network: "tcp", Addr: strings.TrimPrefix(dashboard.URL, "http://")},
		Listener:         ln,
		ErrorWriter:      io.Discard,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	httpClient := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	extractNonce := func(t *testing.T, headerVal string) string {
		t.Helper()
		for _, field := range strings.FieldsFunc(headerVal, func(r rune) bool { return r == ' ' || r == ';' }) {
			if strings.HasPrefix(field, "'nonce-") && strings.HasSuffix(field, "'") {
				return strings.TrimSuffix(strings.TrimPrefix(field, "'nonce-"), "'")
			}
		}
		t.Fatalf("missing per-request nonce in CSP header %q", headerVal)
		return ""
	}

	req1, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/admin/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req1.Header.Set("If-None-Match", `"admin-etag"`)
	req1.Header.Set("If-Modified-Since", "Mon, 01 Jan 2024 00:00:00 GMT")
	req1.Header.Set("Range", "bytes=0-10")
	req1.Header.Set("Accept-Encoding", "br, gzip")

	resp1, err := httpClient.Do(req1)
	if err != nil {
		t.Fatal(err)
	}
	body1Bytes, _ := io.ReadAll(resp1.Body)
	_ = resp1.Body.Close()
	body1 := string(body1Bytes)
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin/ status = %d, want 200", resp1.StatusCode)
	}
	if resp1.Header.Get("Cache-Control") != "no-store" || resp1.Header.Get("ETag") != "" || resp1.Header.Get("Last-Modified") != "" {
		t.Fatalf("unexpected caching headers on nonced named frontend: %+v", resp1.Header)
	}
	csp1 := resp1.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp1, "connect-src 'self' ws: wss:") || !strings.Contains(csp1, "'unsafe-eval'") {
		t.Fatalf("expected dev CSP override on named frontend, got %q", csp1)
	}
	if strings.Contains(csp1, "'unsafe-inline'") {
		t.Fatalf("upstream CSP was not stripped: %q", csp1)
	}
	nonce1 := extractNonce(t, csp1)
	if !strings.Contains(body1, `<script nonce="`+nonce1+`" type="module" src="/admin/@vite/client"></script>`) {
		t.Fatalf("expected prefix-rewritten + nonced script tag, got %s", body1)
	}
	if !strings.Contains(body1, `<script nonce="`+nonce1+`">boot()</script>`) || strings.Contains(body1, "stale") {
		t.Fatalf("expected stale script nonce replaced, got %s", body1)
	}

	// Second request gets a fresh distinct nonce.
	resp2, err := httpClient.Get(baseURL + "/admin/")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	nonce2 := extractNonce(t, resp2.Header.Get("Content-Security-Policy"))
	if nonce1 == nonce2 {
		t.Fatalf("expected distinct nonces across requests, both were %q", nonce1)
	}

	// Non-2xx error HTML gets strict CSP header WITHOUT injecting nonce into <script>.
	errResp, err := httpClient.Get(baseURL + "/admin/error")
	if err != nil {
		t.Fatal(err)
	}
	errBodyBytes, _ := io.ReadAll(errResp.Body)
	_ = errResp.Body.Close()
	errBody := string(errBodyBytes)
	if errResp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("GET /admin/error status = %d, want 500", errResp.StatusCode)
	}
	if errResp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("expected no-store on error HTML, got %q", errResp.Header.Get("Cache-Control"))
	}
	errNonce := extractNonce(t, errResp.Header.Get("Content-Security-Policy"))
	if strings.Contains(errBody, "nonce=") || strings.Contains(errBody, errNonce) {
		t.Fatalf("error HTML must not receive injected nonce: %s", errBody)
	}
	if !strings.Contains(errBody, `<script>alert(1)</script>`) {
		t.Fatalf("unexpected error HTML body: %s", errBody)
	}

	// JS asset still gets root-ref rewriting and no HTML CSP header.
	jsResp, err := httpClient.Get(baseURL + "/admin/src/main.tsx")
	if err != nil {
		t.Fatal(err)
	}
	jsBodyBytes, _ := io.ReadAll(jsResp.Body)
	_ = jsResp.Body.Close()
	if jsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /admin/src/main.tsx status = %d, want 200", jsResp.StatusCode)
	}
	if jsResp.Header.Get("Content-Security-Policy") != "" {
		t.Fatalf("JS response should not receive HTML CSP header: %q", jsResp.Header.Get("Content-Security-Policy"))
	}
	if string(jsBodyBytes) != `import "/admin/@vite/client";` {
		t.Fatalf("unexpected JS body: %s", string(jsBodyBytes))
	}
}

func TestProcessAndBackendReregistrationsPreserveAuthoritativeFrontendCSP(t *testing.T) {
	home := t.TempDir()
	paths := localagent.PathsForHome(home)
	server, err := localagent.NewServer(localagent.RunOptions{
		Home:       home,
		RouterAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Run(ctx) }()
	defer func() {
		cancel()
		<-serverDone
	}()

	client := localagent.NewClient(paths.SocketPath)
	for range 200 {
		if h, pingErr := client.Health(ctx); pingErr == nil && h.RouterAddr != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	root := t.TempDir()
	cspV1 := &workerplan.FrontendCSP{
		Prod: workerplan.FrontendCSPPolicy{
			Directives: map[string][]string{"default-src": {"'self'"}, "script-src": {"'self'"}},
			Nonce:      true,
		},
	}
	cspV2 := &workerplan.FrontendCSP{
		Prod: workerplan.FrontendCSPPolicy{
			Directives: map[string][]string{"default-src": {"'self'"}, "script-src": {"'self'", "https://v2.example"}},
			Nonce:      true,
		},
	}

	staleSession, err := client.Register(ctx, localagent.RegisterRequest{
		BaseAppID:   "demo",
		Environment: "local",
		AppRoot:     root,
		Branch:      "main",
		Status:      "running",
		OwnerPID:    os.Getpid(),
		Backends: map[string]localagent.Backend{
			"web": {Network: "tcp", Addr: "127.0.0.1:5173"},
		},
		FrontendCSP: cspV1,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate a newer compile updating FrontendCSP to v2 in the agent while supervisor holds staleSession (v1).
	if _, err := client.Register(ctx, localagent.RegisterRequest{
		BaseAppID:   "demo",
		Environment: "local",
		AppRoot:     root,
		SessionID:   staleSession.SessionID,
		Branch:      "main",
		Status:      "running",
		OwnerPID:    os.Getpid(),
		Backends:    staleSession.Backends,
		FrontendCSP: cspV2,
	}); err != nil {
		t.Fatal(err)
	}

	supervisor := &devSupervisor{
		root:         root,
		cfg:          app.Config{Name: "demo"},
		env:          app.ResolvedEnv{Name: "local"},
		agent:        client,
		agentSession: &staleSession,
	}

	if err := supervisor.updateManagedFrontendSession(ctx, "web", localagent.Backend{Network: "tcp", Addr: "127.0.0.1:5174"}, nil); err != nil {
		t.Fatalf("updateManagedFrontendSession failed: %v", err)
	}
	got := supervisor.currentAgentSession()
	if got == nil || got.FrontendCSP == nil || !slices.Equal(got.FrontendCSP.Prod.Directives["script-src"], []string{"'self'", "https://v2.example"}) {
		t.Fatalf("updateManagedFrontendSession overwrote newer CSP: %+v", got)
	}

	// Restore stale v1 snapshot and verify updateDesktopSessionProcess also preserves v2.
	supervisor.storeAgentSession(&staleSession)
	if err := supervisor.updateDesktopSessionProcess(ctx, "web", 4242); err != nil {
		t.Fatalf("updateDesktopSessionProcess failed: %v", err)
	}
	got = supervisor.currentAgentSession()
	if got == nil || got.FrontendCSP == nil || !slices.Equal(got.FrontendCSP.Prod.Directives["script-src"], []string{"'self'", "https://v2.example"}) {
		t.Fatalf("updateDesktopSessionProcess overwrote newer CSP: %+v", got)
	}

	// Simulate a newer compile clearing FrontendCSP via ClearFrontendCSP: true.
	if _, err := client.Register(ctx, localagent.RegisterRequest{
		BaseAppID:        "demo",
		Environment:      "local",
		AppRoot:          root,
		SessionID:        staleSession.SessionID,
		Branch:           "main",
		Status:           "running",
		OwnerPID:         os.Getpid(),
		Backends:         staleSession.Backends,
		ClearFrontendCSP: true,
	}); err != nil {
		t.Fatal(err)
	}

	// Both process/backend updates from a stale v1 snapshot must keep FrontendCSP cleared.
	supervisor.storeAgentSession(&staleSession)
	if err := supervisor.updateManagedFrontendSession(ctx, "web", localagent.Backend{Network: "tcp", Addr: "127.0.0.1:5175"}, nil); err != nil {
		t.Fatalf("updateManagedFrontendSession after clear failed: %v", err)
	}
	if cur := supervisor.currentAgentSession(); cur == nil || cur.FrontendCSP != nil {
		t.Fatalf("updateManagedFrontendSession resurrected cleared CSP: %+v", cur)
	}

	supervisor.storeAgentSession(&staleSession)
	if err := supervisor.updateDesktopSessionProcess(ctx, "web", 4243); err != nil {
		t.Fatalf("updateDesktopSessionProcess after clear failed: %v", err)
	}
	if cur := supervisor.currentAgentSession(); cur == nil || cur.FrontendCSP != nil {
		t.Fatalf("updateDesktopSessionProcess resurrected cleared CSP: %+v", cur)
	}
}
