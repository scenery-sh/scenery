package main

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
)

func TestFollowAlreadyRunningDevSessionDetachesOnInterrupt(t *testing.T) {
	oldLogs := runSceneryLogsFunc
	t.Cleanup(func() { runSceneryLogsFunc = oldLogs })
	ctx, cancel := context.WithCancel(context.Background())
	var gotArgs []string
	runSceneryLogsFunc = func(ctx context.Context, stdout io.Writer, args []string) error {
		gotArgs = args
		cancel()
		<-ctx.Done()
		return ctx.Err()
	}

	var out bytes.Buffer
	console := newRunConsole(&out, &bytes.Buffer{}, false, false, "demo", "/tmp/app")
	if err := followAlreadyRunningDevSession(ctx, console, "/tmp/app"); err != nil {
		t.Fatalf("followAlreadyRunningDevSession = %v, want nil on interrupt", err)
	}
	want := []string{"--follow", "--app-root", "/tmp/app"}
	if strings.Join(gotArgs, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("follow args = %#v, want %#v", gotArgs, want)
	}
	if !strings.Contains(out.String(), "Ctrl+C detaches without stopping it") {
		t.Fatalf("output missing detach hint:\n%s", out.String())
	}
}

func TestFollowAlreadyRunningDevSessionOwnerExitInProcess(t *testing.T) {
	t.Parallel()

	runLogs := func(ctx context.Context, stdout io.Writer, args []string) error {
		<-ctx.Done()
		return ctx.Err()
	}
	ownerGone := func(context.Context, string) bool { return true }

	var out bytes.Buffer
	console := newRunConsole(&out, &bytes.Buffer{}, false, false, "demo", "/tmp/app")
	if err := followAlreadyRunningDevSessionWith(context.Background(), console, "/tmp/app", runLogs, ownerGone); err != nil {
		t.Fatalf("followAlreadyRunningDevSessionWith = %v, want nil after owner exit", err)
	}
	if !strings.Contains(out.String(), "The running dev runtime stopped") {
		t.Fatalf("output missing runtime-stopped notice:\n%s", out.String())
	}
}
