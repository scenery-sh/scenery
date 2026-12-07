package egress_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"scenery.sh/egress"
	"scenery.sh/errs"
	"scenery.sh/internal/appsdk"
)

type mockEgressHost struct {
	appsdk.Host
	fetch func(ctx context.Context, req appsdk.EgressRequest) (appsdk.EgressResponse, error)
}

func (m mockEgressHost) EgressFetch(ctx context.Context, req appsdk.EgressRequest) (appsdk.EgressResponse, error) {
	return m.fetch(ctx, req)
}

func TestFetchDelegatesToHostAndNormalizesDefaults(t *testing.T) {
	previous := appsdk.CurrentHost()
	t.Cleanup(func() { appsdk.RegisterHost(previous) })

	var seen appsdk.EgressRequest
	appsdk.RegisterHost(mockEgressHost{
		fetch: func(_ context.Context, req appsdk.EgressRequest) (appsdk.EgressResponse, error) {
			seen = req
			h := make(http.Header)
			h.Add("Content-Type", "application/json")
			return appsdk.EgressResponse{
				StatusCode: http.StatusCreated,
				Headers:    h,
				Body:       []byte(`{"ok":true}`),
				FinalURL:   "https://api.example.com/v1/items",
			}, nil
		},
	})

	zero := 0
	resp, err := egress.Fetch(context.Background(), egress.Request{
		URL:              "https://api.example.com/v1/items",
		Headers:          http.Header{"X-Api-Key": {"secret"}},
		Timeout:          3 * time.Second,
		MaxRedirects:     &zero,
		MaxResponseBytes: 64 << 10,
	})
	if err != nil {
		t.Fatalf("Fetch failed: %v", err)
	}
	if seen.Method != http.MethodGet {
		t.Fatalf("Method = %q, want GET", seen.Method)
	}
	if seen.Timeout != 3*time.Second || seen.MaxRedirects == nil || *seen.MaxRedirects != 0 || seen.MaxResponseBytes != 64<<10 {
		t.Fatalf("unexpected forwarded options: %+v", seen)
	}
	if resp.StatusCode != http.StatusCreated || string(resp.Body) != `{"ok":true}` || resp.FinalURL != "https://api.example.com/v1/items" {
		t.Fatalf("unexpected response: %+v", resp)
	}
}

func TestFetchValidationAndMissingRuntime(t *testing.T) {
	previous := appsdk.CurrentHost()
	t.Cleanup(func() { appsdk.RegisterHost(previous) })
	appsdk.RegisterHost(nil)

	if _, err := egress.Fetch(context.Background(), egress.Request{}); errs.Code(err) != errs.InvalidArgument {
		t.Fatalf("empty URL code = %v, want invalid_argument", errs.Code(err))
	}
	if _, err := egress.Fetch(context.Background(), egress.Request{
		URL:  "https://example.com",
		Body: make([]byte, (4<<20)+1),
	}); errs.Code(err) != errs.InvalidArgument {
		t.Fatalf("oversized body code = %v, want invalid_argument", errs.Code(err))
	}
	if _, err := egress.Fetch(context.Background(), egress.Request{
		URL: "https://example.com",
	}); errs.Code(err) != errs.Unavailable {
		t.Fatalf("missing host code = %v, want unavailable", errs.Code(err))
	}
}

func TestNewClientRoundTripperAdapter(t *testing.T) {
	var seen egress.Request
	ctx := egress.WithTestHandler(context.Background(), func(_ context.Context, req egress.Request) (egress.Response, error) {
		seen = req
		return egress.Response{
			StatusCode: http.StatusOK,
			Headers:    http.Header{"X-Reply": {"yes"}},
			Body:       []byte("hello-egress"),
			FinalURL:   "https://final.example.com/hook",
		}, nil
	})

	client := egress.NewClient(
		egress.WithTimeout(5*time.Second),
		egress.WithMaxRedirects(0),
		egress.WithMaxResponseBytes(4096),
	)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://start.example.com/hook", strings.NewReader(`{"event":"ping"}`))
	if err != nil {
		t.Fatal(err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	httpResp, err := client.Do(httpReq)
	if err != nil {
		t.Fatalf("client.Do failed: %v", err)
	}
	defer func() { _ = httpResp.Body.Close() }()

	payload, err := io.ReadAll(httpResp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if httpResp.StatusCode != http.StatusOK || string(payload) != "hello-egress" {
		t.Fatalf("unexpected HTTP response: status=%d body=%q", httpResp.StatusCode, payload)
	}
	if httpResp.Header.Get("X-Reply") != "yes" {
		t.Fatalf("missing response header: %+v", httpResp.Header)
	}
	if httpResp.Request.URL.String() != "https://final.example.com/hook" {
		t.Fatalf("Request.URL = %q, want final URL", httpResp.Request.URL.String())
	}
	if seen.Method != http.MethodPost || string(seen.Body) != `{"event":"ping"}` || seen.MaxRedirects == nil || *seen.MaxRedirects != 0 {
		t.Fatalf("unexpected captured request: %+v", seen)
	}

	// Verify 3xx returned when max_redirects=0 is NOT followed again by http.Client.
	calls := 0
	redirCtx := egress.WithTestHandler(context.Background(), func(_ context.Context, _ egress.Request) (egress.Response, error) {
		calls++
		return egress.Response{
			StatusCode: http.StatusFound,
			Headers:    http.Header{"Location": {"https://other.example.com/next"}},
		}, nil
	})
	redirReq, err := http.NewRequestWithContext(redirCtx, http.MethodGet, "https://start.example.com/", nil)
	if err != nil {
		t.Fatal(err)
	}
	redirResp, err := client.Do(redirReq)
	if err != nil {
		t.Fatalf("client.Do redirect failed: %v", err)
	}
	_ = redirResp.Body.Close()
	if calls != 1 || redirResp.StatusCode != http.StatusFound {
		t.Fatalf("expected 1 call and 302 status, got calls=%d status=%d", calls, redirResp.StatusCode)
	}

	// Oversized request body rejected cleanly in RoundTripper.
	bigReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://start.example.com/", bytes.NewReader(make([]byte, (4<<20)+10)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Do(bigReq); errs.Code(err) != errs.InvalidArgument {
		t.Fatalf("oversized RoundTripper body code = %v, want invalid_argument", errs.Code(err))
	}
}
