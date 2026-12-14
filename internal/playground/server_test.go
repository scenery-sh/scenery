package playground

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLiveContractTracksDeclarationsAndRecovers(t *testing.T) {
	root := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("app.scn", `application "example" {}`)
	const host = "127.0.0.1:32101"
	var serving string
	handler := Handler(root, host, []byte("wasm"), func() string { return serving })
	request := func(tag string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "http://"+host+"/contract", nil)
		r.Header.Set("X-Scenery-Playground", "1")
		r.Header.Set("If-None-Match", tag)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	first := request("")
	tag := first.Header().Get("ETag")
	if first.Code != 200 || tag == "" {
		t.Fatalf("first snapshot: %d %s", first.Code, first.Body)
	}
	serving = strings.Trim(tag, `"`)
	if cached := request(tag); cached.Code != 304 || cached.Body.Len() != 0 || cached.Header().Get("X-Scenery-Serving") != serving {
		t.Fatalf("unchanged snapshot: %v", cached)
	}
	write("app.scn", `application "example" {`)
	if broken := request(tag); broken.Code != 422 {
		t.Fatalf("invalid snapshot: %v", broken)
	}
	if err := os.Mkdir(filepath.Join(root, "orders"), 0700); err != nil {
		t.Fatal(err)
	}
	write("app.scn", `application "example" {}
module "orders" { source = "./orders" }
`)
	write("orders/package.scn", `package "orders" {}
record "quantity" {
 field "amount" { type = int64 }
}
`)
	edited := request(tag)
	if edited.Code != 200 || edited.Header().Get("ETag") == tag || edited.Header().Get("X-Scenery-Serving") != serving || !strings.Contains(edited.Body.String(), "quantity") {
		t.Fatalf("edited snapshot: %d %s", edited.Code, edited.Body)
	}
}

func TestContractOnlyReadableFromPlayground(t *testing.T) {
	const host = "127.0.0.1:32101"
	handler := Handler(t.TempDir(), host, nil, func() string { return "" })
	for _, tc := range []struct {
		method, authority, origin, marker string
		status                            int
	}{
		{"GET", host, "", "", 404},
		{"GET", "other.example", "", "1", 403},
		{"GET", host, "https://other.example", "1", 403},
		{"POST", host, "", "1", 405},
	} {
		r := httptest.NewRequest(tc.method, "http://"+tc.authority+"/contract", nil)
		r.Header.Set("Origin", tc.origin)
		r.Header.Set("X-Scenery-Playground", tc.marker)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Errorf("%+v got %d", tc, w.Code)
		}
	}
}
