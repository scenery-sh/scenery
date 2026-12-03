package main

import (
	"os/exec"
	"testing"
	"time"
)

// Source edits reach the running host unless a restart was requested or a
// failed restart left its predecessor serving.
func TestHostOwnsChangesUntilARestartIsDue(t *testing.T) {
	t.Parallel()
	s := &devSupervisor{rebuildRequests: make(chan struct{}, 1)}
	if s.hostOwnsChanges() {
		t.Fatal("changes went to a host that is not running")
	}
	s.host = &devHostGeneration{}
	if !s.hostOwnsChanges() {
		t.Fatal("a running host did not own its changes")
	}
	s.requestHostRestart()
	if s.hostOwnsChanges() || !s.hostOwnsChanges() {
		t.Fatal("a restart request was not consumed exactly once")
	}
	s.restartPending = true
	for range 2 {
		if s.hostOwnsChanges() {
			t.Fatal("a pending restart let the old host own changes")
		}
	}
}

func TestHostStopGraceCoversDurableDrainBudget(t *testing.T) {
	t.Parallel()
	if got := (&runningApp{}).stopGracePeriod(); got != stopTimeout {
		t.Fatalf("default stop grace = %v, want %v", got, stopTimeout)
	}
	hostApp := &runningApp{stopGrace: hostStopTimeout}
	if got := hostApp.stopGracePeriod(); got != hostStopTimeout {
		t.Fatalf("host stop grace = %v, want %v", got, hostStopTimeout)
	}
	if hostStopTimeout <= 5*time.Second {
		t.Fatalf("host stop grace %v must exceed the 5s durable drain window", hostStopTimeout)
	}
	cmd := exec.Command("true")
	configureHostCommand(cmd, nil)
	if cmd.Cancel == nil {
		t.Fatal("host command has no cancellation hook")
	}
	if want := hostStopTimeout + time.Second; cmd.WaitDelay != want {
		t.Fatalf("host WaitDelay = %v, want %v", cmd.WaitDelay, want)
	}
}
