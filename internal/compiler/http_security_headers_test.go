package compiler

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHTTPGatewaySecurityHeadersValidation(t *testing.T) {
	writeApp := func(t *testing.T, headersBlock string) *Result {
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
  ` + headersBlock + `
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

	okRes := writeApp(t, `security_headers = {
    "content-security-policy" = "default-src 'self'; img-src 'self' data:"
    "x-content-type-options" = "nosniff"
    "cross-origin-opener-policy" = "same-origin"
    "cross-origin-embedder-policy" = "require-corp"
  }`)
	for _, d := range okRes.Diagnostics {
		if d.Severity == "error" {
			t.Fatalf("unexpected compile error: %+v", d)
		}
	}

	badRes := writeApp(t, `security_headers = {
    "x-custom-unlisted" = "value"
  }`)
	found := false
	for _, d := range badRes.Diagnostics {
		if d.Code == "SCN2119" && strings.Contains(d.Message, "unsupported HTTP gateway security header") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected SCN2119 for unsupported security header, got: %+v", badRes.Diagnostics)
	}
}
