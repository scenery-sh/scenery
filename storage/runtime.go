package storage

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"scenery.sh/internal/appsdk"
	"scenery.sh/internal/envpolicy"
	"scenery.sh/internal/storageconfig"
	"scenery.sh/internal/storagefs"
	"strings"

	"scenery.sh/internal/workerabi"
)

type proxyRuntimeStore struct {
	name         string
	worker       bool
	client       *http.Client
	binding      string
	tenantScoped bool
}

func loadRuntimeConfig() (storageconfig.RuntimeConfig, error) {
	cfg, ok, err := storageconfig.LoadRuntimeConfigValue(envpolicy.Get(storageconfig.RuntimeConfigEnv))
	if err != nil {
		return storageconfig.RuntimeConfig{}, err
	}
	if !ok {
		return storageconfig.RuntimeConfig{}, &NotConfiguredError{}
	}
	return cfg, nil
}

func newRuntimeStore(name string, cfg storageconfig.RuntimeStoreConfig, namespace *storageconfig.Namespace) (Store, error) {
	if (cfg.MaxTenantBytes > 0 || cfg.MaxTenantObjects > 0) && !cfg.TenantScoped {
		return nil, fmt.Errorf("storage store %q defines per-tenant quotas but is not tenant_scoped", name)
	}
	var store Store
	switch strings.TrimSpace(cfg.Kind) {
	case "local":
		root := strings.TrimSpace(cfg.Root)
		if namespace != nil {
			root = namespace.Root
		}
		if root == "" {
			return nil, fmt.Errorf("storage store %q root is empty", name)
		}
		local := &localRuntimeStore{
			name:             name,
			root:             root,
			maxObjectBytes:   cfg.MaxObjectBytes,
			maxTenantBytes:   cfg.MaxTenantBytes,
			maxTenantObjects: cfg.MaxTenantObjects,
			tenantScoped:     cfg.TenantScoped,
		}
		if namespace != nil {
			var err error
			local.namespace, err = namespace.Handle()
			if err != nil {
				return nil, err
			}
		}
		store = local
	case "proxy":
		socket := strings.TrimSpace(cfg.ProxySocket)
		if socket == "" {
			return nil, fmt.Errorf("storage store %q proxy socket is empty", name)
		}
		proxy := newProxyRuntimeStore(name, socket)
		proxy.tenantScoped = cfg.TenantScoped
		if namespace == nil {
			return nil, fmt.Errorf("storage proxy requires namespace binding")
		}
		proxy.binding = namespace.ProxyBinding()
		store = proxy
	default:
		return nil, fmt.Errorf("storage store %q backend %q is not supported by this runtime", name, cfg.Kind)
	}
	if appsdk.CurrentHost() != nil {
		store = &tracedStore{Store: store, name: name}
	}
	return store, nil
}

func newProxyRuntimeStore(name, socket string) *proxyRuntimeStore {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
	}
	return &proxyRuntimeStore{name: name, client: &http.Client{Transport: transport}}
}

// NewWorkerStore creates a store backed by the Worker ABI Host. The transport
// authenticates each operation using its invocation scope.
func NewWorkerStore(name string, transport http.RoundTripper) Store {
	return &proxyRuntimeStore{name: name, worker: true, client: &http.Client{Transport: transport}}
}

func (s *proxyRuntimeStore) Put(ctx context.Context, key string, body io.Reader, opts PutOptions) (*Object, error) {
	if err := ValidateKey(key); err != nil {
		return nil, err
	}
	if err := storagefs.ValidatePutOptions(opts); err != nil {
		return nil, adaptError(err, s.name, key, false)
	}
	req, err := s.newRequest(ctx, http.MethodPut, key, nil, body)
	if err != nil {
		return nil, err
	}
	if opts.ContentType != "" {
		req.Header.Set("Content-Type", opts.ContentType)
	}
	SetMetadataHeaders(req.Header, opts.Metadata)
	if opts.IfNoneMatch {
		req.Header.Set("If-None-Match", "*")
	}
	if opts.IfMatch != "" {
		req.Header.Set("If-Match", opts.IfMatch)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return nil, adaptError(proxyStorageError(resp, s.name, key), s.name, key, opts.IfNoneMatch)
	}
	var obj Object
	if err := json.NewDecoder(resp.Body).Decode(&obj); err != nil {
		return nil, err
	}
	return &obj, nil
}

func (s *proxyRuntimeStore) Get(ctx context.Context, key string, opts GetOptions) (io.ReadCloser, *Object, error) {
	if err := ValidateKey(key); err != nil {
		return nil, nil, err
	}
	query := url.Values{}
	if opts.Offset != nil {
		query.Set("offset", fmt.Sprintf("%d", *opts.Offset))
	}
	if opts.Length != nil {
		query.Set("length", fmt.Sprintf("%d", *opts.Length))
	}
	req, err := s.newRequest(ctx, http.MethodGet, key, query, nil)
	if err != nil {
		return nil, nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode >= 300 {
		defer func() { _ = resp.Body.Close() }()
		return nil, nil, proxyStorageError(resp, s.name, key)
	}
	obj, err := objectFromProxyHeaders(resp.Header)
	if err != nil {
		_ = resp.Body.Close()
		return nil, nil, err
	}
	return resp.Body, obj, nil
}

func (s *proxyRuntimeStore) Head(ctx context.Context, key string) (*Object, error) {
	if err := ValidateKey(key); err != nil {
		return nil, err
	}
	req, err := s.newRequest(ctx, http.MethodHead, key, nil, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return nil, proxyStorageError(resp, s.name, key)
	}
	return objectFromProxyHeaders(resp.Header)
}

func (s *proxyRuntimeStore) List(ctx context.Context, opts ListOptions) (*ListPage, error) {
	opts, err := NormalizeListOptions(opts)
	if err != nil {
		return nil, err
	}
	query := url.Values{}
	query.Set("prefix", opts.Prefix)
	query.Set("delimiter", opts.Delimiter)
	query.Set("cursor", opts.Cursor)
	if opts.Limit > 0 {
		query.Set("limit", fmt.Sprintf("%d", opts.Limit))
	}
	req, err := s.newRequest(ctx, http.MethodGet, "", query, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return nil, proxyStorageError(resp, s.name, "")
	}
	var page ListPage
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		return nil, err
	}
	return &page, nil
}

func (s *proxyRuntimeStore) Delete(ctx context.Context, key string, opts DeleteOptions) error {
	if err := ValidateKey(key); err != nil {
		return err
	}
	req, err := s.newRequest(ctx, http.MethodDelete, key, nil, nil)
	if err != nil {
		return err
	}
	if opts.IfMatch != "" {
		req.Header.Set("If-Match", opts.IfMatch)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return proxyStorageError(resp, s.name, key)
	}
	return nil
}

func (s *proxyRuntimeStore) DeletePrefix(ctx context.Context, prefix string) error {
	query := url.Values{"recursive": []string{"1"}}
	req, err := s.newRequest(ctx, http.MethodDelete, prefix, query, nil)
	if err != nil {
		return err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return proxyStorageError(resp, s.name, prefix)
	}
	return nil
}

func (s *proxyRuntimeStore) CommitStaged(ctx context.Context, key string, staged StagedObjectRef, opts PutOptions) (*Object, error) {
	if !s.worker {
		return nil, fmt.Errorf("%w: store %q does not support Host-staged uploads", ErrInvalidInput, s.name)
	}
	if err := ValidateKey(key); err != nil {
		return nil, err
	}
	if strings.TrimSpace(staged.StagingID) == "" {
		return nil, fmt.Errorf("%w: staging_id is required", ErrInvalidInput)
	}
	if err := storagefs.ValidatePutOptions(opts); err != nil {
		return nil, adaptError(err, s.name, key, false)
	}
	payload, err := json.Marshal(struct {
		StagingID   string            `json:"staging_id"`
		ContentType string            `json:"content_type,omitempty"`
		Metadata    map[string]string `json:"metadata,omitempty"`
		IfMatch     string            `json:"if_match,omitempty"`
		IfNoneMatch bool              `json:"if_none_match,omitempty"`
	}{
		StagingID:   staged.StagingID,
		ContentType: opts.ContentType,
		Metadata:    opts.Metadata,
		IfMatch:     opts.IfMatch,
		IfNoneMatch: opts.IfNoneMatch,
	})
	if err != nil {
		return nil, err
	}
	query := url.Values{}
	query.Set("store", s.name)
	query.Set("key", key)
	if tenant, ok := explicitTenantID(ctx); ok {
		query.Set("tenant", tenant)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://host"+workerabi.CapabilityPrefix+"storage/commit?"+query.Encode(), bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return nil, adaptError(proxyStorageError(resp, s.name, key), s.name, key, opts.IfNoneMatch)
	}
	var obj Object
	if err := json.NewDecoder(resp.Body).Decode(&obj); err != nil {
		return nil, err
	}
	return &obj, nil
}

func (s *proxyRuntimeStore) DiscardStaged(ctx context.Context, staged StagedObjectRef) error {
	if !s.worker {
		return fmt.Errorf("%w: store %q does not support Host-staged uploads", ErrInvalidInput, s.name)
	}
	if strings.TrimSpace(staged.StagingID) == "" {
		return fmt.Errorf("%w: staging_id is required", ErrInvalidInput)
	}
	payload, err := json.Marshal(struct {
		StagingID string `json:"staging_id"`
	}{StagingID: staged.StagingID})
	if err != nil {
		return err
	}
	query := url.Values{}
	if s.name != "" {
		query.Set("store", s.name)
	}
	endpoint := "http://host" + workerabi.CapabilityPrefix + "storage/discard"
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return proxyStorageError(resp, s.name, "")
	}
	return nil
}

func (s *proxyRuntimeStore) newRequest(ctx context.Context, method, key string, query url.Values, body io.Reader) (*http.Request, error) {
	if s.worker {
		recursive := method == http.MethodDelete && query.Has("recursive")
		if query.Has("recursive") && !recursive {
			return nil, fmt.Errorf("worker storage recursive delete requires DELETE")
		}
		if query == nil {
			query = make(url.Values)
		}
		query.Set("store", s.name)
		if tenant, ok := explicitTenantID(ctx); ok {
			query.Set("tenant", tenant)
		}
		action := "list"
		if recursive {
			action = "delete"
		}
		if key != "" {
			query.Set("key", key)
			action = map[string]string{http.MethodGet: "read", http.MethodHead: "read", http.MethodPut: "write", http.MethodDelete: "delete"}[method]
		}
		return http.NewRequestWithContext(ctx, method, "http://host"+workerabi.CapabilityPrefix+"storage/"+action+"?"+query.Encode(), body)
	}
	path := "/v1/stores/" + url.PathEscape(s.name)
	if key != "" {
		path += "/objects/" + url.PathEscape(key)
	}
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	tenant, err := selectedTenant(ctx, s.name, s.tenantScoped)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://scenery-storage"+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Scenery-Storage-Namespace", s.binding)
	if tenant != "" {
		req.Header.Set("X-Scenery-Storage-Tenant", base64.RawURLEncoding.EncodeToString([]byte(tenant)))
	}
	return req, nil
}

func objectFromProxyHeaders(header http.Header) (*Object, error) {
	raw := strings.TrimSpace(header.Get("X-Scenery-Storage-Object"))
	if raw == "" {
		return nil, fmt.Errorf("storage proxy response missing object metadata")
	}
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, err
	}
	var obj Object
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil, err
	}
	return &obj, nil
}

func proxyStorageError(resp *http.Response, store, key string) error {
	var failure storagefs.Failure
	if raw := strings.TrimSpace(resp.Header.Get(storageErrorHeader)); raw != "" {
		if data, err := base64.RawURLEncoding.Strict().DecodeString(raw); err == nil && len(data) <= maxStorageErrorBytes && json.Unmarshal(data, &failure) == nil {
			return proxyFailureError(failure, store, key)
		}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxStorageErrorBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxStorageErrorBytes {
		return fmt.Errorf("storage proxy returned an oversized error")
	}
	if err := json.Unmarshal(data, &failure); err != nil {
		return fmt.Errorf("storage proxy returned invalid HTTP %d error", resp.StatusCode)
	}
	return proxyFailureError(failure, store, key)
}

func proxyFailureError(failure storagefs.Failure, store, key string) error {
	switch failure.Diagnostic {
	case "SCN8006":
		return ErrMigration
	case "SCN8007":
		return &UncertainOutcomeError{Err: errors.New(failure.Message)}
	case "SCN8008":
		return ErrRecovery
	case "SCN8009":
		return ErrCorrupt
	case "SCN8010":
		encoded, _ := json.Marshal(failure.Details)
		var progress storagefs.DeleteResult
		if err := json.Unmarshal(encoded, &progress); err != nil {
			return err
		}
		return &PartialDeleteError{Result: progress, Err: errors.New(failure.Message)}
	}
	switch failure.Code {
	case "storage_ownership_conflict":
		return ErrOwnership
	case "failed_precondition", "already_exists":
		return &PreconditionError{Store: store, Key: key}
	case "not_found":
		return &NotFoundError{Store: store, Key: key}
	case "capability_unavailable":
		return &NotConfiguredError{Store: store}
	case "permission_denied":
		return fmt.Errorf("storage access denied: %w", os.ErrPermission)
	case "tenant_required":
		return &TenantRequiredError{Store: store}
	case "storage_quota_exceeded":
		qerr := &QuotaExceededError{Store: store, Message: failure.Message}
		if details, ok := failure.Details.(map[string]any); ok {
			if s, ok := details["store"].(string); ok && s != "" {
				qerr.Store = s
			}
			qerr.TenantID, _ = details["tenant_id"].(string)
			qerr.Resource, _ = details["resource"].(string)
			qerr.Quota, _ = details["quota"].(string)
			if qerr.Resource == "" {
				qerr.Resource = qerr.Quota
			}
			if qerr.Quota == "" {
				qerr.Quota = qerr.Resource
			}
			if v, ok := details["limit"].(float64); ok {
				qerr.Limit = int64(v)
			}
			if v, ok := details["current"].(float64); ok {
				qerr.Current = int64(v)
			}
			if v, ok := details["requested"].(float64); ok {
				qerr.Requested = int64(v)
			} else if v, ok := details["projected"].(float64); ok {
				qerr.Requested = int64(v)
			}
		}
		return qerr
	case "invalid_argument":
		return &InvalidKeyError{Key: key, Reason: failure.Message}
	default:
		return fmt.Errorf("storage proxy failed: %s (report %s)", failure.Message, failure.ReportToken)
	}
}
