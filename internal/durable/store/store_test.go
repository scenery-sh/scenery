package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"scenery.sh/internal/postgresdb"
)

func TestNormalizeServiceNameRejectsUnsafeServiceNames(t *testing.T) {
	for _, name := range []string{"", "../maps", "/absolute/path", `maps\windows`, "maps:bad", "bad/../name"} {
		t.Run(name, func(t *testing.T) {
			if _, err := NormalizeServiceName(name); err == nil {
				t.Fatalf("expected error for %q", name)
			}
		})
	}
	got, err := NormalizeServiceName("maps/service")
	if err != nil {
		t.Fatal(err)
	}
	if got != "maps-service" {
		t.Fatalf("NormalizeServiceName = %q, want maps-service", got)
	}
}

func TestOpenCreatesPostgresSchemaWithExpectedTables(t *testing.T) {
	ctx := context.Background()
	s := openLiveTestStore(t, "maps")
	defer func() { _ = s.Close() }()

	tables := tableNames(t, s.DB())
	for _, want := range []string{"durable_schema_migrations", "durable_tasks", "durable_jobs", "durable_job_events"} {
		if !tables[want] {
			t.Fatalf("missing table %q in %#v", want, tables)
		}
	}
	if tables["leases"] {
		t.Fatalf("separate leases table still exists")
	}
	second, err := Open(ctx, "maps", s.DatabaseURL, Options{})
	if err != nil {
		t.Fatalf("concurrent-safe second open failed: %v", err)
	}
	defer func() { _ = second.Close() }()
}

func TestOpenCurrentSchemaDoesNotBlockTaskReconciliation(t *testing.T) {
	ctx := context.Background()
	s := openLiveTestStore(t, "maps")
	defer func() { _ = s.Close() }()
	tx, err := s.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	// Reconciliation reads jobs before writing tasks. Reapplying the schema
	// would take tasks' DDL lock and wait for this jobs lock, making a cycle.
	if _, err := tx.ExecContext(ctx, `LOCK TABLE scenery.durable_jobs IN ACCESS SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	startupCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	second, err := Open(startupCtx, "house", s.DatabaseURL, Options{})
	if err != nil {
		t.Fatalf("opening an installed schema blocked on active jobs: %v", err)
	}
	defer func() { _ = second.Close() }()
	if _, err := tx.ExecContext(ctx, `INSERT INTO scenery.durable_tasks (service,name,handler_ref) VALUES ('maps','maps.echo','maps.Echo')`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileTasksAndStartAreIdempotentByDedupeKey(t *testing.T) {
	ctx := context.Background()
	s := openLiveTestStore(t, "maps")
	defer func() { _ = s.Close() }()

	if err := s.ReconcileTasks(ctx, []TaskDeclaration{{Name: "maps.echo.v1", HandlerRef: "maps.Echo"}}); err != nil {
		t.Fatal(err)
	}
	first, err := s.Start(ctx, StartRequest{ID: "job-1", TaskName: "maps.echo.v1", DedupeKey: "echo:1", InputBlob: []byte(`{"message":"hi"}`)})
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.Start(ctx, StartRequest{ID: "job-2", TaskName: "maps.echo.v1", DedupeKey: "echo:1", InputBlob: []byte(`{"message":"hi again"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("dedupe returned %#v, want %#v", second, first)
	}
	if count := rowCount(t, s.DB(), "scenery.durable_jobs", s.Service); count != 1 {
		t.Fatalf("jobs count = %d, want 1", count)
	}
	if count := rowCount(t, s.DB(), "scenery.durable_job_events", s.Service); count != 1 {
		t.Fatalf("events count = %d, want 1", count)
	}
}

func TestLeaseCompleteAndFailJobs(t *testing.T) {
	ctx := context.Background()
	s := openLiveTestStore(t, "maps")
	defer func() { _ = s.Close() }()

	if err := s.ReconcileTasks(ctx, []TaskDeclaration{{Name: "maps.detect.v1", HandlerRef: "maps.detect.v1"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Start(ctx, StartRequest{ID: "job-success", TaskName: "maps.detect.v1", InputBlob: []byte(`{"id":"1"}`)}); err != nil {
		t.Fatal(err)
	}
	leased, ok, err := s.LeaseReadyJob(ctx, "worker-1", "lease-1", "maps.detect.v1")
	if err != nil {
		t.Fatal(err)
	}
	if !ok || leased.ID != "job-success" || leased.TaskName != "maps.detect.v1" || leased.Attempt != 1 {
		t.Fatalf("leased = %+v ok=%v", leased, ok)
	}
	if err := s.CompleteLeasedJob(ctx, leased.ID, "", "", []byte(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}
	assertJobState(t, s, "job-success", "succeeded")

	if _, err := s.Start(ctx, StartRequest{ID: "job-fail", TaskName: "maps.detect.v1", InputBlob: []byte(`{"id":"2"}`)}); err != nil {
		t.Fatal(err)
	}
	leased, ok, err = s.LeaseReadyJob(ctx, "worker-1", "lease-2", "maps.detect.v1")
	if err != nil {
		t.Fatal(err)
	}
	if !ok || leased.ID != "job-fail" {
		t.Fatalf("leased fail = %+v ok=%v", leased, ok)
	}
	if err := s.FailLeasedJob(ctx, leased.ID, "", "", []byte("boom")); err != nil {
		t.Fatal(err)
	}
	assertJobState(t, s, "job-fail", "failed")
}

func TestLeasedJobFencing(t *testing.T) {
	ctx := context.Background()
	s := openLiveTestStore(t, "maps")
	defer func() { _ = s.Close() }()

	if err := s.ReconcileTasks(ctx, []TaskDeclaration{{Name: "maps.remote.v1", HandlerRef: "maps.remote.v1"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Start(ctx, StartRequest{ID: "job-remote", TaskName: "maps.remote.v1", InputBlob: []byte(`{"id":"1"}`)}); err != nil {
		t.Fatal(err)
	}
	leased, ok, err := s.LeaseReadyJob(ctx, "worker-remote", "lease-good", "maps.remote.v1")
	if err != nil || !ok {
		t.Fatalf("LeaseReadyJob = %+v ok=%v err=%v", leased, ok, err)
	}
	if err := s.HeartbeatJob(ctx, leased.ID, "worker-remote", "wrong-lease"); err == nil {
		t.Fatal("expected heartbeat with wrong lease to fail")
	}
	if err := s.CompleteLeasedJob(ctx, leased.ID, "worker-remote", "wrong-lease", []byte(`{"ok":true}`)); err == nil {
		t.Fatal("expected complete with wrong lease to fail")
	}
	if err := s.HeartbeatJob(ctx, leased.ID, "worker-remote", "lease-good"); err != nil {
		t.Fatal(err)
	}
	if err := s.CompleteLeasedJob(ctx, leased.ID, "worker-remote", "lease-good", []byte(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}
	assertJobState(t, s, leased.ID, "succeeded")
}

func TestLeaseAndHeartbeatUseTaskLeaseDuration(t *testing.T) {
	ctx := context.Background()
	s := openLiveTestStore(t, "maps")
	defer func() { _ = s.Close() }()

	if err := s.ReconcileTasks(ctx, []TaskDeclaration{{Name: "maps.lease.v1", HandlerRef: "maps.lease.v1", DefaultLeaseMS: 2500}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Start(ctx, StartRequest{ID: "job-lease", TaskName: "maps.lease.v1", InputBlob: []byte(`{"id":"1"}`)}); err != nil {
		t.Fatal(err)
	}
	leased, ok, err := s.LeaseReadyJob(ctx, "worker-lease", "lease-1", "maps.lease.v1")
	if err != nil || !ok {
		t.Fatalf("LeaseReadyJob = %+v ok=%v err=%v", leased, ok, err)
	}
	if remaining := leaseRemainingMS(t, s, leased.ID); remaining < 1000 || remaining > 10000 {
		t.Fatalf("lease remaining = %dms, want task-specific lease near 2500ms", remaining)
	}

	if err := s.ReconcileTasks(ctx, []TaskDeclaration{{Name: "maps.lease.v1", HandlerRef: "maps.lease.v1", DefaultLeaseMS: 5000}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`UPDATE scenery.durable_jobs SET lease_until = now() + interval '100 milliseconds' WHERE service = $1 AND id = $2`, s.Service, leased.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.HeartbeatJob(ctx, leased.ID, "worker-lease", "lease-1"); err != nil {
		t.Fatal(err)
	}
	if remaining := leaseRemainingMS(t, s, leased.ID); remaining < 3000 || remaining > 10000 {
		t.Fatalf("heartbeat remaining = %dms, want task-specific lease near 5000ms", remaining)
	}
}

func TestStaleWorkerCannotResurrectCanceledJob(t *testing.T) {
	ctx := context.Background()
	s := openLiveTestStore(t, "maps")
	defer func() { _ = s.Close() }()

	if err := s.ReconcileTasks(ctx, []TaskDeclaration{{Name: "maps.cancel.v1", HandlerRef: "maps.cancel.v1", MaxAttempts: 2}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Start(ctx, StartRequest{ID: "job-cancel", TaskName: "maps.cancel.v1", InputBlob: []byte(`{"id":"1"}`)}); err != nil {
		t.Fatal(err)
	}
	leased, ok, err := s.LeaseReadyJob(ctx, "worker-stale", "lease-stale", "maps.cancel.v1")
	if err != nil || !ok {
		t.Fatalf("LeaseReadyJob = %+v ok=%v err=%v", leased, ok, err)
	}
	if err := s.CancelJob(ctx, leased.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.CompleteLeasedJob(ctx, leased.ID, "worker-stale", "lease-stale", []byte(`{"ok":true}`)); err == nil {
		t.Fatal("expected stale complete after cancel to fail")
	}
	assertJobState(t, s, leased.ID, "canceled")
	if err := s.FailLeasedJob(ctx, leased.ID, "worker-stale", "lease-stale", []byte("boom")); err == nil {
		t.Fatal("expected stale fail after cancel to fail")
	}
	assertJobState(t, s, leased.ID, "canceled")
}

func TestFailJobRetriesUntilMaxAttempts(t *testing.T) {
	ctx := context.Background()
	s := openLiveTestStore(t, "maps")
	defer func() { _ = s.Close() }()

	if err := s.ReconcileTasks(ctx, []TaskDeclaration{{Name: "maps.retry.v1", HandlerRef: "maps.retry.v1", MaxAttempts: 2, RetryInitialMS: 1, RetryMaxMS: 1}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Start(ctx, StartRequest{ID: "job-retry", TaskName: "maps.retry.v1", InputBlob: []byte(`{"id":"1"}`)}); err != nil {
		t.Fatal(err)
	}
	leased, ok, err := s.LeaseReadyJob(ctx, "worker-1", "lease-1", "maps.retry.v1")
	if err != nil || !ok {
		t.Fatalf("first lease = %+v ok=%v err=%v", leased, ok, err)
	}
	if err := s.FailLeasedJob(ctx, leased.ID, "", "", []byte("try again")); err != nil {
		t.Fatal(err)
	}
	assertJobState(t, s, "job-retry", "queued")

	leased = waitLeaseReady(t, s, "lease-2", "maps.retry.v1")
	if leased.Attempt != 2 {
		t.Fatalf("retry attempt = %d, want 2", leased.Attempt)
	}
	if err := s.FailLeasedJob(ctx, leased.ID, "", "", []byte("done")); err != nil {
		t.Fatal(err)
	}
	assertJobState(t, s, "job-retry", "failed")
}

func TestJobAdminListEventsCancelAndRetry(t *testing.T) {
	ctx := context.Background()
	s := openLiveTestStore(t, "maps")
	defer func() { _ = s.Close() }()

	if err := s.ReconcileTasks(ctx, []TaskDeclaration{{Name: "maps.admin.v1", HandlerRef: "maps.admin.v1"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Start(ctx, StartRequest{ID: "job-admin", TaskName: "maps.admin.v1", InputBlob: []byte(`{"id":"1"}`)}); err != nil {
		t.Fatal(err)
	}
	jobs, err := s.ListJobs(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].ID != "job-admin" || jobs[0].State != "queued" {
		t.Fatalf("jobs = %+v", jobs)
	}
	if err := s.CancelJob(ctx, "job-admin"); err != nil {
		t.Fatal(err)
	}
	assertJobState(t, s, "job-admin", "canceled")
	if err := s.RetryJob(ctx, "job-admin"); err != nil {
		t.Fatal(err)
	}
	assertJobState(t, s, "job-admin", "queued")
	events, err := s.JobEvents(ctx, "job-admin")
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(events))
	for _, event := range events {
		got = append(got, event.EventType)
	}
	for _, want := range []string{"job.created", "job.canceled", "job.retry_requested"} {
		if !slices.Contains(got, want) {
			t.Fatalf("events = %+v, want %s", got, want)
		}
	}
}

type fakeCancelAuditRow struct {
	exists bool
}

func (r fakeCancelAuditRow) Scan(dest ...any) error {
	if len(dest) == 1 {
		if ptr, ok := dest[0].(*bool); ok {
			*ptr = r.exists
		}
	}
	return nil
}

type fakeCancelAuditSQL struct {
	query string
	args  []any
}

type fakeCancelAuditTx struct {
	tableExists bool
	queries     []fakeCancelAuditSQL
	execs       []fakeCancelAuditSQL
}

func (f *fakeCancelAuditTx) queryAuditRow(_ context.Context, query string, args ...any) cancelAuditRow {
	f.queries = append(f.queries, fakeCancelAuditSQL{query: query, args: args})
	return fakeCancelAuditRow{exists: f.tableExists}
}

func (f *fakeCancelAuditTx) execAudit(_ context.Context, query string, args ...any) (sql.Result, error) {
	f.execs = append(f.execs, fakeCancelAuditSQL{query: query, args: args})
	return nil, nil
}

func TestCancelJobUnifiedAudit(t *testing.T) {
	auditedMemo := []byte(`{
		"audit": true,
		"tenant_id": "tenant-42",
		"operation": "orders/operation/fulfill",
		"service_address": "orders/service/orders",
		"service_name": "orders",
		"caller_binding": "orders/binding/fulfill",
		"trace_id": "0123456789abcdef0123456789abcdef",
		"session_id": "sess-1"
	}`)
	input := []byte(`{"id":"ord_99"}`)

	t.Run("audited job writes unified audit row when scenery.audit_events exists", func(t *testing.T) {
		tx := &fakeCancelAuditTx{tableExists: true}
		if err := recordCancelAuditEvent(context.Background(), tx, "orders", "job_123", "orders.fulfill", auditedMemo, input, "ops@host"); err != nil {
			t.Fatalf("recordCancelAuditEvent: %v", err)
		}
		if len(tx.queries) != 1 || !strings.Contains(tx.queries[0].query, "to_regclass('scenery.audit_events') IS NOT NULL") {
			t.Fatalf("expected single regclass check query, got %+v", tx.queries)
		}
		if len(tx.execs) != 1 {
			t.Fatalf("expected 1 unified audit insert, got %d", len(tx.execs))
		}
		ins := tx.execs[0]
		if !strings.Contains(ins.query, "INSERT INTO scenery.audit_events") ||
			!strings.Contains(ins.query, "'operator'") ||
			!strings.Contains(ins.query, "'app'") ||
			!strings.Contains(ins.query, "'canceled'") ||
			!strings.Contains(ins.query, "ON CONFLICT (id) DO NOTHING") {
			t.Fatalf("unexpected insert SQL: %s", ins.query)
		}
		if strings.Contains(strings.ToUpper(ins.query), "CREATE TABLE") {
			t.Fatalf("CLI cancel must never run DDL: %s", ins.query)
		}
		if gotID, _ := ins.args[0].(string); !strings.HasPrefix(gotID, "aud_") {
			t.Fatalf("event id = %q, want aud_* prefix", gotID)
		}
		if ins.args[1] != "tenant-42" || ins.args[2] != "ops@host" || ins.args[3] != "sess-1" {
			t.Fatalf("unexpected tenant/actor/session args: %+v", ins.args[:4])
		}
		if ins.args[4] != "orders.fulfill" || ins.args[5] != "orders" || ins.args[6] != "ord_99" {
			t.Fatalf("unexpected action/resource args: %+v", ins.args[4:7])
		}
		if ins.args[7] != "orders/service/orders" || ins.args[8] != "orders/operation/fulfill" || ins.args[9] != "job_123" {
			t.Fatalf("unexpected service/operation/request args: %+v", ins.args[7:10])
		}
		var meta map[string]any
		if err := json.Unmarshal([]byte(ins.args[11].(string)), &meta); err != nil {
			t.Fatalf("unmarshal metadata: %v", err)
		}
		if meta["execution_id"] != "job_123" || meta["delivery"] != "durable" {
			t.Fatalf("unexpected metadata: %+v", meta)
		}
		canceledBy, ok := meta["canceled_by"].(map[string]any)
		if !ok || canceledBy["source"] != "cli" || canceledBy["actor_id"] != "ops@host" || canceledBy["actor_type"] != "operator" {
			t.Fatalf("unexpected canceled_by metadata: %+v", meta["canceled_by"])
		}
	})

	t.Run("audited job skips insert without DDL when scenery.audit_events does not exist", func(t *testing.T) {
		tx := &fakeCancelAuditTx{tableExists: false}
		if err := recordCancelAuditEvent(context.Background(), tx, "orders", "job_123", "orders.fulfill", auditedMemo, input, "ops@host"); err != nil {
			t.Fatalf("recordCancelAuditEvent: %v", err)
		}
		if len(tx.queries) != 1 {
			t.Fatalf("expected 1 regclass query, got %d", len(tx.queries))
		}
		if len(tx.execs) != 0 {
			t.Fatalf("expected 0 execs when audit_events is absent, got %d", len(tx.execs))
		}
	})

	t.Run("non-audited job does not touch scenery.audit_events", func(t *testing.T) {
		tx := &fakeCancelAuditTx{tableExists: true}
		nonAuditedMemo := []byte(`{"audit": false, "tenant_id": "tenant-42"}`)
		if err := recordCancelAuditEvent(context.Background(), tx, "orders", "job_456", "orders.sync", nonAuditedMemo, input, "ops@host"); err != nil {
			t.Fatalf("recordCancelAuditEvent: %v", err)
		}
		if len(tx.queries) != 0 || len(tx.execs) != 0 {
			t.Fatalf("expected no audit queries or inserts for non-audited job, got queries=%d execs=%d", len(tx.queries), len(tx.execs))
		}
	})

	t.Run("action falls back to service.task_name when operation is absent from memo", func(t *testing.T) {
		tx := &fakeCancelAuditTx{tableExists: true}
		memo := []byte(`{"audit": true, "tenant_id": "tenant-7"}`)
		if err := recordCancelAuditEvent(context.Background(), tx, "billing", "job_789", "invoice_sync", memo, nil, ""); err != nil {
			t.Fatalf("recordCancelAuditEvent: %v", err)
		}
		if len(tx.execs) != 1 {
			t.Fatalf("expected 1 insert, got %d", len(tx.execs))
		}
		if tx.execs[0].args[2] != "cli" {
			t.Fatalf("actor_id = %v, want cli fallback", tx.execs[0].args[2])
		}
		if tx.execs[0].args[4] != "billing.invoice_sync" {
			t.Fatalf("action = %v, want billing.invoice_sync", tx.execs[0].args[4])
		}
	})
}

func openLiveTestStore(t *testing.T, service string) *Store {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv("SCENERY_TEST_DATABASE_URL"))
	if raw == "" {
		t.Skip("SCENERY_TEST_DATABASE_URL is not set; skipping live Postgres durable store test")
	}
	testURL, cleanup := createLiveTestDatabase(t, raw)
	t.Cleanup(cleanup)
	s, err := Open(context.Background(), service, testURL, Options{})
	if err != nil {
		t.Fatalf("open live durable store: %v", err)
	}
	return s
}

func createLiveTestDatabase(t *testing.T, raw string) (string, func()) {
	t.Helper()
	adminURL, err := adminDatabaseURL(raw)
	if err != nil {
		t.Fatalf("parse SCENERY_TEST_DATABASE_URL: %v", err)
	}
	admin, err := postgresdb.Open(context.Background(), adminURL)
	if err != nil {
		if errors.Is(err, postgresdb.ErrUnsupportedVersion) {
			t.Fatalf("SCENERY_TEST_DATABASE_URL points to an unsupported PostgreSQL version: %v", err)
		}
		t.Skipf("SCENERY_TEST_DATABASE_URL is not reachable for live Postgres tests: %v", err)
	}
	name := "scenery_durable_test_" + randomHex(t, 8)
	if _, err := admin.ExecContext(context.Background(), `CREATE DATABASE `+name); err != nil {
		_ = admin.Close()
		t.Skipf("SCENERY_TEST_DATABASE_URL cannot create per-test database: %v", err)
	}
	u, _ := url.Parse(raw)
	u.Path = "/" + name
	testURL := u.String()
	return testURL, func() {
		db, _ := sql.Open(postgresdb.DriverName, adminURL)
		if db != nil {
			_, _ = db.ExecContext(context.Background(), `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, name)
			_, _ = db.ExecContext(context.Background(), `DROP DATABASE IF EXISTS `+name)
			_ = db.Close()
		}
		_ = admin.Close()
	}
}

func adminDatabaseURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	u.Path = "/postgres"
	return u.String(), nil
}

func randomHex(t *testing.T, n int) string {
	t.Helper()
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(buf)
}

func tableNames(t *testing.T, db *sql.DB) map[string]bool {
	t.Helper()
	rows, err := db.Query(`
SELECT table_name
FROM information_schema.tables
WHERE table_schema = 'scenery'
`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		out[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func rowCount(t *testing.T, db *sql.DB, table, service string) int {
	t.Helper()
	var count int
	if err := db.QueryRow(fmt.Sprintf("SELECT count(*) FROM %s WHERE service = $1", table), service).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func assertJobState(t *testing.T, s *Store, jobID, want string) {
	t.Helper()
	var got string
	if err := s.DB().QueryRow(`SELECT state FROM scenery.durable_jobs WHERE service = $1 AND id = $2`, s.Service, jobID).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("job %s state = %q, want %q", jobID, got, want)
	}
}

func leaseRemainingMS(t *testing.T, s *Store, jobID string) int {
	t.Helper()
	var remaining float64
	if err := s.DB().QueryRow(`SELECT EXTRACT(EPOCH FROM (lease_until - now())) * 1000 FROM scenery.durable_jobs WHERE service = $1 AND id = $2`, s.Service, jobID).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	return int(remaining)
}

func waitLeaseReady(t *testing.T, s *Store, leaseID, taskName string) LeasedJob {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		job, ok, err := s.LeaseReadyJob(ctx, "worker-1", leaseID, taskName)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			return job
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out waiting for lease")
	return LeasedJob{}
}
