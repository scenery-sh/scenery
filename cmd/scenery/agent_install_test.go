package main

import (
	"strings"
	"testing"

	localagent "scenery.sh/internal/agent"
)

func TestAgentInstallRefusesTheHarnessBinary(t *testing.T) {
	isolateCommandAgentHomeAt(t, t.TempDir())
	previousExe, previousInstall := agentExecutableFunc, agentSupervisorInstallFunc
	t.Cleanup(func() { agentExecutableFunc, agentSupervisorInstallFunc = previousExe, previousInstall })
	agentExecutableFunc = func() (string, error) { return "/repo/.scenery/harness/bin/scenery", nil }
	agentSupervisorInstallFunc = func(string, localagent.Paths, localagent.StartOptions) (string, error) {
		t.Fatal("the supervisor was installed from a harness binary")
		return "", nil
	}
	err := agentInstallCommand(nil)
	if err == nil || !strings.Contains(err.Error(), "harness binary") {
		t.Fatalf("install from harness = %v", err)
	}
}
