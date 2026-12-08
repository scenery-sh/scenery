package egress

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"scenery.sh/errs"
)

const supportedVCRCassetteVersion = 1

type vcrCassette struct {
	Version int    `json:"version"`
	Key     string `json:"key"`
	Request struct {
		Method     string `json:"method"`
		URL        string `json:"url"`
		BodySHA256 string `json:"body_sha256"`
	} `json:"request"`
	Response struct {
		Status   int                 `json:"status"`
		Headers  map[string][]string `json:"headers"`
		Body     string              `json:"body"`
		FinalURL string              `json:"final_url"`
	} `json:"response"`
}

type loadedVCRCassette struct {
	method     string
	url        string
	bodySHA256 string
	response   Response
}

// WithVCRCassettes loads recorded Scenery egress VCR cassettes (`*.json`) from
// dir and attaches an offline replay TestHandler to ctx so unit tests calling
// egress.Fetch or egress.NewClient replay captured responses deterministically
// without a running Scenery Host or network access.
func WithVCRCassettes(ctx context.Context, dir string) (context.Context, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ctx, fmt.Errorf("read egress VCR cassette dir %s: %w", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)

	cassettes := make([]loadedVCRCassette, 0, len(names))
	for _, name := range names {
		path := filepath.Join(dir, name)
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return ctx, fmt.Errorf("read egress VCR cassette %s: %w", path, readErr)
		}
		var doc vcrCassette
		if unmarshalErr := json.Unmarshal(raw, &doc); unmarshalErr != nil {
			return ctx, fmt.Errorf("parse egress VCR cassette %s: %w", path, unmarshalErr)
		}
		if doc.Version != supportedVCRCassetteVersion {
			return ctx, fmt.Errorf("unsupported egress VCR cassette version %d in %s", doc.Version, path)
		}
		decodedBody, decodeErr := base64.StdEncoding.DecodeString(doc.Response.Body)
		if decodeErr != nil {
			return ctx, fmt.Errorf("decode egress VCR cassette body in %s: %w", path, decodeErr)
		}
		headers := make(http.Header, len(doc.Response.Headers))
		for k, vals := range doc.Response.Headers {
			copied := append([]string(nil), vals...)
			headers[http.CanonicalHeaderKey(k)] = copied
		}
		cassettes = append(cassettes, loadedVCRCassette{
			method:     strings.ToUpper(strings.TrimSpace(doc.Request.Method)),
			url:        redactVCRURL(doc.Request.URL),
			bodySHA256: strings.ToLower(strings.TrimSpace(doc.Request.BodySHA256)),
			response: Response{
				StatusCode: doc.Response.Status,
				Headers:    headers,
				Body:       decodedBody,
				FinalURL:   doc.Response.FinalURL,
			},
		})
	}

	return WithTestHandler(ctx, func(_ context.Context, req Request) (Response, error) {
		method := strings.ToUpper(strings.TrimSpace(req.Method))
		if method == "" {
			method = http.MethodGet
		}
		redactedURL := redactVCRURL(req.URL)
		sum := sha256.Sum256(req.Body)
		bodyHash := hex.EncodeToString(sum[:])

		// Pass 1: exact match on (method, redacted URL, body SHA-256).
		for _, c := range cassettes {
			if c.method == method && c.url == redactedURL && c.bodySHA256 != "" && c.bodySHA256 == bodyHash {
				return cloneVCRResponse(c.response), nil
			}
		}
		// Pass 2: match flight-recorder cassettes that omitted body_sha256.
		for _, c := range cassettes {
			if c.method == method && c.url == redactedURL && c.bodySHA256 == "" {
				return cloneVCRResponse(c.response), nil
			}
		}
		return Response{}, errs.B().Code(errs.Unavailable).Msgf("egress_vcr_miss: no recorded egress cassette matches %s %s", method, redactedURL).Err()
	}), nil
}

func cloneVCRResponse(resp Response) Response {
	out := Response{
		StatusCode: resp.StatusCode,
		Headers:    resp.Headers.Clone(),
		FinalURL:   resp.FinalURL,
	}
	if resp.Body != nil {
		out.Body = append([]byte(nil), resp.Body...)
	}
	return out
}

func redactVCRURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return strings.TrimSpace(raw)
	}
	u.User = nil
	u.Fragment = ""
	if u.RawQuery != "" {
		parsedQuery, parseErr := url.ParseQuery(u.RawQuery)
		if parseErr == nil {
			keys := make([]string, 0, len(parsedQuery))
			for k := range parsedQuery {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			cleaned := url.Values{}
			for _, k := range keys {
				if isSensitiveVCRQueryParam(k) {
					cleaned.Set(k, "[redacted]")
				} else {
					for _, v := range parsedQuery[k] {
						cleaned.Add(k, v)
					}
				}
			}
			u.RawQuery = cleaned.Encode()
		}
	}
	return u.String()
}

func isSensitiveVCRQueryParam(name string) bool {
	lower := strings.ToLower(name)
	switch lower {
	case "key", "sig", "auth", "token", "secret", "password", "passwd", "code":
		return true
	}
	return strings.Contains(lower, "token") ||
		strings.Contains(lower, "secret") ||
		strings.Contains(lower, "api_key") ||
		strings.Contains(lower, "apikey") ||
		strings.Contains(lower, "password") ||
		strings.Contains(lower, "signature") ||
		strings.Contains(lower, "credential")
}
