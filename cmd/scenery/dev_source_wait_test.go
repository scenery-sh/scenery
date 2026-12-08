package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

const testSourceWaitPoll = 2 * time.Millisecond

// sourceWaitSupervisor is a supervisor whose host has not started.
func sourceWaitSupervisor(t *testing.T) *devSupervisor {
	t.Helper()
	root := t.TempDir()
	writeWatchFile(t, root, "app.scn", "app \"source-wait\" {}\n")
	return &devSupervisor{root: root, sourceWaitPoll: testSourceWaitPoll}
}

// Before a host serves, a failed or blocked start ends the wait; the running
// host owns every later answer.
func TestSourceWaitWithoutHostEndsOnFailureBlockAndTimeout(t *testing.T) {
	s := sourceWaitSupervisor(t)
	if timedOut, err := s.waitForSourceSnapshot(context.Background(), 3*testSourceWaitPoll); err != nil || timedOut.Outcome != "timeout" || timedOut.OK {
		t.Fatalf("pending start = %+v, %v", timedOut, err)
	}
	s.lastBuild = &devBuildAttempt{Error: "syntax error"}
	failed, err := s.waitForSourceSnapshot(context.Background(), time.Second)
	if err != nil || failed.Outcome != "failed" || failed.CompileError != "syntax error" {
		t.Fatalf("failed start = %+v, %v", failed, err)
	}
	schemaPath := filepath.Join(repoRootForTest(t), "docs", "schemas", "scenery.dev-runtime.wait.schema.json")
	if diagnostics := validateHarnessJSONSchemaFile(schemaPath, failed); len(diagnostics) != 0 {
		t.Fatalf("failed result does not match its schema: %v", diagnostics)
	}
	s.lastBuild = nil
	s.buildBlock = &devBuildBlock{Reason: buildBlockGeneratedClients, Cause: "client check failed"}
	if blocked, err := s.waitForSourceSnapshot(context.Background(), time.Second); err != nil || blocked.Outcome != "blocked" || blocked.BuildBlock == nil || blocked.BuildBlock.Cause != "client check failed" {
		t.Fatalf("blocked start = %+v, %v", blocked, err)
	}
	if identity, freshness := s.currentServingState(context.Background()); identity != nil || freshness != "blocked" {
		t.Fatalf("serving state = %+v, %q", identity, freshness)
	}
}

func TestSourceWaitIgnoresStaleFailureAndDetectsSupersededEdit(t *testing.T) {
	s := sourceWaitSupervisor(t)
	// A failure recorded for an earlier snapshot digest must NOT fail a wait
	// started on a newer source snapshot.
	s.lastBuild = &devBuildAttempt{
		SourceSnapshotDigest: "sha256:stale-snapshot-digest",
		Error:                "old syntax error",
	}
	timedOut, err := s.waitForSourceSnapshot(context.Background(), 3*testSourceWaitPoll)
	if err != nil || timedOut.Outcome != "timeout" {
		t.Fatalf("stale failure should not resolve newer wait, got %+v, %v", timedOut, err)
	}

	// Editing a source file while waiting must resolve as superseded.
	go func() {
		time.Sleep(2 * testSourceWaitPoll)
		writeWatchFile(t, s.root, "app.scn", "app \"source-wait-edited\" {}\n")
	}()
	superseded, err := s.waitForSourceSnapshot(context.Background(), time.Second)
	if err != nil || superseded.Outcome != "superseded" || superseded.OK || superseded.CurrentSourceSnapshotDigest == "" || superseded.CurrentSourceSnapshotDigest == superseded.TargetSourceSnapshotDigest {
		t.Fatalf("superseded wait = %+v, %v", superseded, err)
	}
}
