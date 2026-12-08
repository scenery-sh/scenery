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
