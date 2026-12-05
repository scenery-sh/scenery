package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	localagent "scenery.sh/internal/agent"
	"scenery.sh/internal/postgresdb"
	"scenery.sh/internal/postgresname"
)

const harnessDurableLeaseProbeName = "durable lease release, PG recovery, cancel causes, terminal timeouts, and on_failure"

func runHarnessDurableLeaseProbeStep(ctx context.Context, repo string) harnessStep {
	started := time.Now()
	proof, err := runHarnessDurableLeaseProbe(ctx, repo)
	step := harnessStep{
		Name:       harnessDurableLeaseProbeName,
		Summary:    proof,
		OK:         err == nil,
		DurationMS: time.Since(started).Milliseconds(),
	}
	if err != nil {
		step.Error = err.Error()
	}
	return step
}

// Proves durable execution lifecycle end-to-end against a real Host, Go worker,
// and managed PostgreSQL:
//  1. Dropping the Host's PostgreSQL connection mid-attempt does not abort the
//     handler; the Host reconnects, renews the lease, and stores the result.
//  2. Stopping the Host through the dev supervisor (`scenery down`) delivers
//     `scenery.CancelShutdown` to the handler, records `job.lease_released`,
//     returns the attempt, and completes promptly after restart.
//  3. Attempt timeouts are terminal by default (`retry.on_timeout` omitted):
//     the handler observes `scenery.CancelTimeout`, the job fails at attempt=1
//     without burning remaining attempts, and `on_failure` runs atomically.
//  4. Opting into `retry { on_timeout = true }` retries timed-out attempts.
//  5. Exhausting handler failures triggers `on_failure` with reason="exhausted".
//  6. Losing a lease delivers `scenery.CancelLeaseLost` to the running handler.
func runHarnessDurableLeaseProbe(parent context.Context, repo string) (proof map[string]any, resultErr error) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
	defer cancel()
	proof = map[string]any{}
	if !harnessDockerAvailable(ctx) {
		return proof, errors.New("docker unavailable; durable lease release probe did not run")
	}
	base, err := os.MkdirTemp("", "scenery-durable-lease-")
	if err != nil {
		return proof, err
	}
	proof["owned_fixture_root"] = base
	root, home := filepath.Join(base, "app"), filepath.Join(base, "home")
	p := &worktreeRuntimeProbe{
		ctx:    ctx,
		repo:   repo,
		root:   base,
		home:   home,
		binary: harnessLocalSceneryBinaryPath(repo),
		env:    harnessAppEnv(home),
	}
	restore := patchEnv(map[string]*string{"SCENERY_AGENT_HOME": stringPtr(home), "DATABASE_URL": nil})
	defer restore()
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 60*time.Second)
		defer stop()
		_, downErr := p.runWithContext(cleanup, repo, p.binary, "down", "--app-root", root, "-o", "json")
		record, recordErr := p.record(root)
		var databaseErr error
		if recordErr == nil {
			databaseErr = cleanupHarnessWorktreePostgres(cleanup, root, record.AppID)
		} else if !errors.Is(recordErr, os.ErrNotExist) {
			databaseErr = recordErr
		}
		cleanupErr := errors.Join(downErr, databaseErr)
		resultErr = errors.Join(resultErr, cleanupErr)
		if resultErr == nil {
			resultErr = os.RemoveAll(base)
		}
	}()

	if err := p.prepareGitWorktrees(root, filepath.Join(base, "unused-worktree")); err != nil {
		return proof, err
	}
	stateDir := filepath.Join(root, "durable-probe-state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return proof, err
	}
	if err := prepareDurableLeaseFixture(root, stateDir); err != nil {
		return proof, err
	}
	if _, err := p.run(root, p.binary, "provider", "lock", "--app-root", root, "-o", "json"); err != nil {
		return proof, err
	}
	for _, target := range []string{"contracts", "typescript_client.public_api"} {
		if _, err := p.run(root, p.binary, "generate", "--target", target, "--app-root", root, "-o", "json"); err != nil {
			return proof, err
		}
	}

	started, err := p.up(root)
	if err != nil {
		return proof, err
	}
	record, err := p.record(root)
	if err != nil || record.Postgres == nil {
		return proof, fmt.Errorf("fixture Postgres allocation missing: %v", err)
	}
	paths, err := localagent.PathsForWorktree(home, root)
	if err != nil {
		return proof, err
	}
	database := postgresname.DatabaseNameFor(record.AppID, paths.AppRoot)
	openDB := func() (*sql.DB, error) {
		rec, err := p.record(root)
		if err != nil || rec.Postgres == nil {
			return nil, fmt.Errorf("fixture Postgres allocation missing: %v", err)
		}
		return postgresdb.Open(ctx, worktreePostgresURL(rec.Postgres, database))
	}

	client := &http.Client{Timeout: 15 * time.Second}
	defer client.CloseIdleConnections()
	enqueue := func(path, bookID string) error {
		resp, err := client.Post(worktreeProbeAPI(started)+path, "application/json", strings.NewReader(fmt.Sprintf(`{"book_id":%q}`, bookID)))
		if err != nil {
			return fmt.Errorf("enqueue %s: %w", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusAccepted {
			return fmt.Errorf("enqueue %s returned %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
		}
		return nil
	}

	db, err := openDB()
	if err != nil {
		return proof, err
	}

	// 1. PG connection drop during an active attempt: terminate the Host's
	// backend connection while the job runs, wait past a heartbeat cycle, then
	// release the gate and assert the job still succeeds and stores its result.
	if err := enqueue("/pg-drop-work", "pg-drop"); err != nil {
		_ = db.Close()
		return proof, err
	}
	pgDropJobID, err := waitForDurableTaskState(ctx, db, "library.pg_drop_work/v1", "running", 1, 20*time.Second)
	if err != nil {
		_ = db.Close()
		return proof, fmt.Errorf("pg-drop job did not start running: %w", err)
	}
	var terminated int
	if err := db.QueryRowContext(
		ctx,
		`SELECT count(*) FROM (SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()) t`,
	).Scan(&terminated); err != nil {
		_ = db.Close()
		return proof, fmt.Errorf("terminate host PG connections: %w", err)
	}
	proof["pg_drop_terminated_backends"] = terminated
	if terminated < 1 {
		_ = db.Close()
		return proof, fmt.Errorf("expected at least 1 Host PG backend to terminate, got %d", terminated)
	}
	// Wait longer than one heartbeat period (lease=2s -> heartbeat~667ms) so the
	// Host must reconnect and renew its lease across the dropped socket.
	time.Sleep(1100 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(stateDir, "pg-drop.ok"), []byte("ok\n"), 0o600); err != nil {
		_ = db.Close()
		return proof, err
	}
	if _, err := waitForDurableTaskState(ctx, db, "library.pg_drop_work/v1", "succeeded", 1, 20*time.Second); err != nil {
		_ = db.Close()
		return proof, fmt.Errorf("pg-drop job did not succeed after PG disconnect: %w", err)
	}
	proof["pg_drop_job_id"] = pgDropJobID

	// 2. Default terminal timeout: attempts=3 without retry.on_timeout must
	// cancel with CancelTimeout, fail at attempt=1, emit job.timed_out, and
	// trigger on_failure atomically with reason="timeout".
	if err := enqueue("/timeout-terminal", "timeout-terminal"); err != nil {
		_ = db.Close()
		return proof, err
	}
	timeoutTermID, err := waitForDurableTaskState(ctx, db, "library.timeout_terminal/v1", "failed", 1, 20*time.Second)
	if err != nil {
		_ = db.Close()
		return proof, fmt.Errorf("timeout-terminal did not fail at attempt=1: %w", err)
	}
	proof["timeout_terminal_job_id"] = timeoutTermID
	timeoutCause, err := waitForStateFile(ctx, filepath.Join(stateDir, "cause-timeout-terminal.txt"), 10*time.Second)
	if err != nil || timeoutCause != "timeout" {
		_ = db.Close()
		return proof, fmt.Errorf("timeout-terminal cancel cause = %q (err=%v), want timeout", timeoutCause, err)
	}
	var timedOutEvents int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM scenery.durable_job_events WHERE job_id = $1 AND event_type = 'job.timed_out'`, timeoutTermID).Scan(&timedOutEvents); err != nil || timedOutEvents != 1 {
		_ = db.Close()
		return proof, fmt.Errorf("timeout-terminal job.timed_out events = %d (err=%v), want 1", timedOutEvents, err)
	}
	timeoutHookRaw, err := waitForStateFile(ctx, filepath.Join(stateDir, "failed-timeout-terminal.json"), 15*time.Second)
	if err != nil {
		_ = db.Close()
		return proof, fmt.Errorf("on_failure did not run for timeout-terminal: %w", err)
	}
	var timeoutHook durableFailureRecord
	if err := json.Unmarshal([]byte(timeoutHookRaw), &timeoutHook); err != nil {
		_ = db.Close()
		return proof, fmt.Errorf("decode timeout on_failure payload: %w", err)
	}
	if timeoutHook.JobID != timeoutTermID || timeoutHook.TaskName != "library.timeout_terminal/v1" ||
		timeoutHook.Attempt != 1 || timeoutHook.Reason != "timeout" || timeoutHook.Input.BookID != "timeout-terminal" {
		_ = db.Close()
		return proof, fmt.Errorf("unexpected timeout on_failure payload: %+v", timeoutHook)
	}
	proof["timeout_on_failure"] = timeoutHook

	// 3. Opt-in retry { on_timeout = true }: attempt 1 times out, attempt 2 succeeds.
	if err := enqueue("/timeout-retry", "timeout-retry"); err != nil {
		_ = db.Close()
		return proof, err
	}
	timeoutRetryID, err := waitForDurableTaskState(ctx, db, "library.timeout_retry/v1", "succeeded", 2, 20*time.Second)
	if err != nil {
		_ = db.Close()
		return proof, fmt.Errorf("timeout-retry did not succeed on attempt 2: %w", err)
	}
	proof["timeout_retry_job_id"] = timeoutRetryID

	// 4. Exhausted handler failures trigger on_failure with reason="exhausted".
	if err := enqueue("/always-fail", "always-fail"); err != nil {
		_ = db.Close()
		return proof, err
	}
	exhaustedID, err := waitForDurableTaskState(ctx, db, "library.always_fail/v1", "failed", 2, 20*time.Second)
	if err != nil {
		_ = db.Close()
		return proof, fmt.Errorf("always-fail did not fail at attempt 2: %w", err)
	}
	exhaustedHookRaw, err := waitForStateFile(ctx, filepath.Join(stateDir, "failed-always-fail.json"), 15*time.Second)
	if err != nil {
		_ = db.Close()
		return proof, fmt.Errorf("on_failure did not run for always-fail: %w", err)
	}
	var exhaustedHook durableFailureRecord
	if err := json.Unmarshal([]byte(exhaustedHookRaw), &exhaustedHook); err != nil {
		_ = db.Close()
		return proof, fmt.Errorf("decode exhausted on_failure payload: %w", err)
	}
	if exhaustedHook.JobID != exhaustedID || exhaustedHook.Attempt != 2 || exhaustedHook.Reason != "exhausted" || exhaustedHook.Input.BookID != "always-fail" {
		_ = db.Close()
		return proof, fmt.Errorf("unexpected exhausted on_failure payload: %+v", exhaustedHook)
	}
	proof["exhausted_on_failure"] = exhaustedHook

	// 5. Lease loss delivers CancelLeaseLost to the running handler.
	if err := enqueue("/lease-loss", "lease-loss"); err != nil {
		_ = db.Close()
		return proof, err
	}
	leaseLossID, err := waitForDurableTaskState(ctx, db, "library.lease_loss/v1", "running", 1, 20*time.Second)
	if err != nil {
		_ = db.Close()
		return proof, fmt.Errorf("lease-loss job did not start running: %w", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE scenery.durable_jobs SET lease_id = 'stolen-lease' WHERE id = $1`, leaseLossID); err != nil {
		_ = db.Close()
		return proof, fmt.Errorf("steal lease in postgres: %w", err)
	}
	leaseLostCause, err := waitForStateFile(ctx, filepath.Join(stateDir, "cause-lease-loss.txt"), 10*time.Second)
	if err != nil || leaseLostCause != "lease_lost" {
		_ = db.Close()
		return proof, fmt.Errorf("lease-loss cancel cause = %q (err=%v), want lease_lost", leaseLostCause, err)
	}
	proof["lease_lost_cancel_cause"] = leaseLostCause

	// 6. Stop the supervisor while long_work is actively running. The Host must
	// deliver CancelShutdown, release the lease, record job.lease_released, and
	// complete the redelivered job promptly after restart.
	if err := enqueue("/long-work", "probe-job"); err != nil {
		_ = db.Close()
		return proof, err
	}
	jobID, err := waitForDurableTaskState(ctx, db, "library.long_work/v1", "running", 1, 20*time.Second)
	_ = db.Close()
	if err != nil {
		return proof, fmt.Errorf("durable job did not start running: %w", err)
	}
	proof["job_id"] = jobID

	stopStarted := time.Now()
	if _, err := p.run(root, p.binary, "down", "--app-root", root, "-o", "json"); err != nil {
		return proof, fmt.Errorf("stop supervisor during durable attempt: %w", err)
	}
	proof["stop_duration_ms"] = time.Since(stopStarted).Milliseconds()
	shutdownCause, err := waitForStateFile(ctx, filepath.Join(stateDir, "cause-long-work.txt"), 5*time.Second)
	if err != nil || shutdownCause != "shutdown" {
		return proof, fmt.Errorf("long-work cancel cause on down = %q (err=%v), want shutdown", shutdownCause, err)
	}
	proof["shutdown_cancel_cause"] = shutdownCause

	if err := os.WriteFile(filepath.Join(stateDir, "durable-release.ok"), []byte("ok\n"), 0o600); err != nil {
		return proof, err
	}
	restartStarted := time.Now()
	if _, err := p.up(root); err != nil {
		return proof, fmt.Errorf("restart supervisor after durable interruption: %w", err)
	}
	db, err = openDB()
	if err != nil {
		return proof, err
	}
	defer func() { _ = db.Close() }()

	var releasedEvents int
	if err := db.QueryRowContext(
		ctx,
		`SELECT count(*) FROM scenery.durable_job_events WHERE job_id = $1 AND event_type = 'job.lease_released'`,
		jobID,
	).Scan(&releasedEvents); err != nil {
		return proof, fmt.Errorf("query durable_job_events: %w", err)
	}
	proof["lease_released_events"] = releasedEvents
	if releasedEvents != 1 {
		return proof, fmt.Errorf("expected 1 job.lease_released event for %s, got %d", jobID, releasedEvents)
	}

	if _, err := waitForDurableTaskState(ctx, db, "library.long_work/v1", "succeeded", 1, 20*time.Second); err != nil {
		return proof, fmt.Errorf("redelivered durable job did not succeed promptly: %w", err)
	}
	proof["redelivery_completion_ms"] = time.Since(restartStarted).Milliseconds()
	return proof, nil
}

type durableFailureRecord struct {
	JobID    string `json:"job_id"`
	TaskName string `json:"task_name"`
	Attempt  int32  `json:"attempt"`
	Reason   string `json:"reason"`
	Error    string `json:"error"`
	Input    struct {
		BookID string `json:"book_id"`
	} `json:"input"`
}

func waitForStateFile(ctx context.Context, path string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(path); err == nil && len(bytes.TrimSpace(raw)) > 0 {
			return strings.TrimSpace(string(raw)), nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return "", fmt.Errorf("timed out waiting for %s", filepath.Base(path))
}

func waitForDurableTaskState(ctx context.Context, db *sql.DB, taskName, wantState string, wantAttempt int, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	var lastState string
	var lastAttempt int
	var lastErr error
	for time.Now().Before(deadline) {
		var id, state string
		var attempt int
		err := db.QueryRowContext(
			ctx,
			`SELECT id, state, attempt FROM scenery.durable_jobs WHERE task_name = $1 ORDER BY created_at DESC LIMIT 1`,
			taskName,
		).Scan(&id, &state, &attempt)
		if err == nil {
			lastErr = nil
			lastState, lastAttempt = state, attempt
			if state == wantState && attempt == wantAttempt {
				return id, nil
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return "", fmt.Errorf("timed out waiting for %s state=%s attempt=%d (last state=%q attempt=%d err=%v)", taskName, wantState, wantAttempt, lastState, lastAttempt, lastErr)
}

func prepareDurableLeaseFixture(root, stateDir string) error {
	appPath := filepath.Join(root, "app.scn")
	app, err := os.ReadFile(appPath)
	if err != nil {
		return err
	}
	app = bytes.Replace(app, []byte("database = data_source.library"), []byte("database = data_source.library\n    tasks    = execution_engine.probe"), 1)
	app = append(app, []byte(`
provider "durable" { source = "registry.scenery.dev/core/durable" }
execution_engine "probe" {
  provider             = provider.durable
  lifecycle            = "managed"
  require_capabilities = ["execution.durable/v1"]
}
`)...)
	if err := os.WriteFile(appPath, app, 0o600); err != nil {
		return err
	}

	pkgPath := filepath.Join(root, "library/package.scn")
	pkg, err := os.ReadFile(pkgPath)
	if err != nil {
		return err
	}
	pkg = append(pkg, []byte(`
input "tasks" {
  type     = resource_ref("execution_engine")
  phase    = "deployment"
  requires = ["execution.durable/v1"]
}
record "work_failed_input" {
  field "job_id" { type = string }
  field "task_name" { type = string }
  field "attempt" { type = int32 }
  field "reason" { type = string }
  field "error" { type = string }
  field "input" { type = record.lookup }
}
operation "work_failed" {
  service = service.library
  input   = record.work_failed_input
  handler { method = "WorkFailed" }
  result "done" { type = std.type.unit }
}
execution "work_failed_durable" {
  operation     = operation.work_failed
  mode          = "durable"
  engine        = var.tasks
  external_name = "library.work_failed/v1"
  revision      = 1
  timeout       = "30s"
  lease         = "15s"
  attempts      = 2
  retry { strategy = "none" }
  retention {
    success = "1h"
    failure = "1h"
  }
}
operation "long_work" {
  service = service.library
  input   = record.lookup
  handler { method = "LongWork" }
  result "done" { type = std.type.unit }
}
execution "long_work_durable" {
  operation     = operation.long_work
  mode          = "durable"
  engine        = var.tasks
  external_name = "library.long_work/v1"
  revision      = 1
  timeout       = "10m"
  lease         = "5m"
  attempts      = 1
  retry {
    strategy = "exponential"
    initial  = "100ms"
    factor   = 2
    maximum  = "1s"
  }
  retention {
    success = "1h"
    failure = "1h"
  }
}
binding "long_work_http" {
  gateway        = var.gateway
  operation      = operation.long_work
  execution      = execution.long_work_durable
  protocol       = "http"
  delivery       = "enqueue"
  exposure       = "internet"
  authentication = std.authentication.none
  authorization  = std.authorization.public
  pipeline       = std.pipeline.empty
  http {
    method        = "POST"
    path          = "/long-work"
    codec_profile = std.codec.http_json_v1
    body {
      codec = "json"
      to    = operation.long_work.input
    }
    response "accepted" {
      when   = dispatch.enqueued
      status = 202
      body {
        codec = "json"
        from  = dispatch.receipt
      }
    }
  }
}
operation "pg_drop_work" {
  service = service.library
  input   = record.lookup
  handler { method = "PgDropWork" }
  result "done" { type = std.type.unit }
}
execution "pg_drop_work_durable" {
  operation     = operation.pg_drop_work
  mode          = "durable"
  engine        = var.tasks
  external_name = "library.pg_drop_work/v1"
  revision      = 1
  timeout       = "30s"
  lease         = "2s"
  attempts      = 1
  retry { strategy = "none" }
  retention {
    success = "1h"
    failure = "1h"
  }
}
binding "pg_drop_work_http" {
  gateway        = var.gateway
  operation      = operation.pg_drop_work
  execution      = execution.pg_drop_work_durable
  protocol       = "http"
  delivery       = "enqueue"
  exposure       = "internet"
  authentication = std.authentication.none
  authorization  = std.authorization.public
  pipeline       = std.pipeline.empty
  http {
    method        = "POST"
    path          = "/pg-drop-work"
    codec_profile = std.codec.http_json_v1
    body {
      codec = "json"
      to    = operation.pg_drop_work.input
    }
    response "accepted" {
      when   = dispatch.enqueued
      status = 202
      body {
        codec = "json"
        from  = dispatch.receipt
      }
    }
  }
}
operation "timeout_terminal" {
  service = service.library
  input   = record.lookup
  handler { method = "TimeoutTerminal" }
  result "done" { type = std.type.unit }
}
execution "timeout_terminal_durable" {
  operation     = operation.timeout_terminal
  mode          = "durable"
  engine        = var.tasks
  external_name = "library.timeout_terminal/v1"
  revision      = 1
  timeout       = "1s"
  lease         = "1s"
  attempts      = 3
  retry {
    strategy = "exponential"
    initial  = "100ms"
    factor   = 2
    maximum  = "500ms"
  }
  retention {
    success = "1h"
    failure = "1h"
  }
  on_failure { execution = execution.work_failed_durable }
}
binding "timeout_terminal_http" {
  gateway        = var.gateway
  operation      = operation.timeout_terminal
  execution      = execution.timeout_terminal_durable
  protocol       = "http"
  delivery       = "enqueue"
  exposure       = "internet"
  authentication = std.authentication.none
  authorization  = std.authorization.public
  pipeline       = std.pipeline.empty
  http {
    method        = "POST"
    path          = "/timeout-terminal"
    codec_profile = std.codec.http_json_v1
    body {
      codec = "json"
      to    = operation.timeout_terminal.input
    }
    response "accepted" {
      when   = dispatch.enqueued
      status = 202
      body {
        codec = "json"
        from  = dispatch.receipt
      }
    }
  }
}
operation "timeout_retry" {
  service = service.library
  input   = record.lookup
  handler { method = "TimeoutRetry" }
  result "done" { type = std.type.unit }
}
execution "timeout_retry_durable" {
  operation     = operation.timeout_retry
  mode          = "durable"
  engine        = var.tasks
  external_name = "library.timeout_retry/v1"
  revision      = 1
  timeout       = "1s"
  lease         = "1s"
  attempts      = 2
  retry {
    strategy   = "exponential"
    initial    = "100ms"
    factor     = 2
    maximum    = "500ms"
    on_timeout = true
  }
  retention {
    success = "1h"
    failure = "1h"
  }
}
binding "timeout_retry_http" {
  gateway        = var.gateway
  operation      = operation.timeout_retry
  execution      = execution.timeout_retry_durable
  protocol       = "http"
  delivery       = "enqueue"
  exposure       = "internet"
  authentication = std.authentication.none
  authorization  = std.authorization.public
  pipeline       = std.pipeline.empty
  http {
    method        = "POST"
    path          = "/timeout-retry"
    codec_profile = std.codec.http_json_v1
    body {
      codec = "json"
      to    = operation.timeout_retry.input
    }
    response "accepted" {
      when   = dispatch.enqueued
      status = 202
      body {
        codec = "json"
        from  = dispatch.receipt
      }
    }
  }
}
operation "always_fail" {
  service = service.library
  input   = record.lookup
  handler { method = "AlwaysFail" }
  result "done" { type = std.type.unit }
}
execution "always_fail_durable" {
  operation     = operation.always_fail
  mode          = "durable"
  engine        = var.tasks
  external_name = "library.always_fail/v1"
  revision      = 1
  timeout       = "10s"
  lease         = "5s"
  attempts      = 2
  retry {
    strategy = "exponential"
    initial  = "100ms"
    factor   = 2
    maximum  = "500ms"
  }
  retention {
    success = "1h"
    failure = "1h"
  }
  on_failure { execution = execution.work_failed_durable }
}
binding "always_fail_http" {
  gateway        = var.gateway
  operation      = operation.always_fail
  execution      = execution.always_fail_durable
  protocol       = "http"
  delivery       = "enqueue"
  exposure       = "internet"
  authentication = std.authentication.none
  authorization  = std.authorization.public
  pipeline       = std.pipeline.empty
  http {
    method        = "POST"
    path          = "/always-fail"
    codec_profile = std.codec.http_json_v1
    body {
      codec = "json"
      to    = operation.always_fail.input
    }
    response "accepted" {
      when   = dispatch.enqueued
      status = 202
      body {
        codec = "json"
        from  = dispatch.receipt
      }
    }
  }
}
operation "lease_loss" {
  service = service.library
  input   = record.lookup
  handler { method = "LeaseLoss" }
  result "done" { type = std.type.unit }
}
execution "lease_loss_durable" {
  operation     = operation.lease_loss
  mode          = "durable"
  engine        = var.tasks
  external_name = "library.lease_loss/v1"
  revision      = 1
  timeout       = "30s"
  lease         = "1500ms"
  attempts      = 1
  retry { strategy = "none" }
  retention {
    success = "1h"
    failure = "1h"
  }
}
binding "lease_loss_http" {
  gateway        = var.gateway
  operation      = operation.lease_loss
  execution      = execution.lease_loss_durable
  protocol       = "http"
  delivery       = "enqueue"
  exposure       = "internet"
  authentication = std.authentication.none
  authorization  = std.authorization.public
  pipeline       = std.pipeline.empty
  http {
    method        = "POST"
    path          = "/lease-loss"
    codec_profile = std.codec.http_json_v1
    body {
      codec = "json"
      to    = operation.lease_loss.input
    }
    response "accepted" {
      when   = dispatch.enqueued
      status = 202
      body {
        codec = "json"
        from  = dispatch.receipt
      }
    }
  }
}
`)...)
	if err := os.WriteFile(pkgPath, pkg, 0o600); err != nil {
		return err
	}

	handler := fmt.Sprintf(`package library

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	contract "example.com/library-desk/library/scenerycontract"
	"scenery.sh"
)

const probeStateDir = %q

func writeState(name, content string) {
	_ = os.WriteFile(filepath.Join(probeStateDir, name), []byte(content), 0o600)
}

func waitForGate(ctx context.Context, gate, causeFile string) error {
	deadline := time.NewTimer(60 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(filepath.Join(probeStateDir, gate)); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			if causeFile != "" {
				writeState(causeFile, string(scenery.CancelCause(ctx)))
			}
			return ctx.Err()
		case <-deadline.C:
			return nil
		case <-ticker.C:
		}
	}
}

func (s *Service) LongWork(ctx context.Context, _ contract.Lookup) (contract.LongWorkOutcome, error) {
	if err := waitForGate(ctx, "durable-release.ok", "cause-long-work.txt"); err != nil {
		return nil, err
	}
	return contract.LongWorkDone{}, nil
}

func (s *Service) PgDropWork(ctx context.Context, _ contract.Lookup) (contract.PgDropWorkOutcome, error) {
	if err := waitForGate(ctx, "pg-drop.ok", ""); err != nil {
		return nil, err
	}
	return contract.PgDropWorkDone{}, nil
}

func (s *Service) TimeoutTerminal(ctx context.Context, _ contract.Lookup) (contract.TimeoutTerminalOutcome, error) {
	<-ctx.Done()
	writeState("cause-timeout-terminal.txt", string(scenery.CancelCause(ctx)))
	return nil, ctx.Err()
}

func (s *Service) TimeoutRetry(ctx context.Context, _ contract.Lookup) (contract.TimeoutRetryOutcome, error) {
	marker := filepath.Join(probeStateDir, "timeout-retry-seen")
	if _, err := os.Stat(marker); err == nil {
		return contract.TimeoutRetryDone{}, nil
	}
	_ = os.WriteFile(marker, []byte("1"), 0o600)
	<-ctx.Done()
	return nil, ctx.Err()
}

func (s *Service) AlwaysFail(_ context.Context, _ contract.Lookup) (contract.AlwaysFailOutcome, error) {
	return nil, errors.New("intentional durable failure")
}

func (s *Service) LeaseLoss(ctx context.Context, _ contract.Lookup) (contract.LeaseLossOutcome, error) {
	<-ctx.Done()
	writeState("cause-lease-loss.txt", string(scenery.CancelCause(ctx)))
	return nil, ctx.Err()
}

func (s *Service) WorkFailed(_ context.Context, in contract.WorkFailedInput) (contract.WorkFailedOutcome, error) {
	raw, _ := json.Marshal(in)
	writeState("failed-"+in.Input.BookId+".json", string(raw))
	return contract.WorkFailedDone{}, nil
}
`, stateDir)
	return os.WriteFile(filepath.Join(root, "library/long_work.go"), []byte(handler), 0o600)
}
