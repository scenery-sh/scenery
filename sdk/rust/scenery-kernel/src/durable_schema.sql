
CREATE SCHEMA IF NOT EXISTS scenery;

CREATE TABLE IF NOT EXISTS scenery.durable_schema_migrations (
  version INTEGER PRIMARY KEY,
  name TEXT NOT NULL,
  checksum TEXT NOT NULL,
  applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS scenery.durable_tasks (
  service TEXT NOT NULL,
  name TEXT NOT NULL,
  version INTEGER NOT NULL DEFAULT 1,
  handler_ref TEXT NOT NULL,
  input_codec TEXT NOT NULL DEFAULT 'json',
  result_codec TEXT NOT NULL DEFAULT 'json',
  default_timeout_ms INTEGER NOT NULL DEFAULT 60000,
  default_lease_ms INTEGER NOT NULL DEFAULT 60000,
  max_attempts INTEGER NOT NULL DEFAULT 1,
  max_concurrency INTEGER NOT NULL DEFAULT 0,
  per_key_concurrency INTEGER NOT NULL DEFAULT 0,
  deduplication_retention_ms BIGINT NOT NULL DEFAULT 604800000,
  deduplication_conflict TEXT NOT NULL DEFAULT 'return_existing',
  retry_initial_ms INTEGER NOT NULL DEFAULT 1000,
  retry_max_ms INTEGER NOT NULL DEFAULT 60000,
  retry_backoff REAL NOT NULL DEFAULT 2.0,
  retry_jitter REAL NOT NULL DEFAULT 0.1,
  success_retention_ms BIGINT NOT NULL DEFAULT 604800000,
  failure_retention_ms BIGINT NOT NULL DEFAULT 2592000000,
  requirements_json JSONB NOT NULL DEFAULT '{}'::jsonb,
  enabled BOOLEAN NOT NULL DEFAULT true,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (service, name)
);

CREATE TABLE IF NOT EXISTS scenery.durable_jobs (
  service TEXT NOT NULL,
  id TEXT NOT NULL,
  task_name TEXT NOT NULL,
  task_version INTEGER NOT NULL DEFAULT 1,
  state TEXT NOT NULL CHECK (state IN ('staged', 'queued', 'running', 'succeeded', 'failed', 'canceled')),
  staged_expires_at TIMESTAMPTZ,
  stage_token_hash TEXT,
  staged_event_id TEXT,
  dedupe_key TEXT,
  dedupe_expires_at TIMESTAMPTZ,
  concurrency_key TEXT,
  priority INTEGER NOT NULL DEFAULT 0,
  run_after TIMESTAMPTZ NOT NULL DEFAULT now(),
  attempt INTEGER NOT NULL DEFAULT 0,
  max_attempts INTEGER NOT NULL DEFAULT 1,
  success_retention_ms BIGINT NOT NULL DEFAULT 604800000,
  failure_retention_ms BIGINT NOT NULL DEFAULT 2592000000,
  timeout_at TIMESTAMPTZ,
  deadline_at TIMESTAMPTZ,
  lease_id TEXT,
  lease_owner TEXT,
  lease_token_hash TEXT,
  lease_until TIMESTAMPTZ,
  input_codec TEXT NOT NULL DEFAULT 'json',
  input_blob BYTEA NOT NULL,
  result_codec TEXT,
  result_blob BYTEA,
  error_codec TEXT,
  error_blob BYTEA,
  requirements_json JSONB NOT NULL DEFAULT '{}'::jsonb,
  labels_json JSONB NOT NULL DEFAULT '{}'::jsonb,
  memo_json JSONB NOT NULL DEFAULT '{}'::jsonb,
  created_by TEXT,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  completed_at TIMESTAMPTZ,
  PRIMARY KEY (service, id),
  FOREIGN KEY (service, task_name) REFERENCES scenery.durable_tasks(service, name)
);

CREATE UNIQUE INDEX IF NOT EXISTS durable_jobs_dedupe_idx
ON scenery.durable_jobs(service, task_name, dedupe_key)
WHERE dedupe_key IS NOT NULL;

CREATE INDEX IF NOT EXISTS durable_jobs_ready_idx
ON scenery.durable_jobs(service, state, run_after, priority DESC, created_at, id);

CREATE INDEX IF NOT EXISTS durable_jobs_task_state_idx
ON scenery.durable_jobs(service, task_name, state, created_at);

CREATE INDEX IF NOT EXISTS durable_jobs_lease_idx
ON scenery.durable_jobs(service, lease_owner, lease_until);

CREATE TABLE IF NOT EXISTS scenery.durable_job_events (
  seq BIGSERIAL PRIMARY KEY,
  service TEXT NOT NULL,
  job_id TEXT NOT NULL,
  attempt INTEGER,
  event_type TEXT NOT NULL,
  payload_codec TEXT NOT NULL DEFAULT 'json',
  payload_blob BYTEA,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  FOREIGN KEY (service, job_id) REFERENCES scenery.durable_jobs(service, id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS durable_job_events_job_seq_idx
ON scenery.durable_job_events(service, job_id, seq);

CREATE INDEX IF NOT EXISTS durable_job_events_type_idx
ON scenery.durable_job_events(service, event_type, created_at);

CREATE TABLE IF NOT EXISTS scenery.durable_worker_tokens (
  service TEXT NOT NULL,
  id TEXT NOT NULL,
  name TEXT NOT NULL,
  token_hash TEXT NOT NULL,
  scopes_json JSONB NOT NULL DEFAULT '{}'::jsonb,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  expires_at TIMESTAMPTZ,
  disabled_at TIMESTAMPTZ,
  last_used_at TIMESTAMPTZ,
  PRIMARY KEY (service, id)
);

ALTER TABLE scenery.durable_tasks
  ADD COLUMN IF NOT EXISTS success_retention_ms BIGINT NOT NULL DEFAULT 604800000,
  ADD COLUMN IF NOT EXISTS failure_retention_ms BIGINT NOT NULL DEFAULT 2592000000,
  ADD COLUMN IF NOT EXISTS max_concurrency INTEGER NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS per_key_concurrency INTEGER NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS deduplication_retention_ms BIGINT NOT NULL DEFAULT 604800000,
  ADD COLUMN IF NOT EXISTS deduplication_conflict TEXT NOT NULL DEFAULT 'return_existing';

ALTER TABLE scenery.durable_jobs
  ADD COLUMN IF NOT EXISTS success_retention_ms BIGINT NOT NULL DEFAULT 604800000,
  ADD COLUMN IF NOT EXISTS failure_retention_ms BIGINT NOT NULL DEFAULT 2592000000,
  ADD COLUMN IF NOT EXISTS dedupe_expires_at TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS concurrency_key TEXT,
  ADD COLUMN IF NOT EXISTS staged_expires_at TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS stage_token_hash TEXT,
  ADD COLUMN IF NOT EXISTS staged_event_id TEXT;

DO $$
DECLARE
  c RECORD;
BEGIN
  FOR c IN
    SELECT conname
    FROM pg_constraint
    WHERE conrelid = 'scenery.durable_jobs'::regclass
      AND contype = 'c'
      AND pg_get_constraintdef(oid) LIKE '%queued%'
      AND pg_get_constraintdef(oid) NOT LIKE '%staged%'
  LOOP
    EXECUTE format('ALTER TABLE scenery.durable_jobs DROP CONSTRAINT %I', c.conname);
  END LOOP;
  IF NOT EXISTS (
    SELECT 1
    FROM pg_constraint
    WHERE conrelid = 'scenery.durable_jobs'::regclass
      AND conname = 'durable_jobs_state_check'
  ) THEN
    ALTER TABLE scenery.durable_jobs
      ADD CONSTRAINT durable_jobs_state_check
      CHECK (state IN ('staged', 'queued', 'running', 'succeeded', 'failed', 'canceled'));
  END IF;
END $$;

CREATE INDEX IF NOT EXISTS durable_jobs_staged_expires_idx
ON scenery.durable_jobs(staged_expires_at)
WHERE state = 'staged';

CREATE INDEX IF NOT EXISTS durable_jobs_staged_event_idx
ON scenery.durable_jobs(staged_event_id)
WHERE state = 'staged' AND staged_event_id IS NOT NULL;

-- One row per claimed schedule slot. A slot is the UTC instant its period
-- divides; whoever inserts it first runs it, so replicas never double-fire.
-- A running slot holds a renewable lease: a crashed replica's slot expires
-- instead of blocking its schedule. Rows are pruned after a day.
CREATE TABLE IF NOT EXISTS scenery.schedule_slots (
  service TEXT NOT NULL,
  schedule TEXT NOT NULL,
  slot_at TIMESTAMPTZ NOT NULL,
  state TEXT NOT NULL CHECK (state IN ('claimed', 'running', 'queued', 'skipped', 'done', 'replaced', 'expired')),
  owner TEXT NOT NULL,
  lease_until TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (service, schedule, slot_at)
);

-- At most one run of a schedule holds a lease at a time.
CREATE UNIQUE INDEX IF NOT EXISTS schedule_slots_running_idx
ON scenery.schedule_slots(service, schedule)
WHERE state = 'running';

CREATE INDEX IF NOT EXISTS schedule_slots_queued_idx
ON scenery.schedule_slots(service, schedule, slot_at)
WHERE state = 'queued';

CREATE INDEX IF NOT EXISTS schedule_slots_retention_idx
ON scenery.schedule_slots(slot_at);

CREATE TABLE IF NOT EXISTS scenery.domain_events (
  id TEXT PRIMARY KEY,
  event_name TEXT NOT NULL,
  event_address TEXT NOT NULL,
  publisher_service TEXT NOT NULL,
  state TEXT NOT NULL DEFAULT 'published' CHECK (state IN ('staged', 'published')),
  staged_expires_at TIMESTAMPTZ,
  stage_token_hash TEXT,
  dedupe_key TEXT,
  payload_blob BYTEA NOT NULL,
  metadata_json JSONB NOT NULL DEFAULT '{}'::jsonb,
  delivery_count INTEGER NOT NULL DEFAULT 0,
  created_by TEXT,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE scenery.domain_events
  ADD COLUMN IF NOT EXISTS state TEXT NOT NULL DEFAULT 'published',
  ADD COLUMN IF NOT EXISTS staged_expires_at TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS stage_token_hash TEXT;

DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1
    FROM pg_constraint
    WHERE conrelid = 'scenery.domain_events'::regclass
      AND conname = 'domain_events_state_check'
  ) THEN
    ALTER TABLE scenery.domain_events
      ADD CONSTRAINT domain_events_state_check
      CHECK (state IN ('staged', 'published'));
  END IF;
END $$;

CREATE UNIQUE INDEX IF NOT EXISTS domain_events_dedupe_idx
ON scenery.domain_events(event_name, dedupe_key)
WHERE dedupe_key IS NOT NULL;

CREATE INDEX IF NOT EXISTS domain_events_history_idx
ON scenery.domain_events(event_name, created_at DESC);

CREATE INDEX IF NOT EXISTS domain_events_staged_expires_idx
ON scenery.domain_events(staged_expires_at)
WHERE state = 'staged';

CREATE OR REPLACE FUNCTION scenery.commit_staged_job(
  p_service TEXT,
  p_job_id TEXT,
  p_token_hash TEXT
) RETURNS BOOLEAN
LANGUAGE plpgsql
AS $$
DECLARE
  v_updated INTEGER;
BEGIN
  UPDATE scenery.durable_jobs
  SET state = 'queued',
      staged_expires_at = NULL,
      stage_token_hash = NULL,
      updated_at = now()
  WHERE service = p_service
    AND id = p_job_id
    AND state = 'staged'
    AND stage_token_hash = p_token_hash
    AND staged_expires_at > now();
  GET DIAGNOSTICS v_updated = ROW_COUNT;
  IF v_updated > 0 THEN
    INSERT INTO scenery.durable_job_events (service, job_id, event_type, payload_blob)
    VALUES (p_service, p_job_id, 'job.created', '{}'::bytea);
    RETURN TRUE;
  END IF;
  RETURN FALSE;
END;
$$;

CREATE OR REPLACE FUNCTION scenery.commit_staged_event(
  p_event_id TEXT,
  p_token_hash TEXT
) RETURNS INTEGER
LANGUAGE plpgsql
AS $$
DECLARE
  v_events INTEGER;
  v_jobs INTEGER := 0;
BEGIN
  UPDATE scenery.domain_events
  SET state = 'published',
      staged_expires_at = NULL,
      stage_token_hash = NULL
  WHERE id = p_event_id
    AND state = 'staged'
    AND stage_token_hash = p_token_hash
    AND staged_expires_at > now();
  GET DIAGNOSTICS v_events = ROW_COUNT;
  IF v_events = 0 THEN
    RETURN -1;
  END IF;
  WITH promoted AS (
    UPDATE scenery.durable_jobs
    SET state = 'queued',
        staged_expires_at = NULL,
        stage_token_hash = NULL,
        updated_at = now()
    WHERE staged_event_id = p_event_id
      AND state = 'staged'
      AND stage_token_hash = p_token_hash
      AND staged_expires_at > now()
    RETURNING service, id
  ), recorded AS (
    INSERT INTO scenery.durable_job_events (service, job_id, event_type, payload_blob)
    SELECT service, id, 'job.created', '{}'::bytea FROM promoted
  )
  SELECT count(*) INTO v_jobs FROM promoted;
  RETURN v_jobs;
END;
$$;

CREATE TABLE IF NOT EXISTS scenery.assistant_conversations (
  conversation_digest TEXT PRIMARY KEY,
  assistant_address TEXT NOT NULL DEFAULT '',
  continuation_token TEXT NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS assistant_conversations_updated_idx
ON scenery.assistant_conversations(updated_at);

CREATE TABLE IF NOT EXISTS scenery.assistant_runs (
  assistant_address TEXT NOT NULL,
  principal_id TEXT NOT NULL,
  conversation_digest TEXT NOT NULL,
  run_id TEXT NOT NULL,
  principal_json JSONB,
  traceparent TEXT,
  started_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  last_active_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (assistant_address, principal_id, conversation_digest, run_id)
);

CREATE INDEX IF NOT EXISTS assistant_runs_last_active_idx
ON scenery.assistant_runs(last_active_at);

CREATE TABLE IF NOT EXISTS scenery.assistant_approvals (
  assistant_address TEXT NOT NULL,
  principal_id TEXT NOT NULL,
  conversation_digest TEXT NOT NULL,
  run_id TEXT NOT NULL,
  approval_id TEXT NOT NULL,
  token TEXT NOT NULL,
  capability TEXT NOT NULL,
  input_json JSONB,
  local_tool BOOLEAN NOT NULL DEFAULT false,
  decision TEXT NOT NULL CHECK (decision IN ('pending', 'approved', 'consumed', 'denied')),
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (assistant_address, principal_id, conversation_digest, run_id, approval_id),
  FOREIGN KEY (assistant_address, principal_id, conversation_digest, run_id)
    REFERENCES scenery.assistant_runs(assistant_address, principal_id, conversation_digest, run_id)
    ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS assistant_approvals_run_decision_idx
ON scenery.assistant_approvals(assistant_address, principal_id, conversation_digest, run_id, decision);

CREATE TABLE IF NOT EXISTS scenery.rate_limit_buckets (
  route_key TEXT NOT NULL,
  subject_key TEXT NOT NULL,
  tokens DOUBLE PRECISION NOT NULL,
  last_refill TIMESTAMPTZ NOT NULL,
  full_at TIMESTAMPTZ NOT NULL,
  last_allowed BOOLEAN NOT NULL DEFAULT true,
  retry_after_secs BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (route_key, subject_key)
);

CREATE INDEX IF NOT EXISTS rate_limit_buckets_full_at_idx
ON scenery.rate_limit_buckets(full_at);
