package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	localagent "scenery.sh/internal/agent"
	appcfg "scenery.sh/internal/app"
	"scenery.sh/internal/devtelemetry"
	"scenery.sh/internal/envpolicy"
	"scenery.sh/internal/machine"
)

type cliTelemetryApp = devtelemetry.App

type cliTelemetryRecord struct {
	InvocationID   string            `json:"invocation_id,omitempty"`
	Producer       *machine.Producer `json:"producer,omitempty"`
	ErrorCategory  string            `json:"error_category,omitempty"`
	ErrorSubreason string            `json:"error_subreason,omitempty"`
	DiagnosticCode string            `json:"diagnostic_code,omitempty"`
	RejectedToken  string            `json:"rejected_token,omitempty"`
	Caller         string            `json:"caller,omitempty"`
	Purpose        string            `json:"purpose,omitempty"`
	PurposeSource  string            `json:"purpose_source,omitempty"`
	Dirty          *bool             `json:"dirty,omitempty"`
	At             time.Time         `json:"at"`
	Command        string            `json:"command"`
	DurationMS     int64             `json:"duration_ms"`
	ExitCode       int               `json:"exit_code"`
	Version        string            `json:"version"`
	LongRunning    *bool             `json:"long_running,omitempty"`
	Mode           string            `json:"mode"`
	Measurement    string            `json:"measurement,omitempty"`
	App            *cliTelemetryApp  `json:"app,omitempty"`
	// Check is the workflow detail of a `scenery check` completion.
	Check *devtelemetry.Check `json:"check,omitempty"`
}

const (
	cliTelemetryMeasurementCompletion = "completion"
	cliTelemetryMeasurementStartup    = "startup"
)

// cliTelemetryInvocation records ordinary commands on completion and `up`
// when its owner reaches readiness. `up` completion is intentionally omitted:
// an attached supervisor's eventual exit measures process lifetime, not
// startup latency.
type cliTelemetryInvocation struct {
	invocationID    string
	diagnosticCode  string
	errorCategory   string
	errorSubreason  string
	rejectedToken   string
	started         time.Time
	args            []string
	now             func() time.Time
	recorder        func(cliTelemetryRecord)
	startupRecorded bool
	suppressed      bool
	check           *devtelemetry.Check
}

func newCLITelemetryInvocation(started time.Time, args []string) *cliTelemetryInvocation {
	return &cliTelemetryInvocation{
		invocationID: rand.Text(),
		started:      started,
		args:         append([]string(nil), args...),
		now:          time.Now,
		recorder:     recordCLITelemetry,
		suppressed:   envpolicy.Get("SCENERY_TELEMETRY_SUPPRESS") == "1",
	}
}

func (i *cliTelemetryInvocation) suppress() {
	if i != nil {
		i.suppressed = true
	}
}

func (i *cliTelemetryInvocation) startupReady() {
	if i == nil || i.suppressed || i.startupRecorded || telemetryCommand(i.args) != "up" {
		return
	}
	i.startupRecorded = true
	i.record(cliTelemetryMeasurementStartup, 0)
}

func (i *cliTelemetryInvocation) finish(exitCode int) {
	if i == nil || i.suppressed {
		return
	}
	if telemetryCommand(i.args) == "up" {
		if i.startupRecorded || exitCode == 0 {
			return
		}
		i.startupRecorded = true
		i.record(cliTelemetryMeasurementStartup, exitCode)
		return
	}
	i.record("", exitCode)
}

func (i *cliTelemetryInvocation) record(measurement string, exitCode int) {
	recorder := i.recorder
	if recorder == nil {
		recorder = recordCLITelemetry
	}
	recorder(i.recordData(measurement, exitCode))
}

func (i *cliTelemetryInvocation) recordData(measurement string, exitCode int) cliTelemetryRecord {
	duration := max(0, i.now().Sub(i.started))
	producer := cliProducer()
	dirty := cliBuildDirty()
	mode := telemetryMode(i.args)
	purpose, purposeSource := telemetryExecutionPurpose()
	var check *devtelemetry.Check
	if measurement == "" && i.check != nil {
		check = i.check
	}
	return cliTelemetryRecord{
		InvocationID:   i.invocationID,
		Producer:       &producer,
		DiagnosticCode: i.diagnosticCode,
		ErrorCategory:  i.errorCategory,
		ErrorSubreason: i.errorSubreason,
		RejectedToken:  i.rejectedToken,
		Caller:         telemetryCaller(),
		Purpose:        purpose,
		PurposeSource:  purposeSource,
		Dirty:          &dirty,
		At:             i.started.UTC(),
		Command:        telemetryCommand(i.args),
		DurationMS:     duration.Milliseconds(),
		ExitCode:       exitCode,
		Version:        producer.Version,
		Mode:           mode,
		LongRunning:    new(mode == "long_running"),
		Measurement:    measurement,
		App:            telemetryInvocationApp(i.args),
		Check:          check,
	}
}

// telemetryCallers is the closed caller vocabulary; SCENERY_CALLER may name
// any of them explicitly.
var telemetryCallers = []string{"human", "claude", "codex", "antigravity", "gemini", "t3", "agent", "ci", "automated"}

// telemetryCaller classifies the direct caller process without reading
// third-party transcripts. An explicit SCENERY_CALLER wins; known agent
// markers win over a terminal, since agents commonly run commands in a PTY.
func telemetryCaller() string {
	if explicit := envpolicy.Get("SCENERY_CALLER"); explicit != "" && slices.Contains(telemetryCallers, explicit) {
		return explicit
	}
	switch {
	case envpolicy.Get("CLAUDECODE") != "":
		return "claude"
	case envpolicy.Get("CODEX_THREAD_ID") != "" || envpolicy.Get("CODEX_SANDBOX") != "":
		return "codex"
	case envpolicy.Get("ANTIGRAVITY_AGENT") != "":
		return "antigravity"
	case envpolicy.Get("GEMINI_CLI") != "":
		return "gemini"
	case envpolicy.Get("T3CODE_THREAD_ID") != "":
		return "t3"
	case envpolicy.Get("CI") != "":
		return "ci"
	}
	if info, err := os.Stdin.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
		return "human"
	}
	return "automated"
}

// telemetryRejectedToken extracts a sanitized CLI vocabulary token (command,
// flag, output format, target, subcommand, or positional marker) from an
// SCN8001 usage error. It never records flag values, paths, or free-form arguments.
func telemetryRejectedToken(diagnosticCode string, err error) string {
	if diagnosticCode != "SCN8001" || err == nil {
		return ""
	}
	msg := humanCLIErrorMessage(err)
	if token, ok := extractQuotedAfter(msg, "unknown command "); ok {
		if clean := sanitizeTelemetryToken(token); clean != "" {
			return "command:" + clean
		}
	}
	if token, ok := extractQuotedAfter(msg, "unknown subcommand "); ok {
		if clean := sanitizeTelemetryToken(token); clean != "" {
			return "subcommand:" + clean
		}
	}
	if token, ok := extractQuotedAfter(msg, "unknown framework subcommand "); ok {
		if clean := sanitizeTelemetryToken(token); clean != "" {
			return "subcommand:" + clean
		}
	}
	if token, ok := extractQuotedAfter(msg, "unknown generation target "); ok {
		if clean := sanitizeTelemetryToken(token); clean != "" {
			return "target:" + clean
		}
	}
	if token, ok := extractQuotedAfter(msg, "unknown flag "); ok {
		if clean := sanitizeTelemetryToken(token); clean != "" {
			return "flag:" + clean
		}
	}
	if rest, ok := strings.CutPrefix(msg, "flag provided but not defined: "); ok {
		word, _, _ := strings.Cut(strings.TrimSpace(rest), " ")
		if clean := sanitizeTelemetryToken(word); clean != "" {
			return "flag:" + clean
		}
	}
	if token, ok := extractQuotedAfter(msg, "unsupported output "); ok {
		if clean := sanitizeTelemetryToken(token); clean != "" {
			return "output:" + clean
		}
	}
	if strings.Contains(msg, "unexpected positional") || strings.Contains(msg, "unexpected argument ") {
		return "positional"
	}
	if strings.HasPrefix(msg, "usage:") {
		return "usage"
	}
	return ""
}

// telemetryErrorSubreason emits a fixed, allowlisted phase/cause token for
// operational and internal failures (especially SCN6207/SCN8003/SCN9000) so
// telemetry exposes which phase failed without leaking paths or user payloads.
func telemetryErrorSubreason(diagnosticCode string, err error) string {
	if err == nil {
		return ""
	}
	switch diagnosticCode {
	case "SCN6207", "SCN8003", "SCN9000":
	default:
		return ""
	}
	text := err.Error()
	if reported, ok := errors.AsType[*cliDiagnosticError](err); ok && reported.diagnostic.Message != "" {
		text += " " + reported.diagnostic.Message
	}
	lower := strings.ToLower(text)
	switch {
	case strings.Contains(lower, "revision_conflict"):
		return "revision_conflict"
	case strings.Contains(lower, "lock") || strings.Contains(lower, "busy"):
		return "lock_conflict"
	case strings.Contains(lower, "ownership") || strings.Contains(lower, "unmanaged") || strings.Contains(lower, "not owned"):
		return "ownership_conflict"
	case strings.Contains(lower, "is not installed") || strings.Contains(lower, "toolchain"):
		return "toolchain_missing"
	case strings.Contains(lower, "sqlc"):
		return "sqlc_failed"
	case strings.Contains(lower, "overlay") || strings.Contains(lower, "plan"):
		return "overlay_plan"
	case strings.Contains(lower, "transaction") || strings.Contains(lower, "commit") || strings.Contains(lower, "rename") || strings.Contains(lower, "staging"):
		return "transaction_commit"
	case strings.Contains(lower, "typescript"):
		return "typescript_generate"
	case strings.Contains(lower, "scenerycontract") || strings.Contains(lower, "go contract"):
		return "go_generate"
	case strings.Contains(lower, "compile"):
		return "compile_failed"
	default:
		return ""
	}
}

func extractQuotedAfter(msg, prefix string) (string, bool) {
	rest, ok := strings.CutPrefix(msg, prefix)
	if !ok || !strings.HasPrefix(rest, `"`) {
		return "", false
	}
	rest = rest[1:]
	end := strings.IndexByte(rest, '"')
	if end <= 0 {
		return "", false
	}
	return rest[:end], true
}

func sanitizeTelemetryToken(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 48 {
		return ""
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.'
		if !ok {
			return ""
		}
	}
	return raw
}

// telemetryExecutionPurpose attributes the process purpose, independent of
// app/build identity. An explicit SCENERY_EXECUTION_PURPOSE wins. Otherwise
// only CI is inferred, as verification; every other unmarked invocation
// stays unknown rather than inferred from its caller or home.
func telemetryExecutionPurpose() (purpose, source string) {
	if explicit := explicitExecutionPurpose(); explicit != "" {
		return explicit, "explicit"
	}
	if envpolicy.Get("CI") != "" {
		return "verification", "inferred"
	}
	return "unknown", ""
}

// explicitExecutionPurpose is the declared SCENERY_EXECUTION_PURPOSE, or empty.
func explicitExecutionPurpose() string {
	switch value := envpolicy.Get("SCENERY_EXECUTION_PURPOSE"); value {
	case "development", "verification", "release":
		return value
	default:
		return ""
	}
}

func telemetryRecordMeasurement(record cliTelemetryRecord) string {
	if record.Measurement == cliTelemetryMeasurementStartup {
		return cliTelemetryMeasurementStartup
	}
	return cliTelemetryMeasurementCompletion
}

const (
	cliTelemetryRotateBytes       = 4 << 20
	cliTelemetryMaxArchiveBundles = 8
)

var cliTelemetryRotateMaxBytes int64 = cliTelemetryRotateBytes

func recordCLITelemetry(record cliTelemetryRecord) {
	appendTelemetryRecord(record)
}

func appendTelemetryRecord(record any) {
	path, err := cliTelemetryPath()
	if err != nil {
		return
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		return
	}
	deadline := time.Now().Add(250 * time.Millisecond)
	for {
		lock, err := localagent.AcquireProcessLock(path + ".lock")
		if err == nil {
			defer func() { _ = lock.Release() }()
			break
		}
		if !errors.Is(err, localagent.ErrProcessLocked) || time.Now().After(deadline) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	line := append(encoded, '\n')
	rotateCLITelemetryIfNeeded(path, int64(len(line)), time.Now())
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer func() { _ = file.Close() }()
	_, _ = file.Write(line)
}

func rotateCLITelemetryIfNeeded(path string, incoming int64, now time.Time) {
	maxBytes := cliTelemetryRotateMaxBytes
	if maxBytes <= 0 {
		return
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() == 0 || info.Size()+incoming <= maxBytes {
		return
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	archiveRoot := filepath.Join(filepath.Dir(path), "telemetry-archive")
	stamp := "cli-" + now.Format("20060102T150405.000000000Z")
	destDir := filepath.Join(archiveRoot, stamp)
	for suffix := 1; ; suffix++ {
		if _, err := os.Stat(destDir); os.IsNotExist(err) {
			break
		} else if err != nil {
			return
		}
		destDir = filepath.Join(archiveRoot, stamp+"-"+itoa(suffix))
	}
	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return
	}
	if err := os.Rename(path, filepath.Join(destDir, "telemetry.jsonl")); err != nil {
		_ = os.Remove(destDir)
		return
	}
	pruneCLITelemetryArchives(archiveRoot)
}

func pruneCLITelemetryArchives(archiveRoot string) {
	if cliTelemetryMaxArchiveBundles <= 0 {
		return
	}
	entries, err := os.ReadDir(archiveRoot)
	if err != nil {
		return
	}
	var dirs []string
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), "cli-") {
			dirs = append(dirs, entry.Name())
		}
	}
	slices.Sort(dirs)
	excess := len(dirs) - cliTelemetryMaxArchiveBundles
	for i := range excess {
		dir := filepath.Join(archiveRoot, dirs[i])
		contents, err := os.ReadDir(dir)
		if err != nil || len(contents) != 1 || contents[0].Name() != "telemetry.jsonl" || !contents[0].Type().IsRegular() {
			continue
		}
		if err := os.Remove(filepath.Join(dir, "telemetry.jsonl")); err == nil {
			_ = os.Remove(dir)
		}
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func cliTelemetryPath() (string, error) {
	paths, err := commandAgentPaths()
	if err != nil {
		return "", err
	}
	return filepath.Join(paths.Home, "telemetry.jsonl"), nil
}

// telemetryReportCommandFamilies derives public roots and their immediate
// subcommands from the help catalog so CLI telemetry classifies known commands.
func telemetryReportCommandFamilies() map[string][]string {
	// help and version answer without a command entry of their own.
	families := map[string][]string{"help": nil, "version": nil}
	for _, command := range helpCommands {
		words := strings.Fields(command.Command)
		if len(words) == 0 {
			continue
		}
		family := words[0]
		subcommands := families[family]
		if len(words) > 1 {
			families[family] = append(subcommands, words[1])
			continue
		}
		families[family] = append(subcommands, command.Subcommands...)
	}
	return families
}

// telemetryInvocationApp resolves only stable configured identity. App roots
// and raw arguments never enter the telemetry stream.
func telemetryInvocationApp(args []string) *cliTelemetryApp {
	return telemetryInvocationAppFrom(args, ".")
}

func telemetryInvocationAppFrom(args []string, start string) *cliTelemetryApp {
	for index := 0; index < len(args); index++ {
		argument := args[index]
		if argument == "--" {
			break
		}
		if argument == "--app-root" {
			if index+1 >= len(args) {
				return nil
			}
			start = args[index+1]
			break
		}
		if strings.HasPrefix(argument, "--app-root=") {
			start = strings.TrimPrefix(argument, "--app-root=")
			break
		}
	}
	root, cfg, err := appcfg.DiscoverRoot(start)
	if err != nil || root == "" {
		return nil
	}
	return &cliTelemetryApp{ID: cfg.AppID(), Name: cfg.Name}
}

func telemetryCommand(args []string) string {
	if _, help := helpRequestTopics(args); len(args) == 0 || help {
		return "help"
	}
	root := canonicalCommandName(args[0])
	subcommands, known := telemetryReportCommandFamilies()[root]
	if !known {
		return "unknown"
	}
	if len(args) > 1 && slices.Contains(subcommands, args[1]) {
		return root + " " + args[1]
	}
	// These parsers accept interspersed flags before the subcommand.
	var action string
	switch root {
	case "framework":
		if opts, err := parseFrameworkArgs(args[1:]); err == nil {
			action = opts.Command
		}
	case "worktree":
		if opts, err := parseWorktreeArgs(args[1:]); err == nil {
			action = opts.Command
		}
	case "feature":
		if opts, err := parseFeatureArgs(args[1:]); err == nil {
			action = opts.Action
		}
	}
	if slices.Contains(subcommands, action) {
		return root + " " + action
	}
	return root
}

func telemetryMode(args []string) string {
	if _, help := helpRequestTopics(args); len(args) == 0 || help {
		return "oneshot"
	}
	switch args[0] {
	case "feature":
		if options, err := parseFeatureArgs(args[1:]); err == nil && options.Watch {
			return "long_running"
		}
	case "up":
		if opts, err := parseDevArgs(args[1:]); err == nil && !opts.Detach {
			return "long_running"
		}
	case "worker":
		if telemetryCommand(args) == "worker" {
			return "long_running"
		}
	case "system":
		// The agent daemon serves until stopped; agent restart/install/uninstall
		// and other system commands return.
		if len(args) > 1 && args[1] == "agent" {
			if _, err := parseAgentArgs(args[2:]); err == nil {
				return "long_running"
			}
		}
	case "logs":
		if opts, err := parseLogsArgs(args[1:]); err == nil && opts.Follow {
			return "long_running"
		}
	}
	return "oneshot"
}
