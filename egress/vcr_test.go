package egress_test

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"scenery.sh/egress"
)

func TestWithVCRCassettesReplaysFetchAndClientOffline(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bodyB64 := base64.StdEncoding.EncodeToString([]byte(`{"id":"ch_123"}`))
	cassette := `{
  "version": 1,
  "key": "` + strings.Repeat("a", 64) + `",
  "service": "billing/service/billing",
  "recorded_at": "2026-12-09T00:00:00Z",
  "request": {
    "method": "POST",
    "url": "https://api.stripe.com/v1/charges?api_key=%5Bredacted%5D&expand=balance",
    "body_sha256": ""
  },
  "response": {
    "status": 200,
    "headers": {
      "content-type": ["application/json"]
    },
    "body": "` + bodyB64 + `",
    "final_url": "https://api.stripe.com/v1/charges?api_key=%5Bredacted%5D&expand=balance"
  }
}`
	if err := os.WriteFile(filepath.Join(dir, strings.Repeat("a", 64)+".json"), []byte(cassette), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, err := egress.WithVCRCassettes(context.Background(), dir)
	if err != nil {
		t.Fatalf("WithVCRCassettes: %v", err)
	}

	// 1. egress.Fetch matches even when caller passes a different api_key secret.
	resp, err := egress.Fetch(ctx, egress.Request{
		Method: http.MethodPost,
		URL:    "https://api.stripe.com/v1/charges?expand=balance&api_key=sk_live_secret",
		Body:   []byte(`{"amount":9900}`),
	})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if resp.StatusCode != 200 || string(resp.Body) != `{"id":"ch_123"}` {
		t.Fatalf("unexpected VCR response: status=%d body=%q", resp.StatusCode, string(resp.Body))
	}
	if got := resp.Headers.Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}

	// 2. egress.NewClient() also replays through the same VCR handler.
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.stripe.com/v1/charges?api_key=other&expand=balance", strings.NewReader(`{"amount":1}`))
	if err != nil {
		t.Fatal(err)
	}
	httpResp, err := egress.NewClient().Do(httpReq)
	if err != nil {
		t.Fatalf("NewClient().Do: %v", err)
	}
	defer func() { _ = httpResp.Body.Close() }()
	raw, _ := io.ReadAll(httpResp.Body)
	if httpResp.StatusCode != 200 || string(raw) != `{"id":"ch_123"}` {
		t.Fatalf("unexpected client VCR response: status=%d body=%q", httpResp.StatusCode, string(raw))
	}

	// 3. Unrecorded request returns a deterministic miss error.
	if _, err := egress.Fetch(ctx, egress.Request{Method: http.MethodGet, URL: "https://api.stripe.com/v1/unknown"}); err == nil || !strings.Contains(err.Error(), "egress_vcr_miss") {
		t.Fatalf("expected egress_vcr_miss error, got %v", err)
	}
}
