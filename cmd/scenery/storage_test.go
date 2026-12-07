package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	localagent "scenery.sh/internal/agent"
	appcfg "scenery.sh/internal/app"
	"scenery.sh/internal/compiler"
	"scenery.sh/internal/graph"
	"scenery.sh/internal/machine"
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

func TestStorageProxyEnforcesMergedSCNQuotasAndForwardedHeaders(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(parent, "storage")
	binding := storagefs.Binding{AppID: "scn-quota-app", AppRoot: parent, UserID: os.Getuid()}
	ns, err := storagefs.Allocate(context.Background(), dir, binding)
	if err != nil {
		t.Fatalf("allocate namespace: %v", err)
	}

	// Base .scenery.json config has NO quota set; quota comes from .scn data-source.
	baseCfg := appcfg.Config{
		Storage: appcfg.StorageConfig{
			Stores: map[string]appcfg.StorageStoreConfig{
				"uploads": {
					Kind:         "local",
					TenantScoped: true,
				},
			},
		},
	}
	manifest := &graph.Manifest{
		Resources: []graph.Resource{{
			Address: "app/data_source/uploads",
			Kind:    "scenery.data-source",
			Name:    "uploads",
			Spec: map[string]any{
				"require_capabilities": []any{"object.read/v1", "object.write/v1"},
				"config": map[string]any{
					"bucket":             "uploads",
					"max_tenant_bytes":   8,
					"max_tenant_objects": 2,
				},
			},
		}},
	}
	mergedCfg, err := mergeStorageConfigQuotas(baseCfg, manifest)
	if err != nil {
		t.Fatalf("mergeStorageConfigQuotas: %v", err)
	}
	if mergedCfg.Storage.Stores["uploads"].MaxTenantBytes != 8 || mergedCfg.Storage.Stores["uploads"].MaxTenantObjects != 2 {
		t.Fatalf("expected merged .scn quotas in config, got %+v", mergedCfg.Storage.Stores["uploads"])
	}

	proxy := &managedStorageProxy{}
	proxy.UpdateStores(baseCfg.Storage.Stores)
	desc := storageconfig.Namespace{Root: dir, Binding: binding, Incarnation: ns.Incarnation}
	handler := storageProxyHandlerWithLookup(proxy.lookupStore, desc.ProxyBinding(), func(name, tenant string, storeCfg appcfg.StorageStoreConfig) (publicstorage.Store, error) {
		return ns.StoreWithQuota(
			storagefs.Scope{Store: name, Tenant: tenant},
			storeCfg.MaxObjectBytes,
			storeCfg.MaxTenantBytes,
			storeCfg.MaxTenantObjects,
		)
	})

	// 1. Before UpdateStores, forwarded X-Scenery-Storage-Max-Tenant-* headers from
	//    the Rust Host enforce the .scn quota on regular PUT / commit_staged_proxy.
	req := httptest.NewRequest(http.MethodPut, "/v1/stores/uploads/objects/too-big.bin", strings.NewReader("0123456789"))
	req.Header.Set("X-Scenery-Storage-Namespace", desc.ProxyBinding())
	req.Header.Set("X-Scenery-Storage-Tenant", base64.RawURLEncoding.EncodeToString([]byte("tenant-a")))
	req.Header.Set("X-Scenery-Storage-Max-Tenant-Bytes", "8")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 from forwarded quota header, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. After UpdateStores with merged .scn quotas, even requests WITHOUT quota
	//    headers (e.g. direct Go SDK proxy calls) enforce the .scn quota!
	proxy.UpdateStores(mergedCfg.Storage.Stores)
	req2 := httptest.NewRequest(http.MethodPut, "/v1/stores/uploads/objects/also-big.bin", strings.NewReader("0123456789"))
	req2.Header.Set("X-Scenery-Storage-Namespace", desc.ProxyBinding())
	req2.Header.Set("X-Scenery-Storage-Tenant", base64.RawURLEncoding.EncodeToString([]byte("tenant-a")))
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 from merged .scn store config, got %d: %s", rec2.Code, rec2.Body.String())
	}
}

func TestStorageCLIRunStoragePutEnforcesTenantQuotas(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	agentHome := filepath.Join(parent, "agent-home")
	appRoot := filepath.Join(parent, "app")
	if err := os.MkdirAll(appRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := appcfg.Config{
		ID:   "cli-quota-app",
		Name: "cli-quota-app",
		Storage: appcfg.StorageConfig{
			Stores: map[string]appcfg.StorageStoreConfig{
				"uploads": {
					Kind:             "local",
					TenantScoped:     true,
					MaxObjectBytes:   1024,
					MaxTenantBytes:   6,
					MaxTenantObjects: 1,
				},
			},
		},
	}
	plan, err := resolveStorageNamespacePlan(cfg, appRoot, agentHome)
	if err != nil {
		t.Fatalf("resolveStorageNamespacePlan: %v", err)
	}

	// First 4-byte upload succeeds.
	var out bytes.Buffer
	opts := storageCLIOptions{Command: "put", Store: "uploads", Tenant: "tenant-a", Key: "a.bin", File: "-", JSON: true}
	if err := runStoragePut(context.Background(), strings.NewReader("abcd"), &out, cfg, plan, opts); err != nil {
		t.Fatalf("first CLI put failed: %v", err)
	}

	// Second upload hits max_tenant_objects = 1.
	opts2 := storageCLIOptions{Command: "put", Store: "uploads", Tenant: "tenant-a", Key: "b.bin", File: "-", JSON: true}
	if err := runStoragePut(context.Background(), strings.NewReader("e"), &out, cfg, plan, opts2); !errors.Is(err, storagefs.ErrQuotaExceeded) {
		t.Fatalf("expected storagefs.ErrQuotaExceeded for CLI object quota, got %v", err)
	}

	// Overwrite a.bin with 8 bytes hits max_tenant_bytes = 6.
	if err := runStoragePut(context.Background(), strings.NewReader("12345678"), &out, cfg, plan, opts); !errors.Is(err, storagefs.ErrQuotaExceeded) {
		t.Fatalf("expected storagefs.ErrQuotaExceeded for CLI byte quota, got %v", err)
	}
}

func TestStorageCLIPutEnforcesSCNOnlyTenantQuotas(t *testing.T) {
	home := t.TempDir()
	_ = isolateCommandAgentHomeAt(t, home)
	appRoot := t.TempDir()
	if err := os.Chmod(appRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	// .scenery.json configures a tenant-scoped store WITHOUT any quota fields;
	// quotas come ONLY from the .scn object data_source below.
	writeTestAppFile(t, appRoot, ".scenery.json", `{
  "name": "scn-only-quota-app",
  "storage": {
    "stores": {
      "uploads": {
        "kind": "local",
        "tenant_scoped": true,
        "max_object_bytes": 1024
      }
    }
  }
}`)

	// Create an immutable cached provider descriptor supporting object
	// storage quota fields so app.scn compiles cleanly.
	const providerSchemaDescriptor = `{"kind":"scenery.provider-descriptor","schema_revision":"digest","spec_revision":"digest","producer":"producer","source":"string","capabilities":["string"],"config_schema":"object","instance_kinds":{"*":{"capabilities":["string"],"lifecycles":["string"]}},"runtime_abi":"string","deployment_abi":"string","migration_abi":"optional_string"}`
	field := func(typeName string, required, deploymentBindable bool) map[string]any {
		return map[string]any{"type": typeName, "required": required, "deployment_bindable": deploymentBindable}
	}
	descriptor := compiler.ProviderDescriptor{
		ArtifactIdentity: machine.NewArtifactIdentity("scenery.provider-descriptor", providerSchemaDescriptor),
		Source:           "registry.example.test/acme/storage",
		ConfigSchema: map[string]any{
			"bucket":             field("string", true, true),
			"max_tenant_bytes":   field("int64", false, true),
			"max_tenant_objects": field("int64", false, true),
		},
		InstanceKinds: map[string]compiler.ProviderInstanceDescriptor{
			"data_source": {
				Capabilities: []string{"object.delete/v1", "object.read/v1", "object.write/v1"},
				Lifecycles:   []string{"managed", "external", "attached", "ephemeral"},
			},
		},
		RuntimeABI:    "scenery.object/v1",
		DeploymentABI: "scenery.deployment-provider/v1",
	}
	descriptorBytes, err := json.Marshal(descriptor)
	if err != nil {
		t.Fatalf("marshal provider descriptor: %v", err)
	}
	fileSum := sha256.Sum256(descriptorBytes)
	integrity := graph.RevisionHash("scenery.registry-content\x00", map[string]string{
		"scenery.provider.json": "sha256:" + hex.EncodeToString(fileSum[:]),
	})
	cacheDir := filepath.Join(appRoot, ".scenery", "cache", "providers", "sha256", strings.TrimPrefix(integrity, "sha256:"))
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatalf("mkdir provider cache: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cacheDir, "scenery.provider.json"), descriptorBytes, 0o644); err != nil {
		t.Fatalf("write provider descriptor: %v", err)
	}
	lockfile := fmt.Sprintf(`lock {}
provider "storage" {
  source         = %q
  integrity      = %q
  runtime_abi    = "scenery.object/v1"
  deployment_abi = "scenery.deployment-provider/v1"
}
`, descriptor.Source, integrity)
	writeTestAppFile(t, appRoot, "app.lock.scn", lockfile)
	writeTestAppFile(t, appRoot, "app.scn", `
application "scn_only_quota_app" {}

provider "storage" {
  source = "registry.example.test/acme/storage"
}

data_source "uploads" {
  provider             = provider.storage
  lifecycle            = "managed"
  require_capabilities = ["object.read/v1", "object.write/v1"]
  config = {
    bucket             = "uploads"
    max_tenant_bytes   = 6
    max_tenant_objects = 1
  }
}
`)

	compiled, err := compiler.Compile(appRoot)
	if err != nil || !compiled.Valid() {
		t.Fatalf("expected app.scn fixture to compile cleanly, err=%v diagnostics=%+v", err, compiled.Diagnostics)
	}

	// 1. First 4-byte upload via `scenery storage put` succeeds.
	var out bytes.Buffer
	err = runStorageCommandContext(
		context.Background(),
		[]string{"put", "uploads", "a.bin", "-", "--tenant", "tenant-a", "--app-root", appRoot, "-o", "json"},
		strings.NewReader("abcd"),
		&out,
	)
	if err != nil {
		t.Fatalf("first CLI put failed: %v", err)
	}

	// 2. Second object hits max_tenant_objects = 1 declared ONLY in app.scn.
	out.Reset()
	err = runStorageCommandContext(
		context.Background(),
		[]string{"put", "uploads", "b.bin", "-", "--tenant", "tenant-a", "--app-root", appRoot, "-o", "json"},
		strings.NewReader("e"),
		&out,
	)
	if !errors.Is(err, storagefs.ErrQuotaExceeded) {
		t.Fatalf("expected storagefs.ErrQuotaExceeded from .scn-only max_tenant_objects, got %v", err)
	}

	// 3. Overwriting a.bin with 8 bytes hits max_tenant_bytes = 6 declared ONLY in app.scn.
	out.Reset()
	err = runStorageCommandContext(
		context.Background(),
		[]string{"put", "uploads", "a.bin", "-", "--tenant", "tenant-a", "--app-root", appRoot, "-o", "json"},
		strings.NewReader("12345678"),
		&out,
	)
	if !errors.Is(err, storagefs.ErrQuotaExceeded) {
		t.Fatalf("expected storagefs.ErrQuotaExceeded from .scn-only max_tenant_bytes, got %v", err)
	}
}

func TestCompiledStagedHTTPRouteProjectsDirectExecutionIntoWorkerPlan(t *testing.T) {
	dir := t.TempDir()
	appSCN := `
application "staged_demo" {
}

http_gateway "public_api" {
  exposure        = "internet"
  base_path       = "/api"
  cors            = std.cors.none
  trusted_proxies = std.trusted_proxies.none
  forwarded       = std.forwarded_headers.reject
}

module "drive" {
  source = "./drive"
}
`
	driveSCN := `
package "drive" {
  go_contract {
    import_path = "example.test/stageddemo/drive"
  }
}

service "drive" {
  runtime = "go"

  implementation {
    constructor = "NewDrive"
  }
}

record "upload_input" {
  field "content" {
    type = bytes
  }
}

record "upload_output" {
  field "accepted" {
    type = bool
  }
}

operation "upload" {
  service = service.drive
  input   = record.upload_input

  handler {
    method = "Upload"
  }

  result "ok" {
    type = record.upload_output
  }
}

binding "upload_http" {
  protocol       = "http"
  gateway        = http_gateway.public_api
  operation      = operation.upload
  delivery       = "call"
  authentication = std.authentication.none
  authorization  = std.authorization.public
  pipeline       = std.pipeline.empty

  http {
    method        = "POST"
    path          = "/upload"
    codec_profile = std.codec.http_json_v1

    body {
      codec                  = "bytes"
      to                     = operation.upload.input.content
      staged                 = true
      max_compressed_bytes   = 67108864
      max_decompressed_bytes = 67108864
    }

    response "ok" {
      when   = result.ok
      status = 200
      body {
        codec = "json"
        from  = result.ok
      }
    }
  }
}
`
	if err := os.MkdirAll(filepath.Join(dir, "drive"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app.scn"), []byte(appSCN), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "drive", "package.scn"), []byte(driveSCN), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".scenery.json"), []byte(`{"name":"staged_demo","envs":{"local":{"default":true}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	compiled, err := compiler.Compile(dir)
	if err != nil {
		t.Fatalf("compile failed: %v", err)
	}
	if !compiled.Valid() {
		t.Fatalf("compiled .scn is invalid: %+v", compiled.Diagnostics)
	}
	workers, err := projectWorkerServices(compiled.Manifest)
	if err != nil {
		t.Fatalf("projectWorkerServices failed: %v", err)
	}
	if len(workers) != 1 || len(workers[0].Bindings) != 1 {
		t.Fatalf("unexpected workers: %+v", workers)
	}
	svc := workers[0]
	binding := svc.Bindings[0]
	if binding.HTTP == nil || binding.HTTP.Request.Body == nil || !binding.HTTP.Request.Body.Staged {
		t.Fatalf("expected HTTP.Request.Body.Staged = true, got %+v", binding.HTTP)
	}
	if binding.Execution == "" {
		t.Fatalf("expected compiled direct HTTP route to populate binding.Execution, got empty")
	}
	if _, isDurable := svc.Durable[binding.Execution]; isDurable {
		t.Fatalf("direct HTTP execution %q must NOT be in Service.Durable", binding.Execution)
	}
	if binding.Delivery != "call" {
		t.Fatalf("expected Delivery == \"call\", got %q", binding.Delivery)
	}
}
