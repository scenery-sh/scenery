package main

import (
	"bytes"
	"context"
	"database/sql"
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

const harnessDurableLeaseProbeName = "durable lease release on dev supervisor stop"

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

// Proves that stopping the Host through the dev supervisor (`scenery down`)
// while a long durable attempt is in flight gives the Host enough grace to
// finish its drain window, record `job.lease_released`, return the attempt,
// and let the restarted Host claim and complete the job without stalling for
// the job's lease duration.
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
	gatePath := filepath.Join(root, "durable-release.ok")
	if err := prepareDurableLeaseFixture(root, gatePath); err != nil {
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
	endpoint := worktreeProbeAPI(started) + "/long-work"
	resp, err := client.Post(endpoint, "application/json", strings.NewReader(`{"book_id":"probe-job"}`))
	if err != nil {
		return proof, fmt.Errorf("enqueue durable job: %w", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return proof, fmt.Errorf("enqueue durable job returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	db, err := openDB()
	if err != nil {
		return proof, err
	}
	jobID, err := waitForDurableJobState(ctx, db, "running", 1, 20*time.Second)
	_ = db.Close()
	if err != nil {
		return proof, fmt.Errorf("durable job did not start running: %w", err)
	}
	proof["job_id"] = jobID

	// Stop the supervisor while the attempt is actively running (longer than
	// the Host's 5 s drain window). The Host must survive long enough to
	// release the lease and record `job.lease_released`.
	stopStarted := time.Now()
	if _, err := p.run(root, p.binary, "down", "--app-root", root, "-o", "json"); err != nil {
		return proof, fmt.Errorf("stop supervisor during durable attempt: %w", err)
	}
	proof["stop_duration_ms"] = time.Since(stopStarted).Milliseconds()

	// Allow the redelivered attempt to finish quickly once the Host restarts.
	if err := os.WriteFile(gatePath, []byte("ok\n"), 0o600); err != nil {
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

	// Because lease is 5m and attempts is 1, completing within 20s with
	// attempt=1 proves the job was returned with its attempt rather than
	// waiting out the lease or failing.
	if _, err := waitForDurableJobState(ctx, db, "succeeded", 1, 20*time.Second); err != nil {
		return proof, fmt.Errorf("redelivered durable job did not succeed promptly: %w", err)
	}
	proof["redelivery_completion_ms"] = time.Since(restartStarted).Milliseconds()
	return proof, nil
}

func waitForDurableJobState(ctx context.Context, db *sql.DB, wantState string, wantAttempt int, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	var lastState string
	var lastAttempt int
	var lastErr error
	for time.Now().Before(deadline) {
		var id, state string
		var attempt int
		err := db.QueryRowContext(
			ctx,
			`SELECT id, state, attempt FROM scenery.durable_jobs WHERE task_name = 'library.long_work/v1' ORDER BY created_at DESC LIMIT 1`,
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
	return "", fmt.Errorf("timed out waiting for state=%s attempt=%d (last state=%q attempt=%d err=%v)", wantState, wantAttempt, lastState, lastAttempt, lastErr)
}

func prepareDurableLeaseFixture(root, gatePath string) error {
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
`)...)
	if err := os.WriteFile(pkgPath, pkg, 0o600); err != nil {
		return err
	}

	handler := fmt.Sprintf(`package library

import (
	"context"
	"os"
	"time"

	contract "example.com/library-desk/library/scenerycontract"
)

func (s *Service) LongWork(ctx context.Context, _ contract.Lookup) (contract.LongWorkOutcome, error) {
	deadline := time.NewTimer(60 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(%q); err == nil {
			return contract.LongWorkDone{}, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return contract.LongWorkDone{}, nil
		case <-ticker.C:
		}
	}
}
`, gatePath)
	return os.WriteFile(filepath.Join(root, "library/long_work.go"), []byte(handler), 0o600)
}
