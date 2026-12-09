package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"scenery.sh/internal/devreport"
	"scenery.sh/internal/envpolicy"
)

const (
	prodURLDefaultEnv    = "SCENERY_PROD_URL"
	operatorTokenEnv     = "SCENERY_OPERATOR_TOKEN"
	maxFlightRecordBytes = 2 << 20
	vcrCassetteVersion   = 1
	vcrKeyHexLength      = 64
)

type vcrCassetteFile struct {
	Version    int               `json:"version"`
	Key        string            `json:"key"`
	Service    string            `json:"service"`
	RecordedAt string            `json:"recorded_at"`
	Request    vcrRequestMeta    `json:"request"`
	Response   vcrResponseRecord `json:"response"`
}

type vcrRequestMeta struct {
	Method     string              `json:"method"`
	URL        string              `json:"url"`
	Headers    map[string][]string `json:"headers,omitempty"`
	BodySHA256 string              `json:"body_sha256"`
}

type vcrResponseRecord struct {
	Status   int                 `json:"status"`
	Headers  map[string][]string `json:"headers"`
	Body     string              `json:"body"`
	FinalURL string              `json:"final_url"`
}

// resolveReplayReport loads a failure report from either a local report token
// (`rpt_...`) or a production flight-recorder URI (`prod://<rpt_...>` or
// `prod://<host>/<rpt_...>`). When fetched from a remote or exported flight
// record, the report is cached in the local agent report store so follow-up
// `scenery inspect` and offline `scenery replay` calls work without network.
func resolveReplayReport(ctx context.Context, target, fromSource string) (failureReport, bool, error) {
	target = strings.TrimSpace(target)
	fromSource = strings.TrimSpace(fromSource)
	if !strings.HasPrefix(target, "prod://") {
		if fromSource != "" {
			report, err := loadFlightRecordFromSource(ctx, target, fromSource)
			return report, true, err
		}
		report, err := readFailureReport(target)
		return report, false, err
	}

	rest := strings.TrimPrefix(target, "prod://")
	rest = strings.Trim(rest, "/")
	if rest == "" {
		return failureReport{}, true, usageErrorf("invalid prod:// target %q (expected prod://<report-token> or prod://<host>/<report-token>)", target)
	}

	var token string
	source := fromSource
	if idx := strings.LastIndex(rest, "/"); idx >= 0 {
		hostPart := strings.TrimSpace(rest[:idx])
		token = strings.TrimSpace(rest[idx+1:])
		if source == "" && hostPart != "" {
			scheme := "https://"
			if isLoopbackHost(hostPart) {
				scheme = "http://"
			}
			source = scheme + hostPart
		}
	} else {
		token = rest
	}

	if !failureReportTokenPattern.MatchString(token) {
		return failureReport{}, true, usageErrorf("report token %q in %q is not a Scenery report token (rpt_...)", token, target)
	}
	if source == "" {
		source = strings.TrimSpace(envpolicy.Get(prodURLDefaultEnv))
	}
	if source == "" {
		return failureReport{}, true, preconditionErrorf("fetching %s requires --from <url-or-path>, %s, or prod://<host>/%s", target, prodURLDefaultEnv, token)
	}

	report, err := loadFlightRecordFromSource(ctx, token, source)
	if err != nil {
		return failureReport{}, true, err
	}
	// Cache the validated flight record locally for offline follow-ups.
	_ = storeFailureReport(report)
	return report, true, nil
}

func loadFlightRecordFromSource(ctx context.Context, token, source string) (failureReport, error) {
	if !failureReportTokenPattern.MatchString(token) {
		return failureReport{}, usageErrorf("report token %q is not a Scenery report token (rpt_...)", token)
	}
	if strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://") {
		return fetchRemoteFlightRecord(ctx, source, token)
	}
	return readExportedFlightRecord(source, token)
}

func fetchRemoteFlightRecord(ctx context.Context, baseURL, token string) (failureReport, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Host == "" {
		return failureReport{}, usageErrorf("invalid --from URL %q", baseURL)
	}
	if parsed.Scheme != "https" && (parsed.Scheme != "http" || !isLoopbackHost(parsed.Host)) {
		return failureReport{}, usageErrorf("refusing insecure remote flight-recorder URL %q (use https:// for non-loopback hosts)", baseURL)
	}
	endpoint := strings.TrimRight(baseURL, "/") + "/__scenery/operator/flight-records/" + url.PathEscape(token)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return failureReport{}, err
	}
	req.Header.Set("Accept", "application/json")
	if opToken := strings.TrimSpace(envpolicy.Get(operatorTokenEnv)); opToken != "" {
		req.Header.Set("Authorization", "Bearer "+opToken)
	}

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return failureReport{}, fmt.Errorf("fetch flight record %s from %s: %w", token, parsed.Host, err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxFlightRecordBytes+1))
	if err != nil {
		return failureReport{}, err
	}
	if len(raw) > maxFlightRecordBytes {
		return failureReport{}, preconditionErrorf("flight record %s exceeds %d byte limit", token, maxFlightRecordBytes)
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return decodeFlightRecordJSON(raw, token)
	case http.StatusUnauthorized, http.StatusForbidden:
		return failureReport{}, preconditionErrorf("operator authorization rejected by %s (HTTP %d); set %s to a valid operator token", parsed.Host, resp.StatusCode, operatorTokenEnv)
	case http.StatusNotFound:
		return failureReport{}, preconditionErrorf("flight record %s was not found on %s (records are held in a bounded ring buffer)", token, parsed.Host)
	default:
		return failureReport{}, fmt.Errorf("flight recorder %s returned HTTP %d", parsed.Host, resp.StatusCode)
	}
}

func readExportedFlightRecord(sourcePath, token string) (failureReport, error) {
	info, err := os.Stat(sourcePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return failureReport{}, preconditionErrorf("flight record source %q does not exist", sourcePath)
		}
		return failureReport{}, err
	}
	targetFile := sourcePath
	if info.IsDir() {
		targetFile = filepath.Join(sourcePath, token+".json")
	}
	raw, err := os.ReadFile(targetFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return failureReport{}, preconditionErrorf("flight record %s not found in %s", token, sourcePath)
		}
		return failureReport{}, err
	}
	return decodeFlightRecordJSON(raw, token)
}

func decodeFlightRecordJSON(raw []byte, expectedToken string) (failureReport, error) {
	var report failureReport
	if err := json.Unmarshal(raw, &report); err != nil {
		return failureReport{}, fmt.Errorf("decode flight record %s: %w", expectedToken, err)
	}
	if report.ReportToken == "" {
		report.ReportToken = expectedToken
	}
	if report.ReportToken != expectedToken {
		return failureReport{}, preconditionErrorf("flight record token mismatch: got %q, want %q", report.ReportToken, expectedToken)
	}
	return report, nil
}

// writeReplayVCRCassettes materializes captured egress capabilities from a
// failure report into standard Scenery VCR cassette files (`<vcr_key>.json`)
// so `SCENERY_EGRESS_VCR_MODE=replay` can replay the failure offline.
func writeReplayVCRCassettes(dir string, report failureReport) (int, error) {
	if report.Invocation == nil || len(report.Invocation.Capabilities) == 0 {
		return 0, nil
	}
	var egressCaps []devreport.RecordedCapability
	for _, cap := range report.Invocation.Capabilities {
		if cap.Kind != "egress.fetch" || !isValidVCRKeyHex(cap.VCRKey) || cap.Status == nil || cap.ResponseTruncated {
			continue
		}
		egressCaps = append(egressCaps, cap)
	}
	if len(egressCaps) == 0 {
		return 0, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}
	written := 0
	for _, cap := range egressCaps {
		headers := cap.ResponseHeaders
		if headers == nil {
			headers = map[string][]string{}
		}
		method := cap.Method
		if method == "" {
			method = "GET"
		}
		cassette := vcrCassetteFile{
			Version:    vcrCassetteVersion,
			Key:        cap.VCRKey,
			Service:    report.Invocation.Service,
			RecordedAt: firstNonEmpty(report.RecordedAt, time.Now().UTC().Format(time.RFC3339)),
			Request: vcrRequestMeta{
				Method:     method,
				URL:        cap.Target,
				BodySHA256: "",
			},
			Response: vcrResponseRecord{
				Status:   *cap.Status,
				Headers:  headers,
				Body:     cap.ResponseBodyBase64,
				FinalURL: cap.Target,
			},
		}
		encoded, err := json.MarshalIndent(cassette, "", "  ")
		if err != nil {
			return written, err
		}
		dest := filepath.Join(dir, cap.VCRKey+".json")
		if err := os.WriteFile(dest, append(encoded, '\n'), 0o600); err != nil {
			return written, err
		}
		written++
	}
	return written, nil
}

func isValidVCRKeyHex(key string) bool {
	if len(key) != vcrKeyHexLength {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func isLoopbackHost(hostPort string) bool {
	host := hostPort
	if h, _, err := net.SplitHostPort(hostPort); err == nil {
		host = h
	}
	host = strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]")
	if host == "localhost" || host == "::1" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}
