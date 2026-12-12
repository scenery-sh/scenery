package evolution

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"scenery.sh/internal/workspacetx"
)

func TestApplySourceEditsRefusesConcurrentChangeWithoutWriting(t *testing.T) {
	root := t.TempDir()
	first, second := filepath.Join(root, "a.json"), filepath.Join(root, "b.json")
	for _, path := range []string{first, second} {
		if err := os.WriteFile(path, []byte("before"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	edits := []SourceEdit{
		{Path: "a.json", BeforeDigest: byteDigest([]byte("before")), BeforeExists: true, AfterExists: true, After: []byte("after"), Mode: 0o644},
		{Path: "b.json", BeforeDigest: byteDigest([]byte("before")), BeforeExists: true, AfterExists: true, After: []byte("after"), Mode: 0o644},
	}
	// Someone edits b.json after the plan was computed.
	if err := os.WriteFile(second, []byte("edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := ApplySourceEdits(root, edits, nil)
	if err == nil || !strings.HasPrefix(err.Error(), "revision_conflict:") {
		t.Fatalf("err = %v, want revision_conflict", err)
	}
	for path, want := range map[string]string{first: "before", second: "edited"} {
		if got, _ := os.ReadFile(path); string(got) != want {
			t.Fatalf("%s = %q, want %q", path, got, want)
		}
	}
	// A writer can also change the first target while the later files are
	// being synced. The guard runs at the publication boundary.
	edits[1].BeforeDigest = byteDigest([]byte("edited"))
	err = ApplySourceEdits(root, edits, func() error {
		if _, err := os.Stat(filepath.Join(root, ".scenery", "transactions", "change-apply.json")); err != nil {
			t.Fatal(err)
		}
		return os.WriteFile(first, []byte("late edit"), 0o644)
	})
	if err == nil || !strings.HasPrefix(err.Error(), "revision_conflict:") {
		t.Fatalf("late edit: %v, want revision_conflict", err)
	}
	for path, want := range map[string]string{first: "late edit", second: "edited"} {
		if got, _ := os.ReadFile(path); string(got) != want {
			t.Fatalf("%s = %q, want %q", path, got, want)
		}
	}

	// With fresh digests the same edits apply and release the lock.
	edits[0].BeforeDigest = byteDigest([]byte("late edit"))
	if err := ApplySourceEdits(root, edits, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(second); string(got) != "after" {
		t.Fatalf("b.json = %q", got)
	}
	if _, err := os.Stat(filepath.Join(root, ".scenery", "transactions", "change.lock")); !os.IsNotExist(err) {
		t.Fatalf("transaction lock left behind: %v", err)
	}
}

func TestSourceRollbackPreservesEditsAndRestoresOtherFiles(t *testing.T) {
	root := t.TempDir()
	var edits []SourceEdit
	for _, name := range []string{"a.json", "b.json", "c.json", "d.json"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("original"), 0o644); err != nil {
			t.Fatal(err)
		}
		edits = append(edits, SourceEdit{
			Path: name, BeforeExists: true, BeforeDigest: byteDigest([]byte("original")),
			AfterExists: true, After: []byte("migrated"),
		})
	}
	rollback, _, err := commitPlannedEdits(root, edits)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "b.json"), []byte("editor"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "c.json")); err != nil {
		t.Fatal(err)
	}
	rollback()
	for name, want := range map[string]string{"a.json": "original", "b.json": "editor", "d.json": "original"} {
		if got, err := os.ReadFile(filepath.Join(root, name)); err != nil || string(got) != want {
			t.Fatalf("%s = %q, want %q (%v)", name, got, want, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(root, "c.json")); !os.IsNotExist(err) {
		t.Fatalf("rollback undid an external deletion: %v", err)
	}
	if err := workspacetx.RecoverOrReject(root, workspacetx.NormalRead); err != nil {
		t.Fatalf("workspace remains blocked: %v", err)
	}
}

func TestPublishSourceEditsRollsBackOnlyThePublishedPrefix(t *testing.T) {
	root := t.TempDir()
	dir := t.TempDir()
	var entries []workspacetx.Entry
	for i, name := range []string{"first.json", "second.json", "third.json"} {
		entry := workspacetx.Entry{
			Path: name, BeforeExists: true, AfterExists: true,
			BeforeDigest: byteDigest([]byte("original")), AfterDigest: byteDigest([]byte("migrated")),
			Stage:  filepath.Join(dir, fmt.Sprintf("stage-%d", i)),
			Backup: filepath.Join(dir, fmt.Sprintf("backup-%d", i)),
		}
		before := "original"
		if i > 0 {
			before = "late edit"
		}
		if err := os.WriteFile(filepath.Join(root, name), []byte(before), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(entry.Stage, []byte("migrated"), 0o644); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, entry)
	}
	finalized := false
	_, err := publishSourceEdits(root, entries, func() { finalized = true })
	if err == nil || !strings.Contains(err.Error(), "revision_conflict: second.json") || !finalized {
		t.Fatalf("want conflict publishing second entry and completed rollback, got %v, finalized=%v", err, finalized)
	}
	for name, want := range map[string]string{"first.json": "original", "second.json": "late edit", "third.json": "late edit"} {
		if got, err := os.ReadFile(filepath.Join(root, name)); err != nil || string(got) != want {
			t.Fatalf("%s = %q, want %q (%v)", name, got, want, err)
		}
	}
}
