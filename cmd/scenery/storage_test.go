package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	localagent "scenery.sh/internal/agent"
	appcfg "scenery.sh/internal/app"
	"scenery.sh/internal/graph"
	"scenery.sh/internal/storageconfig"
	"scenery.sh/internal/storagefs"
	publicstorage "scenery.sh/storage"
)

// Native CLI/Unix-socket CRUD, durable cleanup and cross-process publication
// belong to the named storage release probe. These tests cover parsing and
// adapter contracts in process; storagefs owns the object protocol tests.
func TestParseStorageArgs(t *testing.T) {
	opts, err := parseStorageArgs([]string{"ls", "app", "--tenant", "team", "--prefix", "reports/", "--delimiter", "/", "--limit", "10", "-o", "json"})
	if err != nil || opts.Store != "app" || opts.Tenant != "team" || opts.Limit != 10 || opts.Delimiter != "/" {
		t.Fatalf("options=%+v error=%v", opts, err)
	}
	for _, args := range [][]string{
		{"status"}, {"webui"}, {"ls"}, {"put", "app", "a", "-", "--if-absent", "--if-match", "tag"},
		{"cleanup", "--yes"}, {"rm", "app", "a", "--recursive", "--yes"}, {"ls", "app", "--if-match", "tag"},
	} {
		if _, err := parseStorageArgs(args); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	if _, err := parseStorageArgs([]string{"cleanup", "--purge", "--yes", "--expect-revision", "sha256:selection", "-o", "json"}); err != nil {
		t.Fatal(err)
	}
}

func TestStorageReadOnlyCommandsDoNotAllocate(t *testing.T) {
	home := t.TempDir()
	_ = isolateCommandAgentHomeAt(t, home)
	root := t.TempDir()
	writeTestAppFile(t, root, ".scenery.json", `{"name":"files-app","storage":{"stores":{"app":{"kind":"local"}}}}`)
	for _, command := range []string{"ls", "stat", "cleanup"} {
		var out bytes.Buffer
		args := []string{command}
		if command != "cleanup" {
			args = append(args, "app")
		}
		if command == "stat" {
			args = append(args, "missing")
		}
		args = append(args, "--app-root", root, "-o", "json")
		err := runStorageCommand(args, &out)
		if command == "stat" {
			if !errors.Is(err, storagefs.ErrNotFound) {
				t.Fatalf("stat: %v", err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
	}
	plan, err := resolveStorageNamespacePlan(appcfg.Config{Name: "files-app"}, root, home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(plan.Worktree.Directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only commands allocated worktree: %v", err)
	}
}

func TestHeadlessStorageRequiresExplicitExternalAuthority(t *testing.T) {
	root := t.TempDir()
	for _, test := range []struct {
		name      string
		config    storageconfig.RuntimeConfig
		wantError bool
	}{
		{"local", storageconfig.RuntimeConfig{Stores: map[string]storageconfig.RuntimeStoreConfig{"app": {Kind: "local", Root: root}}}, false},
		{"relative", storageconfig.RuntimeConfig{Stores: map[string]storageconfig.RuntimeStoreConfig{"app": {Kind: "local", Root: "relative"}}}, true},
		{"unbound proxy", storageconfig.RuntimeConfig{Stores: map[string]storageconfig.RuntimeStoreConfig{"app": {Kind: "proxy", ProxySocket: "/tmp/storage.sock"}}}, true},
		{"empty", storageconfig.RuntimeConfig{}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.config.ArtifactIdentity = storageconfig.NewRuntimeIdentity()
			data, err := json.Marshal(test.config)
			if err != nil {
				t.Fatal(err)
			}
			err = validateHeadlessStorageRuntimeConfig(string(data))
			if (err != nil) != test.wantError {
				t.Fatalf("error=%v", err)
			}
		})
	}
	cfg := appcfg.Config{Storage: appcfg.StorageConfig{Stores: map[string]appcfg.StorageStoreConfig{"app": {Kind: "local"}}}}
	if _, err := headlessStorageCapabilityEnv(cfg, nil); err == nil {
		t.Fatal("headless runtime silently selected managed dev files")
	}
}

func TestStorageProxyRejectsNamespaceAndTenantBeforeResolution(t *testing.T) {
	for _, test := range []struct {
		binding, tenant string
		want            int
	}{
		{"wrong", "", http.StatusConflict}, {"bound", "", http.StatusForbidden}, {"bound", "***", http.StatusBadRequest},
	} {
		h := storageProxyHandler(map[string]appcfg.StorageStoreConfig{"app": {TenantScoped: true}}, "bound", func(string, string) (publicstorage.Store, error) {
			t.Fatal("resolved rejected request")
			return nil, nil
		})
		req := httptest.NewRequest(http.MethodGet, "http://proxy/v1/stores/app", nil)
		req.Header.Set("X-Scenery-Storage-Namespace", test.binding)
		req.Header.Set("X-Scenery-Storage-Tenant", test.tenant)
		recorder := httptest.NewRecorder()
		h.ServeHTTP(recorder, req)
		if recorder.Code != test.want {
			t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
		}
	}
}

type storageProxyContractStore struct {
	publicstorage.Store
	put     publicstorage.PutOptions
	deleted publicstorage.DeleteOptions
	key     string
}

func (s *storageProxyContractStore) Put(_ context.Context, key string, body io.Reader, opts publicstorage.PutOptions) (*publicstorage.Object, error) {
	s.key = key
	s.put = opts
	_, err := io.Copy(io.Discard, body)
	return &publicstorage.Object{Store: "app", Key: key, ETag: `"new"`}, err
}
func (s *storageProxyContractStore) Delete(_ context.Context, key string, opts publicstorage.DeleteOptions) error {
	s.key = key
	s.deleted = opts
	return storagefs.ErrPrecondition
}

func TestStorageProxyPreservesLogicalMetadataAndConditions(t *testing.T) {
	store := &storageProxyContractStore{}
	h := storageProxyHandler(map[string]appcfg.StorageStoreConfig{"app": {TenantScoped: true}}, "bound", func(name, tenant string) (publicstorage.Store, error) {
		if name != "app" || tenant != "team/č" {
			t.Fatalf("wrong tuple %q %q", name, tenant)
		}
		return store, nil
	})
	req := httptest.NewRequest(http.MethodPut, "http://proxy/v1/stores/app/objects/a%252Fb", strings.NewReader("bytes"))
	req.Header.Set("X-Scenery-Storage-Namespace", "bound")
	req.Header.Set("X-Scenery-Storage-Tenant", base64.RawURLEncoding.EncodeToString([]byte("team/č")))
	req.Header.Set("If-Match", `"old"`)
	publicstorage.SetMetadataHeaders(req.Header, map[string]string{"Case-Key": "český"})
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusCreated || store.key != "a%2Fb" || store.put.IfMatch != `"old"` || store.put.Metadata["Case-Key"] != "český" {
		t.Fatalf("bad adapter: %+v status=%d body=%s", store, recorder.Code, recorder.Body.String())
	}
	req.Method = http.MethodDelete
	recorder = httptest.NewRecorder()
	h.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusPreconditionFailed || store.deleted.IfMatch != `"old"` {
		t.Fatalf("conditional delete: %+v status=%d", store.deleted, recorder.Code)
	}
}

type storageProxyPrefixStore struct {
	publicstorage.Store
	prefixes []string
}

func (s *storageProxyPrefixStore) DeletePrefix(_ context.Context, prefix string) error {
	s.prefixes = append(s.prefixes, prefix)
	return nil
}

func TestStorageProxyDeletesEmptyPrefixPerTenant(t *testing.T) {
	tenants := map[string]*storageProxyPrefixStore{"tenant-a": {}, "tenant-b": {}}
	h := storageProxyHandler(map[string]appcfg.StorageStoreConfig{"app": {TenantScoped: true}}, "bound", func(name, tenant string) (publicstorage.Store, error) {
		if name != "app" || tenants[tenant] == nil {
			t.Fatalf("unexpected resolution %q %q", name, tenant)
		}
		return tenants[tenant], nil
	})
	req := httptest.NewRequest(http.MethodDelete, "http://proxy/v1/stores/app?recursive=true", nil)
	req.Header.Set("X-Scenery-Storage-Namespace", "bound")
	req.Header.Set("X-Scenery-Storage-Tenant", base64.RawURLEncoding.EncodeToString([]byte("tenant-a")))
	response := httptest.NewRecorder()
	h.ServeHTTP(response, req)
	if response.Code != http.StatusNoContent || len(tenants["tenant-a"].prefixes) != 1 || tenants["tenant-a"].prefixes[0] != "" || len(tenants["tenant-b"].prefixes) != 0 {
		t.Fatalf("delete status=%d tenant-a=%v tenant-b=%v", response.Code, tenants["tenant-a"].prefixes, tenants["tenant-b"].prefixes)
	}
}

func TestStorageProxySocketPathFallsBackToPrivateShortPath(t *testing.T) {
	name := storageProxySocketPath(&localagent.Session{StateRoot: filepath.Join(t.TempDir(), strings.Repeat("long-", 40))})
	if len(name) > 100 || filepath.Dir(name) == os.TempDir() {
		t.Fatalf("unsafe socket path %q", name)
	}
}

func TestProjectStorageQuotasFromConfigAndManifest(t *testing.T) {
	cfg := appcfg.Config{
		Storage: appcfg.StorageConfig{
			Stores: map[string]appcfg.StorageStoreConfig{
				"uploads": {
					Kind:             "local",
					TenantScoped:     true,
					MaxTenantBytes:   100 << 20,
					MaxTenantObjects: 1000,
				},
			},
		},
	}
	manifest := &graph.Manifest{
		Resources: []graph.Resource{
			{
				Address: "app/data_source/archive",
				Kind:    "scenery.data-source",
				Name:    "archive",
				Spec: map[string]any{
					"require_capabilities": []any{"object.read/v1", "object.write/v1"},
					"config": map[string]any{
						"bucket":             "archive",
						"max_tenant_bytes":   50 << 20,
						"max_tenant_objects": 250,
					},
				},
			},
		},
	}
	quotas, err := projectStorageQuotas(cfg, manifest)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if quotas["uploads"].MaxTenantBytes != 100<<20 || quotas["uploads"].MaxTenantObjects != 1000 {
		t.Fatalf("unexpected uploads quota: %+v", quotas["uploads"])
	}
	if quotas["archive"].MaxTenantBytes != 50<<20 || quotas["archive"].MaxTenantObjects != 250 {
		t.Fatalf("unexpected archive quota: %+v", quotas["archive"])
	}

	// Non-tenant-scoped store with positive per-tenant quota must fail cleanly.
	unscopedCfg := appcfg.Config{
		Storage: appcfg.StorageConfig{
			Stores: map[string]appcfg.StorageStoreConfig{
				"public": {
					Kind:           "local",
					TenantScoped:   false,
					MaxTenantBytes: 1024,
				},
			},
		},
	}
	if _, err := projectStorageQuotas(unscopedCfg, nil); err == nil || !strings.Contains(err.Error(), "not tenant_scoped") {
		t.Fatalf("expected non-tenant-scoped error, got %v", err)
	}
}

func TestManagedStorageProxyEnforcesTenantQuotasWithStructured413(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(parent, "storage")
	binding := storagefs.Binding{AppID: "quota-app", AppRoot: parent, UserID: os.Getuid()}
	ns, err := storagefs.Allocate(context.Background(), dir, binding)
	if err != nil {
		t.Fatalf("allocate namespace: %v", err)
	}
	stores := map[string]appcfg.StorageStoreConfig{
		"uploads": {
			Kind:             "local",
			TenantScoped:     true,
			MaxObjectBytes:   1024,
			MaxTenantBytes:   10,
			MaxTenantObjects: 2,
		},
	}
	desc := storageconfig.Namespace{Root: dir, Binding: binding, Incarnation: ns.Incarnation}
	handler := storageProxyHandler(stores, desc.ProxyBinding(), func(name, tenant string) (publicstorage.Store, error) {
		sc := stores[name]
		return ns.StoreWithQuota(storagefs.Scope{Store: name, Tenant: tenant}, sc.MaxObjectBytes, sc.MaxTenantBytes, sc.MaxTenantObjects)
	})
	putObj := func(tenant, key, data string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/v1/stores/uploads/objects/"+key, strings.NewReader(data))
		req.Header.Set("X-Scenery-Storage-Namespace", desc.ProxyBinding())
		req.Header.Set("X-Scenery-Storage-Tenant", base64.RawURLEncoding.EncodeToString([]byte(tenant)))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// First 6-byte object succeeds.
	if rec := putObj("tenant-a", "a.bin", "123456"); rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 for first put, got %d: %s", rec.Code, rec.Body.String())
	}
	// Second 6-byte object exceeds 10-byte quota -> 413 storage_quota_exceeded with structured metadata.
	rec := putObj("tenant-a", "b.bin", "123456")
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for byte quota overflow, got %d: %s", rec.Code, rec.Body.String())
	}
	var failure storagefs.Failure
	if err := json.Unmarshal(rec.Body.Bytes(), &failure); err != nil {
		t.Fatalf("decode quota failure JSON: %v", err)
	}
	if failure.Code != "storage_quota_exceeded" || failure.Diagnostic != "SCN8014" {
		t.Fatalf("unexpected quota failure envelope: %+v", failure)
	}
	details, _ := failure.Details.(map[string]any)
	if details["store"] != "uploads" || details["tenant_id"] != "tenant-a" || details["resource"] != "bytes" ||
		int64(details["limit"].(float64)) != 10 || int64(details["current"].(float64)) != 6 || int64(details["requested"].(float64)) != 12 {
		t.Fatalf("unexpected quota details: %+v", details)
	}

	// 4-byte second object fits (10/10 bytes, 2/2 objects); 3rd object hits max_tenant_objects.
	if rec := putObj("tenant-a", "b.bin", "1234"); rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 for exact byte quota fit, got %d: %s", rec.Code, rec.Body.String())
	}
	objRec := putObj("tenant-a", "c.bin", "")
	if objRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for object quota overflow, got %d: %s", objRec.Code, objRec.Body.String())
	}
	var objFailure storagefs.Failure
	if err := json.Unmarshal(objRec.Body.Bytes(), &objFailure); err != nil {
		t.Fatalf("decode object quota failure JSON: %v", err)
	}
	objDetails, _ := objFailure.Details.(map[string]any)
	if objDetails["resource"] != "objects" || int64(objDetails["limit"].(float64)) != 2 || int64(objDetails["requested"].(float64)) != 3 {
		t.Fatalf("unexpected object quota details: %+v", objDetails)
	}
}

func TestWorkerPlanProjectsStagedHTTPBody(t *testing.T) {
	op := graph.Resource{
		Address: "drive/operation/upload",
		Kind:    "scenery.operation",
		Name:    "upload",
		Spec: map[string]any{
			"input": "bytes",
		},
	}
	p := workerPlanProjection{
		resources: map[string]graph.Resource{op.Address: op},
	}
	spec := map[string]any{
		"body": map[string]any{
			"codec":  "bytes",
			"to":     map[string]any{"$ref": "operation.upload.input"},
			"staged": true,
		},
	}
	reqPlan, err := p.httpRequest(spec, op)
	if err != nil {
		t.Fatalf("httpRequest failed: %v", err)
	}
	if reqPlan.Body == nil || !reqPlan.Body.Staged {
		t.Fatalf("expected Body.Staged = true, got %+v", reqPlan.Body)
	}
}
