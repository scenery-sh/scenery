package storage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"scenery.sh/internal/storagefs"
	"strings"
	"testing"
)

func TestTenantSelectionIsSeparateFromEveryLogicalKey(t *testing.T) {
	backend := &recordingStore{object: &Object{Key: "a"}}
	var scopes []storagefs.Scope
	local := &localRuntimeStore{name: "app", tenantScoped: true, resolve: func(_ context.Context, scope storagefs.Scope, _ bool) (Store, error) {
		scopes = append(scopes, scope)
		return backend, nil
	}}
	ctx := WithTenantID(context.Background(), "tenant/a")
	if _, err := local.Put(ctx, "a", strings.NewReader("body"), PutOptions{}); err != nil {
		t.Fatal(err)
	}
	body, _, err := local.Get(ctx, "a", GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = body.Close()
	if _, err := local.Head(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := local.List(ctx, ListOptions{Prefix: "dir/", Cursor: "opaque"}); err != nil {
		t.Fatal(err)
	}
	if err := local.Delete(ctx, "a", DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := local.DeletePrefix(ctx, "dir/"); err != nil {
		t.Fatal(err)
	}
	for _, scope := range scopes {
		if scope.Store != "app" || scope.Tenant != "tenant/a" {
			t.Fatalf("wrong scope: %+v", scope)
		}
	}
	if !reflect.DeepEqual(backend.keys, []string{"a", "a", "a", "a", "dir/"}) {
		t.Fatalf("keys were encoded: %v", backend.keys)
	}
	if backend.listOptions.Cursor != "opaque" || backend.listOptions.Prefix != "dir/" {
		t.Fatal("list scope rewrote cursor/prefix")
	}
}
func TestTenantScopedStoreFailsClosedWithoutTenant(t *testing.T) {
	local := &localRuntimeStore{name: "app", tenantScoped: true, resolve: func(context.Context, storagefs.Scope, bool) (Store, error) {
		t.Fatal("resolved backend without tenant")
		return nil, nil
	}}
	_, err := local.Head(context.Background(), "a")
	var required *TenantRequiredError
	if !errors.As(err, &required) {
		t.Fatalf("missing tenant: %v", err)
	}
}
func TestUnscopedStoreRejectsExplicitTenant(t *testing.T) {
	local := &localRuntimeStore{name: "app", resolve: func(context.Context, storagefs.Scope, bool) (Store, error) {
		t.Fatal("resolved backend with forbidden tenant")
		return nil, nil
	}}
	if _, err := local.Head(WithTenantID(context.Background(), "tenant"), "a"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("explicit tenant on unscoped store: %v", err)
	}
}

func TestWorkerStoreForwardsExplicitTenantID(t *testing.T) {
	var seen []*http.Request
	meta, err := json.Marshal(Object{Store: "app", Tenant: "shared-weather", Key: "forecast.json"})
	if err != nil {
		t.Fatal(err)
	}
	encodedMeta := base64.RawURLEncoding.EncodeToString(meta)
	store := NewWorkerStore("app", roundTripFunc(func(req *http.Request) (*http.Response, error) {
		seen = append(seen, req)
		header := http.Header{"X-Scenery-Storage-Object": []string{encodedMeta}}
		body := io.NopCloser(strings.NewReader(`{"objects":[]}`))
		if req.Method == http.MethodGet && req.URL.Path == "/host/v1/storage/read" {
			body = io.NopCloser(strings.NewReader("payload"))
		}
		return &http.Response{StatusCode: http.StatusOK, Header: header, Body: body}, nil
	}))
	ctx := WithTenantID(context.Background(), "shared-weather")
	if _, err := store.Put(ctx, "forecast.json", strings.NewReader("payload"), PutOptions{}); err != nil {
		t.Fatal(err)
	}
	reader, _, err := store.Get(ctx, "forecast.json", GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = reader.Close()
	if _, err := store.Head(ctx, "forecast.json"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.List(ctx, ListOptions{Prefix: "f"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(ctx, "forecast.json", DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := store.DeletePrefix(ctx, "old/"); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 6 {
		t.Fatalf("recorded %d requests, want 6", len(seen))
	}
	for _, req := range seen {
		if got := req.URL.Query().Get("tenant"); got != "shared-weather" {
			t.Fatalf("%s %s tenant query = %q, want shared-weather", req.Method, req.URL.Path, got)
		}
	}
	// Without WithTenantID, no tenant query parameter is sent so the Host falls back to the principal.
	if _, err := store.Head(context.Background(), "forecast.json"); err != nil {
		t.Fatal(err)
	}
	if got := seen[len(seen)-1].URL.Query().Has("tenant"); got {
		t.Fatalf("unexpected tenant query parameter without WithTenantID: %s", seen[len(seen)-1].URL.RawQuery)
	}
}
