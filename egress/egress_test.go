package egress_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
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

func TestNewTransportBlocksDefaultClientRedirectAndRejectsHostMismatch(t *testing.T) {
	calls := 0
	ctx := egress.WithTestHandler(context.Background(), func(_ context.Context, _ egress.Request) (egress.Response, error) {
		calls++
		return egress.Response{
			StatusCode: http.StatusTemporaryRedirect,
			Headers:    http.Header{"Location": {"https://other.example.com/target"}},
			FinalURL:   "https://start.example.com/",
		}, nil
	})
	// Default http.Client WITHOUT CheckRedirect still cannot follow 3xx through NewTransport.
	bareClient := &http.Client{
		Transport: egress.NewTransport(egress.WithMaxRedirects(0)),
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://start.example.com/", strings.NewReader("secret-body"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := bareClient.Do(req)
	if err != nil {
		t.Fatalf("bareClient.Do failed: %v", err)
	}
	_ = resp.Body.Close()
	if calls != 1 || resp.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("expected 1 call and 307 status, got calls=%d status=%d", calls, resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "" {
		t.Fatalf("expected NewTransport to strip Location on 3xx, got %q", loc)
	}

	// NewClient preserves Location on 3xx while still blocking client-side redirects.
	calls = 0
	safeClient := egress.NewClient(egress.WithMaxRedirects(0))
	req2, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://start.example.com/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp2, err := safeClient.Do(req2)
	if err != nil {
		t.Fatalf("safeClient.Do failed: %v", err)
	}
	_ = resp2.Body.Close()
	if calls != 1 || resp2.StatusCode != http.StatusTemporaryRedirect || resp2.Header.Get("Location") != "https://other.example.com/target" {
		t.Fatalf("expected NewClient to preserve 307 + Location without following, got calls=%d status=%d loc=%q", calls, resp2.StatusCode, resp2.Header.Get("Location"))
	}

	// Mismatched req.Host must be rejected before calling Fetch so CookieJar
	// cannot read or store cookies under a different authority.
	calls = 0
	mismatchReq, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://start.example.com/data", nil)
	if err != nil {
		t.Fatal(err)
	}
	mismatchReq.Host = "victim.example.com"
	if _, err := safeClient.Do(mismatchReq); errs.Code(err) != errs.InvalidArgument {
		t.Fatalf("mismatched req.Host code = %v, want invalid_argument", errs.Code(err))
	}
	if calls != 0 {
		t.Fatalf("expected Fetch not to be called on req.Host mismatch, got %d calls", calls)
	}

	// Opaque URLs ignore URL.Host in URL.String() and must be rejected.
	opaqueReq, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://start.example.com/data", nil)
	if err != nil {
		t.Fatal(err)
	}
	opaqueReq.URL.Opaque = "//evil.example.com/data"
	if _, err := safeClient.Do(opaqueReq); errs.Code(err) != errs.InvalidArgument {
		t.Fatalf("opaque URL code = %v, want invalid_argument", errs.Code(err))
	}
	if calls != 0 {
		t.Fatalf("expected Fetch not to be called on opaque URL, got %d calls", calls)
	}
}

func TestRoundTripStripsSetCookieOnCrossOriginRedirectOnly(t *testing.T) {
	startURL, err := url.Parse("https://start.example.com/login")
	if err != nil {
		t.Fatal(err)
	}

	// Cross-origin redirect: Set-Cookie must be stripped from RoundTrip response
	// so http.Client.Jar never stores the target origin's cookie under startURL.
	crossOriginCtx := egress.WithTestHandler(context.Background(), func(_ context.Context, _ egress.Request) (egress.Response, error) {
		return egress.Response{
			StatusCode: http.StatusOK,
			Headers: http.Header{
				"Set-Cookie": {"sid=target-secret; Path=/"},
				"X-Target":   {"kept"},
			},
			Body:     []byte("ok"),
			FinalURL: "https://other.example.com/done",
		}, nil
	})

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := egress.NewClient()
	client.Jar = jar

	req, err := http.NewRequestWithContext(crossOriginCtx, http.MethodGet, startURL.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("cross-origin client.Do failed: %v", err)
	}
	_ = resp.Body.Close()
	if got := resp.Header.Values("Set-Cookie"); len(got) != 0 {
		t.Fatalf("expected Set-Cookie stripped on cross-origin redirect, got %v", got)
	}
	if resp.Header.Get("X-Target") != "kept" {
		t.Fatalf("expected non-cookie header preserved, got %+v", resp.Header)
	}
	if cookies := jar.Cookies(startURL); len(cookies) != 0 {
		t.Fatalf("expected no cookies stored for initial origin, got %v", cookies)
	}

	// Fetch directly MUST preserve Set-Cookie verbatim even on cross-origin redirect.
	fetchResp, err := egress.Fetch(crossOriginCtx, egress.Request{URL: startURL.String()})
	if err != nil {
		t.Fatalf("egress.Fetch failed: %v", err)
	}
	if got := fetchResp.Headers.Values("Set-Cookie"); len(got) != 1 || got[0] != "sid=target-secret; Path=/" {
		t.Fatalf("expected Fetch to preserve Set-Cookie verbatim, got %v", got)
	}

	// Same-origin redirect (including explicit default :443 port): Set-Cookie preserved.
	sameOriginCtx := egress.WithTestHandler(context.Background(), func(_ context.Context, _ egress.Request) (egress.Response, error) {
		return egress.Response{
			StatusCode: http.StatusOK,
			Headers:    http.Header{"Set-Cookie": {"session=same-origin; Path=/"}},
			Body:       []byte("ok"),
			FinalURL:   "https://START.EXAMPLE.COM:443/dashboard",
		}, nil
	})
	sameReq, err := http.NewRequestWithContext(sameOriginCtx, http.MethodGet, startURL.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	sameResp, err := client.Do(sameReq)
	if err != nil {
		t.Fatalf("same-origin client.Do failed: %v", err)
	}
	_ = sameResp.Body.Close()
	if got := sameResp.Header.Values("Set-Cookie"); len(got) != 1 {
		t.Fatalf("expected Set-Cookie preserved on same-origin redirect, got %v", got)
	}
	if cookies := jar.Cookies(startURL); len(cookies) != 1 || cookies[0].Name != "session" || cookies[0].Value != "same-origin" {
		t.Fatalf("expected same-origin cookie stored in jar, got %v", cookies)
	}
}
