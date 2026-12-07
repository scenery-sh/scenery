package audit

import (
	"context"
	"encoding/json"
	"net/url"
	"testing"
	"time"

	"scenery.sh/internal/appsdk"
)

type mockAuditHost struct {
	appsdk.Host
	lastRecord []byte
	lastQuery  string
	recordResp []byte
	queryResp  []byte
}

func (m *mockAuditHost) RecordAuditEvent(_ context.Context, payload []byte) ([]byte, error) {
	m.lastRecord = append([]byte(nil), payload...)
	return m.recordResp, nil
}

func (m *mockAuditHost) QueryAuditEvents(_ context.Context, rawQuery string) ([]byte, error) {
	m.lastQuery = rawQuery
	return m.queryResp, nil
}

func TestTestStoreRecordListAndIsolation(t *testing.T) {
	store := NewTestStore()
	ctx := WithTestStore(context.Background(), store)

	ev1, err := Record(ctx, RecordInput{
		TenantID:     "t1",
		ActorID:      "u1",
		Action:       "project.created",
		ResourceType: "project",
		ResourceID:   "p1",
		Metadata:     map[string]any{"name": "Alpha"},
	})
	if err != nil {
		t.Fatalf("Record ev1: %v", err)
	}
	if ev1.ID == "" || ev1.Category != CategoryApp || ev1.Outcome != OutcomeSuccess {
		t.Fatalf("unexpected ev1: %+v", ev1)
	}

	_, err = Record(ctx, RecordInput{
		TenantID: "t2",
		ActorID:  "u2",
		Action:   "project.created",
	})
	if err != nil {
		t.Fatalf("Record ev2: %v", err)
	}

	page, err := List(ctx, Query{TenantID: "t1", Action: "project.created"})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(page.Events) != 1 || page.Events[0].TenantID != "t1" || page.Events[0].ResourceID != "p1" {
		t.Fatalf("unexpected page: %+v", page)
	}
}

func TestHostCapabilityRoundtripAndQueryEncoding(t *testing.T) {
	prev := appsdk.CurrentHost()
	t.Cleanup(func() { appsdk.RegisterHost(prev) })

	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	mock := &mockAuditHost{
		recordResp: []byte(`{"id":"aud_1","tenant_id":"t1","actor_id":"u1","actor_type":"user","category":"app","action":"invoice.paid","outcome":"success","created_at":"2026-12-07T12:00:00Z"}`),
		queryResp:  []byte(`{"events":[{"id":"aud_1","tenant_id":"t1","actor_id":"u1","actor_type":"user","category":"app","action":"invoice.paid","outcome":"success","created_at":"2026-12-07T12:00:00Z"}],"has_more":true,"next_cursor":"cur_next"}`),
	}
	appsdk.RegisterHost(mock)

	ev, err := Record(context.Background(), RecordInput{
		Action:       "invoice.paid",
		ResourceType: "invoice",
		ResourceID:   "inv_1",
	})
	if err != nil {
		t.Fatalf("Record via host: %v", err)
	}
	if ev.ID != "aud_1" || ev.Action != "invoice.paid" {
		t.Fatalf("unexpected recorded event: %+v", ev)
	}
	var sent map[string]any
	if err := json.Unmarshal(mock.lastRecord, &sent); err != nil {
		t.Fatalf("decode sent payload: %v", err)
	}
	if sent["action"] != "invoice.paid" || sent["resource_id"] != "inv_1" {
		t.Fatalf("unexpected sent payload: %+v", sent)
	}

	page, err := List(context.Background(), Query{
		TenantID:     "t1",
		Category:     CategoryApp,
		Action:       "invoice.paid",
		ActorID:      "u1",
		ResourceType: "invoice",
		ResourceID:   "inv_1",
		Since:        &now,
		Limit:        25,
	})
	if err != nil {
		t.Fatalf("List via host: %v", err)
	}
	if !page.HasMore || page.NextCursor != "cur_next" || len(page.Events) != 1 {
		t.Fatalf("unexpected page: %+v", page)
	}
	parsed, err := url.ParseQuery(mock.lastQuery)
	if err != nil {
		t.Fatalf("parse encoded query: %v", err)
	}
	if parsed.Get("tenant_id") != "t1" || parsed.Get("limit") != "25" || parsed.Get("category") != "app" {
		t.Fatalf("unexpected encoded query params: %v", parsed)
	}
}

func TestValidationRejectsInvalidInputs(t *testing.T) {
	if _, err := Record(context.Background(), RecordInput{}); err == nil {
		t.Fatal("expected error for missing action")
	}
	if _, err := Record(context.Background(), RecordInput{Action: "login_email", Category: CategoryAuth}); err == nil {
		t.Fatal("expected error for reserved auth category on Record")
	}
	if _, err := List(context.Background(), Query{Cursor: "abc", Offset: 10}); err == nil {
		t.Fatal("expected error for cursor + offset combination")
	}
}
