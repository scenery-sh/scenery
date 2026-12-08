// Package contractproof implements automatic proofs derived from Scenery
// contracts: rolling-upgrade safety checks against a baseline revision and
// live contract fuzzing over isolated database branches.
package contractproof

import (
	"sort"

	"scenery.sh/internal/graph"
)

const (
	DiagnosticDurablePayload  = "SCN6401"
	DiagnosticOpenAPIBreaking = "SCN6402"
	DiagnosticSQLMigration    = "SCN6403"
	DiagnosticFuzzAuthLeak    = "SCN6410"
	DiagnosticFuzzIdempotency = "SCN6411"
)

// Finding describes one safety violation or risk detected by a contract proof.
type Finding struct {
	Category   string         `json:"category"` // "durable", "openapi", "sql_migration", "fuzz_auth", "fuzz_idempotency"
	Rule       string         `json:"rule"`
	Code       string         `json:"code"`
	Severity   string         `json:"severity"` // "error" or "warning"
	Subject    string         `json:"subject"`
	Message    string         `json:"message"`
	Suggestion string         `json:"suggestion,omitempty"`
	Details    map[string]any `json:"details,omitempty"`
}

// Diagnostic converts a Finding into a canonical graph.Diagnostic.
func (f Finding) Diagnostic() graph.Diagnostic {
	d := graph.Diagnostic{
		Code:     f.Code,
		Severity: f.Severity,
		Message:  f.Message,
		Address:  f.Subject,
		Details:  f.Details,
	}
	if f.Suggestion != "" {
		d.Suggestions = []string{f.Suggestion}
	}
	return d
}

// MigrationFile captures one SQL migration belonging to a service schema.
type MigrationFile struct {
	Service  string
	Schema   string
	Revision int
	Path     string
	Checksum string
	SQL      string
}

// RollingUpgradeSnapshot holds the compiled contract and SQL migrations for one revision.
type RollingUpgradeSnapshot struct {
	Ref                string
	Commit             string
	Manifest           *graph.Manifest
	FrameworkResources []graph.Resource
	HTTPRevisions      map[string]string
	OpenAPIRevisions   map[string]string
	Migrations         []MigrationFile
}

// RollingUpgradeSummary counts what was checked and how many findings were raised.
type RollingUpgradeSummary struct {
	DurableExecutionsChecked int `json:"durable_executions_checked"`
	OpenAPIGatewaysChecked   int `json:"openapi_gateways_checked"`
	OpenAPIOperationsChecked int `json:"openapi_operations_checked"`
	SQLMigrationsChecked     int `json:"sql_migrations_checked"`
	Errors                   int `json:"errors"`
	Warnings                 int `json:"warnings"`
}

// RollingUpgradeReport is the deterministic output of rolling-upgrade verification.
type RollingUpgradeReport struct {
	OK               bool                  `json:"ok"`
	BaselineRef      string                `json:"baseline_ref"`
	BaselineCommit   string                `json:"baseline_commit,omitempty"`
	BaselineRevision string                `json:"baseline_contract_revision,omitempty"`
	CurrentRevision  string                `json:"current_contract_revision,omitempty"`
	Skipped          bool                  `json:"skipped,omitempty"`
	SkipReason       string                `json:"skip_reason,omitempty"`
	Summary          RollingUpgradeSummary `json:"summary"`
	Findings         []Finding             `json:"findings"`
}

// Diagnostics returns every finding as a graph.Diagnostic.
func (r RollingUpgradeReport) Diagnostics() []graph.Diagnostic {
	out := make([]graph.Diagnostic, 0, len(r.Findings))
	for _, f := range r.Findings {
		out = append(out, f.Diagnostic())
	}
	return out
}

// AuthProbeResult records the result of probing one non-public HTTP binding.
type AuthProbeResult struct {
	Binding    string `json:"binding"`
	Method     string `json:"method"`
	Path       string `json:"path"`
	Access     string `json:"access"` // "auth" or "private"
	Probe      string `json:"probe"`  // "unauthenticated", "forged_bearer", "cross_tenant", "stateful_idor", "livehub_job_isolation", "livehub_event_isolation"
	HTTPStatus int    `json:"http_status"`
	OK         bool   `json:"ok"`
	BranchName string `json:"branch_name,omitempty"`
	BranchMS   int64  `json:"branch_ms,omitempty"`
	DurationMS int64  `json:"duration_ms"`
	Detail     string `json:"detail,omitempty"`
}

// IdempotencyProbeResult records the result of concurrent duplicate calls on one keyed-idempotent operation.
type IdempotencyProbeResult struct {
	Operation        string         `json:"operation"`
	Binding          string         `json:"binding"`
	Method           string         `json:"method"`
	Path             string         `json:"path"`
	Delivery         string         `json:"delivery"` // "call", "enqueue", "wait"
	Concurrency      int            `json:"concurrency"`
	HTTPStatuses     []int          `json:"http_statuses"`
	ResponsesMatch   bool           `json:"responses_match"`
	ReplayMatch      bool           `json:"replay_match"`
	DBStateMatch     bool           `json:"db_state_match"`
	ParallelBranch   string         `json:"parallel_branch,omitempty"`
	ParallelBranchMS int64          `json:"parallel_branch_ms,omitempty"`
	SingleBranch     string         `json:"single_branch,omitempty"`
	SingleBranchMS   int64          `json:"single_branch_ms,omitempty"`
	ParallelRowCount map[string]int `json:"parallel_row_counts,omitempty"`
	SingleRowCount   map[string]int `json:"single_row_counts,omitempty"`
	OK               bool           `json:"ok"`
	DurationMS       int64          `json:"duration_ms"`
	Detail           string         `json:"detail,omitempty"`
}

// FuzzSummary summarizes automatic contract fuzzing coverage and results.
type FuzzSummary struct {
	NonPublicBindingsTested int   `json:"non_public_bindings_tested"`
	AuthProbesExecuted      int   `json:"auth_probes_executed"`
	IdempotentOpsTested     int   `json:"idempotent_ops_tested"`
	DatabaseBranchesCreated int   `json:"database_branches_created"`
	MaxDatabaseBranchMS     int64 `json:"max_database_branch_ms"`
	Errors                  int   `json:"errors"`
	Warnings                int   `json:"warnings"`
}

// FuzzReport is the output of automatic contract fuzzing over isolated DB branches.
type FuzzReport struct {
	OK                bool                     `json:"ok"`
	DurationMS        int64                    `json:"duration_ms"`
	Concurrency       int                      `json:"concurrency"`
	Skipped           bool                     `json:"skipped,omitempty"`
	SkipReason        string                   `json:"skip_reason,omitempty"`
	Summary           FuzzSummary              `json:"summary"`
	AuthProbes        []AuthProbeResult        `json:"auth_probes"`
	IdempotencyProbes []IdempotencyProbeResult `json:"idempotency_probes"`
	Findings          []Finding                `json:"findings"`
}

// Diagnostics returns every fuzz finding as a graph.Diagnostic.
func (r FuzzReport) Diagnostics() []graph.Diagnostic {
	out := make([]graph.Diagnostic, 0, len(r.Findings))
	for _, f := range r.Findings {
		out = append(out, f.Diagnostic())
	}
	return out
}

func sortFindings(findings []Finding) {
	sort.SliceStable(findings, func(i, j int) bool {
		if findings[i].Severity != findings[j].Severity {
			return findings[i].Severity == "error"
		}
		if findings[i].Category != findings[j].Category {
			return findings[i].Category < findings[j].Category
		}
		if findings[i].Subject != findings[j].Subject {
			return findings[i].Subject < findings[j].Subject
		}
		if findings[i].Rule != findings[j].Rule {
			return findings[i].Rule < findings[j].Rule
		}
		return findings[i].Message < findings[j].Message
	})
}
