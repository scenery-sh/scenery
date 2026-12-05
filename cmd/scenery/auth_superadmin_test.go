package main

import (
	"strings"
	"testing"
)

func TestParseAuthSuperadminArgs(t *testing.T) {
	grant, err := parseAuthSuperadminArgs([]string{"grant", "Ops@Example.test", "--reason", "on-call", "--database-url", "postgres://db/app", "-o", "json"})
	if err != nil {
		t.Fatalf("parse grant: %v", err)
	}
	if grant.action != "grant" || grant.email != "ops@example.test" || grant.reason != "on-call" || !grant.json {
		t.Fatalf("unexpected grant opts: %+v", grant)
	}

	revoke, err := parseAuthSuperadminArgs([]string{"revoke", "ops@example.test", "--app-root", "."})
	if err != nil || revoke.action != "revoke" || revoke.email != "ops@example.test" {
		t.Fatalf("parse revoke = %+v, %v", revoke, err)
	}

	list, err := parseAuthSuperadminArgs([]string{"list"})
	if err != nil || list.action != "list" || list.email != "" {
		t.Fatalf("parse list = %+v, %v", list, err)
	}

	for _, bad := range [][]string{
		{},
		{"grant"},
		{"grant", "not-an-email"},
		{"grant", "a@b.test", "extra@b.test"},
		{"list", "a@b.test"},
		{"promote", "a@b.test"},
		{"grant", "a@b.test", "--reason", strings.Repeat("x", 501)},
	} {
		if _, err := parseAuthSuperadminArgs(bad); err == nil {
			t.Errorf("expected error for args %q", bad)
		}
	}
}
