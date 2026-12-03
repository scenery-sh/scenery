package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	localagent "scenery.sh/internal/agent"
	"scenery.sh/internal/app"
)

type agentOptions struct {
	SocketPath string
	RouterAddr string
	RouterHTTP bool
	JSON       bool
	// Supervised is set by the launchd and systemd jobs; see
	// containAgentStartFailure.
	Supervised bool
}

type statusOptions struct {
	AppRoot string
	JSON    bool
	Watch   bool
	Wait    bool
	Timeout time.Duration
}

type downOptions struct {
	AppRoot string
	DB      bool
	State   bool
	All     bool
	JSON    bool
}

type downResponse struct {
	cliPayloadIdentity
	AppRoot          string   `json:"app_root,omitempty"`
	Deleted          bool     `json:"deleted"`
	RecordPreserved  bool     `json:"record_preserved"`
	DBCleanup        bool     `json:"db_cleanup"`
	StateCleanup     bool     `json:"state_cleanup"`
	StateRootRemoved string   `json:"state_root_removed,omitempty"`
	Messages         []string `json:"messages,omitempty"`
}

type pruneOptions struct {
	AppRoot    string
	OlderThan  time.Duration
	DB         bool
	State      bool
	All        bool
	BuildCache bool
	Preview    bool
	JSON       bool
	// Orphaned selects the retained state of checkouts that no longer exist;
	// it applies only with Yes and the ExpectRevision its preview reported.
	Orphaned       bool
	Yes            bool
	ExpectRevision string
}

type pruneResponse struct {
	cliPayloadIdentity
	Cutoff            string                   `json:"cutoff"`
	Pruned            []string                 `json:"pruned"`
	Skipped           []string                 `json:"skipped"`
	DBCleanup         bool                     `json:"db_cleanup"`
	StateCleanup      bool                     `json:"state_cleanup"`
	BuildCacheCleanup bool                     `json:"build_cache_cleanup"`
	DevEventsPruned   int64                    `json:"dev_events_pruned"`
	DevSourcesPruned  int64                    `json:"dev_sources_pruned"`
	Resources         []worktreePrunedResource `json:"resources"`
	BuildCache        *pruneBuildCacheReport   `json:"build_cache"`
	Preview           bool                     `json:"preview"`
	Inventory         []worktreePruneInventory `json:"inventory,omitempty"`
}

func agentCommand(args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "restart":
			return agentRestartCommand(args[1:])
		case "install":
			return agentInstallCommand(args[1:])
		case "uninstall":
			return agentUninstallCommand(args[1:])
		}
	}
	opts, err := parseAgentArgs(args)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	containment := localagent.NewStartContainment(agentIncidentPaths(opts), agentExecutableIdentity())
	if opts.Supervised {
		return runSupervisedAgent(ctx, opts, containment, startAgentServer, os.Stderr)
	}
	run, err := startAgentServer(ctx, opts)
	if err != nil {
		// An unsupervised start reports its failure; the incident only
		// informs doctor and ps.
		_, _ = containment.Record(err, time.Now())
		return err
	}
	return run()
}

// startAgentServer runs the agent's start phase: it binds the listeners,
// starts the runtime backend and publishes the agent state, then returns the
// function that serves until ctx ends. Every failure of the phase, including
// a state write, returns here, where a supervised agent contains it; only a
// complete start ends the start incident.
func startAgentServer(ctx context.Context, opts agentOptions) (func() error, error) {
	if err := reapStaleAgentRouterOwner(opts); err != nil {
		return nil, err
	}
	paths, err := commandAgentPaths()
	if err != nil {
		return nil, err
	}
	if opts.JSON {
		if opts.SocketPath != "" {
			paths.SocketPath = opts.SocketPath
		}
		_, _ = fmt.Fprintf(os.Stdout, "{\"type\":\"agent.start\",\"socket_path\":%q,\"router_addr\":%q,\"router_scheme\":%q}\n", paths.SocketPath, firstNonEmpty(opts.RouterAddr, localagent.RouterAddrFromEnv()), "http")
	}
	dashboardAddr, err := freeLoopbackAddr()
	if err != nil {
		return nil, err
	}
	server, err := localagent.NewServer(localagent.RunOptions{
		Home:       paths.Home,
		SocketPath: opts.SocketPath,
		RouterAddr: opts.RouterAddr,
		DashboardBackend: localagent.Backend{
			Network: "tcp",
			Addr:    dashboardAddr,
		},
		Identity: cliBuildIdentity(),
		JSON:     opts.JSON,
	})
	if err != nil {
		return nil, err
	}
	dashboard, err := startAgentDashboard(ctx, server, dashboardAddr)
	if err != nil {
		_ = server.Close()
		return nil, err
	}
	if err := server.PublishState(); err != nil {
		_ = dashboard.Close()
		_ = server.Close()
		return nil, err
	}
	if err := localagent.ClearStartIncident(agentIncidentPaths(opts)); err != nil {
		fmt.Fprintf(os.Stderr, "scenery agent: started, but could not end the start incident: %v\n", err)
	}
	return func() error {
		defer func() { _ = dashboard.Close() }()
		return server.Run(ctx)
	}, nil
}

// agentIncidentPaths resolves the agent home that holds the start incident.
// An unresolvable home yields empty paths: the incident then cannot be
// recorded, which never weakens containment.
func agentIncidentPaths(opts agentOptions) localagent.Paths {
	paths, err := commandAgentPaths()
	if err != nil {
		return localagent.Paths{}
	}
	if opts.SocketPath != "" {
		paths.SocketPath = filepath.Clean(opts.SocketPath)
	}
	return paths
}

// agentExecutableIdentity names the executable whose starts form one incident:
// a reinstalled or rebuilt executable begins a new one.
func agentExecutableIdentity() string {
	exe, err := os.Executable()
	if err != nil {
		return cliBuildIdentity().String()
	}
	if info, err := os.Stat(exe); err == nil {
		return fmt.Sprintf("%s %s %d@%d", cliBuildIdentity().String(), exe, info.Size(), info.ModTime().UnixNano())
	}
	return cliBuildIdentity().String() + " " + exe
}

// agentStartRetryWait waits out a retry delay; false means the agent is
// stopping.
var agentStartRetryWait = func(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// runSupervisedAgent starts the agent that launchd or systemd supervises.
// Those supervisors restart the agent whenever its process ends, so a failed
// start never ends the process: a transient failure is retried in this
// process after a growing delay, and a persistent failure, or a transient
// one that exhausted its attempts, keeps the process alive idle, holding
// nothing, until an explicit restart. The retry count lives in this process,
// so containment holds even when the start incident cannot be persisted.
func runSupervisedAgent(ctx context.Context, opts agentOptions, containment *localagent.StartContainment, start func(context.Context, agentOptions) (func() error, error), stderr io.Writer) error {
	for {
		run, err := start(ctx, opts)
		if err == nil {
			return run()
		}
		decision, recordErr := containment.Record(err, time.Now())
		if recordErr != nil {
			_, _ = fmt.Fprintf(stderr, "scenery agent: could not record the start incident; this process still bounds its retries: %v\n", recordErr)
		}
		incident := decision.Incident
		if decision.Blocked {
			_, _ = fmt.Fprintf(stderr, "scenery agent: start blocked after %d attempt(s) since %s (%s): %v; fix the cause, then run scenery system agent restart\n",
				incident.Attempts, incident.FirstAt.Format(time.RFC3339), incident.Class, err)
			<-ctx.Done()
			return nil
		}
		_, _ = fmt.Fprintf(stderr, "scenery agent: start attempt %d failed (%s); the next attempt follows in %s: %v\n", incident.Attempts, incident.Class, decision.Delay, err)
		if !agentStartRetryWait(ctx, decision.Delay) {
			return nil
		}
	}
}

func reapStaleAgentRouterOwner(opts agentOptions) error {
	paths, err := commandAgentPaths()
	if err != nil {
		return err
	}
	if opts.SocketPath != "" {
		paths.SocketPath = filepath.Clean(opts.SocketPath)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if localagent.NewClient(paths.SocketPath).Ping(ctx) == nil {
		return nil
	}
	return stopRecordedStaleAgent(paths, 2*time.Second)
}

var (
	agentSupervisorStatusFunc       = localagent.AgentLaunchdStatusForSocket
	agentSupervisorReloadFunc       = localagent.ReloadAgentLaunchd
	agentSupervisorBootstrapFunc    = localagent.BootstrapAgentLaunchd
	agentSupervisorSpawnFailureFunc = localagent.AgentLaunchdSpawnFailure
	agentSupervisorReconcileFunc    = localagent.ReconcileAgentLaunchd
)

func agentRestartCommand(args []string) error {
	opts, err := parseAgentArgs(args)
	if err != nil {
		return err
	}
	paths, err := commandAgentPaths()
	if err != nil {
		return err
	}
	if opts.SocketPath != "" {
		paths.SocketPath = filepath.Clean(opts.SocketPath)
		paths.RunDir = filepath.Dir(paths.SocketPath)
	}
	client := localagent.NewClient(paths.SocketPath)
	// A supervised restart waits for launchd to tear the old job down and
	// load it again before the agent itself starts.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	oldHealth, running := currentAgentHealth(ctx, client)
	health, supervised, supervisorUpdated, err := restartAgentViaSupervisor(ctx, client, paths, oldHealth, running)
	if err != nil {
		return err
	}
	if !supervised {
		if running && oldHealth.PID > 0 {
			if err := signalAgentPID(oldHealth.PID); err != nil {
				return fmt.Errorf("stop scenery agent pid %d: %w", oldHealth.PID, err)
			}
			if err := waitForAgentStop(ctx, client, oldHealth.PID); err != nil {
				return err
			}
		}
		logOffset := fileSize(paths.LogPath)
		if err := localagent.StartProcess(paths, localagent.StartOptions{
			RouterAddr: opts.RouterAddr,
			RouterHTTP: opts.RouterHTTP,
		}); err != nil {
			return err
		}
		health, err = waitForAgentStart(ctx, client, oldHealth.PID, paths.LogPath, logOffset)
		if err != nil {
			return err
		}
	}
	if opts.JSON {
		return writeCLIJSON(os.Stdout, withCLIPayloadIdentity("scenery.agent.restart", map[string]any{
			"old_pid":       oldHealth.PID,
			"pid":           health.PID,
			"socket_path":   health.SocketPath,
			"router_addr":   health.RouterAddr,
			"router_scheme": health.RouterScheme,
			"supervised":    supervised,
			// The restart rewrote the supervisor job, taking up the current
			// agent invocation.
			"supervisor_updated": supervisorUpdated,
		}))
	}
	_, _ = fmt.Fprintf(os.Stdout, "restarted scenery agent")
	if health.PID > 0 {
		_, _ = fmt.Fprintf(os.Stdout, " (pid %d)", health.PID)
	}
	if supervised {
		_, _ = fmt.Fprintf(os.Stdout, " under launchd supervisor %s", localagent.AgentLaunchdLabel)
	}
	_, _ = fmt.Fprintln(os.Stdout)
	return nil
}

// restartAgentViaSupervisor restarts the agent through launchd when the
// installed supervised plist manages this socket. The plist is first brought
// up to the current template, so a job installed by an earlier Scenery takes
// up the current agent invocation, including start failure containment. A
// loaded job is then registered again rather than kickstarted: registration
// reads the plist and pins the executable's launch constraints, so only a
// fresh registration starts a reinstalled binary with its current job.
// Launchd owns the stop and start, so the restart cooperates with KeepAlive
// instead of racing it; a plist that exists but is not loaded is repaired by
// bootstrapping it. It returns supervised=false when no supervisor owns the
// socket, leaving the caller on the unsupervised stop/start path, and
// updated=true when it rewrote the plist.
func restartAgentViaSupervisor(ctx context.Context, client *localagent.Client, paths localagent.Paths, oldHealth localagent.HealthResponse, running bool) (health localagent.HealthResponse, supervised, updated bool, err error) {
	status := agentSupervisorStatusFunc(paths.SocketPath)
	if !status.Supported || !status.PlistPresent || !status.SupervisesSocket {
		return localagent.HealthResponse{}, false, false, nil
	}
	// Nothing is stopped yet, so a plist that cannot be updated leaves the
	// running agent in place.
	updated, err = agentSupervisorReconcileFunc()
	if err != nil {
		return localagent.HealthResponse{}, true, false, preconditionErrorf("update the supervised agent job %s before restarting it: %w", status.PlistPath, err)
	}
	logOffset := fileSize(paths.LogPath)
	// A reachable agent that is not the supervisor's own process (an
	// unsupervised agent, or one from before supervision was installed)
	// holds the agent lock and would make every supervised spawn fail
	// closed; stop it first so launchd's process can take ownership.
	if running && oldHealth.PID > 0 && oldHealth.PID != status.PID {
		if err := signalAgentPID(oldHealth.PID); err != nil {
			return localagent.HealthResponse{}, true, updated, fmt.Errorf("stop scenery agent pid %d: %w", oldHealth.PID, err)
		}
		if err := waitForAgentStop(ctx, client, oldHealth.PID); err != nil {
			return localagent.HealthResponse{}, true, updated, err
		}
	}
	start := agentSupervisorReloadFunc
	if !status.Loaded {
		start = agentSupervisorBootstrapFunc
	}
	if err := start(); err != nil {
		return localagent.HealthResponse{}, true, updated, supervisedAgentStartError(err, status.PlistPath)
	}
	health, err = waitForAgentStart(ctx, client, oldHealth.PID, paths.LogPath, logOffset)
	if err != nil {
		return localagent.HealthResponse{}, true, updated, supervisedAgentStartError(err, status.PlistPath)
	}
	return health, true, updated, nil
}

// supervisedAgentStartError reports a launchd spawn failure as the failed
// precondition it is. launchd never runs the agent in that state, so waiting
// on the socket alone would surface only a timeout.
func supervisedAgentStartError(err error, plistPath string) error {
	failure := agentSupervisorSpawnFailureFunc()
	if failure == "" {
		return err
	}
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	return fmt.Errorf("failed_precondition: launchd cannot start the supervised scenery agent %s (%s); check the executable named in %s, then reload the job with `launchctl bootout %s/%s` and `launchctl bootstrap %s %s`: %w",
		localagent.AgentLaunchdLabel, failure, plistPath, domain, localagent.AgentLaunchdLabel, domain, plistPath, err)
}

func parseAgentArgs(args []string) (agentOptions, error) {
	var opts agentOptions
	flags := newCLIFlagSet("agent")
	flags.StringVar(&opts.SocketPath, "socket", "", "")
	flags.StringVar(&opts.RouterAddr, "router-listen", "", "")
	flags.BoolVar(&opts.RouterHTTP, "router-http", false, "")
	flags.BoolVar(&opts.Supervised, "supervised", false, "")
	registerJSONOutput(flags, &opts.JSON)
	positionals, err := parseCLIFlags(flags, args)
	if err != nil {
		return agentOptions{}, err
	}
	if err := rejectCLIPositionals(positionals); err != nil {
		return agentOptions{}, err
	}
	return opts, nil
}

func currentAgentHealth(ctx context.Context, client *localagent.Client) (localagent.HealthResponse, bool) {
	health, err := client.Health(ctx)
	return health, err == nil
}

func signalAgentPID(pid int) error {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	if err := proc.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

func waitForAgentStop(ctx context.Context, client *localagent.Client, pid int) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		health, err := client.Health(ctx)
		if err != nil || health.PID != pid {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for scenery agent pid %d to stop: %w", pid, ctx.Err())
		case <-ticker.C:
		}
	}
}

func waitForAgentStart(ctx context.Context, client *localagent.Client, oldPID int, logPath string, logOffset int64) (localagent.HealthResponse, error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var lastErr error
	for {
		health, err := client.Health(ctx)
		if err == nil && (oldPID == 0 || health.PID != oldPID) {
			return health, nil
		}
		lastErr = err
		if failure := agentStartFailureFromLog(logPath, logOffset); failure != nil {
			return localagent.HealthResponse{}, failure
		}
		select {
		case <-ctx.Done():
			if failure := agentStartFailureFromLog(logPath, logOffset); failure != nil {
				return localagent.HealthResponse{}, failure
			}
			if lastErr == nil {
				lastErr = ctx.Err()
			}
			return localagent.HealthResponse{}, fmt.Errorf("timed out waiting for restarted scenery agent: %w", lastErr)
		case <-ticker.C:
		}
	}
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

func agentStartFailureFromLog(path string, offset int64) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = file.Close() }()
	if offset > 0 {
		if _, err := file.Seek(offset, io.SeekStart); err != nil {
			return nil
		}
	}
	data, err := io.ReadAll(io.LimitReader(file, 64<<10))
	if err != nil || len(data) == 0 {
		return nil
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.Contains(line, "listen scenery agent router") {
			return fmt.Errorf("restarted scenery agent failed to start: %s", line)
		}
		if strings.Contains(line, "permission denied") {
			return fmt.Errorf("restarted scenery agent failed to start: %s", line)
		}
	}
	return nil
}

func statusCommand(args []string) error {
	return runWorktreeStatus(context.Background(), os.Stdout, args)
}

func parseStatusArgs(args []string) (statusOptions, error) {
	opts := statusOptions{JSON: false}
	flags := newCLIFlagSet("ps")
	registerJSONOutput(flags, &opts.JSON)
	flags.BoolVar(&opts.Watch, "watch", false, "")
	flags.BoolVar(&opts.Wait, "wait", false, "")
	flags.DurationVar(&opts.Timeout, "timeout", 0, "")
	flags.StringVar(&opts.AppRoot, "app-root", "", "")
	positionals, err := parseCLIFlags(flags, args)
	if err != nil {
		return statusOptions{}, err
	}
	if err := rejectCLIPositionals(positionals); err != nil {
		return statusOptions{}, err
	}
	if opts.Wait && opts.Watch {
		return statusOptions{}, usageErrorf("--wait and --watch cannot be combined")
	}
	if cliFlagSet(flags, "timeout") && (!opts.Wait || opts.Timeout <= 0 || opts.Timeout > maxSourceWaitTimeout) {
		return statusOptions{}, usageErrorf("--timeout requires --wait and must be between 1ms and %s", maxSourceWaitTimeout)
	}
	return opts, nil
}

func markInconsistentStatusSessions(sessions []localagent.Session) []localagent.Session {
	out := append([]localagent.Session(nil), sessions...)
	for i := range out {
		out[i].Status, out[i].StatusReason = effectiveSessionStatus(out[i])
	}
	return out
}

func effectiveSessionStatus(session localagent.Session) (string, string) {
	status := strings.TrimSpace(session.Status)
	reason := strings.TrimSpace(session.StatusReason)
	if !sessionStatusHealthy(status) {
		return status, reason
	}
	if next, nextReason := classifySessionStatus(session); next != "" {
		return next, nextReason
	}
	return status, reason
}

func sessionStatusHealthy(status string) bool {
	switch strings.TrimSpace(status) {
	case "starting", "running":
		return true
	default:
		return false
	}
}

func classifySessionStatus(session localagent.Session) (string, string) {
	if status, reason := classifySessionOwnerStatus(session); status != "" {
		return status, reason
	}
	// One process-table read observes the application and every registered
	// process of the session.
	pids := make([]int, 0, len(session.Processes)+1)
	if pid := atoiPID(session.AppPID); pid > 0 {
		pids = append(pids, pid)
	}
	for _, process := range session.Processes {
		pids = append(pids, process.PID)
	}
	live := inspectProcesses(pids)
	if session.AppPID != "" {
		pid := atoiPID(session.AppPID)
		if pid <= 0 {
			return "degraded", "app pid is invalid"
		}
		if _, ok := live[pid]; !ok {
			return "degraded", fmt.Sprintf("app process %d is not running", pid)
		}
	}
	if status, reason := classifySessionRegisteredProcessStatus(session, live); status != "" {
		return status, reason
	}
	if status, reason := classifyConfiguredEdgeRoutesStatus(session); status != "" {
		return status, reason
	}
	return "", ""
}

func classifySessionRegisteredProcessStatus(session localagent.Session, live map[int]procInfo) (string, string) {
	if len(session.Processes) == 0 {
		return "", ""
	}
	names := make([]string, 0, len(session.Processes))
	for name := range session.Processes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		process := session.Processes[name]
		if process.PID <= 0 {
			return "degraded", fmt.Sprintf("registered process %s pid is invalid", name)
		}
		if _, ok := live[process.PID]; !ok {
			return "degraded", fmt.Sprintf("registered process %s pid %d is not running", name, process.PID)
		}
		if process.Owner.PID > 0 {
			if err := localagent.VerifyOwner(process.Owner); err != nil {
				return "degraded", fmt.Sprintf("registered process %s owner fingerprint mismatch: %v", name, err)
			}
		}
	}
	return "", ""
}

func classifyConfiguredEdgeRoutesStatus(session localagent.Session) (string, string) {
	baseDomain := normalizeRouteNamespaceHost(session.RouteNamespace.BaseDomain)
	if baseDomain == "" || baseDomain == localagent.DefaultRouteBaseDomain {
		return "", ""
	}
	for route, record := range session.RouteManifest.Routes {
		raw := record.URL
		parsed, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || parsed.Host == "" {
			continue
		}
		port := parsed.Port()
		if parsed.Scheme == "https" && port != "" && port != "443" {
			return "degraded", fmt.Sprintf("configured route base domain %s requires edge, but route %s uses internal/diagnostic router port %s; run `scenery system edge status`", baseDomain, route, port)
		}
	}
	return "", ""
}

func classifySessionOwnerStatus(session localagent.Session) (string, string) {
	ownerPID := firstPositiveInt(session.OwnerPID, session.Owner.PID)
	if ownerPID <= 0 {
		return "stale", "owner pid is missing"
	}
	owner := session.Owner
	if owner.PID != ownerPID {
		owner = localagent.CaptureOwner(ownerPID, "scenery up")
	}
	if owner.PID <= 0 {
		owner.PID = ownerPID
	}
	err := localagent.VerifyOwner(owner)
	if err == nil {
		return "", ""
	}
	if _, ok := inspectProcess(ownerPID); ok {
		return "degraded", "owner fingerprint mismatch: " + err.Error()
	}
	return "stale", "owner process is not running: " + err.Error()
}

func sessionOwnerLive(session localagent.Session) bool {
	ownerPID := firstPositiveInt(session.OwnerPID, session.Owner.PID)
	if ownerPID <= 0 {
		return false
	}
	owner := session.Owner
	if owner.PID != ownerPID {
		owner = localagent.CaptureOwner(ownerPID, "scenery up")
	} else if owner.PID <= 0 {
		owner.PID = ownerPID
	}
	return localagent.VerifyOwner(owner) == nil
}

func downCommand(args []string) error {
	return runWorktreeDown(context.Background(), os.Stdout, args)
}

func writeDownJSON(w io.Writer, resp downResponse) error {
	return writeCLIJSON(w, resp)
}

func parseDownArgs(args []string) (downOptions, error) {
	var opts downOptions
	flags := newCLIFlagSet("down")
	flags.StringVar(&opts.AppRoot, "app-root", "", "")
	flags.BoolVar(&opts.DB, "db", false, "")
	flags.BoolVar(&opts.State, "state", false, "")
	flags.BoolVar(&opts.All, "all", false, "")
	registerJSONOutput(flags, &opts.JSON)
	positionals, err := parseCLIFlags(flags, args)
	if err != nil {
		return downOptions{}, err
	}
	if err := rejectCLIPositionals(positionals); err != nil {
		return downOptions{}, err
	}
	return opts, nil
}

func pruneCommand(args []string) error {
	return runWorktreePrune(context.Background(), os.Stdout, args)
}

func parsePruneArgs(args []string) (pruneOptions, error) {
	var opts pruneOptions
	age := ""
	flags := newCLIFlagSet("prune")
	flags.StringVar(&opts.AppRoot, "app-root", "", "")
	flags.StringVar(&age, "older-than", "", "")
	flags.BoolVar(&opts.DB, "db", false, "")
	flags.BoolVar(&opts.State, "state", false, "")
	flags.BoolVar(&opts.All, "all", false, "")
	flags.BoolVar(&opts.BuildCache, "build-cache", false, "")
	flags.BoolVar(&opts.Preview, "preview", false, "")
	flags.BoolVar(&opts.Orphaned, "orphaned", false, "")
	flags.BoolVar(&opts.Yes, "yes", false, "")
	flags.StringVar(&opts.ExpectRevision, "expect-revision", "", "")
	registerJSONOutput(flags, &opts.JSON)
	positionals, err := parseCLIFlags(flags, args)
	if err != nil {
		return pruneOptions{}, err
	}
	if err := rejectCLIPositionals(positionals); err != nil {
		return pruneOptions{}, err
	}
	if age != "" {
		opts.OlderThan, err = parsePruneAge(age)
		if err != nil {
			return pruneOptions{}, err
		}
	}
	if opts.OlderThan <= 0 {
		return pruneOptions{}, &codedCLIError{err: fmt.Errorf("prune requires --older-than <duration>, for example 336h or 14d"), code: 2}
	}
	switch {
	case !opts.Orphaned && (opts.Yes || opts.ExpectRevision != ""):
		return pruneOptions{}, usageErrorf("--yes and --expect-revision belong only to scenery prune --orphaned")
	case opts.Orphaned && (opts.AppRoot != "" || opts.DB || opts.State || opts.All || opts.BuildCache):
		return pruneOptions{}, usageErrorf("scenery prune --orphaned selects every checkout that no longer exists; it takes no --app-root, --db, --state, --all or --build-cache")
	case opts.Orphaned && opts.Yes != (opts.ExpectRevision != ""):
		return pruneOptions{}, usageErrorf("scenery prune --orphaned applies only with both --yes and --expect-revision; omit both to preview")
	case opts.Orphaned && opts.Yes && opts.Preview:
		return pruneOptions{}, usageErrorf("--preview cannot be combined with --yes")
	}
	return opts, nil
}

// parsePruneAge rejects a malformed or non-positive age as an invalid request:
// a caller mistyping a duration must read what it should have written, not an
// opaque internal failure report.
func parsePruneAge(value string) (time.Duration, error) {
	invalid := func() error {
		return &codedCLIError{err: fmt.Errorf("invalid --older-than duration %q; use a positive Go duration such as 336h or day shorthand such as 14d", value), code: 2}
	}
	value = strings.TrimSpace(value)
	if strings.HasSuffix(value, "d") {
		days, err := strconv.Atoi(strings.TrimSuffix(value, "d"))
		if err != nil || days <= 0 {
			return 0, invalid()
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration <= 0 {
		return 0, invalid()
	}
	return duration, nil
}

func pruneSessionEligible(session localagent.Session, cutoff time.Time) bool {
	if session.UpdatedAt.IsZero() || session.UpdatedAt.After(cutoff) {
		return false
	}
	if sessionOwnerLive(session) {
		return false
	}
	owner := session.Owner
	if owner.PID <= 0 {
		owner.PID = session.OwnerPID
	}
	if owner.PID <= 0 {
		return true
	}
	err := localagent.VerifyOwner(owner)
	if err == nil {
		return false
	}
	if strings.Contains(err.Error(), "fingerprint is missing") {
		return false
	}
	return true
}

func resolveStatusAppRoot(value string) (string, error) {
	start, err := resolveAppRoot(value)
	if err != nil {
		return "", err
	}
	explicitRoot := ""
	if value != "" {
		paths, err := commandWorktreePaths(start)
		if err != nil {
			return "", err
		}
		explicitRoot = paths.AppRoot
		// Retained identity takes precedence over ancestor discovery, even
		// when its record is pending or invalid. Readers validate it later.
		if _, err := os.Lstat(paths.Directory); err == nil {
			return explicitRoot, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		// A deleted checkout must never select an enclosing application's
		// runtime or data. Existing ordinary subdirectories still discover it.
		if _, err := os.Stat(explicitRoot); errors.Is(err, os.ErrNotExist) {
			return explicitRoot, nil
		} else if err != nil {
			return "", err
		}
	}
	root, _, err := app.DiscoverRoot(start)
	if err == nil {
		return root, nil
	}
	// Status and retained-runtime control must remain available while the
	// desired configuration is malformed or written in a newer syntax. The
	// marker-only resolver identifies the canonical checkout; strict decoding
	// remains the candidate/startup boundary.
	if markerRoot, markerErr := discoverFrameworkRoot(start); markerErr == nil {
		return markerRoot, nil
	}
	if explicitRoot != "" {
		return explicitRoot, nil
	}
	return "", err
}

func freeLoopbackAddr() (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().String(), nil
}

type runtimeProcess struct {
	PID     int
	UID     int
	Command string
}

func parseRuntimeProcesses(output string) []runtimeProcess {
	var processes []runtimeProcess
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		pid, pidErr := strconv.Atoi(fields[0])
		uid, uidErr := strconv.Atoi(fields[1])
		if pidErr == nil && uidErr == nil && pid > 0 {
			processes = append(processes, runtimeProcess{PID: pid, UID: uid, Command: strings.Join(fields[2:], " ")})
		}
	}
	return processes
}

// stopRecordedStaleAgent stops the agent recorded as holding this home's
// agent lock when it no longer answers on its socket. It acts only on that
// record and only while the live process still verifies against it.
func stopRecordedStaleAgent(paths localagent.Paths, timeout time.Duration) error {
	record, err := localagent.LoadAgentOwner(paths)
	if err != nil {
		return nil
	}
	owner := record.Owner
	if owner.PID == os.Getpid() || localagent.VerifyOwner(owner) != nil {
		return nil
	}
	if err := signalPID(owner.PID, syscall.SIGTERM); err != nil {
		return fmt.Errorf("stop stale scenery agent pid %d: %w", owner.PID, err)
	}
	deadline := time.Now().Add(timeout)
	for localagent.VerifyOwner(owner) == nil && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if localagent.VerifyOwner(owner) == nil {
		if err := signalPID(owner.PID, syscall.SIGKILL); err != nil {
			return fmt.Errorf("kill stale scenery agent pid %d: %w", owner.PID, err)
		}
	}
	return nil
}

func signalPID(pid int, signal os.Signal) error {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	if err := proc.Signal(signal); err != nil && !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}
