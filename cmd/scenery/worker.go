package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"scenery.sh/internal/app"
	"scenery.sh/internal/appconfig"
	"scenery.sh/internal/compiler"
	"scenery.sh/internal/devprocess"
	durablestore "scenery.sh/internal/durable/store"
	"scenery.sh/internal/envpolicy"
	"scenery.sh/internal/postgresdb"
)

type workerOptions struct {
	AppRoot   string
	Env       string
	LogFormat string
}

type workerDurableJobsOptions struct {
	AppRoot string
	Service string
	JobID   string
	Limit   int
	Action  string
	JSON    bool
}

type workerDurableJobsResponse struct {
	cliPayloadIdentity
	Service string             `json:"service"`
	DBPath  string             `json:"db_path"`
	Jobs    []durableJobRecord `json:"jobs,omitempty"`
	Job     *durableJobRecord  `json:"job,omitempty"`
	Events  []durableJobEvent  `json:"events,omitempty"`
	Action  string             `json:"action,omitempty"`
	OK      bool               `json:"ok,omitempty"`
}

type durableJobRecord struct {
	ID          string `json:"id"`
	TaskName    string `json:"task_name"`
	State       string `json:"state"`
	DedupeKey   string `json:"dedupe_key,omitempty"`
	Attempt     int    `json:"attempt"`
	MaxAttempts int    `json:"max_attempts"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
	CompletedAt string `json:"completed_at,omitempty"`
	ErrorCodec  string `json:"error_codec,omitempty"`
	Error       string `json:"error,omitempty"`
}

type durableJobEvent struct {
	Seq          int64  `json:"seq"`
	Attempt      int    `json:"attempt,omitempty"`
	EventType    string `json:"event_type"`
	PayloadCodec string `json:"payload_codec"`
	CreatedAt    string `json:"created_at"`
}

func workerCommand(args []string) error {
	if len(args) > 0 && args[0] == "durable" {
		return durableWorkerCommand(args[1:], os.Stdout)
	}
	opts, err := parseWorkerArgs(args)
	if err != nil {
		return err
	}
	if err := validateRuntimePlan(opts.AppRoot); err != nil {
		return err
	}
	return runWorkerFunc(opts)
}

var runWorkerFunc = runWorker
var runWorkerDurableJobsFunc = runWorkerDurableJobs

func durableWorkerCommand(args []string, stdout io.Writer) error {
	if len(args) >= 1 && args[0] == "jobs" {
		opts, err := parseWorkerDurableJobsArgs(args[1:])
		if err != nil {
			return err
		}
		return runWorkerDurableJobsFunc(opts, stdout)
	}
	return usageErrorf("scenery worker durable requires jobs")
}

func parseWorkerArgs(args []string) (workerOptions, error) {
	opts := workerOptions{LogFormat: "text"}
	flags := newCLIFlagSet("worker")
	flags.StringVar(&opts.AppRoot, "app-root", "", "")
	flags.StringVar(&opts.Env, "env", "", "")
	flags.StringVar(&opts.LogFormat, "log-format", opts.LogFormat, "")
	positionals, err := parseCLIFlags(flags, args)
	if err != nil {
		return workerOptions{}, err
	}
	if err := rejectCLIPositionals(positionals); err != nil {
		return workerOptions{}, err
	}
	opts.Env = strings.TrimSpace(opts.Env)
	if cliFlagSet(flags, "env") && opts.Env == "" {
		return workerOptions{}, usageErrorf("--env must not be empty")
	}
	if opts.LogFormat != "text" && opts.LogFormat != "json" {
		return workerOptions{}, usageErrorf("invalid --log-format %q", opts.LogFormat)
	}
	return opts, nil
}

func parseWorkerDurableJobsArgs(args []string) (workerDurableJobsOptions, error) {
	opts := workerDurableJobsOptions{Limit: 100}
	flags := newCLIFlagSet("worker durable jobs")
	flags.StringVar(&opts.AppRoot, "app-root", "", "")
	flags.StringVar(&opts.Service, "service", "", "")
	flags.IntVar(&opts.Limit, "limit", opts.Limit, "")
	registerJSONOutput(flags, &opts.JSON)
	positionals, err := parseCLIFlags(flags, args)
	if err != nil {
		return workerDurableJobsOptions{}, err
	}
	if len(positionals) == 0 {
		return workerDurableJobsOptions{}, usageErrorf("scenery worker durable jobs requires list, inspect, cancel, or retry")
	}
	opts.Action = positionals[0]
	switch opts.Action {
	case "list":
	case "inspect", "cancel", "retry":
		if len(positionals) < 2 {
			return workerDurableJobsOptions{}, usageErrorf("scenery worker durable jobs %s requires a job id", opts.Action)
		}
		opts.JobID = strings.TrimSpace(positionals[1])
		if opts.JobID == "" {
			return workerDurableJobsOptions{}, usageErrorf("job id must not be empty")
		}
		positionals = append(positionals[:1], positionals[2:]...)
	default:
		return workerDurableJobsOptions{}, usageErrorf("unknown scenery worker durable jobs command %q", opts.Action)
	}
	if len(positionals) > 1 {
		return workerDurableJobsOptions{}, usageErrorf("unexpected argument %q", positionals[1])
	}
	opts.Service = strings.TrimSpace(opts.Service)
	if opts.Limit < 1 || opts.Limit > 500 {
		return workerDurableJobsOptions{}, usageErrorf("--limit must be between 1 and 500")
	}
	if opts.Service == "" {
		return workerDurableJobsOptions{}, usageErrorf("--service is required")
	}
	return opts, nil
}

// runWorker builds the application's development bundle and runs its host
// in the foreground, outside a development session.
func runWorker(opts workerOptions) error {
	start, err := resolveAppRoot(opts.AppRoot)
	if err != nil {
		return err
	}
	root, cfg, err := app.DiscoverRoot(start)
	if err != nil {
		return err
	}
	compiled, err := compiler.Compile(root)
	if err != nil {
		return err
	}
	if !compiled.Valid() {
		return invalidGraphError(compiled)
	}
	resolvedEnv, err := cfg.ResolveEnv(opts.Env)
	if err != nil {
		return err
	}
	ctx := context.Background()
	bundle, err := buildWorkerBundle(ctx, compiled, "development", "", false)
	if err != nil {
		return err
	}
	if bundle.Auth != nil {
		bundle.Auth.DevBootstrap.Enabled = resolvedEnv.DevBootstrap
	}
	directory, err := os.MkdirTemp("", "app-bundle-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(directory) }()
	output := filepath.Join(directory, "bundle")
	if err := writeWorkerBundle(ctx, bundle, output); err != nil {
		return err
	}
	return startWorkerApp(root, cfg, compiled.SQLRequirements, compiled.Manifest, filepath.Join(output, "scenery-kernel"), opts)
}

func startWorkerApp(root string, cfg app.Config, requirements compiler.SQLRequirements, manifest *compiler.Manifest, binary string, opts workerOptions) (returnErr error) {
	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	cmd := commandTreeContext(ctx, binary)
	cmd.Dir = root
	env, err := appProcessEnv(root, cfg, requirements, opts.LogFormat, opts.Env)
	if err != nil {
		return err
	}
	lease, err := storageTaskLease(ctx, env)
	if err != nil {
		return err
	}
	if lease != nil {
		defer func() { returnErr = errors.Join(returnErr, lease.Close()) }()
	}
	cmd.Env = env
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = nil
	configuration, err := applicationConfigInput(ctx, root, cfg, opts.Env, manifest)
	if err != nil {
		return err
	}
	started, abandon, err := devprocess.AttachPrivateInput(cmd, configuration)
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		abandon()
		return err
	}
	started()
	err = cmd.Wait()
	if ctx.Err() != nil {
		return nil
	}
	if err != nil {
		return fmt.Errorf("scenery worker exited: %w", err)
	}
	return nil
}

func runWorkerDurableJobs(opts workerDurableJobsOptions, stdout io.Writer) error {
	root, cfg, db, databaseURL, service, err := openWorkerDurableStore(opts.AppRoot, opts.Service)
	if err != nil {
		return err
	}
	_ = root
	_ = cfg
	defer func() { _ = db.Close() }()
	resp := workerDurableJobsResponse{
		cliPayloadIdentity: newCLIPayloadIdentity("scenery.durable.jobs"),
		Service:            service,
		DBPath:             postgresdb.RedactURL(databaseURL),
		Action:             opts.Action,
	}
	switch opts.Action {
	case "list":
		jobs, err := db.ListJobs(context.Background(), opts.Limit)
		if err != nil {
			return err
		}
		for _, job := range jobs {
			resp.Jobs = append(resp.Jobs, durableJobRecordFromStore(job))
		}
	case "inspect":
		job, ok, err := db.GetJob(context.Background(), opts.JobID)
		if err != nil {
			return err
		}
		if !ok {
			return usageErrorf("durable job %q not found", opts.JobID)
		}
		record := durableJobRecordFromStore(job)
		resp.Job = &record
		events, err := db.JobEvents(context.Background(), opts.JobID)
		if err != nil {
			return err
		}
		for _, event := range events {
			resp.Events = append(resp.Events, durableJobEventFromStore(event))
		}
	case "cancel":
		if err := db.CancelJob(context.Background(), opts.JobID); err != nil {
			return err
		}
		resp.OK = true
	case "retry":
		if err := db.RetryJob(context.Background(), opts.JobID); err != nil {
			return err
		}
		resp.OK = true
	default:
		return usageErrorf("unknown durable jobs action %q", opts.Action)
	}
	if opts.JSON {
		return writeCLIJSON(stdout, resp)
	}
	switch opts.Action {
	case "list":
		for _, job := range resp.Jobs {
			_, _ = fmt.Fprintf(stdout, "%s\t%s\t%s\n", job.ID, job.TaskName, job.State)
		}
	case "inspect":
		_, _ = fmt.Fprintf(stdout, "%s\t%s\t%s\n", resp.Job.ID, resp.Job.TaskName, resp.Job.State)
	default:
		_, _ = fmt.Fprintf(stdout, "%s %s\n", opts.Action, opts.JobID)
	}
	return nil
}

func openWorkerDurableStore(appRoot, serviceName string) (string, app.Config, *durablestore.Store, string, string, error) {
	start, err := resolveAppRoot(appRoot)
	if err != nil {
		return "", app.Config{}, nil, "", "", err
	}
	root, cfg, err := app.DiscoverRoot(start)
	if err != nil {
		return "", app.Config{}, nil, "", "", err
	}
	service, err := durablestore.NormalizeServiceName(serviceName)
	if err != nil {
		return "", app.Config{}, nil, "", "", err
	}
	databaseURL, err := durableDatabaseURLForCLI(root, cfg, service)
	if err != nil {
		return "", app.Config{}, nil, "", "", err
	}
	db, err := durablestore.Open(context.Background(), service, databaseURL, durablestore.Options{})
	if err != nil {
		return "", app.Config{}, nil, "", "", err
	}
	return root, cfg, db, databaseURL, service, nil
}

func durableDatabaseURLForCLI(root string, cfg app.Config, service string) (string, error) {
	env := envpolicy.Environ()
	if value := lookupEnvValue(env, appDatabaseURLEnv); strings.TrimSpace(value) != "" {
		return strings.TrimSpace(value), nil
	}
	if value := lookupEnvValue(env, postgresdb.RegistryEnv); strings.TrimSpace(value) != "" {
		registry, err := postgresdb.DecodeRegistry(value)
		if err == nil && strings.TrimSpace(registry.URL) != "" {
			return registry.URL, nil
		}
	}
	// The development runtime keeps its durable rows in the worktree's managed
	// database; resolve it exactly as the db commands do.
	database, err := resolvePostgresDatabaseForCLI(context.Background(), root, cfg)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(database.URL) != "" {
		return database.URL, nil
	}
	return "", fmt.Errorf("durable store of service %s needs an external database; configure %s for the environment", service, appconfig.SQLDatabaseURLKey)
}

func durableJobRecordFromStore(job durablestore.JobDetail) durableJobRecord {
	return durableJobRecord{
		ID:          job.ID,
		TaskName:    job.TaskName,
		State:       job.State,
		DedupeKey:   job.DedupeKey,
		Attempt:     job.Attempt,
		MaxAttempts: job.MaxAttempts,
		CreatedAt:   job.CreatedAt,
		UpdatedAt:   job.UpdatedAt,
		CompletedAt: job.CompletedAt,
		ErrorCodec:  job.ErrorCodec,
		Error:       string(job.ErrorBlob),
	}
}

func durableJobEventFromStore(event durablestore.JobEvent) durableJobEvent {
	return durableJobEvent{
		Seq:          event.Seq,
		Attempt:      event.Attempt,
		EventType:    event.EventType,
		PayloadCodec: event.PayloadCodec,
		CreatedAt:    event.CreatedAt,
	}
}
