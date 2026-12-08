package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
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

	// Staying healthy past hostHealthyWindow also resets the crash streak.
	s.mu.Lock()
	s.hostCrashStreak = hostCrashMaxAttempts
	s.hostStartedAt = time.Now().Add(-2 * hostHealthyWindow)
	s.mu.Unlock()
	s.scheduleHostRecovery("unexpected_exit", errors.New("later-crash"))
	select {
	case <-s.rebuildRequestChan():
	case <-time.After(time.Second):
		t.Fatal("expected crash streak reset after healthy uptime window")
	}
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
