package telemetryreport

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCheckReportTimesAppEpisodesAndAggregatesDetail(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "telemetry.jsonl")
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	var lines strings.Builder
	add := func(id string, offset time.Duration, durationMS int64, exit int, app, diagnostic string, check map[string]any) {
		record := map[string]any{"invocation_id": id, "at": at.Add(offset), "command": "check", "duration_ms": durationMS, "exit_code": exit, "version": "v1", "mode": "oneshot"}
		if app != "" {
			record["app"] = map[string]string{"id": app, "name": app + "-name"}
		}
		if diagnostic != "" {
			record["diagnostic_code"] = diagnostic
		}
		if check != nil {
			record["check"] = check
		}
		encoded, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		lines.Write(encoded)
		lines.WriteByte('\n')
	}
	detail := func(cache, reason, outcome string, compileMS float64) map[string]any {
		value := map[string]any{"mode": "read_only", "cache": cache, "outcome": outcome, "compilations": 1, "refreshed_files": 0, "phases": []map[string]any{{"name": "compile", "duration_ms": compileMS}}}
		if reason != "" {
			value["cache_miss_reason"] = reason
		}
		return value
	}
	// App a: red at 0s (twice), a usage error in between, green at 60s+2s.
	add("a1", 0, 1000, 1, "a", "", detail("miss", "file_changed", "invalid", 400))
	add("a2", 20*time.Second, 1000, 2, "a", "SCN8001", nil)
	add("a3", 30*time.Second, 1000, 1, "a", "", detail("miss", "file_changed", "invalid", 300))
	verified := detail("miss", "go_target_changed", "valid", 500)
	verified["go_verification"] = map[string]int{"targets": 1, "full_targets": 1, "compared_modules": 44, "changed_modules": 1}
	add("a4", 60*time.Second, 2000, 0, "a", "", verified)
	add("a5", 90*time.Second, 50, 0, "a", "", map[string]any{"mode": "read_only", "cache": "hit", "outcome": "valid", "compilations": 0, "refreshed_files": 0, "phases": []any{}})
	// App b: an older record without detail, then still red at the window end.
	add("b1", 0, 500, 0, "b", "", nil)
	add("b2", 10*time.Second, 500, 1, "b", "", detail("miss", "/secret/path", "invalid", 100))
	// Unattributed failure is counted, not timed.
	add("u1", 0, 500, 1, "", "", nil)
	if err := os.WriteFile(path, []byte(lines.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	report, err := Build(Options{CLITelemetryPath: path, Until: at.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	checks := report.CLI.Checks
	// The corrupt detail of b2 is dropped; the record itself still counts.
	if checks.Records != 8 || checks.Detailed != 4 || checks.Compilations != 3 {
		t.Fatalf("check counts = %+v", checks)
	}
	if g := checks.GoVerification; g.Samples != 1 || g.ComparedModules != 44 || g.ChangedModules != 1 {
		t.Fatalf("module counts = %+v", g)
	}
	if len(checks.CacheMissReasons) != 2 || checks.CacheMissReasons[0] != (Count{Name: "file_changed", Count: 2}) {
		t.Fatalf("miss reasons = %+v", checks.CacheMissReasons)
	}
	if len(checks.Phases) != 1 || checks.Phases[0].Step != "compile" || checks.Phases[0].PercentileSampleCount != 3 || *checks.Phases[0].P50MS != 400 || checks.Phases[0].P95MS != nil {
		t.Fatalf("phases = %+v", checks.Phases)
	}
	green := checks.TimeToGreen
	if green.Definition == "" || green.Recovered != 1 || green.Unresolved != 1 || green.FailedChecks != 3 || green.UnattributedFailures != 1 || green.PercentileSampleCount != 1 || *green.P50MS != 62000 {
		t.Fatalf("time to green = %+v", green)
	}
	if len(green.Apps) != 2 || green.Apps[0].ID != "a" || green.Apps[0].Recovered != 1 || green.Apps[1].ID != "b" || green.Apps[1].Unresolved != 1 || green.Apps[1].P50MS != nil {
		t.Fatalf("time to green apps = %+v", green.Apps)
	}
}
