package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestIsAllowedLoopbackHost(t *testing.T) {
	cases := []struct {
		name  string
		host  string
		port  int
		extra []string
		want  bool
	}{
		{name: "localhost with lease port", host: "localhost:4920", port: 4920, want: true},
		{name: "ipv4 loopback with lease port", host: "127.0.0.1:4920", port: 4920, want: true},
		{name: "ipv6 loopback with lease port", host: "[::1]:4920", port: 4920, want: true},
		{name: "localhost wrong port rejected", host: "localhost:9999", port: 4920, want: false},
		{name: "dns rebinding attacker host rejected", host: "evil.example:4920", port: 4920, want: false},
		{name: "empty host rejected", host: "", port: 4920, want: false},
		{name: "explicitly allowed host accepted", host: "dev.my-tailnet.ts.net:4920", port: 4920, extra: []string{"dev.my-tailnet.ts.net"}, want: true},
		{name: "wildcard allowed suffix accepted", host: "box.tail123.ts.net", port: 4920, extra: []string{"*.ts.net"}, want: true},
		{name: "wildcard suffix does not match bare suffix", host: "ts.net", port: 4920, extra: []string{"*.ts.net"}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isAllowedLoopbackHost(tc.host, tc.port, tc.extra); got != tc.want {
				t.Fatalf("isAllowedLoopbackHost(%q, %d, %v) = %v, want %v", tc.host, tc.port, tc.extra, got, tc.want)
			}
		})
	}
}

func TestLocalPathRouterValidateHostBlocksDNSRebinding(t *testing.T) {
	called := false
	handler := localPathRouterValidateHost(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}), 4920, nil)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "http://evil.example:4920/runtime", nil)
	req.Host = "evil.example:4920"
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || called {
		t.Fatalf("expected 403 without invoking next handler, got status=%d called=%v", rec.Code, called)
	}

	recOK := httptest.NewRecorder()
	reqOK := httptest.NewRequest(http.MethodGet, "http://localhost:4920/runtime", nil)
	reqOK.Host = "localhost:4920"
	handler.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK || !called {
		t.Fatalf("expected 200 for localhost:4920, got status=%d called=%v", recOK.Code, called)
	}
}

func TestDashboardCheckOriginBlocksDNSRebinding(t *testing.T) {
	t.Setenv("SCENERY_ROUTER_ALLOWED_HOSTS", "")
	req := httptest.NewRequest(http.MethodGet, "http://evil.example:4920/_scenery/ws", nil)
	req.Host = "evil.example:4920"
	req.Header.Set("Origin", "http://evil.example:4920")
	if dashboardCheckOrigin(req) {
		t.Fatal("dashboardCheckOrigin must reject non-loopback Origin even when matching Host")
	}

	reqOK := httptest.NewRequest(http.MethodGet, "http://localhost:4920/_scenery/ws", nil)
	reqOK.Host = "localhost:4920"
	reqOK.Header.Set("Origin", "http://localhost:4920")
	if !dashboardCheckOrigin(reqOK) {
		t.Fatal("dashboardCheckOrigin must allow matching loopback Origin")
	}

	reqMismatch := httptest.NewRequest(http.MethodGet, "http://localhost:4920/_scenery/ws", nil)
	reqMismatch.Host = "localhost:4920"
	reqMismatch.Header.Set("Origin", "http://127.0.0.1:4920")
	if dashboardCheckOrigin(reqMismatch) {
		t.Fatal("dashboardCheckOrigin must reject mismatched Origin/Host")
	}
}
