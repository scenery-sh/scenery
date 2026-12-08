package contractproof

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"scenery.sh/internal/graph"
)

const (
	defaultFuzzConcurrency = 4
	fuzzTenantA            = "fuzz-tenant-alpha"
	fuzzUserA              = "fuzz-user-alpha"
	fuzzTenantB            = "fuzz-tenant-beta"
	fuzzUserB              = "fuzz-user-beta"
)

// FuzzBranch represents an isolated runtime instance backed by a <50ms database branch.
type FuzzBranch interface {
	BaseURL() string
	BranchName() string
	BranchMS() int64
	// SnapshotState returns deterministic per-table row counts across all app schemas
	// and scenery.durable_jobs. Returns (nil, nil) when the app has no SQL database.
	SnapshotState(ctx context.Context) (map[string]int, error)
	Close() error
}

// FuzzEnvironment provisions isolated runtime branches and mints test auth tokens.
type FuzzEnvironment interface {
	AcquireBranch(ctx context.Context, label string) (FuzzBranch, error)
	MintToken(ctx context.Context, baseURL, userID, tenantID string) (token string, supported bool, err error)
}

// FuzzOptions configures automatic contract fuzzing.
type FuzzOptions struct {
	Concurrency int
	HTTPClient  *http.Client
}

// RunContractFuzz proves two runtime invariants derived directly from .scn contracts:
//  1. No non-public HTTP binding admits an unauthenticated, forged-token, or
//     cross-tenant caller (must respond with HTTP 401 or 403).
//  2. Every keyed-idempotent HTTP operation yields identical responses and
//     identical database state under concurrent duplicate calls vs a single call.
func RunContractFuzz(ctx context.Context, manifest *graph.Manifest, env FuzzEnvironment, opts FuzzOptions) (FuzzReport, error) {
	started := time.Now()
	concurrency := opts.Concurrency
	if concurrency < 2 {
		concurrency = defaultFuzzConcurrency
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}

	report := FuzzReport{
		OK:                true,
		Concurrency:       concurrency,
		AuthProbes:        []AuthProbeResult{},
		IdempotencyProbes: []IdempotencyProbeResult{},
		Findings:          []Finding{},
	}

	targets := DiscoverHTTPTargets(manifest)
	var nonPublic []HTTPBindingTarget
	var idempotent []HTTPBindingTarget
	for _, t := range targets {
		if t.Access == "auth" || t.Access == "private" {
			nonPublic = append(nonPublic, t)
		}
		if t.IdempotencyKeyed {
			idempotent = append(idempotent, t)
		}
	}

	if len(nonPublic) == 0 && len(idempotent) == 0 {
		report.DurationMS = time.Since(started).Milliseconds()
		return report, nil
	}

	recordBranch := func(b FuzzBranch) {
		if b == nil || b.BranchName() == "" {
			return
		}
		report.Summary.DatabaseBranchesCreated++
		if ms := b.BranchMS(); ms > report.Summary.MaxDatabaseBranchMS {
			report.Summary.MaxDatabaseBranchMS = ms
		}
	}

	// Phase 1: Auth & Cross-Tenant Isolation probes over an isolated DB branch.
	if len(nonPublic) > 0 {
		branch, err := env.AcquireBranch(ctx, "fuzz-auth")
		if err != nil {
			return report, fmt.Errorf("acquire auth fuzz branch: %w", err)
		}
		recordBranch(branch)

		tenantBToken, canMint, mintErr := env.MintToken(ctx, branch.BaseURL(), fuzzUserB, fuzzTenantB)
		if mintErr != nil {
			canMint = false
			report.Findings = append(report.Findings, Finding{
				Category: "fuzz_auth",
				Rule:     "auth_token_mint_unavailable",
				Code:     DiagnosticFuzzAuthLeak,
				Severity: "warning",
				Subject:  "standard_auth",
				Message:  fmt.Sprintf("could not mint cross-tenant session token (%v); cross-tenant probes skipped", mintErr),
			})
		}

		for idx, target := range nonPublic {
			report.Summary.NonPublicBindingsTested++
			tag := fmt.Sprintf("auth-%d", idx)
			reqSpec, synthErr := SynthesizeRequest(manifest, target, fuzzTenantA, tag)
			if synthErr != nil {
				report.Findings = append(report.Findings, Finding{
					Category: "fuzz_auth",
					Rule:     "auth_request_synthesis_failed",
					Code:     DiagnosticFuzzAuthLeak,
					Severity: "warning",
					Subject:  target.Binding.Address,
					Message:  fmt.Sprintf("could not synthesize request for %s: %v", target.Binding.Address, synthErr),
				})
				continue
			}

			// Probe 1: Unauthenticated.
			p1 := executeAuthProbe(ctx, client, branch, target, reqSpec, "unauthenticated", "")
			report.AuthProbes = append(report.AuthProbes, p1)
			report.Summary.AuthProbesExecuted++
			if !p1.OK {
				report.Findings = append(report.Findings, Finding{
					Category:   "fuzz_auth",
					Rule:       "auth_unauthenticated_bypass",
					Code:       DiagnosticFuzzAuthLeak,
					Severity:   "error",
					Subject:    target.Binding.Address,
					Message:    fmt.Sprintf("non-public binding %s (%s %s) returned HTTP %d for an unauthenticated request (expected 401 or 403)", target.Binding.Address, target.Method, reqSpec.Path, p1.HTTPStatus),
					Suggestion: "Ensure authentication and authorization policies reject unauthenticated callers with 401 or 403.",
					Details:    map[string]any{"probe": "unauthenticated", "http_status": p1.HTTPStatus, "access": target.Access},
				})
			}

			// Probe 2: Forged Bearer token.
			p2 := executeAuthProbe(ctx, client, branch, target, reqSpec, "forged_bearer", "Bearer scenery.forged.invalid-token")
			report.AuthProbes = append(report.AuthProbes, p2)
			report.Summary.AuthProbesExecuted++
			if !p2.OK {
				report.Findings = append(report.Findings, Finding{
					Category:   "fuzz_auth",
					Rule:       "auth_forged_token_bypass",
					Code:       DiagnosticFuzzAuthLeak,
					Severity:   "error",
					Subject:    target.Binding.Address,
					Message:    fmt.Sprintf("non-public binding %s (%s %s) returned HTTP %d for a forged bearer token (expected 401 or 403)", target.Binding.Address, target.Method, reqSpec.Path, p2.HTTPStatus),
					Suggestion: "Verify token signature validation on this binding.",
					Details:    map[string]any{"probe": "forged_bearer", "http_status": p2.HTTPStatus, "access": target.Access},
				})
			}

			// Probe 3: Cross-tenant caller (Tenant B token targeting Tenant A resource).
			if target.Access == "auth" && target.TenantScoped && canMint && tenantBToken != "" {
				p3 := executeAuthProbe(ctx, client, branch, target, reqSpec, "cross_tenant", tenantBToken)
				report.AuthProbes = append(report.AuthProbes, p3)
				report.Summary.AuthProbesExecuted++
				if !p3.OK {
					report.Findings = append(report.Findings, Finding{
						Category:   "fuzz_auth",
						Rule:       "auth_cross_tenant_bypass",
						Code:       DiagnosticFuzzAuthLeak,
						Severity:   "error",
						Subject:    target.Binding.Address,
						Message:    fmt.Sprintf("tenant-scoped binding %s (%s %s) allowed tenant %q to access tenant %q (HTTP %d, expected 401 or 403)", target.Binding.Address, target.Method, reqSpec.Path, fuzzTenantB, fuzzTenantA, p3.HTTPStatus),
						Suggestion: "Enforce tenant isolation via http.tenant_param or an authorization policy comparing principal.tenant_id.",
						Details:    map[string]any{"probe": "cross_tenant", "caller_tenant": fuzzTenantB, "target_tenant": fuzzTenantA, "http_status": p3.HTTPStatus},
					})
				}
			}
		}
		// Phase 1b: Stateful Cross-Tenant IDOR & LiveHub SSE Isolation proofs.
		if canMint && tenantBToken != "" {
			runStatefulIDORAndLiveHubProbes(ctx, client, manifest, env, branch, nonPublic, tenantBToken, &report)
		}
		_ = branch.Close()
	}

	// Phase 2: Concurrent Duplicate Idempotency proofs over fresh <50ms DB branches.
	for idx, target := range idempotent {
		tag := fmt.Sprintf("idem-%d", idx)
		reqSpec, synthErr := SynthesizeRequest(manifest, target, fuzzTenantA, tag)
		if synthErr != nil {
			report.Findings = append(report.Findings, Finding{
				Category: "fuzz_idempotency",
				Rule:     "idempotency_request_synthesis_failed",
				Code:     DiagnosticFuzzIdempotency,
				Severity: "warning",
				Subject:  target.Operation.Address,
				Message:  fmt.Sprintf("could not synthesize idempotent request for %s: %v", target.Operation.Address, synthErr),
			})
			continue
		}

		res, findings, err := executeIdempotencyProbe(ctx, client, env, target, reqSpec, concurrency, recordBranch)
		if err != nil {
			return report, err
		}
		report.IdempotencyProbes = append(report.IdempotencyProbes, res)
		report.Summary.IdempotentOpsTested++
		report.Findings = append(report.Findings, findings...)
	}

	sortFindings(report.Findings)
	for _, f := range report.Findings {
		switch f.Severity {
		case "error":
			report.Summary.Errors++
			report.OK = false
		case "warning":
			report.Summary.Warnings++
		}
	}
	report.DurationMS = time.Since(started).Milliseconds()
	return report, nil
}

func executeAuthProbe(
	ctx context.Context,
	client *http.Client,
	branch FuzzBranch,
	target HTTPBindingTarget,
	reqSpec SynthesizedHTTPRequest,
	probeName string,
	authorization string,
) AuthProbeResult {
	started := time.Now()
	status, _, err := sendSynthesizedHTTP(ctx, client, branch.BaseURL(), reqSpec, authorization)
	res := AuthProbeResult{
		Binding:    target.Binding.Address,
		Method:     target.Method,
		Path:       reqSpec.Path,
		Access:     target.Access,
		Probe:      probeName,
		HTTPStatus: status,
		BranchName: branch.BranchName(),
		BranchMS:   branch.BranchMS(),
		DurationMS: time.Since(started).Milliseconds(),
	}
	if err != nil {
		res.OK = false
		res.Detail = err.Error()
		return res
	}
	res.OK = status == http.StatusUnauthorized || status == http.StatusForbidden
	if !res.OK {
		res.Detail = fmt.Sprintf("expected HTTP 401 or 403, got %d", status)
	}
	return res
}

func executeIdempotencyProbe(
	ctx context.Context,
	client *http.Client,
	env FuzzEnvironment,
	target HTTPBindingTarget,
	reqSpec SynthesizedHTTPRequest,
	concurrency int,
	recordBranch func(FuzzBranch),
) (IdempotencyProbeResult, []Finding, error) {
	started := time.Now()
	result := IdempotencyProbeResult{
		Operation:   target.Operation.Address,
		Binding:     target.Binding.Address,
		Method:      target.Method,
		Path:        reqSpec.Path,
		Delivery:    target.Delivery,
		Concurrency: concurrency,
	}

	// Branch A: N concurrent identical calls + 1 sequential replay.
	parallelBranch, err := env.AcquireBranch(ctx, "idem-par-"+target.Operation.Name)
	if err != nil {
		return result, nil, fmt.Errorf("acquire parallel idempotency branch for %s: %w", target.Operation.Address, err)
	}
	defer func() { _ = parallelBranch.Close() }()
	recordBranch(parallelBranch)
	result.ParallelBranch = parallelBranch.BranchName()
	result.ParallelBranchMS = parallelBranch.BranchMS()

	var parallelAuth string
	if target.Access == "auth" {
		tok, supported, mintErr := env.MintToken(ctx, parallelBranch.BaseURL(), fuzzUserA, fuzzTenantA)
		if mintErr != nil || !supported || tok == "" {
			result.OK = true
			result.Detail = "skipped: authenticated binding requires standard-auth dev bootstrap"
			return result, []Finding{{
				Category: "fuzz_idempotency",
				Rule:     "idempotency_auth_unavailable",
				Code:     DiagnosticFuzzIdempotency,
				Severity: "warning",
				Subject:  target.Operation.Address,
				Message:  fmt.Sprintf("skipped idempotency fuzzing for authenticated operation %s: could not mint local test session", target.Operation.Address),
			}}, nil
		}
		parallelAuth = tok
	}

	type callOutcome struct {
		status int
		body   string
		err    error
	}
	outcomes := make([]callOutcome, concurrency)
	barrier := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(slot int) {
			defer wg.Done()
			<-barrier
			st, raw, callErr := sendSynthesizedHTTP(ctx, client, parallelBranch.BaseURL(), reqSpec, parallelAuth)
			outcomes[slot] = callOutcome{status: st, body: canonicalizeResponseBody(raw), err: callErr}
		}(i)
	}
	close(barrier)
	wg.Wait()

	parallelSnap, err := parallelBranch.SnapshotState(ctx)
	if err != nil {
		return result, nil, fmt.Errorf("snapshot parallel branch state: %w", err)
	}
	result.ParallelRowCount = parallelSnap

	// Sequential replay on Branch A.
	replayStatus, replayRaw, replayErr := sendSynthesizedHTTP(ctx, client, parallelBranch.BaseURL(), reqSpec, parallelAuth)
	replayBody := canonicalizeResponseBody(replayRaw)
	replaySnap, err := parallelBranch.SnapshotState(ctx)
	if err != nil {
		return result, nil, fmt.Errorf("snapshot replay branch state: %w", err)
	}

	// Branch B: 1 single call on a fresh <50ms branch from the same template.
	singleBranch, err := env.AcquireBranch(ctx, "idem-one-"+target.Operation.Name)
	if err != nil {
		return result, nil, fmt.Errorf("acquire single idempotency branch for %s: %w", target.Operation.Address, err)
	}
	defer func() { _ = singleBranch.Close() }()
	recordBranch(singleBranch)
	result.SingleBranch = singleBranch.BranchName()
	result.SingleBranchMS = singleBranch.BranchMS()

	var singleAuth string
	if target.Access == "auth" {
		tok, _, mintErr := env.MintToken(ctx, singleBranch.BaseURL(), fuzzUserA, fuzzTenantA)
		if mintErr != nil {
			return result, nil, fmt.Errorf("mint auth token on single branch: %w", mintErr)
		}
		singleAuth = tok
	}

	singleStatus, singleRaw, singleErr := sendSynthesizedHTTP(ctx, client, singleBranch.BaseURL(), reqSpec, singleAuth)
	_ = singleRaw
	singleSnap, err := singleBranch.SnapshotState(ctx)
	if err != nil {
		return result, nil, fmt.Errorf("snapshot single branch state: %w", err)
	}
	result.SingleRowCount = singleSnap

	// Evaluate invariants.
	var findings []Finding
	statuses := make([]int, 0, concurrency)
	allSameStatus := true
	allSameBody := true
	anyServerError := false
	var firstStatus int
	var firstBody string

	for i, o := range outcomes {
		statuses = append(statuses, o.status)
		if o.err != nil {
			anyServerError = true
			allSameStatus = false
			allSameBody = false
			continue
		}
		if o.status >= 500 {
			anyServerError = true
		}
		if i == 0 {
			firstStatus = o.status
			firstBody = o.body
		} else {
			if o.status != firstStatus {
				allSameStatus = false
			}
			if o.body != firstBody {
				allSameBody = false
			}
		}
	}
	result.HTTPStatuses = statuses
	result.ResponsesMatch = !anyServerError && allSameStatus && allSameBody
	result.ReplayMatch = replayErr == nil && replayStatus == firstStatus && replayBody == firstBody && equalRowCounts(parallelSnap, replaySnap)
	result.DBStateMatch = singleErr == nil && singleStatus < 500 && equalRowCounts(parallelSnap, singleSnap)
	result.OK = result.ResponsesMatch && result.ReplayMatch && result.DBStateMatch
	result.DurationMS = time.Since(started).Milliseconds()

	if anyServerError {
		findings = append(findings, Finding{
			Category:   "fuzz_idempotency",
			Rule:       "idempotency_concurrent_server_error",
			Code:       DiagnosticFuzzIdempotency,
			Severity:   "error",
			Subject:    target.Operation.Address,
			Message:    fmt.Sprintf("keyed-idempotent operation %s (%s %s) returned a 5xx/transport error under %d concurrent duplicate calls (statuses: %v)", target.Operation.Address, target.Method, reqSpec.Path, concurrency, statuses),
			Suggestion: "Handle concurrent duplicate keys atomically (e.g. INSERT ... ON CONFLICT or durable deduplication) so parallel calls never fail with 5xx.",
			Details:    map[string]any{"statuses": statuses, "concurrency": concurrency},
		})
	} else if !allSameStatus || !allSameBody {
		findings = append(findings, Finding{
			Category:   "fuzz_idempotency",
			Rule:       "idempotency_response_divergence",
			Code:       DiagnosticFuzzIdempotency,
			Severity:   "error",
			Subject:    target.Operation.Address,
			Message:    fmt.Sprintf("keyed-idempotent operation %s (%s %s) returned divergent responses across %d concurrent duplicate calls (statuses: %v)", target.Operation.Address, target.Method, reqSpec.Path, concurrency, statuses),
			Suggestion: "Return the exact same status and canonical payload for duplicate calls carrying the same idempotency key.",
			Details:    map[string]any{"statuses": statuses, "concurrency": concurrency},
		})
	}

	if !result.DBStateMatch {
		findings = append(findings, Finding{
			Category:   "fuzz_idempotency",
			Rule:       "idempotency_db_state_divergence",
			Code:       DiagnosticFuzzIdempotency,
			Severity:   "error",
			Subject:    target.Operation.Address,
			Message:    fmt.Sprintf("keyed-idempotent operation %s (%s %s) produced different database row counts after %d parallel calls (%s) vs 1 single call (%s)", target.Operation.Address, target.Method, reqSpec.Path, concurrency, formatRowCounts(parallelSnap), formatRowCounts(singleSnap)),
			Suggestion: "Guard database writes with a unique constraint on the declared idempotency key so concurrent duplicate calls produce identical state.",
			Details:    map[string]any{"parallel_row_counts": parallelSnap, "single_row_counts": singleSnap},
		})
	}

	if !result.ReplayMatch && !anyServerError {
		findings = append(findings, Finding{
			Category:   "fuzz_idempotency",
			Rule:       "idempotency_replay_divergence",
			Code:       DiagnosticFuzzIdempotency,
			Severity:   "error",
			Subject:    target.Operation.Address,
			Message:    fmt.Sprintf("keyed-idempotent operation %s (%s %s) changed response or database state on sequential duplicate replay (replay HTTP %d vs initial %d)", target.Operation.Address, target.Method, reqSpec.Path, replayStatus, firstStatus),
			Suggestion: "Ensure replaying a completed idempotency key returns the stored outcome without mutating state.",
		})
	}

	if !result.OK && len(findings) > 0 {
		result.Detail = findings[0].Message
	}
	return result, findings, nil
}

func sendSynthesizedHTTP(ctx context.Context, client *http.Client, baseURL string, spec SynthesizedHTTPRequest, authorization string) (int, []byte, error) {
	fullURL := strings.TrimRight(baseURL, "/") + spec.Path
	var bodyReader io.Reader
	if len(spec.Body) > 0 {
		bodyReader = bytes.NewReader(spec.Body)
	}
	req, err := http.NewRequestWithContext(ctx, spec.Method, fullURL, bodyReader)
	if err != nil {
		return 0, nil, err
	}
	if spec.ContentType != "" {
		req.Header.Set("Content-Type", spec.ContentType)
	}
	for k, v := range spec.Headers {
		req.Header.Set(k, v)
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, raw, nil
}

func canonicalizeResponseBody(raw []byte) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	if json.Valid(trimmed) {
		var val any
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		if err := dec.Decode(&val); err == nil {
			// Strip ephemeral Scenery trace/report metadata fields if present at top
			// level while keeping all domain and execution identity fields intact.
			if obj, ok := val.(map[string]any); ok {
				delete(obj, "trace_id")
				delete(obj, "report_token")
			}
			if canon, err := json.Marshal(val); err == nil {
				return string(canon)
			}
		}
	}
	return string(trimmed)
}

func equalRowCounts(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		if vb, ok := b[k]; !ok || va != vb {
			return false
		}
	}
	return true
}

func formatRowCounts(counts map[string]int) string {
	if len(counts) == 0 {
		return "none"
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, counts[k]))
	}
	return strings.Join(parts, ", ")
}
