use std::collections::{BTreeMap, BTreeSet};
use std::sync::Arc;
use std::time::Duration;

use anyhow::{Context, Result, ensure};
use hyper::body::Incoming;
use hyper::{HeaderMap, Request, StatusCode};
use serde::Deserialize;
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use time::OffsetDateTime;
use tokio::sync::Notify;
use tokio::task::JoinSet;
use tokio::time::{Instant, interval, sleep, sleep_until, timeout};
use tokio_postgres::{Client, GenericClient, NoTls, Row};
use tokio_util::sync::CancellationToken;

use scenery_wire::CancelCause;

use crate::abi::Outcome;
use crate::auth::Claims;
use crate::durable_lifecycle::{
    AttemptCompletion, TIMEOUT_ERROR_JSON, expire_stale_jobs, record_attempt_completion,
};
use crate::host::{Call, Fault, Host, Reply, json_reply};
use crate::plan::{Durable, Key, Registration, Schedule, Service};
use crate::process::{DRAIN_TIMEOUT, random_hex};
use crate::{transport, values};

const SCHEMA: &str = include_str!("durable_schema.sql");
const SCHEMA_V6_VERSION: i32 = 6;
const SCHEMA_V6_NAME: &str = "staged_durable_dispatch";
const SCHEMA_V6_CHECKSUM: &str = "durable-postgres-v6";
const SCHEMA_VERSION: i32 = 7;
const SCHEMA_NAME: &str = "multi_replica_state";
const SCHEMA_LOCK_TIMEOUT_SQL: &str = "SET LOCAL lock_timeout = '5s'";
const DEFAULT_STAGE_TTL_SECS: u32 = 60;
const MAX_STAGE_TTL_SECS: u32 = 300;

/// Incremental schema v7 DDL applied on top of a verified v6 database without
/// re-executing v1..v6 DDL or acquiring exclusive locks on live durable tables.
/// Every statement is strictly idempotent (`IF NOT EXISTS`) so repeated runs
/// and upgrades from earlier v7 drafts converge cleanly.
pub(crate) const DURABLE_SCHEMA_V7_SQL: &str = r#"
CREATE TABLE IF NOT EXISTS scenery.live_events (
  seq BIGSERIAL PRIMARY KEY,
  origin TEXT NOT NULL,
  payload JSONB NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS live_events_created_at_idx
ON scenery.live_events(created_at);

CREATE INDEX IF NOT EXISTS live_events_created_at_seq_idx
ON scenery.live_events(created_at, seq);

CREATE TABLE IF NOT EXISTS scenery.assistant_conversations (
  conversation_digest TEXT PRIMARY KEY,
  assistant_address TEXT NOT NULL DEFAULT '',
  principal_id TEXT NOT NULL DEFAULT '',
  tenant_id TEXT NOT NULL DEFAULT '',
  owner_replica TEXT NOT NULL DEFAULT '',
  continuation_token TEXT NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS assistant_conversations_updated_idx
ON scenery.assistant_conversations(updated_at);

CREATE TABLE IF NOT EXISTS scenery.assistant_runs (
  assistant_address TEXT NOT NULL,
  principal_id TEXT NOT NULL,
  tenant_id TEXT NOT NULL DEFAULT '',
  conversation_digest TEXT NOT NULL,
  run_id TEXT NOT NULL,
  owner_replica TEXT NOT NULL DEFAULT '',
  generation_digest TEXT NOT NULL DEFAULT '',
  principal_json JSONB,
  traceparent TEXT,
  started_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  last_active_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (assistant_address, principal_id, tenant_id, conversation_digest, run_id)
);

ALTER TABLE scenery.assistant_runs
  ADD COLUMN IF NOT EXISTS generation_digest TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS assistant_runs_last_active_idx
ON scenery.assistant_runs(last_active_at);

CREATE INDEX IF NOT EXISTS assistant_runs_lookup_idx
ON scenery.assistant_runs(assistant_address, principal_id, conversation_digest, run_id);

CREATE TABLE IF NOT EXISTS scenery.assistant_approvals (
  assistant_address TEXT NOT NULL,
  principal_id TEXT NOT NULL,
  tenant_id TEXT NOT NULL DEFAULT '',
  conversation_digest TEXT NOT NULL,
  run_id TEXT NOT NULL,
  approval_id TEXT NOT NULL,
  token TEXT NOT NULL,
  capability TEXT NOT NULL,
  input_json JSONB,
  local_tool BOOLEAN NOT NULL DEFAULT false,
  decision TEXT NOT NULL CHECK (decision IN ('pending', 'resolving_approve', 'resolving_deny', 'approved', 'consumed', 'denied')),
  delivery_claimed_at TIMESTAMPTZ,
  delivered_at TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (assistant_address, principal_id, tenant_id, conversation_digest, run_id, approval_id),
  FOREIGN KEY (assistant_address, principal_id, tenant_id, conversation_digest, run_id)
    REFERENCES scenery.assistant_runs(assistant_address, principal_id, tenant_id, conversation_digest, run_id)
    ON DELETE CASCADE
);

ALTER TABLE scenery.assistant_approvals
  ADD COLUMN IF NOT EXISTS delivery_claimed_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS assistant_approvals_run_decision_idx
ON scenery.assistant_approvals(assistant_address, principal_id, tenant_id, conversation_digest, run_id, decision);

CREATE TABLE IF NOT EXISTS scenery.assistant_commands (
  id TEXT PRIMARY KEY,
  target_replica TEXT NOT NULL,
  assistant_address TEXT NOT NULL,
  command_type TEXT NOT NULL CHECK (command_type IN ('approval.resolve', 'run.cancel')),
  payload_json JSONB NOT NULL,
  status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'running', 'completed', 'failed')),
  error_code TEXT,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  completed_at TIMESTAMPTZ
);

ALTER TABLE scenery.assistant_commands
  ADD COLUMN IF NOT EXISTS updated_at TIMESTAMPTZ NOT NULL DEFAULT now();

ALTER TABLE scenery.assistant_commands
  DROP CONSTRAINT IF EXISTS assistant_commands_status_check,
  ADD CONSTRAINT assistant_commands_status_check
    CHECK (status IN ('pending', 'running', 'completed', 'failed'));

CREATE INDEX IF NOT EXISTS assistant_commands_target_pending_idx
ON scenery.assistant_commands(target_replica, created_at)
WHERE status = 'pending';

CREATE INDEX IF NOT EXISTS assistant_commands_created_at_idx
ON scenery.assistant_commands(created_at);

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

CREATE INDEX IF NOT EXISTS rate_limit_buckets_route_full_at_idx
ON scenery.rate_limit_buckets(route_key, full_at);
"#;

/// Deterministic SHA-256 checksum for `DURABLE_SCHEMA_V7_SQL`.
pub(crate) fn durable_schema_v7_checksum() -> String {
    let digest = Sha256::digest(DURABLE_SCHEMA_V7_SQL.as_bytes());
    format!("durable-postgres-v7:{}", crate::process::hex(&digest))
}

type ActiveCancelMap = std::sync::Mutex<std::collections::HashMap<(String, String), Call>>;

pub(crate) struct Engine {
    client: std::sync::Mutex<Option<Arc<Client>>>,
    connect_gate: tokio::sync::Mutex<()>,
    pub(crate) tx_pool: crate::events::TxPool,
    wake: Notify,
    active_cancels: Arc<ActiveCancelMap>,
    schema_installed: tokio::sync::OnceCell<()>,
}

impl Engine {
    pub(crate) fn new() -> Self {
        Self::with_tx_capacity(crate::events::MAX_TX_CONNECTIONS)
    }

    pub(crate) fn with_tx_capacity(tx_capacity: usize) -> Self {
        Self {
            client: std::sync::Mutex::new(None),
            connect_gate: tokio::sync::Mutex::new(()),
            tx_pool: crate::events::TxPool::with_capacity(tx_capacity),
            wake: Notify::new(),
            active_cancels: Arc::new(std::sync::Mutex::new(std::collections::HashMap::new())),
            schema_installed: tokio::sync::OnceCell::new(),
        }
    }

    /// Ensures the shared `scenery.*` schema tables are installed once per host
    /// process when PostgreSQL is configured.
    pub(crate) async fn ensure_schema(&self) -> Result<()> {
        self.schema_installed
            .get_or_try_init(|| async {
                let (mut client, _driver) = connect().await?;
                install_schema(&mut client).await
            })
            .await?;
        Ok(())
    }

    pub(crate) fn cancel_active_attempt(&self, service: &str, job_id: &str) {
        if let Some(call) = self
            .active_cancels
            .lock()
            .expect("active cancels lock")
            .get(&(service.to_owned(), job_id.to_owned()))
            .cloned()
        {
            call.cancel_with(CancelCause::Cancel);
        }
    }

    pub(crate) async fn connection(&self) -> Result<Arc<Client>> {
        {
            let pool = self.client.lock().expect("durable client cache");
            if let Some(client) = pool.as_ref().filter(|client| !client.is_closed()) {
                return Ok(client.clone());
            }
        }
        // Serialize reconnects so concurrent callers with an empty cache do
        // not open a connection storm against PostgreSQL.
        let _guard = self.connect_gate.lock().await;
        {
            let pool = self.client.lock().expect("durable client cache");
            if let Some(client) = pool.as_ref().filter(|client| !client.is_closed()) {
                return Ok(client.clone());
            }
        }
        let (client, _driver) = connect().await?;
        let client = Arc::new(client);
        let mut pool = self.client.lock().expect("durable client cache");
        if let Some(existing) = pool.as_ref().filter(|existing| !existing.is_closed()) {
            return Ok(existing.clone());
        }
        *pool = Some(client.clone());
        Ok(client)
    }

    pub(crate) fn reset_connection(&self, failed: &Arc<Client>) {
        let mut pool = self.client.lock().expect("durable client cache");
        if pool
            .as_ref()
            .is_some_and(|current| Arc::ptr_eq(current, failed))
        {
            *pool = None;
        }
    }

    pub(crate) async fn prepare(&self, host: &Host) -> Result<()> {
        let registrations: Vec<_> = host
            .bundle
            .host
            .workers
            .iter()
            .flat_map(|service| service.durable.values())
            .map(|plan| &plan.registration)
            .collect();
        if registrations.is_empty() && host.bundle.host.events.is_empty() {
            return Ok(());
        }
        // Reconciliation needs a transaction of its own, which the shared
        // pipelined connection cannot provide.
        let (mut client, _driver) = connect().await?;
        reconcile(&mut client, &registrations).await?;
        let _ = self.schema_installed.set(());
        Ok(())
    }

    pub(crate) async fn run(host: Arc<Host>, stopping: CancellationToken) {
        let mut tasks = JoinSet::new();
        let mut retention_services = BTreeSet::new();
        for service in &host.bundle.host.workers {
            if !host.service_active(&service.address) {
                continue;
            }
            for plan in service.durable.values() {
                retention_services.insert(plan.registration.service.clone());
            }
        }
        if !retention_services.is_empty() || !host.bundle.host.events.is_empty() {
            let host = host.clone();
            let stop = stopping.clone();
            tasks.spawn(async move {
                let mut tick = interval(Duration::from_secs(60));
                tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
                loop {
                    tokio::select! {
                        biased;
                        () = stop.cancelled() => break,
                        _ = tick.tick() => {
                            if let Err(error) = host.engine.purge(&retention_services).await {
                                eprintln!("durable retention: {error:#}");
                                host.record_runtime_fault("durable_retention", "", Host::classify_runtime_error(&error)).await;
                            }
                        }
                    }
                }
            });
        }
        for (index, service) in host.bundle.host.workers.iter().enumerate() {
            if !host.service_active(&service.address) {
                continue;
            }
            for (address, plan) in &service.durable {
                for _ in 0..plan.registration.max_concurrency.max(1) {
                    let host = host.clone();
                    let stop = stopping.clone();
                    let address = address.clone();
                    tasks.spawn(async move {
                        let service = &host.bundle.host.workers[index];
                        consume(&host, service, &service.durable[&address], &stop).await;
                    });
                }
            }
        }
        while tasks.join_next().await.is_some() {}
    }

    async fn purge(&self, services: &BTreeSet<String>) -> Result<()> {
        let client = self.connection().await?;
        if !services.is_empty() {
            let services: Vec<_> = services.iter().collect();
            client
                .execute(
                    "DELETE FROM scenery.durable_jobs
                 WHERE service = ANY($1::text[]) AND completed_at IS NOT NULL AND (
                    (state = 'succeeded' AND success_retention_ms > 0 AND
                     completed_at <= now() - (success_retention_ms * interval '1 millisecond'))
                    OR (state IN ('failed','canceled') AND failure_retention_ms > 0 AND
                        completed_at <= now() - (failure_retention_ms * interval '1 millisecond'))
                 )",
                    &[&services],
                )
                .await?;
        }
        client
            .execute(
                "DELETE FROM scenery.durable_jobs
                 WHERE state = 'staged' AND staged_expires_at <= now()",
                &[],
            )
            .await?;
        client
            .execute(
                "DELETE FROM scenery.domain_events
                 WHERE state = 'staged' AND staged_expires_at <= now()",
                &[],
            )
            .await?;
        Ok(())
    }

    pub(crate) fn wake_consumers(&self) {
        self.wake.notify_waiters();
    }

    pub(crate) async fn enqueue(&self, call: &Call, plan: &Durable, input: &Value) -> Result<Job> {
        self.enqueue_with_replay(call, plan, input, false).await
    }

    async fn enqueue_with_replay(
        &self,
        call: &Call,
        plan: &Durable,
        input: &Value,
        replay: bool,
    ) -> Result<Job> {
        let client = self.connection().await?;
        let mut memo = dispatch_memo(call);
        if replay {
            memo["replay"] = json!(true);
        }
        let (job, inserted) = enqueue_job(&*client, plan, input, &memo, None).await?;
        if inserted {
            self.wake_consumers();
        }
        Ok(job)
    }

    async fn observe(&self, service: &str, mut job: Job, deadline: Instant) -> Result<(Job, bool)> {
        let client = self.connection().await?;
        while matches!(job.state.as_str(), "queued" | "running") {
            let next = tokio::time::timeout_at(deadline, async {
                sleep(Duration::from_millis(50)).await;
                client
                    .query_one(
                        "SELECT id,state,attempt,result_blob,error_blob,input_blob,memo_json
                     FROM scenery.durable_jobs WHERE service=$1 AND id=$2",
                        &[&service, &job.id],
                    )
                    .await
            })
            .await;
            match next {
                Ok(row) => job = Job::from_row(&row?),
                Err(_) => return Ok((job, true)),
            }
        }
        Ok((job, false))
    }

    pub(crate) async fn dispatch(
        &self,
        call: &Call,
        plan: &Durable,
        delivery: &str,
        input: &Value,
    ) -> Result<Outcome, Fault> {
        const MAX_ENVELOPE_INPUT: usize = scenery_wire::MAX_METADATA - (256 << 10);
        let wire_len = serde_json::to_vec(input).map_err(Fault::internal)?.len();
        if values::encode(input).len() > MAX_ENVELOPE_INPUT || wire_len > MAX_ENVELOPE_INPUT {
            return Err(Fault::new(
                413,
                "transport.payload_too_large",
                "request exceeds the worker invocation limit",
            ));
        }
        let reg = &plan.registration;
        let job = self
            .enqueue(call, plan, input)
            .await
            .map_err(|_| Fault::new(409, "dispatch.rejected", "could not enqueue execution"))?;
        if delivery == "wait" {
            let (job, timed_out) = self
                .observe(&reg.service, job, call.deadline)
                .await
                .map_err(Fault::internal)?;
            if timed_out {
                return Err(Fault::wait_timeout());
            }
            if job.state != "succeeded" {
                return Err(Fault::internal("durable execution failed"));
            }
            let raw = job
                .output
                .context("durable output is missing")
                .map_err(Fault::internal)?;
            let outcome = values::parse(&raw).map_err(Fault::internal)?;
            let kind = outcome["kind"]
                .as_str()
                .context("missing result kind")
                .map_err(Fault::internal)?;
            let name = outcome["name"]
                .as_str()
                .context("missing result name")
                .map_err(Fault::internal)?;
            let payload = outcome[if kind == "result" { "value" } else { "problem" }].clone();
            return Ok(Outcome {
                kind: kind.into(),
                name: name.into(),
                payload,
                stream: None,
                object: None,
                events: None,
                worker: None,
            });
        }
        Ok(Outcome {
            kind: "result".into(),
            name: "dispatch.enqueued".into(),
            stream: None,
            object: None,
            events: None,
            worker: None,
            payload: json!({
                "durable_identity": format!("{}::{}", reg.engine_address, reg.address),
                "execution_id": job.id, "accepted_revision": reg.revision.to_string(),
            }),
        })
    }

    pub(crate) async fn stage(
        &self,
        call: &Call,
        plan: &Durable,
        input: &Value,
        ttl_seconds: Option<u32>,
    ) -> Result<Value, Fault> {
        const MAX_ENVELOPE_INPUT: usize = scenery_wire::MAX_METADATA - (256 << 10);
        let wire_len = serde_json::to_vec(input).map_err(Fault::internal)?.len();
        if values::encode(input).len() > MAX_ENVELOPE_INPUT || wire_len > MAX_ENVELOPE_INPUT {
            return Err(Fault::new(
                413,
                "transport.payload_too_large",
                "request exceeds the worker invocation limit",
            ));
        }
        let client = self.connection().await.map_err(Fault::internal)?;
        let memo = dispatch_memo(call);
        let commit_token = random_hex::<32>().map_err(Fault::internal)?;
        let token_hash = stage_token_hash(&commit_token);
        let ttl_ms = normalize_stage_ttl_ms(ttl_seconds);
        let (job, inserted, expires_at) =
            stage_job(&*client, plan, input, &memo, None, &token_hash, ttl_ms, None)
                .await
                .map_err(|error| {
                    if error.is::<DuplicateExecution>() {
                        Fault::new(409, "dispatch.rejected", "could not stage execution")
                    } else {
                        Fault::internal(error)
                    }
                })?;
        let reg = &plan.registration;
        Ok(json!({
            "durable_identity": format!("{}::{}", reg.engine_address, reg.address),
            "execution_id": job.id,
            "accepted_revision": reg.revision.to_string(),
            "service": reg.service,
            "commit_token": if inserted { commit_token } else { String::new() },
            "expires_at": if inserted { expires_at } else { String::new() },
            "deduplicated": !inserted,
        }))
    }

    pub(crate) async fn dev_run(&self, host: &Arc<Host>, request: Request<Incoming>) -> Reply {
        self.run_development(host, request)
            .await
            .unwrap_or_else(|fault| fault.reply(host, None))
    }

    async fn run_development(
        &self,
        host: &Arc<Host>,
        request: Request<Incoming>,
    ) -> Result<Reply, Fault> {
        let headers = request.headers().clone();
        let raw = transport::read(request.into_body(), scenery_wire::MAX_METADATA)
            .await
            .map_err(|_| Fault::invalid())?;
        let command: DevRequest = serde_json::from_slice(&raw).map_err(|_| Fault::invalid())?;
        if !(1..=3_600_000_000_000).contains(&command.timeout_ns) {
            return Err(Fault::invalid());
        }
        let mut targets = Vec::new();
        for service in &host.bundle.host.workers {
            for plan in service.durable.values() {
                let reg = &plan.registration;
                if command.target == reg.address
                    || command.target == reg.external_name
                    || command.target == format!("{}.{}", service.module, tail(&reg.address))
                    || command.target == format!("{}.{}", service.module, tail(&plan.operation))
                {
                    targets.push((service, Some(plan), None));
                }
            }
            for schedule in &service.schedules {
                if command.target == schedule.address
                    || command.target == tail(&schedule.address)
                    || command.target == format!("{}.{}", service.module, tail(&schedule.address))
                {
                    targets.push((
                        service,
                        service.durable.get(&schedule.execution),
                        Some(schedule),
                    ));
                }
            }
        }
        let [(service, plan, schedule)] = targets.as_slice() else {
            return Err(Fault::invalid());
        };
        let generation = host
            .generation()
            .ok_or_else(|| Fault::unavailable(scenery_wire::Delivery::NotSent))?;
        let address = schedule
            .map(|schedule| schedule.address.as_str())
            .or_else(|| plan.map(|plan| plan.registration.address.as_str()))
            .ok_or_else(Fault::invalid)?;
        let mut call = Call::new(
            generation,
            &HeaderMap::new(),
            "DURABLE",
            address,
            Duration::from_nanos(command.timeout_ns),
        )
        .map_err(Fault::internal)?;
        if schedule.is_none() && headers.contains_key("authorization") {
            host.authenticate(&mut call, &headers, true).await?;
        }
        let operation = schedule
            .map(|schedule| &schedule.operation)
            .or_else(|| plan.map(|plan| &plan.operation))
            .ok_or_else(Fault::invalid)?;
        let input = command
            .input
            .or_else(|| schedule.map(|schedule| schedule.input.clone()))
            .unwrap_or_else(|| json!({}));
        let input = values::normalize(
            &host.bundle.types,
            &service.operations[operation].input,
            input,
        )
        .map_err(|_| Fault::invalid())?;
        if let Some(schedule) = schedule {
            set_workload(&mut call, schedule);
            Host::authorize(&call, &schedule.policy, &input)?;
        }
        let Some(plan) = plan else {
            let execution_id = format!("run_{}", random_hex::<16>().map_err(Fault::internal)?);
            call.method = "SCHEDULE".into();
            call.execution_id = Some(execution_id.clone());
            call.cron_idempotency_key = Some(execution_id);
            let mut reply = json!({"job_id": call.execution_id, "target": address, "module": service.module,
                "execution_kind": "schedule", "attempts": 1, "input": input, "trace_id": call.trace_id, "timed_out": false});
            if !command.wait {
                reply["state"] = json!("queued");
                reply["attempts"] = json!(0);
                let host = host.clone();
                let service_address = service.address.clone();
                let operation = operation.clone();
                tokio::spawn(async move {
                    let Some(service) = host
                        .bundle
                        .host
                        .workers
                        .iter()
                        .find(|service| service.address == service_address)
                    else {
                        return;
                    };
                    tokio::select! {
                        () = host.stop.cancelled() => {}
                        output = host.invoke(&call, service, &operation, None, "direct", &input) => {
                            match output {
                                Ok(output) if !output.is_streamed() => {}
                                Err(fault) => { host.telemetry.fault_failure(&fault, "scheduled execution failed"); }
                                _ => { host.telemetry.failure("scheduled execution failed"); }
                            }
                        }
                    }
                });
                return Ok(json_reply(StatusCode::OK, &reply));
            }
            let output = host
                .invoke(&call, service, operation, None, "direct", &input)
                .await;
            match output {
                Ok(output) if !output.is_streamed() => {
                    reply["state"] = json!("succeeded");
                    reply["output"] = output.json();
                }
                other => {
                    reply["state"] = json!("failed");
                    let report = match other {
                        Err(fault) => host
                            .telemetry
                            .fault_failure(&fault, "scheduled execution failed"),
                        _ => host.telemetry.failure("scheduled execution failed"),
                    };
                    reply["error"] = json!({"code": "SCN9000", "message": "execution failed", "report_token": report});
                }
            }
            return Ok(json_reply(StatusCode::OK, &reply));
        };
        if schedule.is_some() {
            call.method = "SCHEDULE".into();
            call.cron_idempotency_key = Some(format!(
                "run_{}",
                random_hex::<16>().map_err(Fault::internal)?
            ));
        }
        let mut job = self
            .enqueue_with_replay(&call, plan, &input, command.replay)
            .await
            .map_err(Fault::internal)?;
        let mut timed_out = false;
        if command.wait {
            (job, timed_out) = self
                .observe(&plan.registration.service, job, call.deadline)
                .await
                .map_err(Fault::internal)?;
        }
        let mut reply = json!({
            "job_id": job.id, "target": address, "module": service.module,
            "execution_kind": if schedule.is_some() { "schedule" } else { "durable" }, "state": job.state, "attempts": job.attempt,
            "input": values::parse(&job.input).unwrap_or(input), "trace_id": job.memo["trace_id"],
            "timed_out": timed_out,
        });
        if let Some(output) = job.output {
            reply["output"] = values::parse(&output).map_err(Fault::internal)?;
        }
        if timed_out {
            reply["error"] =
                json!({"code": "SCN8003", "message": "timed out waiting for execution"});
        } else if job.state == "failed" {
            let failure = job
                .error
                .as_deref()
                .and_then(|bytes| values::parse(bytes).ok());
            reply["error"] = failure
                .unwrap_or_else(|| json!({"code": "SCN9000", "message": "execution failed"}));
        } else if job.state == "canceled" {
            reply["error"] =
                json!({"code": "SCN8003", "message": "durable execution was canceled"});
        }
        Ok(json_reply(StatusCode::OK, &reply))
    }
}

pub(crate) fn set_workload(call: &mut Call, schedule: &Schedule) {
    call.schedule_target = Some(schedule.address.clone());
    call.workload = Some(json!({
        "workload": "scheduler", "issuer": "std.identity_issuer.runtime",
        "principal_type": "std.type.workload_principal", "workload_identity": "std.workload_identity.scheduler",
        "authorization": schedule.authorization, "pipeline": schedule.pipeline,
    }));
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct DevRequest {
    target: String,
    input: Option<Value>,
    wait: bool,
    #[serde(default)]
    replay: bool,
    timeout_ns: u64,
}

pub(crate) struct Job {
    pub(crate) id: String,
    pub(crate) state: String,
    pub(crate) attempt: i32,
    pub(crate) output: Option<Vec<u8>>,
    pub(crate) error: Option<Vec<u8>>,
    pub(crate) input: Vec<u8>,
    pub(crate) memo: Value,
}

impl Job {
    fn from_row(row: &Row) -> Self {
        Self {
            id: row.get(0),
            state: row.get(1),
            attempt: row.get(2),
            output: row.get(3),
            error: row.get(4),
            input: row.get(5),
            memo: row.get(6),
        }
    }
}

fn build_pg_config() -> Result<tokio_postgres::Config> {
    let address = crate::plan::resolve_app_database_url()?;
    let mut url = url::Url::parse(&address).context("invalid database URL")?;
    let parameters: Vec<_> = url
        .query_pairs()
        .filter_map(|(key, value)| {
            if key == "search_path" {
                return None;
            }
            let value = if key == "sslmode" && matches!(value.as_ref(), "verify-ca" | "verify-full")
            {
                "require".into()
            } else {
                value.into_owned()
            };
            Some((key.into_owned(), value))
        })
        .collect();
    url.set_query(None);
    if !parameters.is_empty() {
        url.query_pairs_mut().extend_pairs(parameters);
    }
    let mut config: tokio_postgres::Config = url
        .as_str()
        .parse()
        .context("invalid database configuration")?;
    if config.get_connect_timeout().is_none() {
        config.connect_timeout(Duration::from_secs(5));
    }
    Ok(config)
}

pub(crate) async fn connect() -> Result<(Client, tokio::task::JoinHandle<()>)> {
    let config = build_pg_config()?;
    if config.get_ssl_mode() == tokio_postgres::config::SslMode::Disable {
        let (client, connection) = config
            .connect(NoTls)
            .await
            .context("connect application database")?;
        return Ok((
            client,
            tokio::spawn(async move {
                if let Err(error) = connection.await {
                    eprintln!("application database connection closed: {error}");
                }
            }),
        ));
    }
    let tls = tokio_postgres_rustls::MakeRustlsConnect::with_native_certs()
        .map(|(connector, _)| connector)
        .unwrap_or_else(|_| tokio_postgres_rustls::MakeRustlsConnect::with_webpki_roots());
    let (client, connection) = config
        .connect(tls)
        .await
        .context("connect application database")?;
    let driver = tokio::spawn(async move {
        if let Err(error) = connection.await {
            eprintln!("application database connection closed: {error}");
        }
    });
    Ok((client, driver))
}

/// Non-blocking coalescing wakeup signal driven by PostgreSQL `LISTEN`/`NOTIFY`.
/// The connection driver calls `signal()` without awaiting channel capacity, so
/// burst notifications can never deadlock SQL queries issued on the same client.
#[derive(Clone)]
pub(crate) struct NotificationWakeup {
    notify: Arc<Notify>,
    closed: Arc<std::sync::atomic::AtomicBool>,
}

impl NotificationWakeup {
    pub(crate) fn new() -> Self {
        Self {
            notify: Arc::new(Notify::new()),
            closed: Arc::new(std::sync::atomic::AtomicBool::new(false)),
        }
    }

    /// Signals a wakeup without blocking; rapid notifications coalesce into one permit.
    pub(crate) fn signal(&self) {
        self.notify.notify_one();
    }

    /// Marks the listener connection closed and wakes any waiter.
    pub(crate) fn close(&self) {
        self.closed.store(true, std::sync::atomic::Ordering::Release);
        self.notify.notify_waiters();
    }

    /// Waits for the next notification wakeup. Returns `false` once the
    /// underlying PostgreSQL connection has closed.
    pub(crate) async fn notified(&self) -> bool {
        let fut = self.notify.notified();
        tokio::pin!(fut);
        fut.as_mut().enable();
        if self.closed.load(std::sync::atomic::Ordering::Acquire) {
            return false;
        }
        fut.await;
        !self.closed.load(std::sync::atomic::Ordering::Acquire)
    }
}

struct WakeupCloseGuard(NotificationWakeup);

impl Drop for WakeupCloseGuard {
    fn drop(&mut self) {
        self.0.close();
    }
}

/// Connects to PostgreSQL and drives asynchronous `NOTIFY` frames into a
/// non-blocking coalescing `NotificationWakeup` until the connection closes.
pub(crate) async fn connect_with_notifications() -> Result<(
    Client,
    NotificationWakeup,
    tokio::task::JoinHandle<()>,
)> {
    use futures_util::future::poll_fn;
    use tokio_postgres::AsyncMessage;

    let config = build_pg_config()?;
    let wakeup = NotificationWakeup::new();
    let driver_wakeup = wakeup.clone();
    if config.get_ssl_mode() == tokio_postgres::config::SslMode::Disable {
        let (client, mut connection) = config
            .connect(NoTls)
            .await
            .context("connect application database listener")?;
        let driver = tokio::spawn(async move {
            let _close = WakeupCloseGuard(driver_wakeup.clone());
            while let Some(message) = poll_fn(|cx| connection.poll_message(cx)).await {
                match message {
                    Ok(AsyncMessage::Notification(_)) => driver_wakeup.signal(),
                    Ok(_) => {}
                    Err(error) => {
                        eprintln!("application database listener connection closed: {error}");
                        break;
                    }
                }
            }
        });
        return Ok((client, wakeup, driver));
    }
    let tls = tokio_postgres_rustls::MakeRustlsConnect::with_native_certs()
        .map(|(connector, _)| connector)
        .unwrap_or_else(|_| tokio_postgres_rustls::MakeRustlsConnect::with_webpki_roots());
    let (client, mut connection) = config
        .connect(tls)
        .await
        .context("connect application database listener")?;
    let driver = tokio::spawn(async move {
        let _close = WakeupCloseGuard(driver_wakeup.clone());
        while let Some(message) = poll_fn(|cx| connection.poll_message(cx)).await {
            match message {
                Ok(AsyncMessage::Notification(_)) => driver_wakeup.signal(),
                Ok(_) => {}
                Err(error) => {
                    eprintln!("application database listener connection closed: {error}");
                    break;
                }
            }
        }
    });
    Ok((client, wakeup, driver))
}

fn ms(nanoseconds: i64) -> i64 {
    nanoseconds / 1_000_000
}

fn tail(address: &str) -> &str {
    address.rsplit('/').next().unwrap_or(address)
}

/// Builds the deduplication or concurrency key of `input` as Go's
/// `contract.EncodeContractCompositeKey` does. Each component is written in
/// exact canonical JSON, so a float the wire spells `1e+06` is keyed as
/// `1000000` and a job enqueued by either host deduplicates against the
/// other's.
pub(crate) fn dispatch_key(input: &Value, fields: &[Key]) -> Result<String> {
    if fields.is_empty() {
        return Ok(String::new());
    }
    let mut encoded = String::from("[");
    for (index, field) in fields.iter().enumerate() {
        let component = match input.get(&field.name) {
            None if field.ty.starts_with("optional(") => {
                json!({"state": "absent", "type": field.ty})
            }
            Some(Value::Null) if field.ty.starts_with("nullable(") => {
                json!({"state": "null", "type": field.ty})
            }
            Some(value) => json!({"state": "value", "type": field.ty, "value": value}),
            _ => anyhow::bail!("required execution key is absent"),
        };
        if index > 0 {
            encoded.push(',');
        }
        encoded.push_str(&values::encode_exact(&component)?);
    }
    encoded.push(']');
    Ok(format!(
        "scenery-key-v1.{}",
        values::base64url(encoded.as_bytes())
    ))
}

pub(crate) fn dispatch_memo(call: &Call) -> Value {
    json!({
        "trace_id": call.trace_id,
        "traceparent": format!("00-{}-{}-01", call.trace_id, call.span_id),
        "caller_binding": call.caller,
        "principal": call.principal_id(),
        "workload": call.workload,
        "schedule_target": call.schedule_target,
        "tenant_id": call.principal.as_ref().map(|claims| &claims.tenant),
        "session_id": call.principal.as_ref().map(|claims| &claims.session),
        "sso_tenant_id": call.principal.as_ref().map(|claims| &claims.sso_tenant_id),
        "auth_method": call.principal.as_ref().map(|claims| &claims.auth_method),
        "api_key_id": call.principal.as_ref().map(|claims| &claims.api_key_id),
        "api_key_profile": call.principal.as_ref().map(|claims| &claims.api_key_profile),
        "scopes": call.principal.as_ref().map(|claims| &claims.scopes),
        "cron_idempotency_key": call.cron_idempotency_key,
        "event_depth": call.event_depth,
    })
}

#[derive(Debug)]
pub(crate) struct DuplicateExecution;

impl std::fmt::Display for DuplicateExecution {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("duplicate durable execution")
    }
}

impl std::error::Error for DuplicateExecution {}

pub(crate) async fn enqueue_job(
    client: &impl GenericClient,
    plan: &Durable,
    input: &Value,
    memo: &Value,
    fallback_key: Option<String>,
) -> Result<(Job, bool)> {
    let reg = &plan.registration;
    let dedupe = if memo["replay"].as_bool() == Some(true) {
        String::new()
    } else if plan.dedupe.is_empty() {
        fallback_key.unwrap_or_default()
    } else {
        dispatch_key(input, &plan.dedupe)?
    };
    let concurrency = dispatch_key(input, &plan.concurrency)?;
    let id = random_hex::<16>()?;
    let input = values::encode(input).into_bytes();
    let caller = memo["principal"].as_str();
    if !dedupe.is_empty() {
        client
            .execute(
                "DELETE FROM scenery.durable_jobs
                 WHERE service = $1 AND task_name = $2 AND dedupe_key = $3
                   AND state = 'staged' AND staged_expires_at <= now()",
                &[&reg.service, &reg.external_name, &dedupe],
            )
            .await?;
        client.execute(
            "UPDATE scenery.durable_jobs SET dedupe_key = NULL, dedupe_expires_at = NULL, updated_at = now()
             WHERE service = $1 AND task_name = $2 AND dedupe_key = $3 AND state <> 'staged' AND dedupe_expires_at <= now()",
            &[&reg.service, &reg.external_name, &dedupe],
        ).await?;
    }
    let mut memo = memo.clone();
    if let Some(obj) = memo.as_object_mut() {
        obj.entry("execution_address".to_owned())
            .or_insert_with(|| json!(reg.address));
    }
    let row = client.query_one(
        "WITH inserted AS (
            INSERT INTO scenery.durable_jobs (
                service, id, task_name, task_version, state, dedupe_key, dedupe_expires_at,
                concurrency_key, input_blob, memo_json, max_attempts, success_retention_ms,
                failure_retention_ms, created_by
            ) VALUES ($1,$2,$3,$4,'queued',NULLIF($5,''),
                CASE WHEN $5 = '' THEN NULL ELSE now() + ($6::bigint * interval '1 millisecond') END,
                NULLIF($7,''),$8,$9,$10,$11,$12,$13)
            ON CONFLICT (service, task_name, dedupe_key) WHERE dedupe_key IS NOT NULL
            DO UPDATE SET dedupe_key = excluded.dedupe_key
            RETURNING id, state, attempt, result_blob, error_blob, input_blob, memo_json
         ), recorded AS (
            INSERT INTO scenery.durable_job_events (service,job_id,event_type,payload_blob)
            SELECT $1,id,'job.created','{}'::bytea FROM inserted WHERE id = $2
         ) SELECT * FROM inserted",
        &[&reg.service, &id, &reg.external_name, &(reg.revision as i32), &dedupe,
            &ms(reg.deduplication_retention), &concurrency, &input, &memo, &reg.max_attempts,
            &ms(reg.success_retention), &ms(reg.failure_retention), &caller],
    ).await?;
    let job = Job::from_row(&row);
    if job.id != id && (reg.deduplication_conflict == "reject" || job.state == "staged") {
        return Err(DuplicateExecution.into());
    }
    let inserted = job.id == id;
    Ok((job, inserted))
}

pub(crate) fn stage_token_hash(token: &str) -> String {
    crate::process::hex(&Sha256::digest(token.as_bytes()))
}

pub(crate) fn normalize_stage_ttl_ms(ttl_seconds: Option<u32>) -> i64 {
    let secs = match ttl_seconds {
        Some(0) | None => DEFAULT_STAGE_TTL_SECS,
        Some(v) => v.min(MAX_STAGE_TTL_SECS),
    };
    i64::from(secs) * 1000
}

#[allow(clippy::too_many_arguments)]
pub(crate) async fn stage_job(
    client: &impl GenericClient,
    plan: &Durable,
    input: &Value,
    memo: &Value,
    fallback_key: Option<String>,
    token_hash: &str,
    ttl_ms: i64,
    staged_event_id: Option<&str>,
) -> Result<(Job, bool, String)> {
    let reg = &plan.registration;
    let dedupe = if memo["replay"].as_bool() == Some(true) {
        String::new()
    } else if plan.dedupe.is_empty() {
        fallback_key.unwrap_or_default()
    } else {
        dispatch_key(input, &plan.dedupe)?
    };
    let concurrency = dispatch_key(input, &plan.concurrency)?;
    let id = random_hex::<16>()?;
    let input = values::encode(input).into_bytes();
    let caller = memo["principal"].as_str();
    if !dedupe.is_empty() {
        client
            .execute(
                "DELETE FROM scenery.durable_jobs
                 WHERE service = $1 AND task_name = $2 AND dedupe_key = $3
                   AND state = 'staged' AND staged_expires_at <= now()",
                &[&reg.service, &reg.external_name, &dedupe],
            )
            .await?;
        client
            .execute(
                "UPDATE scenery.durable_jobs SET dedupe_key = NULL, dedupe_expires_at = NULL, updated_at = now()
                 WHERE service = $1 AND task_name = $2 AND dedupe_key = $3
                   AND state <> 'staged' AND dedupe_expires_at <= now()",
                &[&reg.service, &reg.external_name, &dedupe],
            )
            .await?;
    }
    let mut memo = memo.clone();
    if let Some(obj) = memo.as_object_mut() {
        obj.entry("execution_address".to_owned())
            .or_insert_with(|| json!(reg.address));
    }
    let row = client
        .query_one(
            "INSERT INTO scenery.durable_jobs (
                service, id, task_name, task_version, state, staged_expires_at, stage_token_hash,
                staged_event_id, dedupe_key, dedupe_expires_at, concurrency_key, input_blob,
                memo_json, max_attempts, success_retention_ms, failure_retention_ms, created_by
            ) VALUES (
                $1, $2, $3, $4, 'staged',
                now() + ($15::bigint * interval '1 millisecond'), $14, $16,
                NULLIF($5, ''),
                CASE WHEN $5 = '' THEN NULL ELSE now() + ($6::bigint * interval '1 millisecond') END,
                NULLIF($7, ''), $8, $9, $10, $11, $12, $13
            )
            ON CONFLICT (service, task_name, dedupe_key) WHERE dedupe_key IS NOT NULL
            DO UPDATE SET dedupe_key = excluded.dedupe_key
            RETURNING id, state, attempt, result_blob, error_blob, input_blob, memo_json,
                      to_char(COALESCE(staged_expires_at, now()) AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"')",
            &[
                &reg.service,
                &id,
                &reg.external_name,
                &(reg.revision as i32),
                &dedupe,
                &ms(reg.deduplication_retention),
                &concurrency,
                &input,
                &memo,
                &reg.max_attempts,
                &ms(reg.success_retention),
                &ms(reg.failure_retention),
                &caller,
                &token_hash,
                &ttl_ms,
                &staged_event_id,
            ],
        )
        .await?;
    let job = Job::from_row(&row);
    let expires_at: String = row.get(7);
    if job.id != id {
        if job.state == "staged" || reg.deduplication_conflict == "reject" {
            return Err(DuplicateExecution.into());
        }
        return Ok((job, false, String::new()));
    }
    Ok((job, true, expires_at))
}

/// Installs the durable, schedule, and multi-replica tables.
/// - Once v7 is recorded in `scenery.durable_schema_migrations`, startup skips DDL.
/// - Upgrading a verified v6 database executes ONLY `DURABLE_SCHEMA_V7_SQL`
///   with a bounded `lock_timeout` so live `durable_jobs` tables are never locked.
/// - Fresh (v0) or older (< v6) databases execute the base schema followed by v7.
pub(crate) async fn install_schema(client: &mut Client) -> Result<()> {
    let tx = client
        .transaction()
        .await
        .context("initialize durable schema")?;
    tx.batch_execute(SCHEMA_LOCK_TIMEOUT_SQL)
        .await
        .context("initialize durable schema")?;
    tx.execute(
        "SELECT pg_advisory_xact_lock(hashtextextended('scenery.durable.store', 0))",
        &[],
    )
    .await
    .context("initialize durable schema")?;
    let ledger_exists: bool = tx
        .query_one(
            "SELECT to_regclass('scenery.durable_schema_migrations') IS NOT NULL",
            &[],
        )
        .await
        .context("initialize durable schema")?
        .get(0);
    let v7_checksum = durable_schema_v7_checksum();
    let mut verified_v6 = false;
    if ledger_exists {
        let installed: bool = tx
            .query_one(
                "SELECT EXISTS (
                    SELECT 1 FROM scenery.durable_schema_migrations
                    WHERE version = $1 AND checksum = $2
                )",
                &[&SCHEMA_VERSION, &v7_checksum],
            )
            .await
            .context("initialize durable schema")?
            .get(0);
        if installed {
            tx.commit().await.context("initialize durable schema")?;
            return Ok(());
        }
        verified_v6 = tx
            .query_one(
                "SELECT EXISTS (
                    SELECT 1 FROM scenery.durable_schema_migrations
                    WHERE version = $1 AND checksum = $2
                )",
                &[&SCHEMA_V6_VERSION, &SCHEMA_V6_CHECKSUM],
            )
            .await
            .context("initialize durable schema")?
            .get(0);
    }
    if !verified_v6 {
        tx.batch_execute(SCHEMA)
            .await
            .context("initialize durable schema")?;
        tx.execute(
            "INSERT INTO scenery.durable_schema_migrations(version,name,checksum)
             VALUES($1,$2,$3) ON CONFLICT(version) DO NOTHING",
            &[&SCHEMA_V6_VERSION, &SCHEMA_V6_NAME, &SCHEMA_V6_CHECKSUM],
        )
        .await
        .context("initialize durable schema")?;
    }
    tx.batch_execute(DURABLE_SCHEMA_V7_SQL)
        .await
        .context("initialize durable schema v7")?;
    tx.execute(
        "INSERT INTO scenery.durable_schema_migrations(version,name,checksum)
         VALUES($1,$2,$3)
         ON CONFLICT(version) DO UPDATE
           SET name = excluded.name,
               checksum = excluded.checksum,
               applied_at = now()",
        &[&SCHEMA_VERSION, &SCHEMA_NAME, &v7_checksum],
    )
    .await
    .context("initialize durable schema")?;
    tx.commit().await.context("initialize durable schema")?;
    Ok(())
}

/// Brings the stored task declarations in line with this deployment, as the
/// Go store's `ReconcileTasks` does: it refuses to strand active jobs, then
/// disables what the services no longer declare and registers the rest.
async fn reconcile(client: &mut Client, registrations: &[&Registration]) -> Result<()> {
    install_schema(client).await?;
    let mut declared = BTreeMap::new();
    for reg in registrations {
        let key = (reg.service.as_str(), reg.external_name.as_str());
        ensure!(
            declared
                .insert(key, reg.revision)
                .is_none_or(|previous| previous == reg.revision),
            "durable store: task {:?} has conflicting revisions",
            reg.external_name
        );
    }
    let services: Vec<&str> = declared
        .keys()
        .map(|(service, _)| *service)
        .collect::<BTreeSet<_>>()
        .into_iter()
        .collect();
    let tx = client.transaction().await?;
    tx.execute(
        "SELECT pg_advisory_xact_lock(hashtextextended('scenery.durable.store', 0))",
        &[],
    )
    .await?;
    let active: Vec<ActiveRevision> = tx
        .query(
            "SELECT service, task_name, task_version, count(*) FROM scenery.durable_jobs
             WHERE service = ANY($1::text[]) AND state IN ('queued','running')
             GROUP BY service, task_name, task_version",
            &[&services],
        )
        .await
        .context("inspect active task revisions")?
        .iter()
        .map(|row| (row.get(0), row.get(1), row.get(2), row.get(3)))
        .collect();
    migration_required(&declared, &active)?;
    tx.execute(
        "UPDATE scenery.durable_tasks SET enabled = false, updated_at = now()
         WHERE service = ANY($1::text[])",
        &[&services],
    )
    .await
    .context("disable previous task declarations")?;
    for reg in registrations {
        register(&tx, reg).await?;
    }
    tx.commit().await?;
    Ok(())
}

/// One `(service, task, revision, jobs)` group of queued or running jobs.
type ActiveRevision = (String, String, i32, i64);

/// Refuses to start while queued or running jobs belong to a revision this
/// deployment does not provide. A job is only ever leased at the revision
/// that enqueued it, so registering past it would strand it silently.
fn migration_required(
    declared: &BTreeMap<(&str, &str), u32>,
    active: &[ActiveRevision],
) -> Result<()> {
    for (service, name, version, jobs) in active {
        let wanted = declared
            .get(&(service.as_str(), name.as_str()))
            .copied()
            .unwrap_or(0);
        ensure!(
            i64::from(wanted) == i64::from(*version),
            "durable store: migration_required: task {name:?} has {jobs} active jobs at revision {version} but runtime provides revision {wanted}"
        );
    }
    Ok(())
}

async fn register(client: &impl GenericClient, reg: &Registration) -> Result<()> {
    client.execute(
        "INSERT INTO scenery.durable_tasks (
            service,name,version,handler_ref,default_timeout_ms,default_lease_ms,max_attempts,
            max_concurrency,per_key_concurrency,deduplication_retention_ms,deduplication_conflict,retry_initial_ms,
            retry_max_ms,retry_backoff,retry_jitter,success_retention_ms,failure_retention_ms
         ) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
         ON CONFLICT (service,name) DO UPDATE SET
            version=excluded.version, handler_ref=excluded.handler_ref,
            default_timeout_ms=excluded.default_timeout_ms, default_lease_ms=excluded.default_lease_ms,
            max_attempts=excluded.max_attempts, max_concurrency=excluded.max_concurrency,
            per_key_concurrency=excluded.per_key_concurrency,
            deduplication_retention_ms=excluded.deduplication_retention_ms,
            deduplication_conflict=excluded.deduplication_conflict, retry_initial_ms=excluded.retry_initial_ms,
            retry_max_ms=excluded.retry_max_ms, retry_backoff=excluded.retry_backoff, retry_jitter=excluded.retry_jitter,
            success_retention_ms=excluded.success_retention_ms, failure_retention_ms=excluded.failure_retention_ms,
            enabled=true,updated_at=now()",
        &[&reg.service, &reg.external_name, &(reg.revision as i32), &reg.address,
            &effective_timeout_ms(reg),
            &effective_lease_ms(reg),
            &reg.max_attempts, &reg.max_concurrency, &reg.per_key_concurrency, &ms(reg.deduplication_retention),
            &reg.deduplication_conflict, &(ms(reg.retry_initial) as i32), &(ms(reg.retry_max) as i32),
            &reg.retry_backoff, &reg.retry_jitter, &ms(reg.success_retention), &ms(reg.failure_retention)],
    ).await?;
    Ok(())
}

async fn consume(host: &Host, service: &Service, plan: &Durable, stop: &CancellationToken) {
    let mut idle = interval(Duration::from_millis(100));
    idle.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
    loop {
        tokio::select! {
            biased;
            () = stop.cancelled() => break,
            _ = idle.tick() => {}
            () = host.engine.wake.notified() => {}
        }
        if let Err(error) = execute_next(host, service, plan, stop).await {
            eprintln!(
                "durable engine {}: {error:#}",
                plan.registration.external_name
            );
            host.record_runtime_fault(
                "durable_engine",
                &plan.registration.external_name,
                Host::classify_runtime_error(&error),
            )
            .await;
            tokio::select! {
                biased;
                () = stop.cancelled() => break,
                () = sleep(Duration::from_secs(1)) => {}
            }
        }
    }
}

pub(super) fn effective_timeout_ms(reg: &Registration) -> i32 {
    if reg.default_timeout == 0 {
        60_000
    } else {
        reg.default_timeout.div_ceil(1_000_000).min(i32::MAX as u64) as i32
    }
}

pub(super) fn effective_lease_ms(reg: &Registration) -> i32 {
    let timeout_ms = effective_timeout_ms(reg);
    let lease_ms = if reg.default_lease == 0 {
        60_000
    } else {
        reg.default_lease.div_ceil(1_000_000).min(i32::MAX as u64) as i32
    };
    lease_ms.min(timeout_ms)
}

pub(super) fn effective_timeout(reg: &Registration) -> Duration {
    Duration::from_millis(effective_timeout_ms(reg) as u64)
}

pub(super) fn effective_lease(reg: &Registration) -> Duration {
    Duration::from_millis(effective_lease_ms(reg) as u64)
}

async fn execute_next(
    host: &Host,
    service: &Service,
    plan: &Durable,
    stop: &CancellationToken,
) -> Result<bool> {
    if stop.is_cancelled() {
        return Ok(false);
    }
    let Some(generation) = host.generation() else {
        return Ok(false);
    };
    const DB_STEP_TIMEOUT: Duration = Duration::from_secs(5);
    let client = timeout(DB_STEP_TIMEOUT, host.engine.connection())
        .await
        .map_err(|_| anyhow::anyhow!("durable poll connect timed out"))??;
    let reg = &plan.registration;
    let lease_id = random_hex::<16>()?;
    let owner = std::process::id().to_string();
    expire_stale_jobs(host, service, plan, &client, DB_STEP_TIMEOUT).await?;
    if stop.is_cancelled() {
        return Ok(false);
    }
    let claimed_at = Instant::now();
    let row = match timeout(
        DB_STEP_TIMEOUT,
        client.query_opt(
            "WITH candidate AS (
                SELECT j.id, t.default_lease_ms, t.default_timeout_ms FROM scenery.durable_jobs j
                JOIN scenery.durable_tasks t ON t.service=j.service AND t.name=j.task_name AND t.version=j.task_version
                WHERE j.service=$1 AND j.task_name=$2 AND j.task_version=$5 AND t.enabled AND j.state='queued'
                AND j.run_after <= now() AND j.attempt < j.max_attempts
                AND (
                    (t.per_key_concurrency <= 0 AND (t.max_concurrency <= 0 OR (
                        SELECT count(*) FROM scenery.durable_jobs r
                        WHERE r.service=j.service AND r.task_name=j.task_name AND r.state='running'
                          AND COALESCE(r.concurrency_key,'')=COALESCE(j.concurrency_key,'')
                    ) < t.max_concurrency))
                    OR (t.per_key_concurrency > 0 AND (
                        t.max_concurrency <= 0 OR (
                            SELECT count(*) FROM scenery.durable_jobs r
                            WHERE r.service=j.service AND r.task_name=j.task_name AND r.state='running'
                        ) < t.max_concurrency
                    ) AND (
                        SELECT count(*) FROM scenery.durable_jobs r
                        WHERE r.service=j.service AND r.task_name=j.task_name AND r.state='running'
                          AND COALESCE(r.concurrency_key,'')=COALESCE(j.concurrency_key,'')
                    ) < t.per_key_concurrency)
                )
                ORDER BY j.priority DESC, (
                    SELECT count(*) FROM scenery.durable_jobs r
                    WHERE r.service=j.service AND r.task_name=j.task_name AND r.state='running'
                      AND COALESCE(r.concurrency_key,'')=COALESCE(j.concurrency_key,'')
                ) ASC, j.created_at, j.id LIMIT 1 FOR UPDATE OF t,j SKIP LOCKED
             ), leased AS (
                UPDATE scenery.durable_jobs j SET state='running',attempt=j.attempt+1,lease_id=$3,lease_owner=$4,
                    lease_until=now() + (c.default_lease_ms * interval '1 millisecond'),
                    timeout_at=now() + (c.default_timeout_ms * interval '1 millisecond'),updated_at=now()
                FROM candidate c WHERE j.service=$1 AND j.id=c.id
                RETURNING j.id,j.state,j.attempt,j.result_blob,j.error_blob,j.input_blob,j.memo_json
             ), event AS (
                INSERT INTO scenery.durable_job_events(service,job_id,attempt,event_type,payload_blob)
                SELECT $1,id,attempt,'job.leased','{}'::bytea FROM leased
             ) SELECT * FROM leased",
            &[&reg.service, &reg.external_name, &lease_id, &owner, &(reg.revision as i32)],
        ),
    )
    .await
    {
        Ok(Ok(row)) => row,
        Ok(Err(error)) => {
            host.engine.reset_connection(&client);
            return Err(error.into());
        }
        Err(_) => {
            host.engine.reset_connection(&client);
            return Err(anyhow::anyhow!("durable claim query timed out"));
        }
    };
    drop(client);
    let Some(row) = row else { return Ok(false) };
    let job = Job::from_row(&row);
    let mut headers = HeaderMap::new();
    if let Some(parent) = job.memo["traceparent"].as_str() {
        crate::host::header(&mut headers, "traceparent", parent);
    }
    let mut call = Call::new(
        generation,
        &headers,
        "DURABLE",
        &reg.external_name,
        effective_timeout(reg),
    )?;
    call.invocation_id.clone_from(&job.id);
    call.execution_id = Some(job.id.clone());
    call.event_depth = job.memo["event_depth"]
        .as_u64()
        .map_or(0, |depth| u32::try_from(depth).unwrap_or(u32::MAX));
    call.caller = job.memo["caller_binding"]
        .as_str()
        .unwrap_or_default()
        .into();
    call.cron_idempotency_key = job.memo["cron_idempotency_key"]
        .as_str()
        .filter(|v| !v.is_empty())
        .map(str::to_owned);
    call.schedule_target = job.memo["schedule_target"]
        .as_str()
        .filter(|v| !v.is_empty())
        .map(str::to_owned);
    if job.memo["workload"].is_object()
        && job.memo["principal"] == "workload:std.workload_identity.scheduler"
    {
        call.workload = Some(job.memo["workload"].clone());
    }
    if let Some(user) = job.memo["principal"].as_str().filter(|v| !v.is_empty()) {
        let auth_method = job.memo["auth_method"]
            .as_str()
            .filter(|v| !v.is_empty())
            .unwrap_or("unknown")
            .to_owned();
        let api_key_id = job.memo["api_key_id"]
            .as_str()
            .unwrap_or_default()
            .to_owned();
        let api_key_profile = job.memo["api_key_profile"]
            .as_str()
            .unwrap_or_default()
            .to_owned();
        let scopes = job.memo["scopes"]
            .as_array()
            .map(|items| {
                items
                    .iter()
                    .filter_map(|item| item.as_str().map(str::to_owned))
                    .collect()
            })
            .unwrap_or_default();
        let session = job.memo["session_id"]
            .as_str()
            .unwrap_or_default()
            .to_owned();
        let sso_tenant_id = job.memo["sso_tenant_id"]
            .as_str()
            .unwrap_or_default()
            .to_owned();
        call.principal = Some(Claims {
            user: user.into(),
            tenant: job.memo["tenant_id"].as_str().unwrap_or_default().into(),
            session,
            sso_tenant_id,
            auth_method,
            api_key_id,
            api_key_profile,
            scopes,
            ..Claims::default()
        });
    }
    let execute = async {
        let input = values::parse(&job.input).map_err(Fault::internal)?;
        let operation = &service.operations[&plan.operation];
        let input = values::normalize(&host.bundle.types, &operation.input, input)
            .map_err(Fault::internal)?;
        let outcome = host
            .invoke(&call, service, &plan.operation, None, "durable", &input)
            .await?;
        if outcome.is_streamed() {
            return Err(Fault::internal("execution returned a stream"));
        }
        Ok(outcome)
    };
    let lease = effective_lease(reg);
    let lease_ms = i64::from(effective_lease_ms(reg));
    let timeout_deadline = claimed_at + effective_timeout(reg);
    let initial_lease_deadline = (claimed_at + lease).min(timeout_deadline);
    let heartbeat_period = Duration::from_nanos(
        u64::try_from(lease.as_nanos() / 3)
            .unwrap_or(u64::MAX)
            .max(1_000_000),
    );
    // A stopping host stops claiming work, but a running execution keeps its
    // lease for the drain window: most handlers finish within it.
    let drained = async {
        stop.cancelled().await;
        sleep(DRAIN_TIMEOUT).await;
    };
    let in_flight_heartbeat: std::sync::Mutex<Option<Arc<Client>>> = std::sync::Mutex::new(None);
    let in_flight_ref = &in_flight_heartbeat;
    let job_id = job.id.as_str();
    let lease_ref = lease_id.as_str();
    let call_for_cancel = call.clone();
    struct ActiveCancelGuard {
        map: Arc<ActiveCancelMap>,
        key: (String, String),
    }
    impl Drop for ActiveCancelGuard {
        fn drop(&mut self) {
            self.map
                .lock()
                .expect("active cancels lock")
                .remove(&self.key);
        }
    }
    let cancel_key = (service.address.clone(), job.id.clone());
    host.engine
        .active_cancels
        .lock()
        .expect("active cancels lock")
        .insert(cancel_key.clone(), call.clone());
    let _active_cancel_guard = ActiveCancelGuard {
        map: host.engine.active_cancels.clone(),
        key: cancel_key,
    };
    // Re-verify the lease AFTER registering the local cancel handle so a
    // concurrent CancelJob that committed between claim and registration
    // cannot be missed, preventing post-cancel execution side effects.
    {
        let verify_client = host.engine.connection().await?;
        let still_leased = verify_client
            .query_opt(
                "SELECT 1 FROM scenery.durable_jobs
                 WHERE service=$1 AND id=$2 AND lease_id=$3 AND state='running'",
                &[&reg.service, &job.id, &lease_id],
            )
            .await?;
        if still_leased.is_none() {
            return Ok(true);
        }
    }
    let job_tenant = job.memo["tenant_id"].as_str().unwrap_or_default().to_owned();
    host.live_hub.publish_job(crate::live_hub::JobProgressEvent {
        execution_id: job.id.clone(),
        service: reg.service.clone(),
        tenant_id: job_tenant.clone(),
        state: "running".into(),
        stage: String::new(),
        progress: 0.0,
        meta: None,
    });
    let run_outcome = run_with_lease_heartbeats(
        execute,
        drained,
        move |cause| call_for_cancel.cancel_with(cause),
        heartbeat_period,
        lease,
        initial_lease_deadline,
        timeout_deadline,
        |remaining| async move {
            // Bound each renewal attempt to at most half the remaining lease so a
            // single timeout leaves room to reconnect and retry before expiry.
            let step_budget =
                Duration::from_secs(5).min((remaining / 2).max(Duration::from_millis(1)));
            let step_deadline = Instant::now() + step_budget;
            let client = match timeout(step_budget, host.engine.connection()).await {
                Ok(Ok(client)) => client,
                Ok(Err(error)) => return LeaseAttempt::Retryable(error),
                Err(_) => {
                    return LeaseAttempt::Retryable(anyhow::anyhow!(
                        "durable heartbeat connect timed out"
                    ));
                }
            };
            let Some(query_budget) = step_deadline
                .checked_duration_since(Instant::now())
                .filter(|d| !d.is_zero())
            else {
                return LeaseAttempt::Retryable(anyhow::anyhow!(
                    "durable heartbeat budget exhausted"
                ));
            };
            *in_flight_ref.lock().expect("heartbeat client slot") = Some(client.clone());
            let result = timeout(
                query_budget,
                client.execute(
                    "UPDATE scenery.durable_jobs SET lease_until=LEAST(timeout_at,now() + ($4::bigint * interval '1 millisecond'))
                     WHERE service=$1 AND id=$2 AND lease_id=$3 AND state='running'
                       AND lease_until > now() AND timeout_at > now()",
                    &[&reg.service, &job_id, &lease_ref, &lease_ms],
                ),
            )
            .await;
            *in_flight_ref.lock().expect("heartbeat client slot") = None;
            match result {
                Ok(Ok(updated)) if updated > 0 => LeaseAttempt::Confirmed(()),
                Ok(Ok(_)) => {
                    // Distinguish attempt timeout on Postgres's clock from lease loss.
                    let timed_out = timeout(
                        Duration::from_secs(2),
                        client.query_opt(
                            "SELECT timeout_at IS NOT NULL AND timeout_at <= now()
                             FROM scenery.durable_jobs
                             WHERE service=$1 AND id=$2 AND lease_id=$3 AND state='running'",
                            &[&reg.service, &job_id, &lease_ref],
                        ),
                    )
                    .await
                    .ok()
                    .and_then(|res| res.ok())
                    .flatten()
                    .is_some_and(|row| row.get::<_, bool>(0));
                    if timed_out {
                        LeaseAttempt::TimedOut
                    } else {
                        LeaseAttempt::Lost
                    }
                }
                Ok(Err(error)) => {
                    host.engine.reset_connection(&client);
                    LeaseAttempt::Retryable(error.into())
                }
                Err(_) => {
                    host.engine.reset_connection(&client);
                    LeaseAttempt::Retryable(anyhow::anyhow!(
                        "durable heartbeat query timed out"
                    ))
                }
            }
        },
    )
    .await;
    // If an in-flight heartbeat was cancelled by lease expiry, drain, or completion,
    // clear its cached connection so the next poll does not inherit a wedged socket.
    if let Some(wedged) = in_flight_heartbeat
        .lock()
        .expect("heartbeat client slot")
        .take()
    {
        host.engine.reset_connection(&wedged);
    }
    let (completion, lease_deadline) = match run_outcome {
        LeaseRunOutcome::Finished(Ok(value), deadline) => (
            AttemptCompletion::Succeeded(values::encode(&value.json()).into_bytes()),
            deadline,
        ),
        LeaseRunOutcome::Finished(Err(fault), deadline) if fault.code == "deadline_exceeded" => (
            AttemptCompletion::Failed {
                error_blob: TIMEOUT_ERROR_JSON.to_vec(),
                error_message: "durable attempt timed out".into(),
                retryable: reg.retry_on_timeout,
                timed_out: true,
                reason: "timeout",
            },
            deadline,
        ),
        LeaseRunOutcome::Finished(Err(fault), deadline) => {
            let report = host.telemetry.fault_failure(&fault, fault.code);
            let error_message = match &report {
                Some(token) => format!("execution failed (report {token})"),
                None => "execution failed".into(),
            };
            (
                AttemptCompletion::Failed {
                    error_blob: values::encode(&json!({
                        "code": "SCN9000",
                        "message": "execution failed",
                        "report_token": report,
                    }))
                    .into_bytes(),
                    error_message,
                    retryable: true,
                    timed_out: false,
                    reason: "exhausted",
                },
                deadline,
            )
        }
        LeaseRunOutcome::TimedOut(deadline) => (
            AttemptCompletion::Failed {
                error_blob: TIMEOUT_ERROR_JSON.to_vec(),
                error_message: "durable attempt timed out".into(),
                retryable: reg.retry_on_timeout,
                timed_out: true,
                reason: "timeout",
            },
            deadline,
        ),
        LeaseRunOutcome::Drained(deadline) => {
            call.cancel_with(CancelCause::Shutdown);
            let release_deadline = deadline.min(Instant::now() + Duration::from_secs(5));
            retry_lease_write(
                release_deadline,
                Duration::from_millis(100),
                Duration::from_millis(500),
                |remaining| async move {
                    let connect_budget = Duration::from_secs(2).min(remaining);
                    let client = match timeout(connect_budget, host.engine.connection()).await {
                        Ok(Ok(client)) => client,
                        Ok(Err(error)) => return LeaseAttempt::Retryable(error),
                        Err(_) => {
                            return LeaseAttempt::Retryable(anyhow::anyhow!(
                                "durable release connect timed out"
                            ));
                        }
                    };
                    let Some(query_budget) = release_deadline
                        .checked_duration_since(Instant::now())
                        .filter(|d| !d.is_zero())
                        .map(|d| Duration::from_secs(2).min(d))
                    else {
                        return LeaseAttempt::Retryable(anyhow::anyhow!(
                            "durable release budget exhausted"
                        ));
                    };
                    match timeout(query_budget, release(&client, reg, job_id, lease_ref)).await {
                        Ok(Ok(true)) => LeaseAttempt::Confirmed(()),
                        Ok(Ok(false)) => LeaseAttempt::Lost,
                        Ok(Err(error)) => {
                            host.engine.reset_connection(&client);
                            LeaseAttempt::Retryable(error)
                        }
                        Err(_) => {
                            host.engine.reset_connection(&client);
                            LeaseAttempt::Retryable(anyhow::anyhow!(
                                "durable release query timed out"
                            ))
                        }
                    }
                },
            )
            .await?;
            return Ok(true);
        }
        LeaseRunOutcome::LeaseLost => {
            call.cancel_with(CancelCause::LeaseLost);
            return Ok(true);
        }
    };
    let delay = retry_delay(reg, job.attempt);
    let recorded_state = record_attempt_completion(
        host,
        service,
        plan,
        &job,
        lease_ref,
        lease_deadline,
        delay,
        &completion,
    )
    .await?;
    if let Some(state) = recorded_state.filter(|s| matches!(s.as_str(), "succeeded" | "failed")) {
        host.live_hub.publish_job(crate::live_hub::JobProgressEvent {
            execution_id: job.id.clone(),
            service: reg.service.clone(),
            tenant_id: job_tenant,
            state,
            stage: String::new(),
            progress: if matches!(completion, AttemptCompletion::Succeeded(_)) {
                1.0
            } else {
                0.0
            },
            meta: None,
        });
    }
    Ok(true)
}

#[derive(Deserialize)]
struct CancelJobRequest {
    execution_id: String,
}

/// Handles `POST /host/v1/durable/cancel` from a worker to explicitly cancel a
/// queued or running durable job belonging to its service.
pub(crate) async fn serve_cancel(
    host: &Host,
    scope: &crate::host::Scope,
    service: &Service,
    body: Incoming,
) -> Result<Reply, Fault> {
    let raw = transport::read(body, 16 << 10)
        .await
        .map_err(|_| Fault::invalid())?;
    let req: CancelJobRequest = serde_json::from_slice(&raw).map_err(|_| Fault::invalid())?;
    let execution_id = req.execution_id.trim();
    if execution_id.is_empty() || execution_id.len() > 128 {
        return Err(Fault::invalid());
    }
    let owned_addresses: Vec<String> = service
        .durable
        .values()
        .map(|plan| plan.registration.address.clone())
        .collect();
    if owned_addresses.is_empty() {
        return Ok(json_reply(StatusCode::OK, &json!({"canceled": false})));
    }
    let client = host.engine.connection().await.map_err(Fault::internal)?;
    let row = client
        .query_opt(
            "WITH canceled AS (
                UPDATE scenery.durable_jobs j
                SET state='canceled', completed_at=now(), updated_at=now(),
                    lease_id=NULL, lease_owner=NULL, lease_until=NULL
                FROM scenery.durable_tasks t
                WHERE j.service=$1 AND j.id=$2 AND j.state IN ('queued','running')
                  AND t.service=j.service AND t.name=j.task_name AND t.version=j.task_version
                  AND COALESCE(NULLIF(j.memo_json->>'execution_address', ''), t.handler_ref) = ANY($3)
                RETURNING j.id, j.attempt, j.memo_json
            ), ev AS (
                INSERT INTO scenery.durable_job_events(service, job_id, attempt, event_type, payload_blob)
                SELECT $1, id, attempt, 'job.canceled', '{\"reason\":\"cancel\"}'::bytea FROM canceled
            )
            SELECT id, memo_json FROM canceled",
            &[&service.name, &execution_id, &owned_addresses],
        )
        .await
        .map_err(Fault::internal)?;
    let canceled = if let Some(row) = row {
        let memo: Value = row.get(1);
        let tenant = memo["tenant_id"]
            .as_str()
            .or_else(|| scope.call.principal.as_ref().map(|p| p.tenant.as_str()))
            .unwrap_or_default()
            .to_owned();
        host.engine
            .cancel_active_attempt(&service.address, execution_id);
        host.live_hub.publish_job(crate::live_hub::JobProgressEvent {
            execution_id: execution_id.to_owned(),
            service: service.name.clone(),
            tenant_id: tenant,
            state: "canceled".into(),
            stage: String::new(),
            progress: 0.0,
            meta: None,
        });
        true
    } else {
        false
    };
    Ok(json_reply(StatusCode::OK, &json!({"canceled": canceled})))
}

#[derive(Deserialize)]
struct ProgressReportRequest {
    #[serde(default)]
    stage: String,
    #[serde(default)]
    progress: f64,
    #[serde(default)]
    meta: Option<Value>,
}

/// Handles `POST /host/v1/durable/progress` from a running durable worker,
/// persisting a `job.progress` event and broadcasting it to live SSE watchers.
pub(crate) async fn serve_progress(
    host: &Host,
    scope: &crate::host::Scope,
    service: &Service,
    body: Incoming,
) -> Result<Reply, Fault> {
    let Some(execution_id) = scope
        .call
        .execution_id
        .as_deref()
        .filter(|id| !id.is_empty())
    else {
        return Err(Fault::new(
            400,
            "failed_precondition",
            "progress reporting requires an active durable execution",
        ));
    };
    let raw = transport::read(body, 64 << 10)
        .await
        .map_err(|_| Fault::invalid())?;
    let req: ProgressReportRequest = serde_json::from_slice(&raw).map_err(|_| Fault::invalid())?;
    if !req.progress.is_finite() || !(0.0..=1.0).contains(&req.progress) {
        return Err(Fault::invalid());
    }
    let tenant_id = scope
        .call
        .principal
        .as_ref()
        .map(|p| p.tenant.clone())
        .unwrap_or_default();
    let payload = json!({
        "stage": req.stage,
        "progress": req.progress,
        "meta": req.meta,
    });
    if let Ok(client) = host.engine.connection().await {
        let blob = values::encode(&payload).into_bytes();
        let _ = client
            .execute(
                "INSERT INTO scenery.durable_job_events(service, job_id, event_type, payload_blob)
                 SELECT $1, id, 'job.progress', $3
                 FROM scenery.durable_jobs
                 WHERE service=$1 AND id=$2 AND state='running'",
                &[&service.name, &execution_id, &blob],
            )
            .await;
    }
    host.live_hub.publish_job(crate::live_hub::JobProgressEvent {
        execution_id: execution_id.to_owned(),
        service: service.name.clone(),
        tenant_id,
        state: "running".into(),
        stage: req.stage,
        progress: req.progress,
        meta: req.meta,
    });
    Ok(json_reply(StatusCode::OK, &json!({"ok": true})))
}

/// Handles `POST /host/v1/durable/wake` after a worker commits a SQL
/// transaction containing `scenery.commit_staged_job`.
pub(crate) async fn serve_wake(host: &Host) -> Result<Reply, Fault> {
    host.engine.wake_consumers();
    Ok(json_reply(StatusCode::OK, &json!({"ok": true})))
}

#[derive(Debug)]
pub(crate) enum LeaseAttempt<T> {
    Confirmed(T),
    Lost,
    TimedOut,
    Retryable(anyhow::Error),
}

enum LeaseRunOutcome<T> {
    Finished(T, Instant),
    TimedOut(Instant),
    Drained(Instant),
    LeaseLost,
}

async fn cancel_and_finish<T, Exec: std::future::Future<Output = T>>(
    execute: &mut std::pin::Pin<&mut Exec>,
    on_cancel: impl FnOnce(CancelCause),
    cause: CancelCause,
) {
    on_cancel(cause);
    let _ = timeout(Duration::from_millis(500), execute.as_mut()).await;
}

#[allow(clippy::too_many_arguments)]
async fn run_with_lease_heartbeats<T, Exec, Drain, Cancel, Renew, RenewFut>(
    execute: Exec,
    drained: Drain,
    on_cancel: Cancel,
    heartbeat_period: Duration,
    lease: Duration,
    initial_lease_deadline: Instant,
    timeout_deadline: Instant,
    mut renew: Renew,
) -> LeaseRunOutcome<T>
where
    Exec: std::future::Future<Output = T>,
    Drain: std::future::Future<Output = ()>,
    Cancel: FnOnce(CancelCause),
    Renew: FnMut(Duration) -> RenewFut,
    RenewFut: std::future::Future<Output = LeaseAttempt<()>>,
{
    tokio::pin!(execute);
    tokio::pin!(drained);
    let mut lease_deadline = initial_lease_deadline;
    let mut heartbeat = interval(heartbeat_period);
    heartbeat.tick().await;
    let mut retry_delay = Duration::from_millis(250).min(heartbeat_period);
    let mut retry_at: Option<Instant> = None;

    loop {
        let _should_renew = tokio::select! {
            result = &mut execute => return LeaseRunOutcome::Finished(result, lease_deadline),
            () = &mut drained => {
                cancel_and_finish(&mut execute, on_cancel, CancelCause::Shutdown).await;
                return LeaseRunOutcome::Drained(lease_deadline);
            }
            () = sleep_until(timeout_deadline) => {
                cancel_and_finish(&mut execute, on_cancel, CancelCause::Timeout).await;
                return LeaseRunOutcome::TimedOut(lease_deadline);
            }
            () = sleep_until(lease_deadline), if lease_deadline < timeout_deadline => {
                eprintln!("durable lease expired before renewal succeeded; cancelling attempt");
                cancel_and_finish(&mut execute, on_cancel, CancelCause::LeaseLost).await;
                return LeaseRunOutcome::LeaseLost;
            }
            _ = heartbeat.tick(), if retry_at.is_none() => true,
            () = sleep_until(retry_at.unwrap_or(lease_deadline)), if retry_at.is_some() => true,
        };
        let started = Instant::now();
        if started >= timeout_deadline {
            cancel_and_finish(&mut execute, on_cancel, CancelCause::Timeout).await;
            return LeaseRunOutcome::TimedOut(lease_deadline);
        }
        let remaining = lease_deadline.saturating_duration_since(started);
        if remaining.is_zero() {
            eprintln!("durable lease expired before renewal started; cancelling attempt");
            cancel_and_finish(&mut execute, on_cancel, CancelCause::LeaseLost).await;
            return LeaseRunOutcome::LeaseLost;
        }
        let attempt = tokio::select! {
            result = &mut execute => return LeaseRunOutcome::Finished(result, lease_deadline),
            () = &mut drained => {
                cancel_and_finish(&mut execute, on_cancel, CancelCause::Shutdown).await;
                return LeaseRunOutcome::Drained(lease_deadline);
            }
            () = sleep_until(timeout_deadline) => {
                cancel_and_finish(&mut execute, on_cancel, CancelCause::Timeout).await;
                return LeaseRunOutcome::TimedOut(lease_deadline);
            }
            () = sleep_until(lease_deadline), if lease_deadline < timeout_deadline => {
                eprintln!("durable lease expired while renewing; cancelling attempt");
                cancel_and_finish(&mut execute, on_cancel, CancelCause::LeaseLost).await;
                return LeaseRunOutcome::LeaseLost;
            }
            attempt = renew(remaining) => attempt,
        };
        match attempt {
            LeaseAttempt::Confirmed(()) => {
                lease_deadline = (started + lease).min(timeout_deadline);
                if retry_at.take().is_some() {
                    heartbeat.reset();
                }
                retry_delay = Duration::from_millis(250).min(heartbeat_period);
            }
            LeaseAttempt::TimedOut => {
                cancel_and_finish(&mut execute, on_cancel, CancelCause::Timeout).await;
                return LeaseRunOutcome::TimedOut(lease_deadline);
            }
            LeaseAttempt::Lost => {
                cancel_and_finish(&mut execute, on_cancel, CancelCause::LeaseLost).await;
                return LeaseRunOutcome::LeaseLost;
            }
            LeaseAttempt::Retryable(error) => {
                eprintln!("durable lease heartbeat failed; retrying until lease deadline: {error:#}");
                let now = Instant::now();
                let left = lease_deadline.saturating_duration_since(now);
                let wait = retry_delay.min(left / 4);
                retry_at = Some((now + wait).min(lease_deadline));
                retry_delay = (retry_delay * 2).min(Duration::from_secs(2));
            }
        }
    }
}

pub(crate) async fn retry_lease_write<Op, OpFut>(
    deadline: Instant,
    initial_backoff: Duration,
    max_backoff: Duration,
    mut op: Op,
) -> Result<bool>
where
    Op: FnMut(Duration) -> OpFut,
    OpFut: std::future::Future<Output = LeaseAttempt<()>>,
{
    let mut backoff = initial_backoff;
    let mut last_error: Option<anyhow::Error> = None;
    loop {
        let now = Instant::now();
        let Some(remaining) = deadline
            .checked_duration_since(now)
            .filter(|duration| !duration.is_zero())
        else {
            return match last_error {
                Some(error) => Err(error),
                None => Ok(false),
            };
        };
        match op(remaining).await {
            LeaseAttempt::Confirmed(()) => return Ok(true),
            LeaseAttempt::Lost | LeaseAttempt::TimedOut => return Ok(false),
            LeaseAttempt::Retryable(error) => {
                let now = Instant::now();
                let Some(left) = deadline
                    .checked_duration_since(now)
                    .filter(|duration| !duration.is_zero())
                else {
                    return Err(error);
                };
                if left <= Duration::from_millis(1) {
                    return Err(error);
                }
                last_error = Some(error);
                let wait = backoff.min(left / 2).max(Duration::from_millis(1));
                sleep(wait).await;
                backoff = (backoff * 2).min(max_backoff);
            }
        }
    }
}

/// Hands a leased job back when the host stops before its handler finished.
/// The attempt is returned with the lease: a deployment is not a failure,
/// and the job is claimable again at once instead of after its lease.
async fn release(client: &Client, reg: &Registration, job: &str, lease: &str) -> Result<bool> {
    let updated = client
        .execute(
            "WITH released AS (
                UPDATE scenery.durable_jobs SET state='queued', attempt=GREATEST(attempt-1,0), run_after=now(),
                    lease_id=NULL, lease_owner=NULL, lease_token_hash=NULL, lease_until=NULL, timeout_at=NULL,
                    updated_at=now()
                WHERE service=$1 AND id=$2 AND lease_id=$3 AND state='running' AND lease_until > now()
                RETURNING service,id,attempt
             ) INSERT INTO scenery.durable_job_events (service,job_id,attempt,event_type)
               SELECT service,id,attempt,'job.lease_released' FROM released",
            &[&reg.service, &job, &lease],
        )
        .await?;
    Ok(updated > 0)
}

fn retry_delay(reg: &Registration, attempt: i32) -> i64 {
    let delay = ms(reg.retry_initial) as f64
        * f64::from(reg.retry_backoff.max(1.0)).powi(attempt.saturating_sub(1));
    let bound = ms(reg.retry_max).max(ms(reg.retry_initial)) as f64;
    let noise = OffsetDateTime::now_utc().nanosecond() as f64 / 1e9;
    (delay.min(bound) * (1.0 + (2.0 * noise - 1.0) * f64::from(reg.retry_jitter)))
        .min(bound)
        .max(0.0) as i64
}

#[cfg(test)]
#[path = "durable_test.rs"]
mod tests;
