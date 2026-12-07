package main

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type fakeSuperadminRow struct {
	vals []any
}

func (r fakeSuperadminRow) Scan(dest ...any) error {
	for i := range dest {
		switch d := dest[i].(type) {
		case *string:
			*d = r.vals[i].(string)
		case *bool:
			*d = r.vals[i].(bool)
		}
	}
	return nil
}

type recordedSQL struct {
	sql  string
	args []any
}

type fakeSuperadminTx struct {
	auditTableExists bool
	authEventID      string
	queries          []recordedSQL
	execs            []recordedSQL
}

func (f *fakeSuperadminTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	f.queries = append(f.queries, recordedSQL{sql: sql, args: args})
	if strings.Contains(sql, "scenery_auth_auth_events") {
		return fakeSuperadminRow{vals: []any{f.authEventID}}
	}
	return fakeSuperadminRow{vals: []any{f.auditTableExists}}
}

func (f *fakeSuperadminTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f.execs = append(f.execs, recordedSQL{sql: sql, args: args})
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func TestSuperadminAuditEventsDualWritesUnifiedAuditLog(t *testing.T) {
	meta := []byte(`{"operator":"alice@host","reason":"on-call","source":"cli"}`)

	t.Run("when audit_events table already exists", func(t *testing.T) {
		tx := &fakeSuperadminTx{
			auditTableExists: true,
			authEventID:      "11111111-1111-4111-8111-111111111111",
		}
		if err := recordSuperadminAuditEvents(context.Background(), tx, "superadmin_granted", "22222222-2222-4222-8222-222222222222", "alice@host", meta); err != nil {
			t.Fatalf("recordSuperadminAuditEvents: %v", err)
		}
		if len(tx.queries) != 2 {
			t.Fatalf("expected 2 queries (legacy insert + regclass check), got %d", len(tx.queries))
		}
		if len(tx.execs) != 1 {
			t.Fatalf("expected 1 exec (unified audit insert), got %d", len(tx.execs))
		}
		ins := tx.execs[0]
		if !strings.Contains(ins.sql, "INSERT INTO scenery.audit_events") || !strings.Contains(ins.sql, "'auth'") || !strings.Contains(ins.sql, "ON CONFLICT (id) DO NOTHING") {
			t.Fatalf("unexpected unified audit insert SQL: %s", ins.sql)
		}
		if ins.args[0] != tx.authEventID || ins.args[1] != "alice@host" || ins.args[2] != "superadmin_granted" || ins.args[3] != "22222222-2222-4222-8222-222222222222" {
			t.Fatalf("unexpected unified audit insert args: %+v", ins.args)
		}
	})

	t.Run("when audit_events table does not yet exist", func(t *testing.T) {
		tx := &fakeSuperadminTx{
			auditTableExists: false,
			authEventID:      "33333333-3333-4333-8333-333333333333",
		}
		if err := recordSuperadminAuditEvents(context.Background(), tx, "superadmin_revoked", "44444444-4444-4444-8444-444444444444", "bob@host", meta); err != nil {
			t.Fatalf("recordSuperadminAuditEvents: %v", err)
		}
		if len(tx.execs) != 3 {
			t.Fatalf("expected 3 execs (advisory lock + DDL + unified insert), got %d", len(tx.execs))
		}
		if !strings.Contains(tx.execs[0].sql, "pg_advisory_xact_lock") || tx.execs[0].args[0] != superadminUnifiedAuditSchemaLockKey {
			t.Fatalf("expected shared audit advisory lock, got %+v", tx.execs[0])
		}
		if !strings.Contains(tx.execs[1].sql, "CREATE TABLE IF NOT EXISTS scenery.audit_events") {
			t.Fatalf("expected audit_events table DDL, got %s", tx.execs[1].sql)
		}
		if !strings.Contains(tx.execs[2].sql, "INSERT INTO scenery.audit_events") {
			t.Fatalf("expected unified audit insert, got %s", tx.execs[2].sql)
		}
	})
}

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
