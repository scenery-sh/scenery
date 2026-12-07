package storage

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"scenery.sh/internal/storageconfig"
	"scenery.sh/internal/storagefs"
	"strings"
	"testing"
)

func TestProxyHeadPreservesFailureIdentityOverUnixTransport(t *testing.T) {
	socket := startUnixStorageTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v1/stores/app/objects/missing":
			HTTPError(w, &NotFoundError{Store: "app", Key: "missing"})
		case "/v1/stores/app/objects/recovery":
			HTTPError(w, storagefs.ErrRecovery)
		default:
			http.NotFound(w, req)
		}
	}))
	proxy := newProxyRuntimeStore("app", socket)
	proxy.binding = "test-binding"

	_, err := proxy.Head(context.Background(), "missing")
	var missing *NotFoundError
	if !errors.As(err, &missing) || missing.Store != "app" || missing.Key != "missing" {
		t.Fatalf("missing HEAD identity: %v", err)
	}
	_, err = proxy.Head(context.Background(), "recovery")
	if !errors.Is(err, ErrRecovery) {
		t.Fatalf("recovery HEAD identity: %v", err)
	}
}

func TestDefaultUsesRuntimeConfigWithoutAllocating(t *testing.T) {
	root := filepath.Join(t.TempDir(), "external")
	raw, err := json.Marshal(storageconfig.RuntimeConfig{ArtifactIdentity: storageconfig.NewRuntimeIdentity(), Default: "app", Stores: map[string]storageconfig.RuntimeStoreConfig{"app": {Kind: "local", Root: root}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(storageconfig.RuntimeConfigEnv, string(raw))
	store, err := Default(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	local, ok := store.(*localRuntimeStore)
	if !ok || local.root != root || local.name != "app" {
		t.Fatalf("configured store: %#v", store)
	}
	page, err := store.List(context.Background(), ListOptions{})
	if err != nil || len(page.Objects) != 0 {
		t.Fatalf("uninitialized list: %+v, %v", page, err)
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read allocated namespace: %v", err)
	}
}
func TestDefaultWithoutRuntimeConfigReturnsNotConfigured(t *testing.T) {
	t.Setenv(storageconfig.RuntimeConfigEnv, "")
	_, err := Default(context.Background())
	var missing *NotConfiguredError
	if !errors.As(err, &missing) {
		t.Fatalf("Default: %v", err)
	}
}
func TestLocalAdapterPreservesVersionConditionsAndFullSize(t *testing.T) {
	backend := &recordingStore{putErr: storagefs.ErrPrecondition}
	local := &localRuntimeStore{name: "app", resolve: func(context.Context, storagefs.Scope, bool) (Store, error) { return backend, nil }}
	_, err := local.Put(context.Background(), "a", strings.NewReader("body"), PutOptions{IfNoneMatch: true})
	var exists *AlreadyExistsError
	if !errors.As(err, &exists) || !backend.putOptions.IfNoneMatch {
		t.Fatalf("create-only: %v, %+v", err, backend.putOptions)
	}
	_, err = local.Put(context.Background(), "a", strings.NewReader("body"), PutOptions{IfMatch: "opaque"})
	var condition *PreconditionError
	if !errors.As(err, &condition) || backend.putOptions.IfMatch != "opaque" {
		t.Fatalf("If-Match: %v, %+v", err, backend.putOptions)
	}
	backend.object = &Object{Key: "a", SizeBytes: 100, ETag: "version"}
	offset, length := int64(5), int64(2)
	body, obj, err := local.Get(context.Background(), "a", GetOptions{Offset: &offset, Length: &length})
	if err != nil {
		t.Fatal(err)
	}
	_ = body.Close()
	if obj.SizeBytes != 100 || *backend.getOptions.Offset != 5 || *backend.getOptions.Length != 2 {
		t.Fatalf("range metadata: %+v", obj)
	}
	if err := local.Delete(context.Background(), "a", DeleteOptions{IfMatch: "version"}); err != nil {
		t.Fatal(err)
	}
	if backend.deleteOptions.IfMatch != "version" {
		t.Fatal("delete lost condition")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestWorkerStoreDeletePrefixSendsRecursiveQuery(t *testing.T) {
	var seen *http.Request
	store := NewWorkerStore("files", roundTripFunc(func(req *http.Request) (*http.Response, error) {
		seen = req
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	}))
	if err := store.DeletePrefix(context.Background(), "tmp/"); err != nil {
		t.Fatal(err)
	}
	if seen == nil || seen.Method != http.MethodDelete || seen.URL.Path != "/host/v1/storage/delete" {
		t.Fatalf("unexpected request: %+v", seen)
	}
	if q := seen.URL.Query(); q.Get("store") != "files" || q.Get("key") != "tmp/" || q.Get("recursive") != "1" {
		t.Fatalf("unexpected query: %v", q)
	}
}

type recordingStore struct {
	keys          []string
	body          string
	putOptions    PutOptions
	getOptions    GetOptions
	deleteOptions DeleteOptions
	listOptions   ListOptions
	object        *Object
	putErr        error
}

func (s *recordingStore) Put(_ context.Context, key string, body io.Reader, opts PutOptions) (*Object, error) {
	s.keys = append(s.keys, key)
	data, err := io.ReadAll(body)
	if err != nil {
		return nil, err
	}
	s.body = string(data)
	s.putOptions = opts
	return s.object, s.putErr
}
func (s *recordingStore) Get(_ context.Context, key string, opts GetOptions) (io.ReadCloser, *Object, error) {
	s.keys = append(s.keys, key)
	s.getOptions = opts
	return io.NopCloser(strings.NewReader(s.body)), s.object, nil
}
func (s *recordingStore) Head(_ context.Context, key string) (*Object, error) {
	s.keys = append(s.keys, key)
	return s.object, nil
}
func (s *recordingStore) List(_ context.Context, opts ListOptions) (*ListPage, error) {
	s.listOptions = opts
	return &ListPage{Objects: []Object{}, NextCursor: opts.Cursor}, nil
}
func (s *recordingStore) Delete(_ context.Context, key string, opts DeleteOptions) error {
	s.keys = append(s.keys, key)
	s.deleteOptions = opts
	return nil
}
func (s *recordingStore) DeletePrefix(_ context.Context, prefix string) error {
	s.keys = append(s.keys, prefix)
	return nil
}

func startUnixStorageTestServer(t *testing.T, handler http.Handler) string {
	t.Helper()
	directory, err := os.MkdirTemp("", "scenery-storage-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	socket := filepath.Join(directory, "storage.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		_ = listener.Close()
		<-done
	})
	return socket
}

func TestWorkerStoreCommitDiscardStagedAndQuotaExceeded(t *testing.T) {
	staged := StagedObjectRef{
		StagingID:   "abc123",
		Store:       "files",
		TenantID:    "tenant-a",
		Size:        42,
		SHA256:      strings.Repeat("a", 64),
		ContentType: "application/octet-stream",
		Filename:    "asset.bin",
	}

	var gotCommitPath, gotDiscardPath string
	var gotCommitBody map[string]any
	store := NewWorkerStore("files", roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/host/v1/storage/commit":
			gotCommitPath = req.URL.RequestURI()
			if err := json.NewDecoder(req.Body).Decode(&gotCommitBody); err != nil {
				t.Fatalf("decode commit body: %v", err)
			}
			if req.URL.Query().Get("key") == "over-quota.bin" {
				failure := `{"code":"storage_quota_exceeded","diagnostic":"SCN8014","message":"tenant storage quota exceeded","details":{"quota":"bytes","limit":10,"current":8,"projected":50}}`
				return &http.Response{
					StatusCode: http.StatusRequestEntityTooLarge,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(failure)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusCreated,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"store":"files","key":"uploads/asset.bin","size_bytes":42,"content_type":"application/octet-stream","etag":"\"e1\"","sha256":"` + staged.SHA256 + `"}`)),
			}, nil
		case "/host/v1/storage/discard":
			gotDiscardPath = req.URL.RequestURI()
			return &http.Response{
				StatusCode: http.StatusNoContent,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		default:
			t.Fatalf("unexpected path %q", req.URL.Path)
			return nil, nil
		}
	}))

	ctx := WithTenantID(t.Context(), "tenant-a")
	obj, err := CommitStaged(ctx, store, "uploads/asset.bin", staged, PutOptions{
		ContentType: "model/gltf-binary",
		Metadata:    map[string]string{"owner": "u1"},
		IfNoneMatch: true,
	})
	if err != nil {
		t.Fatalf("CommitStaged failed: %v", err)
	}
	if obj.Key != "uploads/asset.bin" || obj.SizeBytes != 42 {
		t.Fatalf("unexpected committed object: %+v", obj)
	}
	if !strings.Contains(gotCommitPath, "store=files") || !strings.Contains(gotCommitPath, "key=uploads%2Fasset.bin") || !strings.Contains(gotCommitPath, "tenant=tenant-a") {
		t.Fatalf("unexpected commit URI: %s", gotCommitPath)
	}
	if gotCommitBody["staging_id"] != "abc123" || gotCommitBody["if_none_match"] != true {
		t.Fatalf("unexpected commit body: %+v", gotCommitBody)
	}

	_, err = CommitStaged(ctx, store, "over-quota.bin", staged, PutOptions{})
	if !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded, got %v", err)
	}
	var quotaErr *QuotaExceededError
	if !errors.As(err, &quotaErr) || quotaErr.Quota != "bytes" || quotaErr.Store != "files" {
		t.Fatalf("unexpected QuotaExceededError: %+v", quotaErr)
	}

	if err := DiscardStaged(ctx, store, staged); err != nil {
		t.Fatalf("DiscardStaged failed: %v", err)
	}
	if !strings.HasPrefix(gotDiscardPath, "/host/v1/storage/discard") {
		t.Fatalf("unexpected discard URI: %s", gotDiscardPath)
	}
}

func TestLocalRuntimeStoreEnforcesConfiguredTenantQuotas(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(parent, "storage")
	store, err := newRuntimeStore("uploads", storageconfig.RuntimeStoreConfig{
		Kind:             "local",
		Root:             root,
		TenantScoped:     true,
		MaxObjectBytes:   1024,
		MaxTenantBytes:   10,
		MaxTenantObjects: 2,
	}, nil)
	if err != nil {
		t.Fatalf("newRuntimeStore: %v", err)
	}
	ctx := WithTenantID(t.Context(), "tenant-a")

	if _, err := store.Put(ctx, "a.bin", strings.NewReader("123456"), PutOptions{}); err != nil {
		t.Fatalf("first put failed: %v", err)
	}
	// Exceeds 10-byte tenant quota (6 + 6 = 12 > 10).
	_, err = store.Put(ctx, "b.bin", strings.NewReader("123456"), PutOptions{})
	if !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded for byte quota, got %v", err)
	}
	var qerr *QuotaExceededError
	if !errors.As(err, &qerr) || qerr.Resource != "bytes" || qerr.Limit != 10 {
		t.Fatalf("unexpected byte QuotaExceededError: %+v", qerr)
	}
	// 4 bytes fits (10/10 bytes, 2/2 objects); 3rd object hits object-count quota.
	if _, err := store.Put(ctx, "b.bin", strings.NewReader("1234"), PutOptions{}); err != nil {
		t.Fatalf("second put failed: %v", err)
	}
	_, err = store.Put(ctx, "c.bin", strings.NewReader(""), PutOptions{})
	if !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded for object quota, got %v", err)
	}
	qerr = nil
	if !errors.As(err, &qerr) || qerr.Resource != "objects" || qerr.Limit != 2 {
		t.Fatalf("unexpected object QuotaExceededError: %+v", qerr)
	}
}
