package runtime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"scenery.sh/errs"
	"scenery.sh/internal/appsdk"
	"scenery.sh/internal/workerabi"
)

func TestEgressFetchWorkerCapabilityWireRoundTrip(t *testing.T) {
	var capturedPath string
	var capturedAuth string
	var capturedScope string
	var capturedBody map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedPath = r.URL.Path
		capturedAuth = r.Header.Get("Authorization")
		capturedScope = r.Header.Get(workerabi.ScopeHeader)
		if err := json.NewDecoder(r.Body).Decode(&capturedBody); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if capturedBody["url"] == "http://169.254.169.254/latest/meta-data/" {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":    "permission_denied",
				"message": "egress target address is blocked",
				"meta":    map[string]any{"reason": "ssrf_blocked"},
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":    200,
			"headers":   map[string][]string{"content-type": {"text/plain"}},
			"body":      base64.StdEncoding.EncodeToString([]byte("wire-ok")),
			"final_url": "https://api.example.com/final",
		})
	}))
	defer server.Close()

	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{
		Proxy: func(*http.Request) (*url.URL, error) { return parsed, nil },
	}
	ctx := context.WithValue(context.Background(), workerCapabilitiesKey{}, &workerCapabilities{
		scope:     "scope-123",
		token:     "tok-abc",
		transport: transport,
	})

	zero := 0
	resp, err := EgressFetch(ctx, appsdk.EgressRequest{
		Method:           http.MethodPost,
		URL:              "https://api.example.com/hook",
		Headers:          http.Header{"X-Custom": {"v1"}},
		Body:             []byte("hello"),
		Timeout:          2 * time.Second,
		MaxRedirects:     &zero,
		MaxResponseBytes: 1024,
	})
	if err != nil {
		t.Fatalf("EgressFetch failed: %v", err)
	}
	if capturedPath != "/host/v1/egress/fetch" || capturedAuth != "Bearer tok-abc" || capturedScope != "scope-123" {
		t.Fatalf("unexpected capability request: path=%q auth=%q scope=%q", capturedPath, capturedAuth, capturedScope)
	}
	if resp.StatusCode != 200 || string(resp.Body) != "wire-ok" || resp.FinalURL != "https://api.example.com/final" {
		t.Fatalf("unexpected EgressResponse: %+v", resp)
	}
	if resp.Headers.Get("Content-Type") != "text/plain" {
		t.Fatalf("unexpected headers: %+v", resp.Headers)
	}

	_, err = EgressFetch(ctx, appsdk.EgressRequest{
		Method: http.MethodGet,
		URL:    "http://169.254.169.254/latest/meta-data/",
	})
	if errs.Code(err) != errs.PermissionDenied {
		t.Fatalf("blocked SSRF error code = %v, want permission_denied (err=%v)", errs.Code(err), err)
	}
}
