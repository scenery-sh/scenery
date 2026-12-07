package main

import (
	"context"
	"encoding/json"
	"io"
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

func TestBuildWorkerDevRouterConfigProjectsNamedFrontendAndCSP(t *testing.T) {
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
	baseURL := "http://localhost:4920"
	session := &localagent.Session{
		SessionID: "wt-named-frontend",
		BaseAppID: "demo",
		AppRoot:   t.TempDir(),
		Status:    "running",
		Backends: map[string]localagent.Backend{
			"admin": {Network: "tcp", Addr: "127.0.0.1:5175"},
		},
		RouteManifest: localagent.RouteManifest{
			Mode:     localagent.RouteModePath,
			BaseURL:  baseURL,
			Worktree: "main",
			Routes: map[string]localagent.RouteRecord{
				"root": {Name: "root", Kind: "scenery-index", URL: baseURL + "/", Path: "/"},
				"api":  {Name: "api", Kind: "api", URL: baseURL + "/api/", Path: "/api/", StripPrefix: "/api", Backend: "api"},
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
	}
	cfg := buildWorkerDevRouterConfig(session, localagent.PortLease{Port: 4920, URL: baseURL}, "127.0.0.1:5900", "", csp)
	if cfg == nil {
		t.Fatal("expected non-nil dev router config")
	}
	if cfg.LeasePort != 4920 || cfg.DashboardAddr != "127.0.0.1:5900" || cfg.FrontendCSP == nil || cfg.FrontendCSP.Dev == nil {
		t.Fatalf("unexpected dev router config: %+v", cfg)
	}
	var adminRoute *workerDevRouterRoute
	for i := range cfg.Routes {
		if cfg.Routes[i].Name == "admin" {
			adminRoute = &cfg.Routes[i]
			break
		}
	}
	if adminRoute == nil || adminRoute.Upstream != "127.0.0.1:5175" || adminRoute.StripPrefix != "/admin" {
		t.Fatalf("expected admin frontend upstream in dev router config, got %+v", cfg.Routes)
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
