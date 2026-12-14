package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"scenery.sh/internal/termstyle"
)

type runConsole struct {
	out        io.Writer
	err        io.Writer
	verbose    bool
	json       bool
	palette    termstyle.Palette
	appName    string
	appRoot    string
	mu         sync.Mutex
	events     *cliEventWriter
	eventLog   *cliEventWriter
	eventCount int
}

type runURLs struct {
	// App is the dev domain base URL when dev.routing.domain is configured
	// and the local edge is serving it; empty otherwise.
	App        string
	API        string
	DevMCP     string
	Playground string
	Frontends  map[string]string
	Victoria   map[string]string
}

type runEvent struct {
	cliPayloadIdentity
	Type string         `json:"type"`
	Time string         `json:"time"`
	App  runEventApp    `json:"app"`
	Data map[string]any `json:"data,omitempty"`
}

type runEventApp struct {
	Name string `json:"name"`
	Root string `json:"root"`
}

func newRunConsole(out, err io.Writer, verbose, jsonMode bool, appName, appRoot string) *runConsole {
	console := &runConsole{
		out:     out,
		err:     err,
		verbose: verbose,
		json:    jsonMode,
		palette: termstyle.New(out),
		appName: appName,
		appRoot: appRoot,
	}
	if jsonMode {
		console.events = newCLIEventWriter(out)
	}
	return console
}

func (c *runConsole) SetEventLog(w io.Writer) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if w == nil {
		c.eventLog = nil
		return
	}
	c.eventLog = newCLIEventWriter(w)
}

func (c *runConsole) Phase(title string, fn func() error) error {
	if c == nil {
		return fn()
	}
	started := time.Now()
	c.Event("phase.start", map[string]any{
		"title": title, "phase_id": localPhaseID(title), "started_at": started.UTC().Format(time.RFC3339Nano),
	})
	err := fn()
	data := map[string]any{
		"title": title, "phase_id": localPhaseID(title), "started_at": started.UTC().Format(time.RFC3339Nano), "boundary": "phase wall interval; overlaps are not summed",
		"ok":          err == nil,
		"duration_ms": time.Since(started).Milliseconds(),
	}
	if err != nil {
		data["error"] = err.Error()
	}
	c.Event("phase.finish", data)
	if c.json {
		return err
	}
	icon := c.palette.Green("✔")
	if err != nil {
		icon = c.palette.Red("✖")
	}
	c.printf(c.out, "  %s %s %s\n", icon, title, c.palette.Dim("("+formatDuration(time.Since(started))+")"))
	return err
}

func (c *runConsole) RebuildDetected(paths []string) {
	c.Event("rebuild.detected", map[string]any{
		"paths": append([]string(nil), paths...),
	})
	if c.json {
		return
	}
	c.printf(c.out, "\n  %s\n", c.palette.Bold("Changes detected. Rebuilding..."))
	if !c.verbose || len(paths) == 0 {
		c.printf(c.out, "\n")
		return
	}
	for _, path := range paths {
		c.printf(c.out, "    %s\n", c.palette.Dim("changed: "+path))
	}
	c.printf(c.out, "\n")
}

func (c *runConsole) InitialBuildFailed(err error, urls runURLs) {
	if err != nil {
		diagnostic := cliErrorDiagnostic(err)
		failure := map[string]any{
			"stage":      "initial",
			"error":      err.Error(),
			"diagnostic": diagnostic,
			"exit_code":  cliExitCode(err),
		}
		if operation := devBuildFailureOperation(err); operation != "" {
			failure["operation_id"] = operation
		}
		c.Event("build.error", failure)
		data := runURLData(urls, c.verbose)
		data["stage"] = "initial"
		data["error"] = err.Error()
		data["diagnostic"] = diagnostic
		data["exit_code"] = cliExitCode(err)
		c.Event("run.failed", data)
	}
	if c.json && err != nil {
		return
	}
	c.printError("initial build failed", err)
	if err == nil {
		return
	}
	c.printf(c.err, "  %s\n\n", c.palette.Dim("scenery up is still running and will rebuild after file changes."))
}

func (c *runConsole) RebuildFailed(err error) {
	if errors.Is(err, errBuildSuperseded) {
		c.Event("build.superseded", map[string]any{"operation_id": devBuildFailureOperation(err)})
		return
	}
	if err != nil {
		failure := map[string]any{
			"stage":      "rebuild",
			"error":      err.Error(),
			"diagnostic": cliErrorDiagnostic(err),
			"exit_code":  cliExitCode(err),
		}
		if operation := devBuildFailureOperation(err); operation != "" {
			failure["operation_id"] = operation
		}
		c.Event("build.error", failure)
	}
	if c.json && err != nil {
		return
	}
	c.printError("rebuild failed", err)
}

// BuildBlocked reports a rebuild that was not attempted because it would fail
// for the cause that blocked the last build.
func (c *runConsole) BuildBlocked(block devBuildBlock) {
	c.Event("build.blocked", map[string]any{
		"reason": block.Reason, "cause": block.Cause,
		"since": block.Since.Format(time.RFC3339Nano), "prevented_builds": block.Prevented,
	})
	if c.json {
		return
	}
	c.printf(c.err, "\n  %s\n  %s\n\n",
		c.palette.Bold(fmt.Sprintf("Build blocked (%s): changes are not applied; the runtime keeps serving the last good build.", block.Reason)),
		c.palette.Dim(fmt.Sprintf("%s (%d rebuild(s) not attempted since %s)", block.Cause, block.Prevented, block.Since.Format(time.Kitchen))))
}

// FrameworkHandoff announces that the runtime stops so the prepared producer
// of the app's newly selected Scenery continues this `scenery up`.
func (c *runConsole) FrameworkHandoff(handoff *frameworkHandoff) {
	if c == nil {
		return
	}
	c.Event("framework.handoff", handoff.summary())
	if c.json {
		return
	}
	c.printf(c.out, "\n  %s\n  %s\n\n",
		c.palette.Bold("The app now selects Scenery "+handoff.label()+"; restarting with it."),
		c.palette.Dim(handoff.Executable))
}

// FrameworkHandoffWarning reports that a linked Scenery checkout failed to
// prepare (e.g. a WIP compile error) while the last-known-good binary stays
// active and serving.
func (c *runConsole) FrameworkHandoffWarning(label, sourceRoot string, err error) {
	if c == nil || err == nil {
		return
	}
	c.Event("framework.handoff_failed", map[string]any{
		"label":       label,
		"source_root": sourceRoot,
		"kept_active": true,
		"error":       err.Error(),
		"diagnostic":  cliErrorDiagnostic(err),
		"exit_code":   cliExitCode(err),
	})
	if c.json {
		return
	}
	c.printf(c.err, "\n  %s %s\n", c.palette.Red("⚠"), c.palette.Bold("Linked Scenery checkout "+label+" failed to compile; keeping last-known-good binary active."))
	for _, line := range strings.Split(strings.TrimSpace(err.Error()), "\n") {
		c.printf(c.err, "    %s\n", c.formatErrorLine(line))
	}
	if sourceRoot != "" {
		c.printf(c.err, "  %s\n\n", c.palette.Dim("scenery up will retry automatically after the next edit to "+sourceRoot+"."))
	} else {
		c.printf(c.err, "  %s\n\n", c.palette.Dim("scenery up will retry automatically after the next edit."))
	}
}

func (c *runConsole) Banner(urls runURLs) {
	c.Event("run.ready", runURLData(urls, c.verbose))
	if c.json {
		return
	}
	c.printf(c.out, "\n  %s\n\n", c.palette.Bold("scenery development server running"))
	c.printURLRows(urls)
	c.printf(c.out, "\n")
}

// AlreadyRunning reports an existing live dev runtime for the app root as an
// idempotent `scenery up` outcome: the runtime keeps its current owner and
// this invocation only surfaces how to reach, follow, and stop it.
func (c *runConsole) AlreadyRunning(ownerPID int, status string, urls runURLs, attachCommand, downCommand string) {
	data := runURLData(urls, c.verbose)
	data["owner_pid"] = ownerPID
	data["status"] = status
	data["attach_command"] = attachCommand
	data["down_command"] = downCommand
	c.Event("run.already_running", data)
	if c.json {
		return
	}
	c.printf(c.out, "\n  %s %s\n\n",
		c.palette.Bold("scenery up is already running for this app root"),
		c.palette.Dim(fmt.Sprintf("(owner PID %d)", ownerPID)))
	c.printURLRows(urls)
	c.printf(c.out, "\n  %s %s\n", c.palette.Dim("logs:"), attachCommand)
	c.printf(c.out, "  %s %s\n\n", c.palette.Dim("stop:"), downCommand)
}

func (c *runConsole) printURLRows(urls runURLs) {
	type bannerRow struct {
		label string
		url   string
	}
	var rows []bannerRow
	if urls.App != "" {
		rows = append(rows, bannerRow{label: "App:", url: urls.App})
	}
	rows = append(rows, bannerRow{label: "API:", url: urls.API})
	if urls.Playground != "" {
		rows = append(rows, bannerRow{label: "Playground:", url: urls.Playground})
	}
	if urls.DevMCP != "" {
		rows = append(rows, bannerRow{label: "Dev MCP:", url: urls.DevMCP})
	}
	for _, name := range sortedKeys(urls.Frontends) {
		rows = append(rows, bannerRow{label: frontendLabel(name), url: urls.Frontends[name]})
	}
	if c.verbose {
		for _, item := range []bannerRow{
			{label: "VictoriaMetrics:", url: urls.Victoria["metrics"]},
			{label: "VictoriaLogs:", url: urls.Victoria["logs"]},
			{label: "VictoriaTraces:", url: urls.Victoria["traces"]},
		} {
			if item.url != "" {
				rows = append(rows, item)
			}
		}
	}
	width := 0
	for _, row := range rows {
		if len(row.label) > width {
			width = len(row.label)
		}
	}
	for _, row := range rows {
		c.printf(c.out, "  %s %-*s %s\n", c.palette.Cyan("➜"), width, row.label, c.palette.Cyan(row.url))
	}
}

func (c *runConsole) SetupOutput(line, stream string) {
	line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
	if line == "" {
		return
	}
	if c == nil {
		return
	}
	if c.json {
		c.Event("setup.output", map[string]any{
			"line":   line,
			"stream": stream,
		})
		return
	}
	normalized := strings.TrimSpace(strings.TrimPrefix(line, "==>"))
	lower := strings.ToLower(normalized)
	switch {
	case strings.HasPrefix(lower, "atlas target:"):
		c.printSetupDetail("Atlas target", strings.TrimSpace(strings.TrimPrefix(normalized, "Atlas target:")))
	case strings.HasPrefix(lower, "atlas dry-run:"):
		c.printSetupDetail("Atlas dry-run", strings.TrimSpace(strings.TrimPrefix(normalized, "Atlas dry-run:")))
	case normalized == "Schema is synced, no changes to be made":
		c.printSetupDone("Atlas schema synced")
	case normalized == "No database changes needed":
		c.printSetupDone("No database changes needed")
	case strings.HasPrefix(line, "==>"):
		c.printSetupDetail(normalized, "")
	case !c.verbose && isSetupNoiseLine(line):
		// SQL chatter stays out of the run output; warnings, errors, and
		// unrecognized lines still print below.
	default:
		c.printf(c.out, "    %s\n", c.palette.Dim(line))
	}
}

// isSetupNoiseLine reports informational SQL runner chatter that drowns the
// run output: NOTICE/INFO lines and bare command tags such as "CREATE INDEX"
// or "COMMENT". Warnings, errors, and anything unrecognized are not noise.
func isSetupNoiseLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return true
	}
	if strings.HasPrefix(trimmed, "NOTICE:") || strings.HasPrefix(trimmed, "INFO:") {
		return true
	}
	for _, field := range strings.Fields(trimmed) {
		for _, r := range field {
			if r < 'A' || r > 'Z' {
				return false
			}
		}
	}
	// Every word is bare uppercase: a SQL command tag like "CREATE TABLE".
	return true
}

func (c *runConsole) printSetupDetail(label, value string) {
	if value == "" {
		c.printf(c.out, "  %s %s\n", c.palette.Cyan("•"), label)
		return
	}
	c.printf(c.out, "  %s %s: %s\n", c.palette.Cyan("•"), label, c.palette.Dim(value))
}

func (c *runConsole) printSetupDone(title string) {
	c.printf(c.out, "  %s %s\n", c.palette.Green("✔"), title)
}

func runURLData(urls runURLs, verbose bool) map[string]any {
	data := map[string]any{
		"api_url":       urls.API,
		"frontend_urls": urls.Frontends,
	}
	if urls.App != "" {
		data["app_url"] = urls.App
	}
	if urls.DevMCP != "" {
		data["dev_mcp_url"] = urls.DevMCP
	}
	if urls.Playground != "" {
		data["playground_url"] = urls.Playground
	}
	if verbose {
		data["victoria_urls"] = urls.Victoria
	}
	return data
}

func sortedKeys(values map[string]string) []string {
	if len(values) == 0 {
		return nil
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func frontendLabel(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "Frontend:"
	}
	return "Frontend " + name + ":"
}

func (c *runConsole) printError(label string, err error) {
	if err == nil {
		return
	}
	if c.json {
		c.Event("error", map[string]any{
			"label": label,
			"error": err.Error(),
		})
		return
	}
	c.printf(c.err, "\n  %s %s\n", c.palette.Red("✖"), c.palette.Bold(label))
	for _, line := range strings.Split(strings.TrimSpace(err.Error()), "\n") {
		c.printf(c.err, "    %s\n", c.formatErrorLine(line))
	}
	c.printf(c.err, "\n")
}

// formatErrorLine highlights the leading "path:line:" position in diagnostics
// so individual findings stand out from their messages.
func (c *runConsole) formatErrorLine(line string) string {
	position, message, ok := splitDiagnosticPosition(line)
	if !ok {
		return line
	}
	return c.palette.Cyan(position) + c.palette.Dim(":") + message
}

func splitDiagnosticPosition(line string) (string, string, bool) {
	index := strings.Index(line, ": ")
	if index <= 0 {
		return "", "", false
	}
	position := line[:index]
	if strings.ContainsAny(position, " \t") {
		return "", "", false
	}
	return position, line[index+1:], true
}

func (c *runConsole) printf(w io.Writer, format string, args ...any) {
	if c.json {
		return
	}
	_, _ = fmt.Fprintf(w, format, args...)
}

func formatDuration(duration time.Duration) string {
	switch {
	case duration < time.Second:
		return fmt.Sprintf("%dms", duration.Milliseconds())
	case duration < time.Minute:
		return fmt.Sprintf("%.1fs", duration.Seconds())
	default:
		return fmt.Sprintf("%dm%02ds", int(duration.Minutes()), int(duration.Seconds())%60)
	}
}

func (c *runConsole) Event(eventType string, data map[string]any) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.events == nil && c.eventLog == nil {
		return
	}
	event := runEvent{
		cliPayloadIdentity: newCLIPayloadIdentity("scenery.run.event"),
		Type:               eventType,
		Time:               time.Now().UTC().Format(time.RFC3339Nano),
		App: runEventApp{
			Name: c.appName,
			Root: c.appRoot,
		},
		Data: data,
	}
	wrote := c.events != nil && c.events.event(event) == nil
	if c.eventLog != nil && c.eventLog.event(event) == nil {
		wrote = true
	}
	if wrote {
		c.eventCount++
	}
}

func (c *runConsole) Finish(err error) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.events == nil && c.eventLog == nil {
		return false
	}
	data := map[string]any{"event_count": c.eventCount, "ok": err == nil}
	if handoff, ok := errors.AsType[*frameworkHandoff](err); ok {
		// The runtime stopped cleanly; the next producer starts its own stream.
		data["ok"] = true
		data["handoff"] = handoff.summary()
	} else if err != nil {
		data["error"] = err.Error()
		data["diagnostic"] = cliErrorDiagnostic(err)
		data["exit_code"] = cliExitCode(err)
	}
	wroteStdout := false
	if c.events != nil {
		wroteStdout = c.events.write("summary", true, data) == nil
	}
	if c.eventLog != nil {
		_ = c.eventLog.write("summary", true, data)
	}
	return wroteStdout
}

type setupOutputWriter struct {
	console  *runConsole
	stream   string
	fallback io.Writer
	mu       sync.Mutex
	buf      []byte
}

func newSetupOutputWriter(console *runConsole, stream string, fallback io.Writer) *setupOutputWriter {
	return &setupOutputWriter{
		console:  console,
		stream:   stream,
		fallback: fallback,
	}
}

func (w *setupOutputWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	total := len(p)
	for len(p) > 0 {
		index := bytes.IndexByte(p, '\n')
		if index < 0 {
			w.buf = append(w.buf, p...)
			return total, nil
		}
		line := append(w.buf, p[:index]...)
		w.buf = w.buf[:0]
		w.emit(line)
		p = p[index+1:]
	}
	return total, nil
}

func (w *setupOutputWriter) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) == 0 {
		return
	}
	w.emit(w.buf)
	w.buf = nil
}

func (w *setupOutputWriter) emit(line []byte) {
	if w.console == nil {
		if w.fallback != nil {
			_, _ = fmt.Fprintln(w.fallback, string(line))
		}
		return
	}
	w.console.SetupOutput(string(line), w.stream)
}

func localPhaseID(title string) string {
	return strings.Join(strings.Fields(strings.ToLower(title)), "-")
}
