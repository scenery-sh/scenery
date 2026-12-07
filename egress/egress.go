// Package egress provides an SSRF-safe outbound HTTP client backed by the
// Scenery Host (`/host/v1/egress/fetch`). Services opt in declaratively via an
// `egress { ... }` block on their service resource in `.scn`.
//
// The Host enforces scheme and host allowlists, blocks all non-public IPv4/IPv6
// ranges (including CGNAT, NAT64, IPv4-mapped private, loopback, link-local,
// and cloud metadata), pins single-lookup DNS resolution against rebinding,
// validates every redirect hop, strips sensitive credentials on cross-origin
// redirects, and caps response body sizes while streaming.
package egress

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"scenery.sh/errs"
	"scenery.sh/internal/appsdk"
)

const maxRequestBodyBytes = 4 << 20

// Request describes an outbound HTTP request executed by the Scenery Host.
type Request struct {
	// Method is the HTTP verb (defaults to GET when empty).
	Method string
	// URL is the target URL. HTTPS is required unless the service's egress
	// policy explicitly sets allow_http = true.
	URL string
	// Headers are optional request headers. Hop-by-hop headers and Host are
	// managed by the Host.
	Headers http.Header
	// Body is the optional request payload (at most 4 MiB).
	Body []byte
	// Timeout optionally tightens the per-request deadline relative to the
	// service's declared egress timeout.
	Timeout time.Duration
	// MaxRedirects optionally tightens the redirect limit relative to the
	// service's declared egress policy. Setting *MaxRedirects = 0 disables
	// following redirects and returns 3xx responses directly.
	MaxRedirects *int
	// MaxResponseBytes optionally tightens the streaming response body cap
	// relative to the service's declared egress policy.
	MaxResponseBytes int64
}

// Response holds the HTTP response returned by the Scenery Host.
type Response struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
	FinalURL   string
}

// Fetch executes req through the Host's SSRF-safe outbound HTTP capability.
func Fetch(ctx context.Context, req Request) (Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	normalized, err := normalizeRequest(req)
	if err != nil {
		return Response{}, err
	}
	if handler, ok := testHandlerFromContext(ctx); ok {
		return handler(ctx, normalized)
	}
	host := appsdk.CurrentHost()
	if host == nil {
		return Response{}, errs.B().Code(errs.Unavailable).Msg("egress capability requires the scenery runtime").Err()
	}
	resp, err := host.EgressFetch(ctx, appsdk.EgressRequest{
		Method:           normalized.Method,
		URL:              normalized.URL,
		Headers:          normalized.Headers,
		Body:             normalized.Body,
		Timeout:          normalized.Timeout,
		MaxRedirects:     normalized.MaxRedirects,
		MaxResponseBytes: normalized.MaxResponseBytes,
	})
	if err != nil {
		return Response{}, err
	}
	return Response{
		StatusCode: resp.StatusCode,
		Headers:    resp.Headers,
		Body:       resp.Body,
		FinalURL:   resp.FinalURL,
	}, nil
}

func normalizeRequest(req Request) (Request, error) {
	req.URL = strings.TrimSpace(req.URL)
	if req.URL == "" {
		return Request{}, errs.B().Code(errs.InvalidArgument).Msg("egress URL is required").Err()
	}
	req.Method = strings.ToUpper(strings.TrimSpace(req.Method))
	if req.Method == "" {
		req.Method = http.MethodGet
	}
	if len(req.Body) > maxRequestBodyBytes {
		return Request{}, errs.B().Code(errs.InvalidArgument).Msg("egress request body exceeds maximum size of 4 MiB").Err()
	}
	if req.Timeout < 0 {
		return Request{}, errs.B().Code(errs.InvalidArgument).Msg("egress timeout must not be negative").Err()
	}
	if req.MaxRedirects != nil && *req.MaxRedirects < 0 {
		return Request{}, errs.B().Code(errs.InvalidArgument).Msg("egress max_redirects must not be negative").Err()
	}
	if req.MaxResponseBytes < 0 {
		return Request{}, errs.B().Code(errs.InvalidArgument).Msg("egress max_response_bytes must not be negative").Err()
	}
	if req.Headers != nil {
		req.Headers = req.Headers.Clone()
	}
	return req, nil
}

type transportConfig struct {
	timeout          time.Duration
	maxRedirects     *int
	maxResponseBytes int64
}

// TransportOption configures a RoundTripper or http.Client created by
// NewTransport or NewClient.
type TransportOption func(*transportConfig)

// WithTimeout tightens the per-request timeout sent to the Host.
func WithTimeout(timeout time.Duration) TransportOption {
	return func(c *transportConfig) {
		c.timeout = timeout
	}
}

// WithMaxRedirects tightens the maximum redirect hops followed by the Host.
// Pass 0 to disable following redirects.
func WithMaxRedirects(maxRedirects int) TransportOption {
	return func(c *transportConfig) {
		value := maxRedirects
		c.maxRedirects = &value
	}
}

// WithMaxResponseBytes tightens the maximum streaming response body size.
func WithMaxResponseBytes(maxBytes int64) TransportOption {
	return func(c *transportConfig) {
		c.maxResponseBytes = maxBytes
	}
}

type roundTripper struct {
	cfg                   transportConfig
	stripRedirectLocation bool
}

// NoClientRedirect disables redirect following in net/http.Client so that
// redirect limits, SSRF validation, and cross-origin header stripping remain
// enforced centrally by the Scenery Host.
func NoClientRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// NewTransport returns an http.RoundTripper that routes all outbound HTTP
// requests through the Host's SSRF-safe egress capability.
//
// Because net/http.Client follows 3xx responses by default when CheckRedirect
// is unset, NewTransport strips the Location header on 3xx responses so an
// arbitrary http.Client cannot bypass Host redirect limits or cross-origin
// header/body policies. Prefer NewClient (which installs NoClientRedirect and
// preserves Location on 3xx) or Fetch for callers that need raw 3xx headers.
func NewTransport(opts ...TransportOption) http.RoundTripper {
	return newTransport(true, opts...)
}

func newTransport(stripRedirectLocation bool, opts ...TransportOption) http.RoundTripper {
	var cfg transportConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return &roundTripper{
		cfg:                   cfg,
		stripRedirectLocation: stripRedirectLocation,
	}
}

// NewClient returns an *http.Client backed by the SSRF-safe egress transport
// with CheckRedirect set to NoClientRedirect. Client-side redirect following is
// disabled because the Host validates and follows redirects centrally under
// the service's egress policy.
func NewClient(opts ...TransportOption) *http.Client {
	return &http.Client{
		Transport:     newTransport(false, opts...),
		CheckRedirect: NoClientRedirect,
	}
}

func (t *roundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, errs.B().Code(errs.InvalidArgument).Msg("egress request URL is required").Err()
	}
	if req.URL.Opaque != "" {
		return nil, errs.B().Code(errs.InvalidArgument).Msg("egress request URL must not use opaque form").Err()
	}
	// Require exact match when req.Host is set: Go's net/http.Client uses
	// req.Host when interacting with CookieJar, while the Host dispatches to
	// req.URL. Using ASCII/exact equality avoids Unicode case-fold mismatches
	// across distinct IDNA domains.
	if req.Host != "" && req.Host != req.URL.Host {
		return nil, errs.B().Code(errs.InvalidArgument).Msg("egress request Host must match URL host").Err()
	}
	var body []byte
	if req.Body != nil {
		defer func() { _ = req.Body.Close() }()
		data, err := io.ReadAll(io.LimitReader(req.Body, maxRequestBodyBytes+1))
		if err != nil {
			return nil, err
		}
		if len(data) > maxRequestBodyBytes {
			return nil, errs.B().Code(errs.InvalidArgument).Msg("egress request body exceeds maximum size of 4 MiB").Err()
		}
		body = data
	}

	resp, err := Fetch(req.Context(), Request{
		Method:           req.Method,
		URL:              req.URL.String(),
		Headers:          req.Header,
		Body:             body,
		Timeout:          t.cfg.timeout,
		MaxRedirects:     t.cfg.maxRedirects,
		MaxResponseBytes: t.cfg.maxResponseBytes,
	})
	if err != nil {
		return nil, err
	}

	headers := make(http.Header)
	if resp.Headers != nil {
		headers = resp.Headers.Clone()
	}
	// net/http.Client applies Set-Cookie from RoundTrip responses against the
	// initial req.URL in client.Jar, even if resp.Request.URL was updated to
	// FinalURL. Strip Set-Cookie whenever the Host followed a cross-origin
	// redirect so a target origin's cookies cannot be assigned to the initial
	// origin. Callers needing raw Set-Cookie headers can use Fetch directly.
	if originChanged(req.URL, resp.FinalURL) {
		deleteHeaderFold(headers, "Set-Cookie")
	}
	if t.stripRedirectLocation && resp.StatusCode >= 300 && resp.StatusCode < 400 {
		deleteHeaderFold(headers, "Location")
	}
	outReq := req.Clone(req.Context())
	if resp.FinalURL != "" {
		if parsed, parseErr := url.Parse(resp.FinalURL); parseErr == nil {
			outReq.URL = parsed
			outReq.Host = parsed.Host
		}
	}
	statusText := http.StatusText(resp.StatusCode)
	statusLine := strconv.Itoa(resp.StatusCode)
	if statusText != "" {
		statusLine += " " + statusText
	}
	return &http.Response{
		Status:        statusLine,
		StatusCode:    resp.StatusCode,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        headers,
		Body:          io.NopCloser(bytes.NewReader(resp.Body)),
		ContentLength: int64(len(resp.Body)),
		Request:       outReq,
	}, nil
}

type urlOrigin struct {
	scheme string
	host   string
	port   string
}

func originChanged(initial *url.URL, finalURL string) bool {
	if initial == nil || strings.TrimSpace(finalURL) == "" {
		return false
	}
	parsed, err := url.Parse(finalURL)
	if err != nil {
		return true
	}
	return canonicalOrigin(initial) != canonicalOrigin(parsed)
}

func canonicalOrigin(u *url.URL) urlOrigin {
	scheme := strings.ToLower(u.Scheme)
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	port := u.Port()
	if port == "" {
		switch scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	return urlOrigin{scheme: scheme, host: host, port: port}
}

func deleteHeaderFold(headers http.Header, name string) {
	for key := range headers {
		if strings.EqualFold(key, name) {
			delete(headers, key)
		}
	}
}

// TestHandler stubs Fetch in unit tests running outside the Scenery Host.
type TestHandler func(ctx context.Context, req Request) (Response, error)

type testHandlerKey struct{}

// WithTestHandler attaches an in-process Fetch stub to ctx for unit tests.
func WithTestHandler(ctx context.Context, handler TestHandler) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, testHandlerKey{}, handler)
}

func testHandlerFromContext(ctx context.Context) (TestHandler, bool) {
	if ctx == nil {
		return nil, false
	}
	handler, ok := ctx.Value(testHandlerKey{}).(TestHandler)
	return handler, ok && handler != nil
}
