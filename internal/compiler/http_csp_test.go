package compiler

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func compileFrontendCSPApp(t *testing.T, extraGatewayBody string) *Result {
	t.Helper()
	dir := t.TempDir()
	appSCN := `
application "demo" {}
http_gateway "public_api" {
  exposure        = "internet"
  base_path       = "/"
  cors            = std.cors.application
  trusted_proxies = std.trusted_proxies.none
  forwarded       = std.forwarded_headers.reject
` + extraGatewayBody + `
}
`
	if err := os.WriteFile(filepath.Join(dir, "app.scn"), []byte(appSCN), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := Compile(dir)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestHTTPGatewayFrontendCSPValidAndMergedDev(t *testing.T) {
	t.Parallel()
	res := compileFrontendCSPApp(t, `
  frontend_csp {
    report_only               = false
    nonce                     = true
    default_src               = ["'self'"]
    script_src                = ["'self'"]
    style_src                 = ["'self'", "'unsafe-inline'"]
    img_src                   = ["'self'", "data:"]
    connect_src               = ["'self'"]
    font_src                  = ["'self'"]
    frame_ancestors           = ["'none'"]
    upgrade_insecure_requests = true
    directives = {
      "report-to" = "csp-endpoint"
    }
    dev {
      script_src                = ["'self'", "'unsafe-eval'"]
      connect_src               = ["'self'", "ws:", "wss:"]
      upgrade_insecure_requests = false
    }
  }
`)
	for _, d := range res.Diagnostics {
		if d.Severity == "error" {
			t.Fatalf("unexpected compile error: %+v", d)
		}
	}

	resolved, err := ResolveFrontendCSP(res.Manifest.Resources)
	if err != nil {
		t.Fatalf("ResolveFrontendCSP failed: %v", err)
	}
	if resolved == nil {
		t.Fatal("expected resolved frontend CSP")
	}
	if resolved.Prod.ReportOnly || !resolved.Prod.Nonce {
		t.Fatalf("unexpected prod flags: %+v", resolved.Prod)
	}
	if !slices.Equal(resolved.Prod.Directives["default-src"], []string{"'self'"}) {
		t.Fatalf("unexpected prod default-src: %v", resolved.Prod.Directives["default-src"])
	}
	if _, ok := resolved.Prod.Directives["upgrade-insecure-requests"]; !ok {
		t.Fatalf("expected upgrade-insecure-requests in prod: %v", resolved.Prod.Directives)
	}
	if !slices.Equal(resolved.Prod.Directives["report-to"], []string{"csp-endpoint"}) {
		t.Fatalf("unexpected prod report-to: %v", resolved.Prod.Directives["report-to"])
	}
	if resolved.Dev == nil {
		t.Fatal("expected resolved dev policy")
	}
	if !resolved.Dev.Nonce {
		t.Fatalf("expected dev policy to inherit nonce=true: %+v", resolved.Dev)
	}
	if !slices.Equal(resolved.Dev.Directives["connect-src"], []string{"'self'", "ws:", "wss:"}) {
		t.Fatalf("unexpected dev connect-src: %v", resolved.Dev.Directives["connect-src"])
	}
	if !slices.Equal(resolved.Dev.Directives["img-src"], []string{"'self'", "data:"}) {
		t.Fatalf("expected dev policy to inherit prod img-src, got: %v", resolved.Dev.Directives["img-src"])
	}
	if _, ok := resolved.Dev.Directives["upgrade-insecure-requests"]; ok {
		t.Fatalf("expected dev upgrade_insecure_requests=false to remove inherited directive")
	}
}

func TestHTTPGatewayFrontendCSPValidationRejectsUnsafeAndInvalidSpecs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		body    string
		wantSub string
	}{
		{
			name: "rejects crlf header injection",
			body: `
  frontend_csp {
    default_src = ["'self'\r\nX-Injected: evil"]
  }
`,
			wantSub: "forbidden header or directive delimiter",
		},
		{
			name: "rejects semicolon directive smuggling",
			body: `
  frontend_csp {
    script_src = ["'self'; script-src 'unsafe-inline'"]
  }
`,
			wantSub: "forbidden header or directive delimiter",
		},
		{
			name: "rejects comma header splitting",
			body: `
  frontend_csp {
    default_src = ["'self',default-src *"]
  }
`,
			wantSub: "forbidden header or directive delimiter",
		},
		{
			name: "rejects unknown directive name",
			body: `
  frontend_csp {
    directives = {
      "x-evil-src" = ["'self'"]
    }
  }
`,
			wantSub: "unsupported CSP directive",
		},
		{
			name: "rejects duplicate directive in attribute and map",
			body: `
  frontend_csp {
    script_src = ["'self'"]
    directives = {
      "script-src" = ["'self'"]
    }
  }
`,
			wantSub: "both as an attribute and in directives",
		},
		{
			name: "rejects empty frontend_csp block",
			body: `
  frontend_csp {
    nonce = true
  }
`,
			wantSub: "must declare at least one CSP directive",
		},
		{
			name: "rejects nonce placeholder without nonce enabled",
			body: `
  frontend_csp {
    nonce      = false
    script_src = ["'self'", "'nonce'"]
  }
`,
			wantSub: "uses 'nonce' placeholder without nonce = true",
		},
		{
			name: "rejects script_src none with nonce enabled",
			body: `
  frontend_csp {
    nonce      = true
    script_src = ["'none'"]
  }
`,
			wantSub: "effective script directive script-src is ['none']",
		},
		{
			name: "rejects script_src_elem none with nonce enabled",
			body: `
  frontend_csp {
    nonce      = true
    script_src = ["'self'"]
    directives = {
      "script-src-elem" = ["'none'"]
    }
  }
`,
			wantSub: "effective script directive script-src-elem is ['none']",
		},
		{
			name: "rejects default_src none with nonce enabled when no script directive overrides",
			body: `
  frontend_csp {
    nonce       = true
    default_src = ["'none'"]
  }
`,
			wantSub: "effective script directive default-src is ['none']",
		},
		{
			name: "rejects script_src none even when style_src declares nonce placeholder",
			body: `
  frontend_csp {
    nonce      = true
    script_src = ["'none'"]
    style_src  = ["'self'", "'nonce'"]
  }
`,
			wantSub: "effective script directive script-src is ['none']",
		},
		{
			name: "rejects nonce placeholder in non-element directive img_src",
			body: `
  frontend_csp {
    nonce   = true
    img_src = ["'self'", "'nonce'"]
  }
`,
			wantSub: "non-element directive \"img-src\"",
		},
		{
			name: "rejects nonce placeholder in script-src-attr",
			body: `
  frontend_csp {
    nonce = true
    directives = {
      "script-src-attr" = ["'nonce'"]
    }
  }
`,
			wantSub: "non-element directive \"script-src-attr\"",
		},
		{
			name: "rejects shadowed nonce placeholder in script-src when script-src-elem lacks nonce",
			body: `
  frontend_csp {
    nonce      = true
    script_src = ["'self'", "'nonce'"]
    directives = {
      "script-src-elem" = ["'self'"]
    }
  }
`,
			wantSub: "shadowed 'nonce' placeholder in script-src",
		},
		{
			name: "rejects shadowed nonce placeholder in style-src when style-src-elem lacks nonce",
			body: `
  frontend_csp {
    nonce     = true
    style_src = ["'self'", "'nonce'"]
    directives = {
      "style-src-elem" = ["'self'"]
    }
  }
`,
			wantSub: "shadowed 'nonce' placeholder in style-src",
		},
		{
			name: "rejects shadowed nonce placeholder in default-src when script and style override it",
			body: `
  frontend_csp {
    nonce       = true
    default_src = ["'self'", "'nonce'"]
    script_src  = ["'self'"]
    style_src   = ["'self'"]
  }
`,
			wantSub: "shadowed 'nonce' placeholder in default-src",
		},
		{
			name: "rejects dev override turning off nonce while inheriting placeholder",
			body: `
  frontend_csp {
    nonce      = true
    script_src = ["'self'", "'nonce'"]
    dev {
      nonce = false
    }
  }
`,
			wantSub: "uses 'nonce' placeholder without nonce = true",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := compileFrontendCSPApp(t, tc.body)
			found := false
			for _, d := range res.Diagnostics {
				if d.Code == "SCN2124" && strings.Contains(d.Message, tc.wantSub) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected SCN2124 containing %q, got: %+v", tc.wantSub, res.Diagnostics)
			}
		})
	}
}

func TestHTTPGatewayFrontendCSPRejectsMultipleGateways(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	appSCN := `
application "demo" {}
http_gateway "one" {
  exposure        = "internet"
  base_path       = "/"
  cors            = std.cors.application
  trusted_proxies = std.trusted_proxies.none
  forwarded       = std.forwarded_headers.reject
  frontend_csp {
    default_src = ["'self'"]
  }
}
http_gateway "two" {
  exposure        = "internet"
  base_path       = "/admin"
  cors            = std.cors.application
  trusted_proxies = std.trusted_proxies.none
  forwarded       = std.forwarded_headers.reject
  frontend_csp {
    default_src = ["'self'"]
  }
}
`
	if err := os.WriteFile(filepath.Join(dir, "app.scn"), []byte(appSCN), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := Compile(dir)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range res.Diagnostics {
		if d.Code == "SCN2124" && strings.Contains(d.Message, "at most one HTTP gateway") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected SCN2124 for multiple frontend_csp gateways, got: %+v", res.Diagnostics)
	}
}

func TestHTTPGatewayFrontendCSPAllowsValidElementDirectivesAndNonShadowedPlaceholders(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		body string
	}{
		{
			name: "script-src-elem overrides script-src none",
			body: `
  frontend_csp {
    nonce      = true
    script_src = ["'none'"]
    directives = {
      "script-src-elem" = ["'self'"]
    }
  }
`,
		},
		{
			name: "style-only nonce placeholder with auto script nonce",
			body: `
  frontend_csp {
    nonce      = true
    default_src = ["'self'"]
    script_src = ["'self'"]
    style_src  = ["'self'", "'nonce'"]
  }
`,
		},
		{
			name: "default-src nonce applies to styles when only script-src overrides",
			body: `
  frontend_csp {
    nonce       = true
    default_src = ["'self'", "'nonce'"]
    script_src  = ["'self'"]
  }
`,
		},
		{
			name: "both script-src and script-src-elem declare nonce",
			body: `
  frontend_csp {
    nonce      = true
    script_src = ["'self'", "'nonce'"]
    directives = {
      "script-src-elem" = ["'self'", "'nonce'"]
    }
  }
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := compileFrontendCSPApp(t, tc.body)
			for _, d := range res.Diagnostics {
				if d.Severity == "error" {
					t.Fatalf("unexpected compile error: %+v", d)
				}
			}
			resolved, err := ResolveFrontendCSP(res.Manifest.Resources)
			if err != nil || resolved == nil {
				t.Fatalf("ResolveFrontendCSP failed: resolved=%+v err=%v", resolved, err)
			}
		})
	}
}
