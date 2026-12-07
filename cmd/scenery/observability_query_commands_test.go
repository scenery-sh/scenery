package main

import (
	"context"
	"strings"
	"testing"
	"time"

	localagent "scenery.sh/internal/agent"
	appcfg "scenery.sh/internal/app"
)

func TestParseLogsQueryArgsClampsLimit(t *testing.T) {
	t.Parallel()

	opts, err := parseLogsQueryArgs([]string{"--query", "*", "--limit", "1000000"})
	if err != nil {
		t.Fatalf("parseLogsQueryArgs: %v", err)
	}
	if opts.Limit != logsQueryLimitMax || len(opts.Warnings) != 1 || !strings.Contains(opts.Warnings[0], "clamped") {
		t.Fatalf("limit clamp = %d warnings=%+v", opts.Limit, opts.Warnings)
	}
}
func TestResolveQueryScopeRequiresExplicitSessionToExist(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeTestAppFile(t, root, ".scenery.json", `{"name":"obsapp","id":"obs-id"}`)

	agentServer, err := localagent.NewServer(localagent.RunOptions{Home: t.TempDir(), RouterAddr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- agentServer.Run(ctx) }()
	defer stopObservabilityQueryTestAgent(t, cancel, done)

	client := localagent.NewClient(agentServer.Paths().SocketPath)
	if err := waitForAgentCommandPing(ctx, client); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Register(ctx, localagent.RegisterRequest{
		BaseAppID: "obs-id",
		AppRoot:   root,
		SessionID: "session-a",
		Branch:    "feature/a",
	}); err != nil {
		t.Fatal(err)
	}
	_, cfg, err := appcfg.DiscoverRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := resolveQueryScopeForAppWithClient(ctx, client, root, cfg, "session-a")
	if err != nil {
		t.Fatalf("resolve existing session: %v", err)
	}
	if scope.SessionID != "session-a" || scope.Branch != "feature/a" {
		t.Fatalf("scope = %+v", scope)
	}
	if _, err := resolveQueryScopeForAppWithClient(ctx, client, root, cfg, "typo-session"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("resolve missing session error = %v", err)
	}
}

func stopObservabilityQueryTestAgent(t *testing.T, cancel context.CancelFunc, done <-chan error) {
	t.Helper()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("agent server shutdown: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for agent server shutdown")
	}
}
