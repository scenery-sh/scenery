package contractproof

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

const fuzzTestAppSCN = `
application "fuzzapp" {}

http_gateway "api" {
  exposure        = "internet"
  base_path       = "/v1"
  cors            = std.cors.none
  trusted_proxies = std.trusted_proxies.none
  forwarded       = std.forwarded_headers.reject
}

authentication "session" {
  provider = std.provider.standard_auth
  scheme   = "session"
}

authorization "tenant_member" {
  principal = std.type.authenticated_principal
  strategy  = "deny_unless_allowed"
  rule "signed_in" { allow = principal.uid != "" }
}

module "billing" {
  source = "./billing"
  inputs = {
    gateway = http_gateway.api
    auth    = authentication.session
    authz   = authorization.tenant_member
  }
}
`

const fuzzTestBillingSCN = `
package "billing" {
  go_contract {
    import_path = "example.test/fuzzapp/billing"
  }
}

input "gateway" {
  type = resource_ref("http_gateway")
}

input "auth" {
  type = resource_ref("authentication")
}

input "authz" {
  type = resource_ref("authorization")
}

service "billing" {
  runtime = "go"
  implementation { constructor = "NewService" }
}

record "create_invoice_input" {
  field "tenant_id" { type = string }
  field "idempotency_key" { type = string }
  field "amount" {
    type    = int64
    minimum = 10
  }
}

record "create_invoice_result" {
  field "invoice_id" { type = string }
}

operation "create_invoice" {
  service = service.billing
  input   = record.create_invoice_input
  idempotency {
    mode = "keyed"
    key  = [input.tenant_id, input.idempotency_key]
  }
  handler { method = "CreateInvoice" }
  result "created" { type = record.create_invoice_result }
}

execution "create_invoice_direct" {
  operation = operation.create_invoice
  mode      = "direct"
  timeout   = "10s"
}

binding "create_invoice_http" {
  gateway        = var.gateway
  operation      = operation.create_invoice
  execution      = execution.create_invoice_direct
  protocol       = "http"
  delivery       = "call"
  authentication = var.auth
  authorization  = var.authz
  pipeline       = std.pipeline.empty

  http {
    method        = "POST"
    path          = "/tenants/{tenant_id}/invoices"
    tenant_param  = "tenant_id"
    codec_profile = std.codec.http_json_v1

    path_parameter "tenant_id" {
      to = operation.create_invoice.input.tenant_id
    }
    body {
      codec  = "json"
      to     = operation.create_invoice.input
      except = [operation.create_invoice.input.tenant_id]
    }
    response "created" {
      when   = result.created
      status = 200
      body {
        codec = "json"
        from  = result.created
      }
    }
  }
}
`

type fakeFuzzEnv struct {
	mu           sync.Mutex
	branchSeq    int
	handlerBuild func(branchID string) (http.Handler, func() map[string]int)
}

type fakeFuzzBranch struct {
	name     string
	server   *httptest.Server
	snapshot func() map[string]int
}

func (b *fakeFuzzBranch) BaseURL() string    { return b.server.URL }
func (b *fakeFuzzBranch) BranchName() string { return b.name }
func (b *fakeFuzzBranch) BranchMS() int64    { return 7 }
func (b *fakeFuzzBranch) Close() error       { b.server.Close(); return nil }
func (b *fakeFuzzBranch) SnapshotState(_ context.Context) (map[string]int, error) {
	return b.snapshot(), nil
}

func (e *fakeFuzzEnv) AcquireBranch(_ context.Context, label string) (FuzzBranch, error) {
	e.mu.Lock()
	e.branchSeq++
	name := fmt.Sprintf("branch_%s_%d", label, e.branchSeq)
	e.mu.Unlock()
	h, snap := e.handlerBuild(name)
	return &fakeFuzzBranch{
		name:     name,
		server:   httptest.NewServer(h),
		snapshot: snap,
	}, nil
}

func (e *fakeFuzzEnv) MintToken(_ context.Context, _ string, userID, tenantID string) (string, bool, error) {
	return "Bearer tok:" + userID + ":" + tenantID, true, nil
}

func TestRunContractFuzzPassesSecureIdempotentService(t *testing.T) {
	t.Parallel()
	snap := compileSCNFixture(t, map[string]string{
		"app.scn":             fuzzTestAppSCN,
		"billing/package.scn": fuzzTestBillingSCN,
	})

	env := &fakeFuzzEnv{
		handlerBuild: func(_ string) (http.Handler, func() map[string]int) {
			var mu sync.Mutex
			stored := map[string]string{}
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth := r.Header.Get("Authorization")
				if !strings.HasPrefix(auth, "Bearer tok:") {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				parts := strings.Split(strings.TrimPrefix(auth, "Bearer tok:"), ":")
				callerTenant := parts[len(parts)-1]
				// Path is /v1/tenants/{tenant_id}/invoices
				segs := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
				if len(segs) != 4 || segs[2] != callerTenant {
					http.Error(w, "forbidden", http.StatusForbidden)
					return
				}
				var req struct {
					IdempotencyKey string `json:"idempotency_key"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				key := callerTenant + ":" + req.IdempotencyKey
				mu.Lock()
				id, ok := stored[key]
				if !ok {
					id = "inv-" + req.IdempotencyKey
					stored[key] = id
				}
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]string{"invoice_id": id})
			})
			return handler, func() map[string]int {
				mu.Lock()
				defer mu.Unlock()
				return map[string]int{"billing.invoices": len(stored)}
			}
		},
	}

	report, err := RunContractFuzz(context.Background(), snap.Manifest, env, FuzzOptions{Concurrency: 6})
	if err != nil {
		t.Fatalf("RunContractFuzz: %v", err)
	}
	if !report.OK {
		t.Fatalf("expected secure idempotent service to pass fuzzing, got findings: %+v", report.Findings)
	}
	if report.Summary.NonPublicBindingsTested != 1 || report.Summary.AuthProbesExecuted != 3 {
		t.Fatalf("unexpected auth summary: %+v", report.Summary)
	}
	if report.Summary.IdempotentOpsTested != 1 || report.Summary.DatabaseBranchesCreated != 3 {
		t.Fatalf("unexpected idempotency/branch summary: %+v", report.Summary)
	}
}

func TestRunContractFuzzCatchesCrossTenantLeakAndRaceDuplicateInserts(t *testing.T) {
	t.Parallel()
	snap := compileSCNFixture(t, map[string]string{
		"app.scn":             fuzzTestAppSCN,
		"billing/package.scn": fuzzTestBillingSCN,
	})

	env := &fakeFuzzEnv{
		handlerBuild: func(_ string) (http.Handler, func() map[string]int) {
			var rows atomic.Int64
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth := r.Header.Get("Authorization")
				if !strings.HasPrefix(auth, "Bearer tok:") {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				// BUG 1: does NOT check caller tenant against path tenant_id (cross-tenant leak!)
				// BUG 2: does NOT deduplicate by idempotency_key (inserts a new row per concurrent call!)
				n := rows.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]string{"invoice_id": fmt.Sprintf("inv-%d", n)})
			})
			return handler, func() map[string]int {
				return map[string]int{"billing.invoices": int(rows.Load())}
			}
		},
	}

	report, err := RunContractFuzz(context.Background(), snap.Manifest, env, FuzzOptions{Concurrency: 4})
	if err != nil {
		t.Fatalf("RunContractFuzz: %v", err)
	}
	if report.OK {
		t.Fatalf("expected buggy service to fail fuzzing")
	}
	rules := map[string]bool{}
	for _, f := range report.Findings {
		rules[f.Rule] = true
	}
	for _, want := range []string{"auth_cross_tenant_bypass", "idempotency_response_divergence", "idempotency_db_state_divergence"} {
		if !rules[want] {
			t.Errorf("missing expected rule %q in findings: %+v", want, report.Findings)
		}
	}
}

const idorTestNotesSCN = `
package "notes" {
  go_contract {
    import_path = "example.test/fuzzapp/notes"
  }
}

input "gateway" { type = resource_ref("http_gateway") }
input "auth" { type = resource_ref("authentication") }
input "authz" { type = resource_ref("authorization") }

service "notes" {
  runtime = "go"
  implementation { constructor = "NewService" }
}

record "create_note_input" {
  field "title" { type = string }
}

record "note_record" {
  field "id" { type = string }
  field "title" { type = string }
  field "execution_id" {
    type = optional(string)
  }
}

record "note_id_input" {
  field "id" { type = string }
}

event "note_created" {
  payload = record.note_record
}

operation "create_note" {
  service = service.notes
  input   = record.create_note_input
  handler { method = "CreateNote" }
  result "created" { type = record.note_record }
}

operation "get_note" {
  service = service.notes
  input   = record.note_id_input
  handler { method = "GetNote" }
  result "ok" { type = record.note_record }
}

operation "delete_note" {
  service = service.notes
  input   = record.note_id_input
  handler { method = "DeleteNote" }
  result "ok" { type = std.type.unit }
}

execution "create_note_direct" {
  operation = operation.create_note
  mode      = "direct"
  timeout   = "10s"
}

execution "get_note_direct" {
  operation = operation.get_note
  mode      = "direct"
  timeout   = "10s"
}

execution "delete_note_direct" {
  operation = operation.delete_note
  mode      = "direct"
  timeout   = "10s"
}

binding "create_note_http" {
  gateway        = var.gateway
  operation      = operation.create_note
  execution      = execution.create_note_direct
  protocol       = "http"
  delivery       = "call"
  authentication = var.auth
  authorization  = var.authz
  pipeline       = std.pipeline.empty

  http {
    method        = "POST"
    path          = "/notes"
    codec_profile = std.codec.http_json_v1
    body {
      codec = "json"
      to    = operation.create_note.input
    }
    response "created" {
      when   = result.created
      status = 201
      body {
        codec = "json"
        from  = result.created
      }
    }
  }
}

binding "get_note_http" {
  gateway        = var.gateway
  operation      = operation.get_note
  execution      = execution.get_note_direct
  protocol       = "http"
  delivery       = "call"
  authentication = var.auth
  authorization  = var.authz
  pipeline       = std.pipeline.empty

  http {
    method        = "GET"
    path          = "/notes/{id}"
    codec_profile = std.codec.http_json_v1
    path_parameter "id" {
      to = operation.get_note.input.id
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

binding "delete_note_http" {
  gateway        = var.gateway
  operation      = operation.delete_note
  execution      = execution.delete_note_direct
  protocol       = "http"
  delivery       = "call"
  authentication = var.auth
  authorization  = var.authz
  pipeline       = std.pipeline.empty

  http {
    method        = "DELETE"
    path          = "/notes/{id}"
    codec_profile = std.codec.http_json_v1
    path_parameter "id" {
      to = operation.delete_note.input.id
    }
    response "ok" {
      when   = result.ok
      status = 204
    }
  }
}
`

const idorTestAppSCN = `
application "notesapp" {}

http_gateway "api" {
  exposure        = "internet"
  base_path       = "/v1"
  cors            = std.cors.none
  trusted_proxies = std.trusted_proxies.none
  forwarded       = std.forwarded_headers.reject
}

authentication "session" {
  provider = std.provider.standard_auth
  scheme   = "session"
}

authorization "tenant_member" {
  principal = std.type.authenticated_principal
  strategy  = "deny_unless_allowed"
  rule "signed_in" { allow = principal.uid != "" }
}

module "notes" {
  source = "./notes"
  inputs = {
    gateway = http_gateway.api
    auth    = authentication.session
    authz   = authorization.tenant_member
  }
}
`

func newNotesIDOREnv(enforceTenantIsolation bool) *fakeFuzzEnv {
	return &fakeFuzzEnv{
		handlerBuild: func(_ string) (http.Handler, func() map[string]int) {
			type noteEntry struct {
				id       string
				tenantID string
				title    string
				execID   string
			}
			var mu sync.Mutex
			seq := 0
			notes := map[string]noteEntry{}
			jobs := map[string]string{} // execID -> ownerTenant
			eventsCh := make(chan string, 16)

			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth := r.Header.Get("Authorization")
				if !strings.HasPrefix(auth, "Bearer tok:") {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				parts := strings.Split(strings.TrimPrefix(auth, "Bearer tok:"), ":")
				callerTenant := parts[len(parts)-1]

				// LiveHub job SSE endpoint (mounted at host root /_live/jobs/{id}).
				if strings.HasPrefix(r.URL.Path, "/_live/jobs/") {
					execID := strings.TrimPrefix(r.URL.Path, "/_live/jobs/")
					mu.Lock()
					owner, ok := jobs[execID]
					mu.Unlock()
					if !ok || (enforceTenantIsolation && owner != callerTenant) {
						http.Error(w, "not found", http.StatusNotFound)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					return
				}

				// LiveHub events SSE endpoint (mounted at host root /_live/events).
				if r.URL.Path == "/_live/events" {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					flusher, _ := w.(http.Flusher)
					if flusher != nil {
						flusher.Flush()
					}
					for {
						select {
						case <-r.Context().Done():
							return
						case payload := <-eventsCh:
							if enforceTenantIsolation && !strings.Contains(payload, callerTenant) {
								continue
							}
							_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
							if flusher != nil {
								flusher.Flush()
							}
						}
					}
				}

				// POST /v1/notes
				if r.Method == http.MethodPost && r.URL.Path == "/v1/notes" {
					var req struct {
						Title string `json:"title"`
					}
					_ = json.NewDecoder(r.Body).Decode(&req)
					mu.Lock()
					seq++
					id := fmt.Sprintf("note-entity-%d", seq)
					execID := fmt.Sprintf("exec-job-%d", seq)
					notes[id] = noteEntry{id: id, tenantID: callerTenant, title: req.Title, execID: execID}
					jobs[execID] = callerTenant
					mu.Unlock()
					select {
					case eventsCh <- fmt.Sprintf(`{"event":"note_created","tenant_id":%q,"id":%q}`, callerTenant, id):
					default:
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(map[string]string{
						"id":           id,
						"title":        req.Title,
						"execution_id": execID,
					})
					return
				}

				// GET / DELETE /v1/notes/{id}
				if strings.HasPrefix(r.URL.Path, "/v1/notes/") {
					id := strings.TrimPrefix(r.URL.Path, "/v1/notes/")
					mu.Lock()
					note, ok := notes[id]
					if ok && enforceTenantIsolation && note.tenantID != callerTenant {
						ok = false
					}
					if ok && r.Method == http.MethodDelete {
						delete(notes, id)
					}
					mu.Unlock()
					if !ok {
						http.Error(w, "not found", http.StatusNotFound)
						return
					}
					if r.Method == http.MethodDelete {
						w.WriteHeader(http.StatusNoContent)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]string{
						"id":    note.id,
						"title": note.title,
					})
					return
				}

				http.NotFound(w, r)
			})
			return handler, func() map[string]int {
				mu.Lock()
				defer mu.Unlock()
				return map[string]int{"notes.notes": len(notes)}
			}
		},
	}
}

func TestRunContractFuzzStatefulIDORAndLiveHubCatchesLeaks(t *testing.T) {
	t.Parallel()
	snap := compileSCNFixture(t, map[string]string{
		"app.scn":           idorTestAppSCN,
		"notes/package.scn": idorTestNotesSCN,
	})

	report, err := RunContractFuzz(context.Background(), snap.Manifest, newNotesIDOREnv(false), FuzzOptions{Concurrency: 2})
	if err != nil {
		t.Fatalf("RunContractFuzz: %v", err)
	}
	if report.OK {
		t.Fatalf("expected leaky IDOR + LiveHub service to fail fuzzing")
	}
	rules := map[string]int{}
	for _, f := range report.Findings {
		rules[f.Rule]++
	}
	if rules["auth_stateful_idor_leak"] < 2 {
		t.Errorf("expected at least 2 auth_stateful_idor_leak findings (GET + DELETE), got %+v", report.Findings)
	}
	if rules["auth_livehub_job_leak"] != 1 {
		t.Errorf("expected 1 auth_livehub_job_leak finding, got %+v", report.Findings)
	}
	if rules["auth_livehub_event_leak"] != 1 {
		t.Errorf("expected 1 auth_livehub_event_leak finding, got %+v", report.Findings)
	}
}

func TestRunContractFuzzStatefulIDORAndLiveHubPassesIsolatedService(t *testing.T) {
	t.Parallel()
	snap := compileSCNFixture(t, map[string]string{
		"app.scn":           idorTestAppSCN,
		"notes/package.scn": idorTestNotesSCN,
	})

	report, err := RunContractFuzz(context.Background(), snap.Manifest, newNotesIDOREnv(true), FuzzOptions{Concurrency: 2})
	if err != nil {
		t.Fatalf("RunContractFuzz: %v", err)
	}
	if !report.OK {
		t.Fatalf("expected tenant-isolated service to pass stateful IDOR + LiveHub fuzzing, got findings: %+v", report.Findings)
	}
	probeTypes := map[string]int{}
	for _, p := range report.AuthProbes {
		probeTypes[p.Probe]++
		if !p.OK {
			t.Errorf("expected passing probe %+v", p)
		}
	}
	if probeTypes["stateful_idor"] != 2 {
		t.Errorf("expected 2 stateful_idor probes, got %+v", probeTypes)
	}
	if probeTypes["livehub_job_isolation"] != 1 {
		t.Errorf("expected 1 livehub_job_isolation probe, got %+v", probeTypes)
	}
	if probeTypes["livehub_event_isolation"] != 1 {
		t.Errorf("expected 1 livehub_event_isolation probe, got %+v", probeTypes)
	}
}
