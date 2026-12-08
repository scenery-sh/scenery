package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	localagent "scenery.sh/internal/agent"
	"scenery.sh/internal/devdash"
)

type trackingCloser struct {
	closed atomic.Int32
}

func (c *trackingCloser) Close() error {
	c.closed.Add(1)
	return nil
}

func TestHandleExitReleasesGenerationAndSchedulesRecoveryWithCap(t *testing.T) {
	origBase, origMax, origAttempts, origHealthy := hostCrashBackoffBase, hostCrashBackoffMax, hostCrashMaxAttempts, hostHealthyWindow
	hostCrashBackoffBase = 10 * time.Millisecond
	hostCrashBackoffMax = 40 * time.Millisecond
	hostCrashMaxAttempts = 2
	hostHealthyWindow = 50 * time.Millisecond
	defer func() {
		hostCrashBackoffBase, hostCrashBackoffMax, hostCrashMaxAttempts, hostHealthyWindow = origBase, origMax, origAttempts, origHealthy
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	lease := &trackingCloser{}
	launchDir := t.TempDir()
	app := &runningApp{pid: "4242"}
	gen := &devHostGeneration{
		app:    app,
		lease:  lease,
		launch: &workerHostLaunch{Directory: launchDir},
	}

	s := &devSupervisor{
		ctx:             ctx,
		cancel:          cancel,
		current:         app,
		host:            gen,
		hostStartedAt:   time.Now(),
		rebuildRequests: make(chan struct{}, 1),
		hostStateCh:     make(chan struct{}, 1),
	}

	// 1st unexpected exit: releases generation resources and schedules restart.
	s.handleExit(ctx, app)
	if lease.closed.Load() != 1 {
		t.Fatalf("expected crashed generation lease to be closed once, got %d", lease.closed.Load())
	}
	if _, err := os.Stat(launchDir); !os.IsNotExist(err) {
		t.Fatalf("expected crashed launch directory to be removed, stat err=%v", err)
	}
	select {
	case <-s.rebuildRequestChan():
	case <-time.After(time.Second):
		t.Fatal("expected automatic restart after 1st unexpected host exit")
	}

	// 2nd unexpected exit within healthy window: still schedules restart.
	s.scheduleHostRecovery("unexpected_exit", errors.New("boom-2"))
	select {
	case <-s.rebuildRequestChan():
	case <-time.After(time.Second):
		t.Fatal("expected automatic restart after 2nd unexpected host exit")
	}

	// 3rd rapid failure exceeds hostCrashMaxAttempts: stops automatic retries and wakes parked watcher.
	s.scheduleHostRecovery("unexpected_exit", errors.New("boom-3"))
	select {
	case <-s.hostStateChan():
	case <-time.After(time.Second):
		t.Fatal("expected hostStateCh signal when crash-loop cap pauses automatic restarts")
	}
	select {
	case <-s.rebuildRequestChan():
		t.Fatal("did not expect automatic restart once crash-loop cap was reached")
	case <-time.After(60 * time.Millisecond):
	}

	// A source edit resets the crash streak so recovery resumes.
	s.resetHostCrashRecovery()
	s.scheduleHostRecovery("replacement_start_failed", errors.New("transient"))
	select {
	case <-s.rebuildRequestChan():
	case <-time.After(time.Second):
		t.Fatal("expected recovery restart after resetHostCrashRecovery")
	}

	// Staying healthy past hostHealthyWindow resets the crash streak ONCE;
	// subsequent failed replacement starts must NOT keep resetting it.
	s.mu.Lock()
	s.hostCrashStreak = hostCrashMaxAttempts
	s.hostStartedAt = time.Now().Add(-2 * hostHealthyWindow)
	s.mu.Unlock()
	s.scheduleHostRecovery("unexpected_exit", errors.New("later-crash-1"))
	select {
	case <-s.rebuildRequestChan():
	case <-time.After(time.Second):
		t.Fatal("expected crash streak reset after healthy uptime window")
	}
	// 2nd failure (attempt 2 == hostCrashMaxAttempts) still schedules.
	s.scheduleHostRecovery("replacement_start_failed", errors.New("later-crash-2"))
	select {
	case <-s.rebuildRequestChan():
	case <-time.After(time.Second):
		t.Fatal("expected 2nd recovery attempt")
	}
	// 3rd failure exceeds hostCrashMaxAttempts (2) instead of resetting again!
	s.scheduleHostRecovery("replacement_start_failed", errors.New("later-crash-3"))
	select {
	case <-s.hostStateChan():
	case <-time.After(time.Second):
		t.Fatal("expected crash-loop cap to trigger on repeated replacement failures after a healthy run")
	}
	select {
	case <-s.rebuildRequestChan():
		t.Fatal("did not expect restart after crash-loop cap on repeated replacement failures")
	case <-time.After(60 * time.Millisecond):
	}
}

func TestIsAllowedLoopbackHostRejectsInvalidWildcards(t *testing.T) {
	for _, bad := range []string{"*", "*.", "*..example.com", "*example.com", "a.*.example.com"} {
		if isAllowedLoopbackHost("evil.example", 4920, []string{bad}) {
			t.Fatalf("wildcard %q must never match arbitrary host", bad)
		}
	}
	if !isAllowedLoopbackHost("app.dev.example", 4920, []string{"*.dev.example"}) {
		t.Fatal("valid *.dev.example wildcard must match subdomain")
	}
}

func TestFramedBodyReaderDetectsTruncatedUpload(t *testing.T) {
	// Complete framed body: "hello" + 0 terminator.
	var complete bytes.Buffer
	_ = binary.Write(&complete, binary.BigEndian, uint32(5))
	complete.WriteString("hello")
	_ = binary.Write(&complete, binary.BigEndian, uint32(0))
	got, err := io.ReadAll(&framedBodyReader{r: &complete})
	if err != nil || string(got) != "hello" {
		t.Fatalf("complete framed read = (%q, %v), want (\"hello\", nil)", string(got), err)
	}

	// Truncated framed body (missing 0 terminator after chunk): must fail with ErrUnexpectedEOF.
	var missingEnd bytes.Buffer
	_ = binary.Write(&missingEnd, binary.BigEndian, uint32(5))
	missingEnd.WriteString("hello")
	if _, err := io.ReadAll(&framedBodyReader{r: &missingEnd}); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("missing terminator err = %v, want io.ErrUnexpectedEOF", err)
	}

	// Truncated mid-chunk: must fail with ErrUnexpectedEOF.
	var midChunk bytes.Buffer
	_ = binary.Write(&midChunk, binary.BigEndian, uint32(10))
	midChunk.WriteString("hel")
	if _, err := io.ReadAll(&framedBodyReader{r: &midChunk}); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("mid-chunk truncation err = %v, want io.ErrUnexpectedEOF", err)
	}
}

func TestStandbyRuntimeServesStatusAndPausesWithoutClosingListener(t *testing.T) {
	tcpListener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tcpListener.Close() }()
	port := tcpListener.Addr().(*net.TCPAddr).Port

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "app.scn"), []byte("app \"demo\" {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &devSupervisor{
		ctx:             ctx,
		cancel:          cancel,
		root:            root,
		browserListener: tcpListener,
		portLease: localagent.PortLease{
			Port: port,
			URL:  "http://localhost:" + tcpListener.Addr().String()[len("127.0.0.1:"):],
		},
		status: devdash.AppRecord{
			ID:           "demo",
			BaseAppID:    "demo",
			SessionID:    "sess-standby",
			Root:         root,
			CompileError: "syntax error in app.scn",
		},
		rebuildRequests: make(chan struct{}, 1),
		hostStateCh:     make(chan struct{}, 1),
	}

	s.startStandbyRuntime()
	defer s.pauseStandbyRuntime()

	// Cross-origin WS rejected with 403.
	badHeaders := http.Header{"Origin": []string{"http://evil.example"}}
	_, badResp, err := websocket.DefaultDialer.Dial("ws://"+tcpListener.Addr().String()+"/runtime", badHeaders)
	if err == nil || badResp == nil || badResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin standby WS, got err=%v resp=%v", err, badResp)
	}
	_ = badResp.Body.Close()

	// Same-origin WS answers status with compile_error and running=false.
	conn, resp, err := websocket.DefaultDialer.Dial("ws://"+tcpListener.Addr().String()+"/runtime", nil)
	if err != nil {
		t.Fatalf("dial standby WS: %v", err)
	}
	_ = resp.Body.Close()
	if err := conn.WriteJSON(rpcRequest{JSONRPC: "2.0", ID: "1", Method: "status"}); err != nil {
		t.Fatalf("write status: %v", err)
	}
	var answer struct {
		ID     string        `json:"id"`
		Result runtimeStatus `json:"result"`
		Error  *rpcError     `json:"error"`
	}
	if err := conn.ReadJSON(&answer); err != nil {
		t.Fatalf("read status: %v", err)
	}
	if answer.Error != nil || answer.Result.Kind != "scenery.dev-runtime.status" || answer.Result.Running || answer.Result.CompileError != "syntax error in app.scn" {
		t.Fatalf("unexpected standby status response: %+v", answer)
	}

	// Keep the WebSocket open across pauseStandbyRuntime: handoff must close
	// active standby WebSockets immediately so clients reconnect to scenery-kernel.
	readErrCh := make(chan error, 1)
	go func() {
		var msg map[string]any
		readErrCh <- conn.ReadJSON(&msg)
	}()

	// Pausing must NOT close the underlying TCPListener FD so scenery-kernel can inherit it.
	s.pauseStandbyRuntime()
	select {
	case readErr := <-readErrCh:
		if readErr == nil {
			t.Fatal("expected open standby WS to close on pauseStandbyRuntime")
		}
	case <-time.After(time.Second):
		t.Fatal("open standby WS survived pauseStandbyRuntime")
	}
	_ = conn.Close()

	// Standby must refuse to activate while a Host is starting or running.
	s.mu.Lock()
	s.hostStarting = true
	s.mu.Unlock()
	s.startStandbyRuntime()
	s.standby.mu.Lock()
	activeWhileStarting := s.standby.active
	s.standby.mu.Unlock()
	if activeWhileStarting {
		t.Fatal("standby must not activate while hostStarting is true")
	}
	s.mu.Lock()
	s.hostStarting = false
	s.mu.Unlock()

	dup, err := tcpListener.File()
	if err != nil {
		t.Fatalf("expected browser TCPListener FD to stay open after pauseStandbyRuntime: %v", err)
	}
	_ = dup.Close()
}

func TestCanParkFileWatcherAndWaitForHostOwnedEvent(t *testing.T) {
	origPoll := watchBackupPollInterval
	watchBackupPollInterval = 15 * time.Millisecond
	defer func() { watchBackupPollInterval = origPoll }()

	root := t.TempDir()
	appScn := filepath.Join(root, "app.scn")
	if err := os.WriteFile(appScn, []byte("app \"demo\" {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	s := &devSupervisor{
		host:            &devHostGeneration{},
		rebuildRequests: make(chan struct{}, 1),
		hostStateCh:     make(chan struct{}, 1),
	}
	if !s.canParkFileWatcher(root) {
		t.Fatal("expected canParkFileWatcher=true when host is live and no Go-owned watch dirs exist")
	}
	s.restartPending = true
	if s.canParkFileWatcher(root) {
		t.Fatal("expected canParkFileWatcher=false when restartPending is true")
	}
	s.restartPending = false
	s.host = nil
	if s.canParkFileWatcher(root) {
		t.Fatal("expected canParkFileWatcher=false when host is nil")
	}

	// Framework wake returns immediately without scanning workspace.
	frameworkWake := make(chan struct{}, 1)
	frameworkWake <- struct{}{}
	_, kind, err := waitForHostOwnedEvent(context.Background(), root, fileSnapshot{}, s.rebuildRequestChan(), frameworkWake, s.hostStateChan())
	if err != nil || kind != watchWakeFramework {
		t.Fatalf("framework wake = (%v, %v), want (watchWakeFramework, nil)", kind, err)
	}

	// State change wake unparks cleanly.
	s.notifyHostStateChange()
	_, kind, err = waitForHostOwnedEvent(context.Background(), root, fileSnapshot{}, s.rebuildRequestChan(), nil, s.hostStateChan())
	if err != nil || kind != watchWakeModeChange {
		t.Fatalf("state wake = (%v, %v), want (watchWakeModeChange, nil)", kind, err)
	}

	// Removing app.scn triggers watchSourceLostError via lightweight stat check.
	if err := os.Remove(appScn); err != nil {
		t.Fatal(err)
	}
	_, _, err = waitForHostOwnedEvent(context.Background(), root, fileSnapshot{}, s.rebuildRequestChan(), nil, s.hostStateChan())
	var lost *watchSourceLostError
	if !errors.As(err, &lost) {
		t.Fatalf("expected watchSourceLostError when app.scn removed, got %v", err)
	}
}
