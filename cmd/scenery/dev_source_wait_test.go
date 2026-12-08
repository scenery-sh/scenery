package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"scenery.sh/internal/compiler"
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

func TestSourceWaitMatchesCustomImplementationRoot(t *testing.T) {
	root := t.TempDir()
	writeWatchFile(t, root, "app.scn", "application \"custom_impl\" {}\nworkspace {\n implementation_root \"go\" {\n  path = \".\"\n  revision_include = [\"**/*.go\", \"go.mod\", \"custom_assets/**/*.txt\"]\n }\n}\n")
	writeWatchFile(t, root, "go.mod", "module example.test/custom-impl\n")
	writeWatchFile(t, root, "custom_assets/config.txt", "v1\n")

	contract, err := compiler.Compile(root)
	if err != nil || !contract.Valid() {
		t.Fatalf("compile custom implementation_root: err=%v diagnostics=%+v", err, contract.Diagnostics)
	}
	captured, err := scanWatchedFilesReusing(root, fileSnapshot{contract: contract})
	if err != nil || !captured.compilerValid {
		t.Fatalf("scan captured snapshot: %v", err)
	}
	if _, ok := captured.compilerFiles["custom_assets/config.txt"]; !ok {
		t.Fatalf("expected custom_assets/config.txt in compilerFiles, got %v", captured.compilerFiles)
	}

	s := &devSupervisor{root: root, sourceWaitPoll: testSourceWaitPoll}
	s.recordBuildOutcome(captured, errors.New("compile failed inside implementation_root"))

	// Digest must match captured snapshot including implementation_root files.
	failed, err := s.waitForSourceSnapshot(context.Background(), time.Second)
	if err != nil || failed.Outcome != "failed" || failed.OK {
		t.Fatalf("expected failed outcome for matching implementation_root snapshot, got %+v, %v", failed, err)
	}

	// Editing a file tracked only via implementation_root must supersede an
	// active wait.
	s.mu.Lock()
	s.lastBuild = nil
	s.mu.Unlock()
	go func() {
		time.Sleep(2 * testSourceWaitPoll)
		writeWatchFile(t, root, "custom_assets/config.txt", "v2\n")
	}()
	superseded, err := s.waitForSourceSnapshot(context.Background(), time.Second)
	if err != nil || superseded.Outcome != "superseded" || superseded.OK {
		t.Fatalf("expected superseded outcome after implementation_root edit, got %+v, %v", superseded, err)
	}
}

func TestWaitForWorktreeSourceContinuesAcrossStandbyHandoff(t *testing.T) {
	root := t.TempDir()
	writeWatchFile(t, root, "app.scn", "application \"handoff\" {}\n")

	attempts := 0
	var seenTimeouts []time.Duration
	want := newCLIPayloadIdentity(devRuntimeWaitKind)
	got, err := waitForWorktreeSourceWith(context.Background(), root, time.Second, 5*time.Millisecond, func(_ context.Context, remaining time.Duration) (runtimeSourceWait, error) {
		attempts++
		seenTimeouts = append(seenTimeouts, remaining)
		if attempts == 1 {
			return runtimeSourceWait{}, &websocket.CloseError{Code: websocket.CloseServiceRestart, Text: "runtime host starting"}
		}
		return runtimeSourceWait{
			cliPayloadIdentity: want,
			OK:                 true,
			Outcome:            "served",
			SourceFreshness:    "current",
		}, nil
	})
	if err != nil {
		t.Fatalf("expected handoff retry to succeed, got error: %v", err)
	}
	if attempts != 2 || !got.OK || got.Outcome != "served" {
		t.Fatalf("unexpected handoff result: attempts=%d got=%+v", attempts, got)
	}
	if len(seenTimeouts) != 2 || seenTimeouts[1] >= seenTimeouts[0] {
		t.Fatalf("expected remaining timeout budget to shrink across retries, got %v", seenTimeouts)
	}

	// If source changes during the handoff gap, the wait must report superseded
	// for the original snapshot rather than silently returning served.
	attempts = 0
	superseded, err := waitForWorktreeSourceWith(context.Background(), root, time.Second, 5*time.Millisecond, func(_ context.Context, _ time.Duration) (runtimeSourceWait, error) {
		attempts++
		if attempts == 1 {
			writeWatchFile(t, root, "app.scn", "application \"handoff_v2\" {}\n")
			return runtimeSourceWait{}, &websocket.CloseError{Code: websocket.CloseServiceRestart, Text: "runtime host starting"}
		}
		return runtimeSourceWait{
			cliPayloadIdentity: want,
			OK:                 true,
			Outcome:            "served",
			SourceFreshness:    "current",
		}, nil
	})
	if err != nil {
		t.Fatalf("superseded handoff returned error: %v", err)
	}
	if superseded.Outcome != "superseded" || superseded.OK {
		t.Fatalf("expected superseded outcome across handoff edit, got %+v", superseded)
	}

	// Non-handoff errors (e.g. failed_precondition) must fail immediately.
	terminalErr := errors.New("failed_precondition: no running session")
	attempts = 0
	_, err = waitForWorktreeSourceWith(context.Background(), root, time.Second, 5*time.Millisecond, func(_ context.Context, _ time.Duration) (runtimeSourceWait, error) {
		attempts++
		return runtimeSourceWait{}, terminalErr
	})
	if !errors.Is(err, terminalErr) || attempts != 1 {
		t.Fatalf("expected immediate failure without retry, attempts=%d err=%v", attempts, err)
	}
}

func TestWaitForWorktreeSourceRealStandbyListenerHandoff(t *testing.T) {
	root := t.TempDir()
	writeWatchFile(t, root, "app.scn", "application \"standby_handoff\" {}\n")

	tcpListener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	defer func() { _ = tcpListener.Close() }()

	s := &devSupervisor{
		root:            root,
		ctx:             context.Background(),
		browserListener: tcpListener,
		sourceWaitPoll:  testSourceWaitPoll,
	}
	s.startStandbyRuntime()
	defer s.pauseStandbyRuntime()

	addr := tcpListener.Addr().String()
	callWSWait := func(ctx context.Context, remaining time.Duration) (runtimeSourceWait, error) {
		conn, resp, dialErr := websocket.DefaultDialer.DialContext(ctx, "ws://"+addr+"/__scenery", nil)
		if resp != nil && resp.Body != nil {
			defer func() { _ = resp.Body.Close() }()
		}
		if dialErr != nil {
			return runtimeSourceWait{}, dialErr
		}
		defer func() { _ = conn.Close() }()
		params, _ := json.Marshal(map[string]any{"timeout_ms": remaining.Milliseconds()})
		if writeErr := conn.WriteJSON(rpcRequest{JSONRPC: "2.0", ID: "cli-call", Method: "wait", Params: params}); writeErr != nil {
			return runtimeSourceWait{}, writeErr
		}
		var answer struct {
			ID     string          `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *rpcError       `json:"error"`
		}
		if readErr := conn.ReadJSON(&answer); readErr != nil {
			return runtimeSourceWait{}, readErr
		}
		if answer.Error != nil {
			return runtimeSourceWait{}, errors.New(answer.Error.Message)
		}
		var out runtimeSourceWait
		return out, json.Unmarshal(answer.Result, &out)
	}

	// Simulate standby -> kernel handoff on the exact same TCPListener while the
	// client's first WS wait RPC is already blocked inside standby.
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	kernelSrv := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, upErr := upgrader.Upgrade(w, r, nil)
			if upErr != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			var req rpcRequest
			if err := conn.ReadJSON(&req); err != nil {
				return
			}
			payload := runtimeSourceWait{
				cliPayloadIdentity: newCLIPayloadIdentity(devRuntimeWaitKind),
				OK:                 true,
				Outcome:            "served",
				SourceFreshness:    "current",
			}
			_ = conn.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": payload})
		}),
	}
	kernelDone := make(chan struct{})
	go func() {
		defer close(kernelDone)
		// Wait until standby has accepted the client WebSocket.
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			s.standby.mu.Lock()
			connected := len(s.standby.conns)
			s.standby.mu.Unlock()
			if connected > 0 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		s.pauseStandbyRuntime()
		_ = tcpListener.SetDeadline(time.Time{})
		_ = kernelSrv.Serve(tcpListener)
	}()
	defer func() {
		_ = kernelSrv.Close()
		<-kernelDone
	}()

	got, err := waitForWorktreeSourceWith(context.Background(), root, 2*time.Second, 10*time.Millisecond, callWSWait)
	if err != nil {
		t.Fatalf("real standby->kernel handoff failed: %v", err)
	}
	if !got.OK || got.Outcome != "served" {
		t.Fatalf("expected served after handoff, got %+v", got)
	}
}
