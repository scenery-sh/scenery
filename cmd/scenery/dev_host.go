package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"scenery.sh/internal/app"
	"scenery.sh/internal/build"
	"scenery.sh/internal/compiler"
	"scenery.sh/internal/devdash"
	"scenery.sh/internal/devprocess"
	"scenery.sh/internal/envpolicy"
	"scenery.sh/internal/graph"
	"scenery.sh/internal/workerplan"
	workerruntime "scenery.sh/runtime"
)

// hostRestartRequired is how the host reports a change that it cannot apply
// in place, such as a new application configuration.
const hostRestartRequired = "restart the application"

const (
	hostReadyTimeout  = 2 * time.Minute
	hostStatusPolling = 250 * time.Millisecond
	// hostStopTimeout covers the Host's shutdown budget: 5 s durable drain and
	// lease release, worker drain, and telemetry flush.
	hostStopTimeout = 20 * time.Second
)

var (
	hostCrashBackoffBase = 250 * time.Millisecond
	hostCrashBackoffMax  = 5 * time.Second
	hostCrashMaxAttempts = 5
	hostHealthyWindow    = 10 * time.Second
)

func configureHostCommand(command *exec.Cmd, files []*os.File) {
	command.ExtraFiles = files
	devprocess.ConfigureCancellation(command, hostStopTimeout)
}

// devHostGeneration is one running development host and the private inputs
// it was started with. The host rebuilds and publishes ordinary source edits
// itself; the supervisor replaces the generation only to restart it.
type devHostGeneration struct {
	app      *runningApp
	launch   *workerHostLaunch
	lease    io.Closer
	endpoint workerDevEndpoint
	// status is the latest source status the host reported, guarded by the
	// supervisor's mu.
	status  runtimeSourceWait
	monitor context.CancelFunc
	watched chan struct{}
	// config is the configuration the generation applied to manifest.
	config      *devConfigResolution
	manifest    *graph.Manifest
	frontendCSP *workerplan.FrontendCSP
	// services are the worker services the host runs.
	services []string
}

// RebuildAndRestart builds the application's workers from the captured source
// and starts a development host that serves them on the supervisor's API
// backend. A running host is replaced. Later ordinary edits are rebuilt by
// the host, so the watch loop calls this again only to start a host that is
// not running or to restart one that asked for it.
func (s *devSupervisor) RebuildAndRestart(ctx context.Context, initial bool, snapshot *fileSnapshot) (returnErr error) {
	if snapshot == nil {
		return errors.New("application rebuild requires a captured source snapshot")
	}
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	captured := *snapshot
	operationID := newDevBuildOperationID()
	editClass := "initial"
	if !initial {
		editClass = "restart"
	}
	defer func() {
		if s.recordBuildOutcome(captured, returnErr) {
			_ = s.persistStatus(context.WithoutCancel(ctx))
		}
		if returnErr != nil {
			returnErr = devBuildOperationError{operationID: operationID, err: returnErr}
		}
	}()
	ctx = build.WithTraceOperation(ctx, operationID, func(step build.Step) {
		s.emitBuildStepWithEditClass(step, editClass)
	})
	recordDevScheduling(ctx, clearInheritedBackgroundPolicy)
	requestStarted := time.Now()
	build.RecordStep(ctx, build.Step{Name: "build.queue", StartedAt: requestStarted, Cache: "not_applicable", Reason: "captured_snapshot_to_build_start", OK: true})
	defer func() {
		outcome := "success"
		if returnErr != nil {
			outcome = "failure"
		}
		build.RecordStep(ctx, build.Step{Outcome: outcome, Name: "build.request", StartedAt: requestStarted, Duration: time.Since(requestStarted),
			Cache: "not_applicable", Reason: editClass, OK: returnErr == nil, SnapshotDigest: snapshotFingerprint(captured)})
	}()
	previousConfig, previousEnvironment := s.cfg, s.env
	cfg, err := s.reloadConfig(captured)
	if err != nil {
		return s.handleCompileError(ctx, nil, nil, err)
	}
	s.cfg = cfg
	s.setAppIdentity(cfg)
	s.setCompiling(true, "")
	if err := s.persistStatus(ctx); err != nil {
		return err
	}
	s.eventSink().Emit(ctx, devdash.DevSource{ID: "build", Kind: "build", Name: "build", Status: "running"}, "info", "build started", map[string]any{"initial": initial})
	s.console.Event("process.compile-start", map[string]any{"initial": initial})
	// The running host keeps serving until a complete candidate replaces it.
	replaced := false
	replace := func() {
		replaced = true
		s.stopHost()
	}
	generation, metadata, apiEncoding, err := s.startHost(ctx, initial, &captured, replace)
	if err != nil {
		s.cfg, s.env = previousConfig, previousEnvironment
		s.setAppIdentity(previousConfig)
		s.mu.Lock()
		// A predecessor still serving keeps the restart pending, so the next
		// change retries it instead of reaching the host.
		s.restartPending = s.host != nil
		hostNil := s.host == nil
		if replaced && hostNil {
			s.status.Running = false
			s.status.Offline = true
			s.status.PID = ""
			s.status.UpdatedAt = time.Now().UTC()
		}
		s.mu.Unlock()
		if replaced {
			s.updateAgentSession(ctx, "stopped", "")
			if ctx.Err() == nil && (s.ctx == nil || s.ctx.Err() == nil) {
				s.startStandbyRuntime()
				if !initial {
					s.scheduleHostRecovery("replacement_start_failed", err)
				}
			}
		} else if hostNil && ctx.Err() == nil && (s.ctx == nil || s.ctx.Err() == nil) {
			s.startStandbyRuntime()
		}
		return s.handleCompileError(ctx, metadata, apiEncoding, err)
	}
	monitor, stopMonitor := context.WithCancel(context.WithoutCancel(ctx))
	generation.monitor, generation.watched = stopMonitor, make(chan struct{})
	s.cancelHostRestartTimer()
	s.mu.Lock()
	s.hostStarting = false
	s.buildFailed = false
	s.restartPending = false
	s.current = generation.app
	s.host = generation
	s.hostStartedAt = time.Now()
	s.frontendCSP = generation.frontendCSP
	s.frontendCSPSet = true
	s.mu.Unlock()
	s.recordAppliedConfig(generation.config, &devActiveGeneration{manifest: generation.manifest})
	s.setCompiling(false, "")
	s.setRunning(generation.app.pid, metadata, apiEncoding)
	if err := s.persistStatus(ctx); err != nil {
		return err
	}
	s.eventSink().Emit(ctx, devdash.DevSource{ID: "build", Kind: "build", Name: "build", Status: "ready"}, "info", "build succeeded", map[string]any{"initial": initial, "pid": generation.app.pid})
	s.console.Event("process/start", map[string]any{"pid": generation.app.pid, "listen_addr": s.addr, "initial": initial})
	if err := s.console.Phase("Publishing application process identity", func() error {
		s.updateAgentSession(ctx, "running", generation.app.pid)
		return nil
	}); err != nil {
		return err
	}
	if initial {
		s.console.Banner(s.runURLs())
	}
	go s.monitorHost(monitor, generation)
	return nil
}

// startHost prepares the capabilities, database and workers of the current
// application and starts its development host, calling replace to stop its
// predecessor only once the candidate is complete. It returns once the host
// has published its first generation and accepts connections.
func (s *devSupervisor) startHost(ctx context.Context, initial bool, captured *fileSnapshot, replace func()) (_ *devHostGeneration, metadata, apiEncoding []byte, returnErr error) {
	var err error
	if err := s.console.Phase("Verifying framework source and producer", func() error {
		ctx, err = build.VerifyFrameworkSessionForBuild(ctx, s.root, runningFrameworkVersion())
		return err
	}); err != nil {
		return nil, nil, nil, err
	}
	var precompiled *compiler.Result
	if captured != nil {
		precompiled = captured.contract
	}
	var contract *compiler.Result
	if err := s.console.Phase("Building scenery application graph", func() error {
		if initial && precompiled != nil && filepath.Clean(precompiled.Root) == filepath.Clean(s.root) {
			contract = precompiled
		} else if precompiled != nil {
			contract, err = reuseStartupCompilerResult(s.root, precompiled)
		} else {
			contract, err = compiler.CompileContext(ctx, s.root)
		}
		if err == nil && !contract.Valid() {
			err = invalidGraphError(contract)
		}
		return err
	}); err != nil {
		return nil, nil, nil, err
	}
	metadata, apiEncoding, err = buildDevMetadataFromResult(contract)
	if err != nil {
		return nil, nil, nil, err
	}
	if s.currentPID() == "" {
		s.setMetadata(metadata, apiEncoding)
	}
	// On rebuilds (!initial), stage assistant overlays concurrently with database
	// setup and Go worker compilation so live handoff verifies overlays before
	// swapping. On initial startup, only lightweight descriptors are needed to
	// boot scenery-kernel; StartPrepared materializes overlays asynchronously.
	var (
		preStage     *assistantStage
		preStageDone chan struct{}
	)
	if !initial && s.assistants != nil && len(assistantDefinitionsFromResult(contract, s.root)) > 0 {
		preStageDone = make(chan struct{})
		go func() {
			defer close(preStageDone)
			preStage, _ = s.assistants.stage(ctx, contract)
		}()
		defer func() {
			<-preStageDone
			if preStage != nil {
				s.assistants.releaseStage(preStage)
			}
		}()
	}
	// Resolve database/storage capabilities, start retained PostgreSQL, and run
	// database setup concurrently with worker compilation. Process environment
	// updates happen on this goroutine after the join so child Go builds never
	// race with os.Setenv.
	var (
		environment *devRuntimeEnvironment
		dbErr       error
		dbDone      = make(chan struct{})
	)
	go func() {
		defer close(dbDone)
		if err := s.console.Phase("Resolving database and storage capabilities", func() error {
			if err := s.waitForStorageStartup(ctx); err != nil {
				return err
			}
			var prepErr error
			environment, prepErr = s.prepareRuntimeEnvironment(ctx, contract)
			return prepErr
		}); err != nil {
			dbErr = err
			return
		}
		setup, run, err := s.nextDevDatabaseSetup(initial, s.readDevDatabaseSetupInputs(contract))
		if err != nil {
			dbErr = err
			return
		}
		if run {
			if err := s.console.Phase("Running database setup", func() error {
				return s.runDevDatabaseSetup(ctx, setup, contract, environment)
			}); err != nil {
				dbErr = err
				return
			}
		}
	}()
	defer func() { <-dbDone }()
	reports, err := newWorkerReportListener(s.activeAppID(), s.currentSessionID())
	if err != nil {
		return nil, metadata, apiEncoding, err
	}
	generation := &devHostGeneration{}
	defer func() {
		if returnErr != nil {
			// Always stop a partially started candidate before clearing
			// hostStarting or resuming standby so two processes never accept on
			// the shared browser listener at the same time.
			if generation.app != nil {
				_ = generation.app.stop()
				generation.app = nil
			}
			generation.release()
			if generation.launch == nil {
				_ = reports.Close()
			}
			s.mu.Lock()
			s.hostStarting = false
			s.mu.Unlock()
		}
	}()
	var (
		dev    *workerDevelopment
		bundle workerBundle
	)
	if err := s.console.Phase("Compiling application workers", func() error {
		scope := &workerInputScope{root: s.root}
		if captured != nil {
			scope.cached = captured.files
		}
		if scope.generated, err = compiler.ManagedGeneratedRoots(contract); err != nil {
			return err
		}
		var sourceSnapshot *build.SourceSnapshot
		if captured != nil {
			sourceSnapshot = buildSourceSnapshotFromWatch(captured, contract)
		}
		if dev, bundle, err = startWorkerDevelopment(ctx, scope, s.cfg, s.env, contract, sourceSnapshot); err != nil {
			return err
		}
		if generation.config, err = s.resolveGenerationConfig(ctx, dev.compiled.Manifest); err != nil {
			return err
		}
		generation.manifest = dev.compiled.Manifest
		if generation.frontendCSP, err = projectWorkerFrontendCSP(dev.compiled.Manifest); err != nil {
			return err
		}
		for _, program := range bundle.Programs {
			generation.services = append(generation.services, program.Service)
		}
		bundle.config, err = workerruntime.DecodeConfigSnapshot(generation.config.snapshotFor(applicationConsumer).data)
		return err
	}); err != nil {
		return nil, metadata, apiEncoding, err
	}
	<-dbDone
	if dbErr != nil {
		return nil, metadata, apiEncoding, dbErr
	}
	// Every worker launch inherits this process's environment.
	processEnv := append(append([]string(nil), environment.managed...), environment.storage...)
	processEnv = append(processEnv, s.observabilityEnvironment()...)
	if err := setProcessEnvironment(processEnv); err != nil {
		return nil, metadata, apiEncoding, err
	}
	options := workerHostOptions{Root: s.root, Environment: s.env.Name, SessionID: s.currentSessionID(), Victoria: s.victoriaEndpoints()}
	if tcpListener, ok := s.browserListener.(*net.TCPListener); ok && tcpListener != nil {
		if routerConfig := buildWorkerDevRouterConfig(s.currentAgentSession(), s.portLease, s.dashboardAddr, "", generation.frontendCSP); routerConfig != nil {
			options.RouterListener = tcpListener
			options.Router = routerConfig
		}
	}
	if s.assistants != nil && len(bundle.Host.Assistants) > 0 {
		if initial {
			if err := s.assistants.PrepareDescriptors(ctx, dev.compiled); err != nil {
				return nil, metadata, apiEncoding, err
			}
		} else {
			var staged *assistantStage
			if preStageDone != nil {
				<-preStageDone
				staged, preStage = preStage, nil
			}
			if err := s.assistants.PrepareFromStage(ctx, dev.compiled, staged); err != nil {
				return nil, metadata, apiEncoding, err
			}
		}
		s.refreshAssistantRuntimeConfig()
		options.Assistants = workerAssistantProcess{RuntimePath: s.assistantRuntimeConfigPath(), KeyPath: s.assistantTokenKeyPath}
	}
	environmentVariables := s.hostEnvironment(contract, environment)
	if generation.lease, err = storageTaskLease(ctx, environmentVariables); err != nil {
		return nil, metadata, apiEncoding, err
	}
	if held, ok := generation.lease.(interface{ File() *os.File }); ok {
		options.Held = append(options.Held, held.File())
	} else if generation.lease != nil {
		return nil, metadata, apiEncoding, fmt.Errorf("storage lease does not support host handoff")
	}
	if generation.launch, err = prepareWorkerHost(ctx, bundle, dev, reports, options); err != nil {
		return nil, metadata, apiEncoding, err
	}
	launch := generation.launch
	request := s.hostStartRequest(ctx, launch.Executable, environmentVariables)
	request.Args = append(append([]string(nil), launch.Args...), s.addr)
	request.Configure = func(command *exec.Cmd) { configureHostCommand(command, launch.Files) }
	replace()
	s.mu.Lock()
	s.hostStarting = true
	s.mu.Unlock()
	s.pauseStandbyRuntime()
	var process *devManagedProcess
	if err := s.console.Phase("Starting application host", func() error {
		process, err = startDevManagedProcess(s.ctx, request)
		if err != nil {
			return err
		}
		generation.app = &runningApp{process: process, pid: strconv.Itoa(process.PID), stopGrace: hostStopTimeout}
		return waitForHostReady(ctx, s.root, launch.Directory, process, &generation.endpoint)
	}); err != nil {
		if generation.app != nil {
			_ = generation.app.stop()
		}
		return nil, metadata, apiEncoding, err
	}
	if options.Assistants.RuntimePath != "" {
		assistCtx := s.ctx
		if assistCtx == nil {
			assistCtx = context.WithoutCancel(ctx)
		}
		go func() {
			if err := s.assistants.StartPrepared(assistCtx); err != nil {
				s.eventSink().Emit(assistCtx, devdash.DevSource{ID: "assistant-runtime", Kind: "assistant", Name: "assistant-runtime", Status: "error"}, "error", "assistant helpers unavailable", map[string]any{"error": err.Error()})
			}
		}()
	}
	if initial {
		if err := s.waitForStartupReady(ctx); err != nil {
			return nil, metadata, apiEncoding, err
		}
	}
	return generation, metadata, apiEncoding, nil
}

// waitForHostReady waits until the host bound its public listener after its
// first publication and advertised its control endpoint, or until it exits.
func waitForHostReady(ctx context.Context, root, directory string, process *devManagedProcess, endpoint *workerDevEndpoint) error {
	ctx, cancel := context.WithTimeout(ctx, hostReadyTimeout)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(filepath.Join(directory, "ready")); err == nil {
			found, ok, err := readWorkerDevEndpoint(root)
			if err != nil {
				return err
			}
			if ok {
				*endpoint = found
				return nil
			}
		}
		select {
		case <-process.Done:
			return fmt.Errorf("application host exited during startup: %w\n%s", process.WaitError(), process.Tail.String())
		case <-ctx.Done():
			return fmt.Errorf("application host did not become ready: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// monitorHost follows one host generation: its rebuild outcomes become
// status, events and console output, and its exit ends the generation.
// It runs until ctx ends or the host exits.
func (s *devSupervisor) monitorHost(ctx context.Context, generation *devHostGeneration) {
	defer close(generation.watched)
	ticker := time.NewTicker(hostStatusPolling)
	defer ticker.Stop()
	var reported string
	for {
		select {
		case <-ctx.Done():
			return
		case <-generation.app.process.Done:
			s.handleExit(ctx, generation.app)
			return
		case <-ticker.C:
		}
		var status runtimeSourceWait
		probe, stop := context.WithTimeout(ctx, time.Second)
		err := readWorkerSourceStatus(probe, generation.endpoint, 0, &status)
		stop()
		if err != nil {
			continue
		}
		s.mu.Lock()
		generation.status = status
		s.mu.Unlock()
		key := status.CompileError
		if status.Serving != nil {
			key += "\x00" + strconv.FormatUint(status.Serving.Generation, 10)
		}
		if key == reported {
			continue
		}
		first := reported == ""
		reported = key
		if status.CompileError != "" {
			s.reportHostBuildFailure(ctx, status.CompileError)
			continue
		}
		if !first {
			s.setCompiling(false, "")
			_ = s.persistStatus(ctx)
			s.eventSink().Emit(ctx, devdash.DevSource{ID: "build", Kind: "build", Name: "build", Status: "ready"}, "info", "build succeeded", map[string]any{"rebuild_timing": status.RebuildTiming})
			s.console.Event("process/reload", map[string]any{"pid": generation.app.pid, "listen_addr": s.addr})
		}
	}
}

// reportHostBuildFailure records a failed host rebuild. The previous
// generation keeps serving; a change the host cannot apply restarts it.
func (s *devSupervisor) reportHostBuildFailure(ctx context.Context, message string) {
	s.mu.Lock()
	s.buildFailed = true
	s.mu.Unlock()
	s.setCompiling(false, message)
	_ = s.persistStatus(ctx)
	s.eventSink().Emit(ctx, devdash.DevSource{ID: "build", Kind: "build", Name: "build", Status: "error", Reason: message}, "error", "build failed", map[string]any{"error": message})
	if strings.Contains(message, hostRestartRequired) {
		s.requestHostRestart()
		return
	}
	s.console.RebuildFailed(&cliDiagnosticError{code: 3, diagnostic: graph.Diagnostic{Code: "SCN6163", Severity: "error", Message: boundedOutput(message)}})
}

// serviceProcessStatuses projects the worker services of the running host.
func (s *devSupervisor) serviceProcessStatuses() []devdash.ServiceProcess {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.host == nil {
		return nil
	}
	var generation uint64
	if s.host.status.Serving != nil {
		generation = s.host.status.Serving.Generation
	}
	statuses := make([]devdash.ServiceProcess, 0, len(s.host.services))
	for _, service := range s.host.services {
		statuses = append(statuses, devdash.ServiceProcess{Name: service, Generation: generation, State: "running"})
	}
	return statuses
}

// requestHostRestart asks the watch loop to replace the running host.
func (s *devSupervisor) requestHostRestart() {
	s.mu.Lock()
	s.hostRestart = true
	s.mu.Unlock()
	select {
	case s.rebuildRequests <- struct{}{}:
	default:
	}
}

// scheduleHostRecovery restarts a dead host with bounded exponential backoff
// after an unexpected exit or a failed post-replace start. Once consecutive
// rapid failures exceed hostCrashMaxAttempts, automatic retries pause until a
// source edit or explicit rebuild resets the streak.
func (s *devSupervisor) scheduleHostRecovery(reason string, cause error) {
	if s == nil || (s.ctx != nil && s.ctx.Err() != nil) {
		return
	}
	s.mu.Lock()
	if s.host != nil {
		s.mu.Unlock()
		return
	}
	if !s.hostStartedAt.IsZero() {
		if time.Since(s.hostStartedAt) >= hostHealthyWindow {
			s.hostCrashStreak = 0
		}
		// Consume the previous generation's start timestamp once so repeated
		// replacement start failures cannot keep resetting the crash streak.
		s.hostStartedAt = time.Time{}
	}
	s.hostCrashStreak++
	attempt := s.hostCrashStreak
	if s.hostRestartTimer != nil {
		s.hostRestartTimer.Stop()
		s.hostRestartTimer = nil
	}
	if attempt > hostCrashMaxAttempts {
		s.mu.Unlock()
		fields := map[string]any{"reason": reason, "attempts": attempt - 1}
		if cause != nil {
			fields["error"] = cause.Error()
		}
		if s.console != nil {
			s.console.Event("host.crash_loop", fields)
		}
		s.notifyHostStateChange()
		return
	}
	delay := hostCrashBackoffBase
	for i := 1; i < attempt && delay < hostCrashBackoffMax; i++ {
		delay = min(delay*2, hostCrashBackoffMax)
	}
	s.hostRestartTimer = time.AfterFunc(delay, func() {
		if s.ctx != nil && s.ctx.Err() != nil {
			return
		}
		s.requestHostRestart()
	})
	s.mu.Unlock()
	fields := map[string]any{"reason": reason, "attempt": attempt, "delay_ms": delay.Milliseconds()}
	if cause != nil {
		fields["error"] = cause.Error()
	}
	if s.console != nil {
		s.console.Event("process.restart_scheduled", fields)
	}
}

func (s *devSupervisor) cancelHostRestartTimer() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.hostRestartTimer != nil {
		s.hostRestartTimer.Stop()
		s.hostRestartTimer = nil
	}
	s.mu.Unlock()
}

func (s *devSupervisor) resetHostCrashRecovery() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.hostCrashStreak = 0
	if s.hostRestartTimer != nil {
		s.hostRestartTimer.Stop()
		s.hostRestartTimer = nil
	}
	s.mu.Unlock()
}

func (s *devSupervisor) notifyHostStateChange() {
	if s == nil || s.hostStateCh == nil {
		return
	}
	select {
	case s.hostStateCh <- struct{}{}:
	default:
	}
}

func (s *devSupervisor) hostStateChan() <-chan struct{} {
	if s == nil {
		return nil
	}
	return s.hostStateCh
}

// canParkFileWatcher reports whether scenery-kernel owns all source watching
// and Go does not need a duplicate fsnotify tree watcher or full repo scan.
func (s *devSupervisor) canParkFileWatcher(root string) bool {
	if s == nil || hasGoOwnedFileWatch(root) {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.host != nil && !s.restartPending && !s.hostRestart
}

// hostOwnsChanges reports whether a running host rebuilds source edits
// itself, and consumes a requested restart. A restart that failed while its
// predecessor kept serving stays pending until one succeeds.
func (s *devSupervisor) hostOwnsChanges() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hostRestart {
		s.hostRestart = false
		return false
	}
	return s.host != nil && !s.restartPending
}

// stopHost stops the running host generation, if any.
func (s *devSupervisor) stopHost() {
	s.mu.Lock()
	generation := s.host
	s.host = nil
	if generation != nil && s.current == generation.app {
		s.current = nil
	}
	s.mu.Unlock()
	if generation == nil {
		return
	}
	if generation.monitor != nil {
		generation.monitor()
		<-generation.watched
	}
	_ = generation.app.stop()
	generation.release()
}

// release closes what a generation holds once its host is gone.
func (generation *devHostGeneration) release() {
	if generation == nil {
		return
	}
	if generation.lease != nil {
		_ = generation.lease.Close()
		generation.lease = nil
	}
	generation.launch.Close()
}

// hostEnvironment is the complete environment of a development host serving
// the supervisor's API backend.
func (s *devSupervisor) hostEnvironment(contract *compiler.Result, environment *devRuntimeEnvironment) []string {
	env := appChildEnv(
		minimalAppProcessEnv(s.appDatabaseAuthorityEnv(environment.base, contract.SQLRequirements)),
		s.console != nil && s.console.palette.Enabled(),
		"SCENERY_LISTEN_NETWORK="+s.backend.Network,
		"SCENERY_LISTEN_ADDR="+s.addr,
		"SCENERY_APP_ID="+s.activeAppID(),
		"SCENERY_APP_ROOT="+s.root,
		"SCENERY_ENV="+s.env.Name,
		"SCENERY_RUNTIME_ENV="+s.env.Name,
		"SCENERY_RUNTIME_MODE=development",
	)
	env = append(env, s.sessionIdentityEnv()...)
	// Worker failure reports reach the host's own report listener.
	for _, key := range []string{"SCENERY_DEV_REPORT_URL", "SCENERY_DEV_REPORT_TOKEN"} {
		env = append(env, key+"="+envpolicy.Get(key))
	}
	if value := strings.TrimSpace(envpolicy.Get("SCENERY_DEV_EAGER_WORKERS")); value != "" {
		env = append(env, "SCENERY_DEV_EAGER_WORKERS="+value)
	}
	env = append(env, environment.managed...)
	env = append(env, environment.storage...)
	env = append(env, s.observabilityEnvironment()...)
	env = append(env, s.sessionAuthEnv()...)
	return env
}

// victoriaEndpoints are the OTLP endpoints the host exports telemetry to.
func (s *devSupervisor) victoriaEndpoints() map[string]string {
	if s.victoriaPlanned != nil {
		return s.victoriaPlanned
	}
	s.mu.RLock()
	stack := s.victoria
	s.mu.RUnlock()
	endpoints := map[string]string{}
	if stack == nil {
		return endpoints
	}
	for _, signal := range []string{"logs", "metrics", "traces"} {
		if endpoint := stack.Endpoint(signal); endpoint != "" {
			endpoints[signal] = endpoint
		}
	}
	return endpoints
}

func (s *devSupervisor) hostStartRequest(ctx context.Context, executable string, env []string) devProcessStartRequest {
	const name = "app"
	return devProcessStartRequest{
		Name: name, Kind: "app", Role: "host", Dir: s.root, Command: executable, Env: env,
		Stdout: s.processOutputWriter(os.Stdout), Stderr: s.processOutputWriter(os.Stderr), Filter: s.processOutputFilter,
		OnOutput: func(pid int, stream string, data []byte) {
			source := devdash.DevSource{ID: name, Kind: "app", Name: name, Role: "host", PID: strconv.Itoa(pid), Stream: stream, Status: "running"}
			s.eventSink().Output(ctx, source, data)
		},
	}
}

func buildSourceSnapshotFromWatch(captured *fileSnapshot, contract *compiler.Result) *build.SourceSnapshot {
	if captured == nil || len(captured.files) == 0 {
		return nil
	}
	toFiles := func(src map[string]fileStamp, impl map[string]bool) map[string]build.SourceSnapshotFile {
		if len(src) == 0 {
			return nil
		}
		out := make(map[string]build.SourceSnapshotFile, len(src))
		for rel, stamp := range src {
			out[rel] = build.SourceSnapshotFile{
				Size:           stamp.size,
				ModTimeNano:    stamp.modTime.UnixNano(),
				Perm:           stamp.mode,
				Hash:           stamp.hash,
				Embedded:       stamp.embed,
				Implementation: impl[rel],
				Data:           stamp.data,
			}
		}
		return out
	}
	return &build.SourceSnapshot{
		Files:                  toFiles(captured.files, nil),
		CompilerFiles:          toFiles(captured.compilerFiles, captured.compilerImpl),
		CompilerAbsent:         captured.compilerAbsent,
		ContractFiles:          toFiles(captured.contractFiles, nil),
		ContractCompilerFiles:  toFiles(captured.contractCompiler, nil),
		ContractCompilerAbsent: captured.contractCompilerAbsent,
		CompilerCaptureValid:   captured.compilerValid,
		Contract:               contract,
		Generated:              captured.generated,
	}
}

func (s *devSupervisor) reloadConfig(snapshot fileSnapshot) (app.Config, error) {
	stamp, ok := snapshot.files[app.PrimaryConfigFilename]
	if !ok || stamp.data == nil {
		return app.Config{}, fmt.Errorf("scenery app config moved from %s", s.root)
	}
	cfg, err := app.ParseConfig(s.root, stamp.data)
	if err != nil {
		return app.Config{}, err
	}
	resolved, err := cfg.ResolveEnv(s.env.Name)
	if err != nil {
		return app.Config{}, err
	}
	cfg.Frontends = resolved.Frontends
	s.env = resolved
	return cfg, nil
}
