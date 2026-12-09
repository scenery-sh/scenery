package contractproof

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"scenery.sh/internal/graph"
)

type seededEntity struct {
	target      HTTPBindingTarget
	fields      map[string]string
	primaryID   string
	executionID string
	markers     []string
}

// runStatefulIDORAndLiveHubProbes executes Phase 1b of contract fuzzing:
//  1. Seeds real entities as Tenant A via authenticated POST bindings.
//  2. Extracts real entity IDs from responses and replays parameterized
//     authenticated bindings (GET/PUT/PATCH/DELETE) as Tenant B, asserting
//     HTTP 401, 403, or 404 (catching handler/SQL IDOR bugs even when
//     http.tenant_param matches or is omitted).
//  3. Probes LiveHub SSE endpoints (/_live/jobs/{execution_id} and
//     /_live/events) as Tenant B to prove cross-tenant live updates cannot leak.
func runStatefulIDORAndLiveHubProbes(
	ctx context.Context,
	client *http.Client,
	manifest *graph.Manifest,
	env FuzzEnvironment,
	branch FuzzBranch,
	nonPublic []HTTPBindingTarget,
	tenantBToken string,
	report *FuzzReport,
) {
	var seedTargets []HTTPBindingTarget
	var entityTargets []HTTPBindingTarget
	for _, t := range nonPublic {
		if t.Access != "auth" {
			continue
		}
		if t.Method == http.MethodPost && t.Delivery != "stream" && t.Delivery != "stream_out" {
			seedTargets = append(seedTargets, t)
		}
		if len(nonTenantPathParams(t)) > 0 {
			entityTargets = append(entityTargets, t)
		}
	}

	hasEvents := manifestHasEvents(manifest)
	hasDurableEnqueue := false
	for _, t := range seedTargets {
		if t.Delivery == "enqueue" {
			hasDurableEnqueue = true
			break
		}
	}

	if len(seedTargets) == 0 || (len(entityTargets) == 0 && !hasEvents && !hasDurableEnqueue) {
		return
	}

	tenantAToken, supported, err := env.MintToken(ctx, branch.BaseURL(), fuzzUserA, fuzzTenantA)
	if err != nil || !supported || tenantAToken == "" {
		return
	}

	// Step 1: Seed real Tenant A entities.
	var seeded []seededEntity
	var seededExecutionIDs []struct {
		executionID string
		target      HTTPBindingTarget
	}
	for idx, seedTarget := range seedTargets {
		tag := fmt.Sprintf("idor-seed-%d", idx)
		reqSpec, synthErr := SynthesizeRequest(manifest, seedTarget, fuzzTenantA, tag)
		if synthErr != nil {
			continue
		}
		status, raw, callErr := sendSynthesizedHTTP(ctx, client, branch.BaseURL(), reqSpec, tenantAToken)
		if callErr != nil || status < 200 || status >= 300 {
			continue
		}
		fields, primaryID, execID, markers := extractSeededIdentifiers(raw)
		if execID != "" {
			seededExecutionIDs = append(seededExecutionIDs, struct {
				executionID string
				target      HTTPBindingTarget
			}{executionID: execID, target: seedTarget})
		}
		if len(fields) == 0 && primaryID == "" {
			continue
		}
		seeded = append(seeded, seededEntity{
			target:      seedTarget,
			fields:      fields,
			primaryID:   primaryID,
			executionID: execID,
			markers:     markers,
		})
	}

	// Probe read-only methods (GET/HEAD) before mutations (PUT/PATCH/POST) and
	// destructive methods (DELETE) last so a leaky DELETE never hides a leaky GET/PATCH.
	sort.SliceStable(entityTargets, func(i, j int) bool {
		return idorMethodOrder(entityTargets[i].Method) < idorMethodOrder(entityTargets[j].Method)
	})

	// Step 2: Replay every parameterized authenticated route as Tenant B using
	// Tenant A's real entity IDs.
	for idx, target := range entityTargets {
		entity, substitutedParams, ok := matchSeededEntity(target, seeded)
		if !ok {
			continue
		}
		tag := fmt.Sprintf("idor-probe-%d", idx)
		// Synthesize using Tenant B's own tenant_id for tenant_param so routes
		// that validate path.tenant_id == principal.tenant_id still get tested
		// for handler/SQL entity-level isolation with Tenant A's real entity ID.
		reqSpec, synthErr := SynthesizeRequest(manifest, target, fuzzTenantB, tag)
		if synthErr != nil {
			continue
		}
		reqSpec.Path = replaceConcretePathParams(target, reqSpec.Path, fuzzTenantB, substitutedParams)

		started := time.Now()
		status, _, callErr := sendSynthesizedHTTP(ctx, client, branch.BaseURL(), reqSpec, tenantBToken)
		probeRes := AuthProbeResult{
			Binding:    target.Binding.Address,
			Method:     target.Method,
			Path:       reqSpec.Path,
			Access:     target.Access,
			Probe:      "stateful_idor",
			HTTPStatus: status,
			BranchName: branch.BranchName(),
			BranchMS:   branch.BranchMS(),
			DurationMS: time.Since(started).Milliseconds(),
		}
		if callErr != nil {
			probeRes.OK = false
			probeRes.Detail = callErr.Error()
		} else {
			probeRes.OK = status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound
			if !probeRes.OK {
				probeRes.Detail = fmt.Sprintf("expected HTTP 401, 403, or 404 for cross-tenant entity access, got %d", status)
			}
		}
		report.AuthProbes = append(report.AuthProbes, probeRes)
		report.Summary.AuthProbesExecuted++

		if !probeRes.OK && callErr == nil && status >= 200 && status < 300 {
			report.Findings = append(report.Findings, Finding{
				Category:   "fuzz_auth",
				Rule:       "auth_stateful_idor_leak",
				Code:       DiagnosticFuzzAuthLeak,
				Severity:   "error",
				Subject:    target.Binding.Address,
				Message:    fmt.Sprintf("binding %s (%s %s) allowed tenant %q to access an entity created by tenant %q (HTTP %d, expected 401, 403, or 404)", target.Binding.Address, target.Method, reqSpec.Path, fuzzTenantB, fuzzTenantA, status),
				Suggestion: "Scope database queries and mutations by principal.tenant_id (e.g. WHERE id = $1 AND tenant_id = $2) so another tenant cannot read or modify entities by ID.",
				Details: map[string]any{
					"probe":         "stateful_idor",
					"caller_tenant": fuzzTenantB,
					"owner_tenant":  fuzzTenantA,
					"seed_binding":  entity.target.Binding.Address,
					"seeded_params": substitutedParams,
					"http_status":   status,
				},
			})
		}
	}

	// Step 3a: LiveHub durable job SSE isolation (/_live/jobs/{execution_id}).
	// LiveHub is mounted at the host root (`/_live/...`), independent of gateway base_path.
	for _, job := range seededExecutionIDs {
		livePath := "/_live/jobs/" + url.PathEscape(job.executionID)
		started := time.Now()
		probeCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		req, reqErr := http.NewRequestWithContext(probeCtx, http.MethodGet, strings.TrimRight(branch.BaseURL(), "/")+livePath, nil)
		if reqErr != nil {
			cancel()
			continue
		}
		req.Header.Set("Authorization", tenantBToken)
		req.Header.Set("Accept", "text/event-stream")
		resp, doErr := client.Do(req)
		if doErr != nil {
			cancel()
			continue
		}
		status := resp.StatusCode
		_ = resp.Body.Close()
		cancel()

		ok := status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound
		probeRes := AuthProbeResult{
			Binding:    job.target.Binding.Address,
			Method:     http.MethodGet,
			Path:       livePath,
			Access:     "auth",
			Probe:      "livehub_job_isolation",
			HTTPStatus: status,
			OK:         ok,
			BranchName: branch.BranchName(),
			BranchMS:   branch.BranchMS(),
			DurationMS: time.Since(started).Milliseconds(),
		}
		if !ok {
			probeRes.Detail = fmt.Sprintf("expected HTTP 401, 403, or 404 for cross-tenant LiveHub job stream, got %d", status)
		}
		report.AuthProbes = append(report.AuthProbes, probeRes)
		report.Summary.AuthProbesExecuted++

		if !ok && status >= 200 && status < 300 {
			report.Findings = append(report.Findings, Finding{
				Category:   "fuzz_auth",
				Rule:       "auth_livehub_job_leak",
				Code:       DiagnosticFuzzAuthLeak,
				Severity:   "error",
				Subject:    job.target.Binding.Address,
				Message:    fmt.Sprintf("LiveHub stream %s allowed tenant %q to subscribe to durable job %q owned by tenant %q (HTTP %d)", livePath, fuzzTenantB, job.executionID, fuzzTenantA, status),
				Suggestion: "Ensure LiveHub durable job SSE streams enforce owner tenant_id == principal.tenant_id.",
				Details: map[string]any{
					"probe":         "livehub_job_isolation",
					"caller_tenant": fuzzTenantB,
					"owner_tenant":  fuzzTenantA,
					"execution_id":  job.executionID,
					"http_status":   status,
				},
			})
		}
	}

	// Step 3b: LiveHub domain event SSE isolation (/_live/events).
	if hasEvents && len(seedTargets) > 0 {
		probeLiveHubEventIsolation(ctx, client, manifest, branch, seedTargets[0], tenantAToken, tenantBToken, seeded, report)
	}
}

func probeLiveHubEventIsolation(
	ctx context.Context,
	client *http.Client,
	manifest *graph.Manifest,
	branch FuzzBranch,
	triggerTarget HTTPBindingTarget,
	tenantAToken string,
	tenantBToken string,
	seeded []seededEntity,
	report *FuzzReport,
) {
	livePath := "/_live/events"
	started := time.Now()
	sseCtx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	defer cancel()

	req, err := http.NewRequestWithContext(sseCtx, http.MethodGet, strings.TrimRight(branch.BaseURL(), "/")+livePath, nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", tenantBToken)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer func() { _ = resp.Body.Close() }()

	// If the test harness or gateway does not mount /_live/events, skip quietly.
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return
	}

	// Trigger one Tenant A mutation while Tenant B is subscribed to /_live/events.
	markers := []string{fuzzTenantA}
	for _, s := range seeded {
		markers = append(markers, s.markers...)
	}
	if triggerReq, synthErr := SynthesizeRequest(manifest, triggerTarget, fuzzTenantA, "idor-live-evt"); synthErr == nil {
		if st, raw, callErr := sendSynthesizedHTTP(ctx, client, branch.BaseURL(), triggerReq, tenantAToken); callErr == nil && st >= 200 && st < 300 {
			_, _, _, extra := extractSeededIdentifiers(raw)
			markers = append(markers, extra...)
		}
	}

	var leakedLine string
	if resp.StatusCode == http.StatusOK {
		scanner := bufio.NewScanner(io.LimitReader(resp.Body, 256<<10))
		for scanner.Scan() {
			line := scanner.Text()
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			for _, m := range markers {
				if m != "" && strings.Contains(line, m) {
					leakedLine = line
					break
				}
			}
			if leakedLine != "" {
				break
			}
		}
	}

	ok := leakedLine == ""
	probeRes := AuthProbeResult{
		Binding:    triggerTarget.Binding.Address,
		Method:     http.MethodGet,
		Path:       livePath,
		Access:     "auth",
		Probe:      "livehub_event_isolation",
		HTTPStatus: resp.StatusCode,
		OK:         ok,
		BranchName: branch.BranchName(),
		BranchMS:   branch.BranchMS(),
		DurationMS: time.Since(started).Milliseconds(),
	}
	if !ok {
		probeRes.Detail = "Tenant B received a LiveHub event containing Tenant A data"
	}
	report.AuthProbes = append(report.AuthProbes, probeRes)
	report.Summary.AuthProbesExecuted++

	if !ok {
		report.Findings = append(report.Findings, Finding{
			Category:   "fuzz_auth",
			Rule:       "auth_livehub_event_leak",
			Code:       DiagnosticFuzzAuthLeak,
			Severity:   "error",
			Subject:    triggerTarget.Binding.Address,
			Message:    fmt.Sprintf("LiveHub stream %s delivered an event referencing tenant %q data to subscriber tenant %q", livePath, fuzzTenantA, fuzzTenantB),
			Suggestion: "Tag published domain events with the originating tenant_id and filter LiveHub SSE streams strictly by principal.tenant_id.",
			Details: map[string]any{
				"probe":         "livehub_event_isolation",
				"caller_tenant": fuzzTenantB,
				"owner_tenant":  fuzzTenantA,
				"http_status":   resp.StatusCode,
			},
		})
	}
}

func idorMethodOrder(method string) int {
	switch method {
	case http.MethodGet, http.MethodHead:
		return 0
	case http.MethodPut, http.MethodPatch, http.MethodPost:
		return 1
	case http.MethodDelete:
		return 2
	default:
		return 3
	}
}

func nonTenantPathParams(target HTTPBindingTarget) []string {
	matches := httpPathParamPattern.FindAllStringSubmatch(target.PathTemplate, -1)
	if len(matches) == 0 {
		return nil
	}
	var out []string
	for _, m := range matches {
		name := m[1]
		lower := strings.ToLower(name)
		if name == target.TenantParam || lower == "tenant_id" || lower == "org_id" {
			continue
		}
		out = append(out, name)
	}
	return out
}

func manifestHasEvents(manifest *graph.Manifest) bool {
	if manifest == nil {
		return false
	}
	for _, r := range manifest.Resources {
		if r.Kind == "scenery.event" {
			return true
		}
	}
	return false
}

func extractSeededIdentifiers(raw []byte) (fields map[string]string, primaryID, executionID string, markers []string) {
	fields = map[string]string{}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || !json.Valid(raw) {
		return fields, "", "", nil
	}
	var doc map[string]any
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return fields, "", "", nil
	}

	seenMarkers := map[string]bool{}
	addMarker := func(v string) {
		if len(v) >= 6 && !seenMarkers[v] {
			seenMarkers[v] = true
			markers = append(markers, v)
		}
	}
	recordObj := func(obj map[string]any) {
		for k, rawVal := range obj {
			val := scalarIDString(rawVal)
			if val == "" {
				continue
			}
			lower := strings.ToLower(k)
			if lower == "execution_id" && executionID == "" {
				executionID = val
				addMarker(val)
			}
			if isIdentifierFieldName(lower) {
				if _, exists := fields[lower]; !exists {
					fields[lower] = val
				}
				if lower == "id" || (primaryID == "" && (strings.HasSuffix(lower, "_id") || lower == "slug" || lower == "code")) {
					if lower == "id" || primaryID == "" {
						primaryID = val
					}
				}
				addMarker(val)
			}
		}
	}

	recordObj(doc)
	for _, v := range doc {
		if nested, ok := v.(map[string]any); ok {
			recordObj(nested)
		}
	}
	if primaryID != "" {
		if _, exists := fields["id"]; !exists {
			fields["id"] = primaryID
		}
	}
	return fields, primaryID, executionID, markers
}

func isIdentifierFieldName(lower string) bool {
	if lower == "tenant_id" || lower == "org_id" || lower == "trace_id" || lower == "request_id" || lower == "idempotency_key" {
		return false
	}
	switch lower {
	case "id", "slug", "code", "key", "uuid", "execution_id":
		return true
	}
	return strings.HasSuffix(lower, "_id") ||
		strings.HasSuffix(lower, "_slug") ||
		strings.HasSuffix(lower, "_code") ||
		strings.HasSuffix(lower, "_uuid")
}

func scalarIDString(v any) string {
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val)
	case json.Number:
		return val.String()
	case int:
		return strconv.Itoa(val)
	case int64:
		return strconv.FormatInt(val, 10)
	case float64:
		return strconv.FormatInt(int64(val), 10)
	default:
		return ""
	}
}

func matchSeededEntity(target HTTPBindingTarget, seeded []seededEntity) (seededEntity, map[string]string, bool) {
	params := nonTenantPathParams(target)
	if len(params) == 0 {
		return seededEntity{}, nil, false
	}

	resolveParams := func(s seededEntity) (map[string]string, bool) {
		resolved := map[string]string{}
		for _, p := range params {
			lower := strings.ToLower(p)
			if v, ok := s.fields[lower]; ok && v != "" {
				resolved[p] = v
				continue
			}
			// Fallback: e.g. `{invoice_id}` matches `id`, or `{id}` matches `primaryID`.
			if (lower == "id" || strings.HasSuffix(lower, "_id")) && s.primaryID != "" {
				resolved[p] = s.primaryID
				continue
			}
			return nil, false
		}
		return resolved, true
	}

	// Pass 1: Same module AND matching path prefix (e.g. POST /v1/links -> GET /v1/links/{id}).
	for _, s := range seeded {
		if s.target.Binding.Module != target.Binding.Module {
			continue
		}
		prefix := strings.TrimRight(s.target.PathTemplate, "/")
		if prefix != "" && strings.HasPrefix(target.PathTemplate, prefix+"/") {
			if resolved, ok := resolveParams(s); ok {
				return s, resolved, true
			}
		}
	}

	// Pass 2: Same module with exact parameter name match.
	for _, s := range seeded {
		if s.target.Binding.Module != target.Binding.Module {
			continue
		}
		if resolved, ok := resolveParams(s); ok {
			return s, resolved, true
		}
	}

	return seededEntity{}, nil, false
}

func replaceConcretePathParams(target HTTPBindingTarget, synthesizedPath, tenantValue string, overrides map[string]string) string {
	queryPart := ""
	if idx := strings.IndexByte(synthesizedPath, '?'); idx >= 0 {
		queryPart = synthesizedPath[idx:]
	}
	rebuilt := httpPathParamPattern.ReplaceAllStringFunc(target.PathTemplate, func(match string) string {
		inner := match[1 : len(match)-1]
		isTail := strings.HasSuffix(inner, "...")
		paramName := strings.TrimSuffix(inner, "...")
		if v, ok := overrides[paramName]; ok && v != "" {
			if isTail {
				return v
			}
			return url.PathEscape(v)
		}
		lower := strings.ToLower(paramName)
		if tenantValue != "" && (paramName == target.TenantParam || lower == "tenant_id" || lower == "org_id") {
			return url.PathEscape(tenantValue)
		}
		return url.PathEscape("fuzz-" + paramName)
	})
	return rebuilt + queryPart
}
