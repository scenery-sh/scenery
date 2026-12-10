package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"scenery.sh/internal/harnessreport"
)

func TestRunArchivesPreserveEvidenceAcrossLaterPublication(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	var first []byte
	for _, id := range []string{"first", "second"} {
		revision := "sha256:" + strings.Repeat("a", 64)
		if id == "second" {
			revision = "sha256:" + strings.Repeat("b", 64)
		}
		run := &harnessreport.ValidationRun{ID: id, InputRevision: revision, FinalInputRevision: revision, InputsStable: true, ArchivePath: ".scenery/harness/runs/" + id}
		resp := harnessSelfResponse{PayloadIdentity: newCLIPayloadIdentity("scenery.harness.self"), Run: run, OK: true, Repo: harnessSelfRepo{Root: root}, Steps: []harnessStep{}, Artifacts: []harnessArtifact{}}
		contextPack := harnessAgentContext{Run: run}
		if err := publishHarnessRun(root, resp, contextPack); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"self.json", "summary.json", "agent-context.json", "agent-context-summary.json"} {
			data, err := os.ReadFile(filepath.Join(root, run.ArchivePath, name))
			if err != nil {
				t.Fatal(err)
			}
			var value struct {
				Run harnessreport.ValidationRun `json:"run"`
			}
			if err := json.Unmarshal(data, &value); err != nil {
				t.Fatal(err)
			}
			if value.Run != *run {
				t.Fatalf("%s changed run identity: %+v", name, value.Run)
			}
			if id == "first" && name == "self.json" {
				first = data
			}
		}
		if err := publishHarnessRun(root, resp, contextPack); err == nil {
			t.Fatal("published archive was replaced")
		}
	}
	data, err := os.ReadFile(filepath.Join(root, ".scenery/harness/runs/first/self.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != string(first) {
		t.Fatal("first evidence changed")
	}
	latest, err := os.ReadFile(filepath.Join(root, ".scenery/harness/self-latest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var value harnessSelfResponse
	if err := json.Unmarshal(latest, &value); err != nil {
		t.Fatal(err)
	}
	if value.Run.ID != "second" {
		t.Fatalf("latest = %+v", value.Run)
	}
}

func TestRunPublicationRejectsMismatchedContext(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	run := &harnessreport.ValidationRun{ID: "run", ArchivePath: ".scenery/harness/runs/run"}
	if err := publishHarnessRun(root, harnessSelfResponse{Run: run}, harnessAgentContext{}); err == nil {
		t.Fatal("accepted unrelated context")
	}
	if _, err := os.Stat(filepath.Join(root, run.ArchivePath)); !os.IsNotExist(err) {
		t.Fatal("published invalid archive")
	}
}

func TestInputRevisionBindsContentsModesDeletionAndInventory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeTestAppFile(t, root, "source.go", "original")
	digest := func(paths ...string) string {
		t.Helper()
		value, err := hashHarnessInputs(root, paths)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	original := digest("source.go", "missing")
	if original != digest("missing", "source.go", "source.go") {
		t.Fatal("inventory order changed digest")
	}
	writeTestAppFile(t, root, "source.go", "modified")
	if original == digest("source.go", "missing") {
		t.Fatal("content change hidden")
	}
	writeTestAppFile(t, root, "source.go", "original")
	if original != digest("source.go", "missing") {
		t.Fatal("unchanged bytes not reusable")
	}
	if err := os.Chmod(filepath.Join(root, "source.go"), 0o755); err != nil {
		t.Fatal(err)
	}
	if original == digest("source.go", "missing") {
		t.Fatal("mode change hidden")
	}
	if err := os.Remove(filepath.Join(root, "source.go")); err != nil {
		t.Fatal(err)
	}
	if original == digest("source.go", "missing") {
		t.Fatal("deletion hidden")
	}
	if digest("missing") == digest("another") {
		t.Fatal("inventory change hidden")
	}
	if _, err := hashHarnessInputs(root, []string{"../escape"}); err == nil {
		t.Fatal("accepted outside path")
	}
}

func TestRunArchiveRetentionKeepsNewestReferencedAndForeignEntries(t *testing.T) {
	t.Parallel()
	runs := t.TempDir()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var ids []string
	for i := range 25 {
		id := start.Add(time.Duration(i) * time.Minute).Format(harnessRunIDLayout)
		ids = append(ids, id)
		if err := os.Mkdir(filepath.Join(runs, id), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"first", ".pending-1", "2026-not-a-run"} {
		if err := os.Mkdir(filepath.Join(runs, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(runs, ids[0]+".json"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	baseline, newest := ids[1], ids[24]
	if err := pruneHarnessRuns(runs, 3, map[string]bool{newest: true, baseline: true}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(runs)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	want := []string{".pending-1", "2026-not-a-run", ids[0] + ".json", baseline, ids[22], ids[23], newest, "first"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("retained = %v, want %v", names, want)
	}
}

// Twenty newer cached or quick runs never evict the newest qualified fresh
// timing baseline or the runs test-timing-latest.json names; an older
// qualified baseline is still pruned.
func TestRunArchiveRetentionKeepsFreshTimingBaselineAndLatestTimingRuns(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	runs := filepath.Join(root, "runs")
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	timing := func(lane string) harnessSelfResponse {
		report := &harnessTestTimingReport{PayloadIdentity: newCLIPayloadIdentity(harnessTestTimingKind)}
		report.Discovery.Complete = true
		report.Budgets.Lane = lane
		return harnessSelfResponse{OK: true, Run: &harnessreport.ValidationRun{InputsStable: true}, TestTiming: report}
	}
	var ids []string
	for i := range 25 {
		id := start.Add(time.Duration(i) * time.Minute).Format(harnessRunIDLayout)
		ids = append(ids, id)
		lane := "quick"
		if i <= 1 {
			lane = "fresh"
		}
		if err := writeHarnessJSONFile(filepath.Join(runs, id, "self.json"), timing(lane)); err != nil {
			t.Fatal(err)
		}
	}
	latest := harnessTestTimingReport{RunID: ids[2], BaselineRun: ids[3]}
	if err := writeHarnessJSONFile(filepath.Join(root, "test-timing-latest.json"), latest); err != nil {
		t.Fatal(err)
	}
	if err := pruneHarnessRuns(runs, harnessRunRetention, map[string]bool{}); err != nil {
		t.Fatal(err)
	}
	for i, want := range map[int]bool{0: false, 1: true, 2: true, 3: true, 4: false, 5: true, 24: true} {
		_, err := os.Stat(filepath.Join(runs, ids[i]))
		if got := err == nil; got != want {
			t.Fatalf("run %d retained = %v, want %v", i, got, want)
		}
	}
}
