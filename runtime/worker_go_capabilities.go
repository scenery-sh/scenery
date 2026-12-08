package runtime

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"scenery.sh/errs"
	"scenery.sh/internal/appsdk"
	"scenery.sh/internal/contract"
	"scenery.sh/internal/runtimeapi"
	"scenery.sh/internal/workerabi"
	"scenery.sh/storage"
)

type workerCapabilitiesKey struct{}

type workerCapabilities struct {
	scope     string
	token     string
	transport *http.Transport
}

func capabilitiesFromContext(ctx context.Context) *workerCapabilities {
	if ctx == nil {
		return nil
	}
	capabilities, _ := ctx.Value(workerCapabilitiesKey{}).(*workerCapabilities)
	return capabilities
}

func (workerCapabilitiesKey) RoundTrip(request *http.Request) (*http.Response, error) {
	capabilities := capabilitiesFromContext(request.Context())
	if capabilities == nil {
		return nil, errs.B().Code(errs.PermissionDenied).Msg("worker capability requires an active invocation").Err()
	}
	request = request.Clone(request.Context())
	request.Header.Set("Authorization", "Bearer "+capabilities.token)
	request.Header.Set(workerabi.ScopeHeader, capabilities.scope)
	request.GetBody = nil
	return capabilities.transport.RoundTrip(request)
}

// InvokeWorkerBinding is the generated worker client's entry point. The Host
// resolves the local client name and the caller's authority from its scope.
func InvokeWorkerBinding(ctx context.Context, invocation any, client string, enqueue bool, input []byte) ([]byte, error) {
	if !currentWorkerInvocation(ctx, invocation) {
		return nil, errs.B().Code(errs.PermissionDenied).Msg("internal binding requires the current runtime invocation").Err()
	}
	path := "binding/invoke"
	if enqueue {
		path = "durable/enqueue"
	}
	data, err := callWorkerCapability(ctx, http.MethodPost, path, struct {
		Client string          `json:"client"`
		Input  json.RawMessage `json:"input"`
	}{Client: client, Input: input})
	if err != nil {
		return nil, err
	}
	return workerCapabilityOutput(data)
}

// StageWorkerBinding is the generated durable client's transactional staging
// entry point. The Host inserts the job in state='staged' and returns a
// single-use commit token for scenery.CommitStagedJob.
func StageWorkerBinding(ctx context.Context, invocation any, client string, input []byte) (runtimeapi.StagedJobReceipt, error) {
	if !currentWorkerInvocation(ctx, invocation) {
		return runtimeapi.StagedJobReceipt{}, errs.B().Code(errs.PermissionDenied).Msg("internal binding requires the current runtime invocation").Err()
	}
	data, err := callWorkerCapability(ctx, http.MethodPost, "durable/stage", struct {
		Client string          `json:"client"`
		Input  json.RawMessage `json:"input"`
	}{Client: client, Input: input})
	if err != nil {
		return runtimeapi.StagedJobReceipt{}, err
	}
	output, err := workerCapabilityOutput(data)
	if err != nil {
		return runtimeapi.StagedJobReceipt{}, err
	}
	var receipt runtimeapi.StagedJobReceipt
	if err := json.Unmarshal(output, &receipt); err != nil {
		return runtimeapi.StagedJobReceipt{}, workerUnavailable(workerabi.Unknown, fmt.Errorf("invalid staged job receipt"))
	}
	return receipt, nil
}

// EmitWorkerEvent is the generated publisher's invocation-scoped entry point.
func EmitWorkerEvent(ctx context.Context, invocation any, publisher string, payload []byte) ([]byte, error) {
	if !currentWorkerInvocation(ctx, invocation) {
		return nil, errs.B().Code(errs.PermissionDenied).Msg("event publisher requires the current runtime invocation").Err()
	}
	data, err := callWorkerCapability(ctx, http.MethodPost, "events/emit", struct {
		Publisher string          `json:"publisher"`
		Payload   json.RawMessage `json:"payload"`
	}{Publisher: publisher, Payload: payload})
	if err != nil {
		return nil, err
	}
	return workerCapabilityOutput(data)
}

// StageWorkerEvent is the generated publisher's transactional staging entry
// point. The Host inserts the event and all subscriber jobs in state='staged'
// and returns a single-use commit token for scenery.CommitStagedEvent.
func StageWorkerEvent(ctx context.Context, invocation any, publisher string, payload []byte) (contract.StagedEventReceipt, error) {
	if !currentWorkerInvocation(ctx, invocation) {
		return contract.StagedEventReceipt{}, errs.B().Code(errs.PermissionDenied).Msg("event publisher requires the current runtime invocation").Err()
	}
	data, err := callWorkerCapability(ctx, http.MethodPost, "events/stage", struct {
		Publisher string          `json:"publisher"`
		Payload   json.RawMessage `json:"payload"`
	}{Publisher: publisher, Payload: payload})
	if err != nil {
		return contract.StagedEventReceipt{}, err
	}
	output, err := workerCapabilityOutput(data)
	if err != nil {
		return contract.StagedEventReceipt{}, err
	}
	var receipt contract.StagedEventReceipt
	if err := json.Unmarshal(output, &receipt); err != nil {
		return contract.StagedEventReceipt{}, workerUnavailable(workerabi.Unknown, fmt.Errorf("invalid staged event receipt"))
	}
	return receipt, nil
}

// WakeDurable notifies the Host to wake durable job consumers after a worker
// commits a transaction containing CommitStagedJob.
func WakeDurable(ctx context.Context) error {
	_, err := callWorkerCapability(ctx, http.MethodPost, "durable/wake", struct{}{})
	return err
}

// WakeEvent notifies the Host after a worker commits a transaction containing
// CommitStagedEvent, waking durable consumers and invalidating cached authz.
func WakeEvent(ctx context.Context, eventName, eventID string) error {
	_, err := callWorkerCapability(ctx, http.MethodPost, "events/wake", struct {
		Event   string `json:"event,omitempty"`
		EventID string `json:"event_id,omitempty"`
	}{Event: eventName, EventID: eventID})
	return err
}

// CancelDurableJob requests cancellation of a queued or running durable job
// owned by the calling service. It returns true if the job transitioned to
// canceled, or false if it was already terminal or absent.
func CancelDurableJob(ctx context.Context, executionID string) (bool, error) {
	data, err := callWorkerCapability(ctx, http.MethodPost, "durable/cancel", struct {
		ExecutionID string `json:"execution_id"`
	}{ExecutionID: executionID})
	if err != nil {
		return false, err
	}
	var resp struct {
		Canceled bool `json:"canceled"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return false, workerUnavailable(workerabi.Unknown, fmt.Errorf("invalid durable cancel response"))
	}
	return resp.Canceled, nil
}

// ReportDurableProgress publishes a live progress update for the currently
// executing durable job. Host records it and broadcasts it to live SSE watchers.
func ReportDurableProgress(ctx context.Context, stage string, progress float64, meta any) error {
	var rawMeta json.RawMessage
	if meta != nil {
		encoded, err := json.Marshal(meta)
		if err != nil {
			return fmt.Errorf("marshal progress metadata: %w", err)
		}
		rawMeta = encoded
	}
	_, err := callWorkerCapability(ctx, http.MethodPost, "durable/progress", struct {
		Stage    string          `json:"stage"`
		Progress float64         `json:"progress"`
		Meta     json.RawMessage `json:"meta,omitempty"`
	}{Stage: stage, Progress: progress, Meta: rawMeta})
	return err
}

// LoadDurableStep loads a previously saved checkpoint for the named step within
// the currently executing durable job. Returns (nil, false, nil) when no checkpoint
// exists yet.
func LoadDurableStep(ctx context.Context, name string) ([]byte, bool, error) {
	data, err := callWorkerCapability(ctx, http.MethodPost, "durable/step/load", struct {
		StepName string `json:"step_name"`
	}{StepName: strings.TrimSpace(name)})
	if err != nil {
		return nil, false, err
	}
	var resp struct {
		Found  bool            `json:"found"`
		Output json.RawMessage `json:"output"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, false, workerUnavailable(workerabi.Unknown, fmt.Errorf("invalid durable step load response"))
	}
	if !resp.Found {
		return nil, false, nil
	}
	return []byte(resp.Output), true, nil
}

// SaveDurableStep persists a checkpointed step output for the currently
// executing durable job so retries resume past completed steps.
func SaveDurableStep(ctx context.Context, name string, output []byte) error {
	_, err := callWorkerCapability(ctx, http.MethodPost, "durable/step/save", struct {
		StepName string          `json:"step_name"`
		Output   json.RawMessage `json:"output"`
	}{
		StepName: strings.TrimSpace(name),
		Output:   json.RawMessage(output),
	})
	return err
}

// WaitDurable asks the Host to resolve or register a durable timer (`sleep`)
// or event (`event`) wait for the currently executing durable job.
func WaitDurable(ctx context.Context, req appsdk.DurableWaitRequest) (appsdk.DurableWaitResult, error) {
	data, err := callWorkerCapability(ctx, http.MethodPost, "durable/wait", struct {
		StepName   string `json:"step_name"`
		Kind       string `json:"kind"`
		DurationMS *int64 `json:"duration_ms,omitempty"`
		EventName  string `json:"event_name,omitempty"`
		MatchField string `json:"match_field,omitempty"`
		MatchValue string `json:"match_value,omitempty"`
		TimeoutMS  *int64 `json:"timeout_ms,omitempty"`
	}{
		StepName:   strings.TrimSpace(req.StepName),
		Kind:       strings.TrimSpace(req.Kind),
		DurationMS: req.DurationMS,
		EventName:  strings.TrimSpace(req.EventName),
		MatchField: strings.TrimSpace(req.MatchField),
		MatchValue: strings.TrimSpace(req.MatchValue),
		TimeoutMS:  req.TimeoutMS,
	})
	if err != nil {
		return appsdk.DurableWaitResult{}, err
	}
	var resp struct {
		Status string          `json:"status"`
		Output json.RawMessage `json:"output"`
		WakeAt string          `json:"wake_at"`
	}
	if err := json.Unmarshal(data, &resp); err != nil || resp.Status == "" {
		return appsdk.DurableWaitResult{}, workerUnavailable(workerabi.Unknown, fmt.Errorf("invalid durable wait response"))
	}
	return appsdk.DurableWaitResult{
		Status: resp.Status,
		Output: []byte(resp.Output),
		WakeAt: resp.WakeAt,
	}, nil
}

// SignalDurableEvent delivers an in-service workflow signal for eventName and
// optional matchKey, waking any suspended durable workflows waiting for it.
func SignalDurableEvent(ctx context.Context, eventName, matchKey string, payload []byte) (int, error) {
	var rawPayload json.RawMessage
	if len(payload) > 0 {
		rawPayload = json.RawMessage(payload)
	}
	data, err := callWorkerCapability(ctx, http.MethodPost, "durable/signal", struct {
		EventName string          `json:"event_name"`
		MatchKey  string          `json:"match_key,omitempty"`
		Payload   json.RawMessage `json:"payload,omitempty"`
	}{
		EventName: strings.TrimSpace(eventName),
		MatchKey:  strings.TrimSpace(matchKey),
		Payload:   rawPayload,
	})
	if err != nil {
		return 0, err
	}
	var resp struct {
		Woken int `json:"woken"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return 0, workerUnavailable(workerabi.Unknown, fmt.Errorf("invalid durable signal response"))
	}
	return resp.Woken, nil
}

// SealSecret asks the Host to encrypt plaintext with its managed symmetric
// sealing key, bound to the calling service, tenant, purpose, and optional AAD.
func SealSecret(ctx context.Context, purpose, aad, tenantID string, plaintext []byte) ([]byte, error) {
	data, err := callWorkerCapability(ctx, http.MethodPost, "crypto/seal", struct {
		Purpose   string `json:"purpose"`
		AAD       string `json:"aad,omitempty"`
		TenantID  string `json:"tenant_id,omitempty"`
		Plaintext string `json:"plaintext"`
	}{
		Purpose:   purpose,
		AAD:       aad,
		TenantID:  tenantID,
		Plaintext: base64.StdEncoding.EncodeToString(plaintext),
	})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Ciphertext string `json:"ciphertext"`
	}
	if err := json.Unmarshal(data, &resp); err != nil || resp.Ciphertext == "" {
		return nil, workerUnavailable(workerabi.Unknown, fmt.Errorf("invalid crypto seal response"))
	}
	ciphertext, err := base64.StdEncoding.DecodeString(resp.Ciphertext)
	if err != nil {
		return nil, workerUnavailable(workerabi.Unknown, fmt.Errorf("invalid crypto seal ciphertext"))
	}
	return ciphertext, nil
}

// OpenSecret asks the Host to authenticate and decrypt ciphertext previously
// produced by SealSecret under the same service, tenant, purpose, and AAD.
func OpenSecret(ctx context.Context, purpose, aad, tenantID string, ciphertext []byte) ([]byte, error) {
	data, err := callWorkerCapability(ctx, http.MethodPost, "crypto/open", struct {
		Purpose    string `json:"purpose"`
		AAD        string `json:"aad,omitempty"`
		TenantID   string `json:"tenant_id,omitempty"`
		Ciphertext string `json:"ciphertext"`
	}{
		Purpose:    purpose,
		AAD:        aad,
		TenantID:   tenantID,
		Ciphertext: base64.StdEncoding.EncodeToString(ciphertext),
	})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Plaintext string `json:"plaintext"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, workerUnavailable(workerabi.Unknown, fmt.Errorf("invalid crypto open response"))
	}
	plaintext, err := base64.StdEncoding.DecodeString(resp.Plaintext)
	if err != nil {
		return nil, workerUnavailable(workerabi.Unknown, fmt.Errorf("invalid crypto open plaintext"))
	}
	return plaintext, nil
}

// EgressFetch asks the Host to execute an SSRF-safe outbound HTTP request under
// the calling service's declared egress policy.
func EgressFetch(ctx context.Context, req appsdk.EgressRequest) (appsdk.EgressResponse, error) {
	var encodedBody string
	if len(req.Body) > 0 {
		encodedBody = base64.StdEncoding.EncodeToString(req.Body)
	}
	var headers map[string][]string
	if len(req.Headers) > 0 {
		headers = make(map[string][]string, len(req.Headers))
		for k, vals := range req.Headers {
			if len(vals) > 0 {
				headers[k] = append([]string(nil), vals...)
			}
		}
	}
	var timeoutMS *int64
	if req.Timeout > 0 {
		ms := max(req.Timeout.Milliseconds(), 1)
		timeoutMS = &ms
	}
	var maxRespBytes *int64
	if req.MaxResponseBytes > 0 {
		v := req.MaxResponseBytes
		maxRespBytes = &v
	}
	data, err := callWorkerCapability(ctx, http.MethodPost, "egress/fetch", struct {
		Method           string              `json:"method,omitempty"`
		URL              string              `json:"url"`
		Headers          map[string][]string `json:"headers,omitempty"`
		Body             string              `json:"body,omitempty"`
		TimeoutMS        *int64              `json:"timeout_ms,omitempty"`
		MaxRedirects     *int                `json:"max_redirects,omitempty"`
		MaxResponseBytes *int64              `json:"max_response_bytes,omitempty"`
	}{
		Method:           req.Method,
		URL:              req.URL,
		Headers:          headers,
		Body:             encodedBody,
		TimeoutMS:        timeoutMS,
		MaxRedirects:     req.MaxRedirects,
		MaxResponseBytes: maxRespBytes,
	})
	if err != nil {
		return appsdk.EgressResponse{}, err
	}
	var resp struct {
		Status   int                 `json:"status"`
		Headers  map[string][]string `json:"headers"`
		Body     string              `json:"body"`
		FinalURL string              `json:"final_url"`
	}
	if err := json.Unmarshal(data, &resp); err != nil || resp.Status <= 0 {
		return appsdk.EgressResponse{}, workerUnavailable(workerabi.Unknown, fmt.Errorf("invalid egress fetch response"))
	}
	var body []byte
	if resp.Body != "" {
		decoded, err := base64.StdEncoding.DecodeString(resp.Body)
		if err != nil {
			return appsdk.EgressResponse{}, workerUnavailable(workerabi.Unknown, fmt.Errorf("invalid egress response body"))
		}
		body = decoded
	}
	outHeaders := make(http.Header, len(resp.Headers))
	for k, vals := range resp.Headers {
		for _, v := range vals {
			outHeaders.Add(k, v)
		}
	}
	return appsdk.EgressResponse{
		StatusCode: resp.Status,
		Headers:    outHeaders,
		Body:       body,
		FinalURL:   resp.FinalURL,
	}, nil
}

// RecordAuditEvent writes a tenant-scoped audit event through the Host capability.
func RecordAuditEvent(ctx context.Context, payload []byte) ([]byte, error) {
	return callWorkerCapability(ctx, http.MethodPost, "audit", json.RawMessage(payload))
}

// QueryAuditEvents queries tenant-scoped audit events through the Host capability.
func QueryAuditEvents(ctx context.Context, rawQuery string) ([]byte, error) {
	path := "audit"
	if trimmed := strings.TrimPrefix(strings.TrimSpace(rawQuery), "?"); trimmed != "" {
		path += "?" + trimmed
	}
	return callWorkerCapability(ctx, http.MethodGet, path, nil)
}

// GetTelemetrySummary fetches operator telemetry metrics for the requested window
// from the Host capability.
func GetTelemetrySummary(ctx context.Context, window string) ([]byte, error) {
	path := "telemetry/summary"
	if trimmed := strings.TrimSpace(window); trimmed != "" {
		path += "?window=" + url.QueryEscape(trimmed)
	}
	return callWorkerCapability(ctx, http.MethodGet, path, nil)
}

// CheckAuthzResource evaluates a declarative authorization check policy against
// the current request's authenticated principal using the Host's shared authz cache.
func CheckAuthzResource(ctx context.Context, policy, resourceID string) (bool, error) {
	data, err := callWorkerCapability(ctx, http.MethodPost, "authz/check", struct {
		Policy     string `json:"policy"`
		ResourceID string `json:"resource_id"`
	}{
		Policy:     strings.TrimSpace(policy),
		ResourceID: strings.TrimSpace(resourceID),
	})
	if err != nil {
		return false, err
	}
	var resp struct {
		Allowed bool `json:"allowed"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return false, workerUnavailable(workerabi.Unknown, fmt.Errorf("invalid authz check response"))
	}
	return resp.Allowed, nil
}

// FilterAuthzResources evaluates a declarative authorization check policy over
// a batch of resource IDs using the Host's shared authz cache, returning the
// subset of allowed IDs in input order.
func FilterAuthzResources(ctx context.Context, policy string, resourceIDs []string) ([]string, error) {
	if len(resourceIDs) == 0 {
		return nil, nil
	}
	data, err := callWorkerCapability(ctx, http.MethodPost, "authz/filter", struct {
		Policy      string   `json:"policy"`
		ResourceIDs []string `json:"resource_ids"`
	}{
		Policy:      strings.TrimSpace(policy),
		ResourceIDs: resourceIDs,
	})
	if err != nil {
		return nil, err
	}
	var resp struct {
		AllowedIDs []string `json:"allowed_ids"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, workerUnavailable(workerabi.Unknown, fmt.Errorf("invalid authz filter response"))
	}
	return resp.AllowedIDs, nil
}

func currentWorkerInvocation(ctx context.Context, invocation any) bool {
	current, currentOK := runtimeapi.InvocationFromContext(ctx)
	token, ok := invocation.(runtimeapi.Invocation)
	return ok && token.Valid() && !token.Standalone() && currentOK && !current.Standalone() && runtimeapi.SameInvocation(token, current)
}

func workerCapabilityOutput(data []byte) ([]byte, error) {
	var response processLinkResponse
	if err := json.Unmarshal(data, &response); err != nil || (response.Error == nil) == (len(response.Output) == 0) {
		return nil, workerUnavailable(workerabi.Unknown, fmt.Errorf("invalid binding capability response"))
	}
	if response.Error != nil {
		return nil, response.Error.err()
	}
	return response.Output, nil
}

func callWorkerCapability(ctx context.Context, method, path string, input any) ([]byte, error) {
	var body io.Reader
	if input != nil {
		encoded, err := json.Marshal(input)
		if err != nil {
			return nil, err
		}
		if len(encoded) > workerabi.MaxMetadataBytes {
			return nil, workerUnavailable(workerabi.NotSent, fmt.Errorf("capability exceeds metadata limit"))
		}
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, "http://host"+workerabi.CapabilityPrefix+path, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := (workerCapabilitiesKey{}).RoundTrip(request)
	if err != nil {
		if _, ok := errs.As(err); ok {
			return nil, err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if workerabi.WasNotSent(err) {
			return nil, workerUnavailable(workerabi.NotSent, err)
		}
		return nil, workerUnavailable(workerabi.Unknown, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		delivery := workerabi.Unknown
		if response.StatusCode >= 400 && response.StatusCode < 500 {
			delivery = workerabi.NotSent
		}
		body, readErr := io.ReadAll(io.LimitReader(response.Body, workerabi.MaxMetadataBytes))
		if readErr == nil {
			var wireErr errs.Error
			if json.Unmarshal(body, &wireErr) == nil && wireErr.Code != "" {
				if response.StatusCode >= 500 {
					if wireErr.Code == errs.DeadlineExceeded {
						return nil, &wireErr
					}
				} else if wireErr.Code != errs.Unknown && wireErr.Code != errs.Internal && wireErr.Code != "system.internal" && wireErr.Code != errs.Unavailable {
					return nil, &wireErr
				}
			}
		}
		return nil, workerUnavailable(delivery, fmt.Errorf("host capability %s returned HTTP %d", path, response.StatusCode))
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, workerabi.MaxMetadataBytes+1))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, workerUnavailable(workerabi.Unknown, err)
	}
	if len(data) > workerabi.MaxMetadataBytes {
		return nil, workerUnavailable(workerabi.Unknown, fmt.Errorf("capability response exceeds metadata limit"))
	}
	return data, nil
}

// WorkerStorage supplies a generated dependency backed by an invocation-scoped
// Host capability. A store handle can be retained by the service constructor.
func WorkerStorage(name string) storage.Store {
	return storage.NewWorkerStore(name, workerCapabilitiesKey{})
}

func workerConnectionToken(ctx context.Context, provider string, scopes []string) (string, error) {
	data, err := callWorkerCapability(ctx, http.MethodPost, "connections/token", struct {
		Provider string   `json:"provider"`
		Scopes   []string `json:"scopes"`
	}{Provider: provider, Scopes: scopes})
	if err != nil {
		return "", err
	}
	var response struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return "", err
	}
	return response.Token, nil
}

func workerUnavailable(delivery string, cause error) error {
	return &errs.Error{Code: errs.Unavailable, Message: "service is unavailable", Meta: errs.Metadata{"delivery": delivery}, Cause: cause}
}
