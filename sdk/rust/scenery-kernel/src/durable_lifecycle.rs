use std::sync::Arc;
use std::time::Duration;

use anyhow::{Context, Result, ensure};
use serde_json::{Value, json};
use tokio::time::{Instant, timeout};
use tokio_postgres::{Client, Transaction};

use crate::durable::{Job, LeaseAttempt, enqueue_job, retry_lease_write};
use crate::host::Host;
use crate::plan::{Durable, Service};
use crate::values;

pub(crate) const TIMEOUT_ERROR_JSON: &[u8] =
    br#"{"code":"deadline_exceeded","message":"durable attempt timed out"}"#;

pub(crate) enum AttemptCompletion {
    Succeeded(Vec<u8>),
    Suspended,
    Failed {
        error_blob: Vec<u8>,
        error_message: String,
        retryable: bool,
        timed_out: bool,
        reason: &'static str,
    },
}

pub(crate) fn verify_durable(workers: &[Service]) -> Result<()> {
    for service in workers {
        for (address, plan) in &service.durable {
            let Some(target_address) = plan.on_failure_address() else {
                continue;
            };
            ensure!(
                target_address != address,
                "durable execution {} cannot target itself in on_failure",
                address
            );
            let target = service.durable.get(target_address).with_context(|| {
                format!(
                    "durable execution {} on_failure target {} is absent from service {}",
                    address, target_address, service.address
                )
            })?;
            ensure!(
                target.on_failure_address().is_none(),
                "durable execution {} on_failure target {} cannot declare on_failure",
                address,
                target_address
            );
        }
    }
    Ok(())
}

pub(crate) async fn enqueue_on_failure(
    tx: &Transaction<'_>,
    host: &Host,
    service: &Service,
    plan: &Durable,
    job_id: &str,
    attempt: i32,
    reason: &str,
    error_message: &str,
    input_blob: &[u8],
    original_memo: &Value,
) -> Result<bool> {
    let Some(target_address) = plan.on_failure_address() else {
        return Ok(false);
    };
    let target = service
        .durable
        .get(target_address)
        .context("on_failure target execution is absent from service")?;
    let original_input = values::parse(input_blob).context("parse failed job input")?;
    let payload = json!({
        "job_id": job_id,
        "task_name": plan.registration.external_name,
        "attempt": attempt,
        "reason": reason,
        "error": error_message,
        "input": original_input,
    });
    let mut memo = json!({
        "origin": original_memo.get("origin").cloned().unwrap_or(Value::Null),
        "trace_id": original_memo.get("trace_id").cloned().unwrap_or(Value::Null),
        "traceparent": original_memo.get("traceparent").cloned().unwrap_or(Value::Null),
        "caller_binding": format!("{}:on_failure", plan.registration.address),
        "principal": original_memo.get("principal").cloned().unwrap_or(Value::Null),
        "workload": original_memo.get("workload").cloned().unwrap_or(Value::Null),
        "tenant_id": original_memo.get("tenant_id").cloned().unwrap_or(Value::Null),
        "session_id": original_memo.get("session_id").cloned().unwrap_or(Value::Null),
        "sso_tenant_id": original_memo.get("sso_tenant_id").cloned().unwrap_or(Value::Null),
        "actor_id": original_memo.get("actor_id").cloned().unwrap_or(Value::Null),
        "auth_method": original_memo.get("auth_method").cloned().unwrap_or(Value::Null),
        "api_key_id": original_memo.get("api_key_id").cloned().unwrap_or(Value::Null),
        "api_key_profile": original_memo.get("api_key_profile").cloned().unwrap_or(Value::Null),
        "scopes": original_memo.get("scopes").cloned().unwrap_or(Value::Null),
        "failed_job_id": job_id,
        "failure_reason": reason,
        "event_depth": original_memo["event_depth"].as_u64().unwrap_or(0),
    });
    crate::durable::stamp_durable_audit_memo(&mut memo, service, target);
    let key = format!("on_failure:{job_id}");
    let (target_job, inserted) = enqueue_job(tx, target, &payload, &memo, Some(key)).await?;
    if inserted
        && service
            .operations
            .get(&target.operation)
            .is_some_and(|op| op.audit)
        && let Some(generation) = host.generation()
        && let Ok(target_call) =
            crate::durable::build_durable_call(generation, target, &target_job.id, &memo)
    {
        let binding_ref = format!("{}:on_failure", plan.registration.address);
        let event = crate::audit::build_operation_audit_event(
            &target_call,
            service,
            &target.operation,
            &binding_ref,
            "enqueue",
            &payload,
            "accepted",
            Some("dispatch.enqueued"),
            Some(&target_job.id),
            None,
        );
        crate::audit::insert_event_in_tx(tx, &event).await?;
    }
    Ok(inserted)
}

pub(crate) async fn expire_stale_jobs(
    host: &Host,
    service: &Service,
    plan: &Durable,
    client: &Arc<Client>,
    step_timeout: Duration,
) -> Result<()> {
    let reg = &plan.registration;
    let audit_enabled = service
        .operations
        .get(&plan.operation)
        .is_some_and(|op| op.audit);
    let has_hook = plan.on_failure_address().is_some();
    let on_failure_audited = plan
        .on_failure_address()
        .and_then(|addr| service.durable.get(addr))
        .and_then(|target| service.operations.get(&target.operation))
        .is_some_and(|op| op.audit);
    if !has_hook && !audit_enabled {
        let expire_result = timeout(
            step_timeout,
            client.execute(
                "WITH targets AS (
                    SELECT id, (timeout_at IS NOT NULL AND timeout_at <= now()) AS timed_out
                    FROM scenery.durable_jobs
                    WHERE service=$1 AND task_name=$2 AND state='running'
                      AND (lease_until <= now() OR timeout_at <= now())
                    FOR UPDATE SKIP LOCKED
                 ), expired AS (
                    UPDATE scenery.durable_jobs j SET
                        state=CASE
                            WHEN t.timed_out THEN
                                CASE WHEN $3 AND j.attempt < j.max_attempts THEN 'queued' ELSE 'failed' END
                            ELSE
                                CASE WHEN j.attempt < j.max_attempts THEN 'queued' ELSE 'failed' END
                        END,
                        run_after=now(),
                        error_codec='json',
                        error_blob=CASE
                            WHEN t.timed_out THEN '{\"code\":\"deadline_exceeded\",\"message\":\"durable attempt timed out\"}'::bytea
                            ELSE '{\"code\":\"lease_expired\",\"message\":\"durable lease expired\"}'::bytea
                        END,
                        lease_id=NULL, lease_owner=NULL, lease_token_hash=NULL, lease_until=NULL, timeout_at=NULL,
                        completed_at=CASE
                            WHEN (t.timed_out AND (NOT $3 OR j.attempt >= j.max_attempts))
                              OR (NOT t.timed_out AND j.attempt >= j.max_attempts)
                            THEN now()
                            ELSE NULL
                        END,
                        updated_at=now()
                    FROM targets t
                    WHERE j.service=$1 AND j.id=t.id
                    RETURNING j.service, j.id, j.attempt, t.timed_out
                 )
                 INSERT INTO scenery.durable_job_events (service, job_id, attempt, event_type)
                 SELECT service, id, attempt,
                        CASE WHEN timed_out THEN 'job.timed_out' ELSE 'job.lease_expired' END
                 FROM expired",
                &[&reg.service, &reg.external_name, &reg.retry_on_timeout],
            ),
        )
        .await;
        return match expire_result {
            Ok(Ok(_)) => Ok(()),
            Ok(Err(error)) => {
                host.engine.reset_connection(client);
                Err(error.into())
            }
            Err(_) => {
                host.engine.reset_connection(client);
                Err(anyhow::anyhow!("durable expire query timed out"))
            }
        };
    }

    // Fast path when on_failure or audit is configured: avoid checking out a
    // dedicated transaction connection unless at least one stale row exists.
    let has_stale = match timeout(
        step_timeout,
        client.query_one(
            "SELECT EXISTS(
                SELECT 1 FROM scenery.durable_jobs
                WHERE service=$1 AND task_name=$2 AND state='running'
                  AND (lease_until <= now() OR timeout_at <= now())
            )",
            &[&reg.service, &reg.external_name],
        ),
    )
    .await
    {
        Ok(Ok(row)) => row.get::<_, bool>(0),
        Ok(Err(error)) => {
            host.engine.reset_connection(client);
            return Err(error.into());
        }
        Err(_) => {
            host.engine.reset_connection(client);
            return Err(anyhow::anyhow!("durable stale check timed out"));
        }
    };
    if !has_stale {
        return Ok(());
    }

    if audit_enabled || on_failure_audited {
        timeout(step_timeout, host.audit.ensure_schema())
            .await
            .map_err(|_| anyhow::anyhow!("durable expire audit schema init timed out"))??;
    }

    let mut conn = timeout(step_timeout, host.engine.tx_pool.checkout())
        .await
        .map_err(|_| anyhow::anyhow!("durable expire tx checkout timed out"))??;
    let tx = timeout(step_timeout, conn.client_mut().transaction())
        .await
        .map_err(|_| anyhow::anyhow!("durable expire tx begin timed out"))??;
    let rows = timeout(
        step_timeout,
        tx.query(
            "WITH targets AS (
                SELECT id, (timeout_at IS NOT NULL AND timeout_at <= now()) AS timed_out
                FROM scenery.durable_jobs
                WHERE service=$1 AND task_name=$2 AND state='running'
                  AND (lease_until <= now() OR timeout_at <= now())
                FOR UPDATE SKIP LOCKED
             ), expired AS (
                UPDATE scenery.durable_jobs j SET
                    state=CASE
                        WHEN t.timed_out THEN
                            CASE WHEN $3 AND j.attempt < j.max_attempts THEN 'queued' ELSE 'failed' END
                        ELSE
                            CASE WHEN j.attempt < j.max_attempts THEN 'queued' ELSE 'failed' END
                    END,
                    run_after=now(),
                    error_codec='json',
                    error_blob=CASE
                        WHEN t.timed_out THEN '{\"code\":\"deadline_exceeded\",\"message\":\"durable attempt timed out\"}'::bytea
                        ELSE '{\"code\":\"lease_expired\",\"message\":\"durable lease expired\"}'::bytea
                    END,
                    lease_id=NULL, lease_owner=NULL, lease_token_hash=NULL, lease_until=NULL, timeout_at=NULL,
                    completed_at=CASE
                        WHEN (t.timed_out AND (NOT $3 OR j.attempt >= j.max_attempts))
                          OR (NOT t.timed_out AND j.attempt >= j.max_attempts)
                        THEN now()
                        ELSE NULL
                    END,
                    updated_at=now()
                FROM targets t
                WHERE j.service=$1 AND j.id=t.id
                RETURNING j.service, j.id, j.attempt, j.state, t.timed_out, j.input_blob, j.memo_json
             ), recorded AS (
                INSERT INTO scenery.durable_job_events (service, job_id, attempt, event_type)
                SELECT service, id, attempt,
                       CASE WHEN timed_out THEN 'job.timed_out' ELSE 'job.lease_expired' END
                FROM expired
             ) SELECT id, attempt, state, timed_out, input_blob, memo_json FROM expired",
            &[&reg.service, &reg.external_name, &reg.retry_on_timeout],
        ),
    )
    .await
    .map_err(|_| anyhow::anyhow!("durable expire tx query timed out"))??;

    let mut woke = false;
    for row in rows {
        let state: String = row.get(2);
        if state != "failed" {
            continue;
        }
        let id: String = row.get(0);
        let attempt: i32 = row.get(1);
        let timed_out: bool = row.get(3);
        let input_blob: Vec<u8> = row.get(4);
        let memo: Value = row.get(5);
        if has_hook {
            let (reason, message) = if timed_out {
                ("timeout", "durable attempt timed out")
            } else {
                ("lease_expired", "durable lease expired")
            };
            if enqueue_on_failure(
                &tx,
                host,
                service,
                plan,
                &id,
                attempt,
                reason,
                message,
                &input_blob,
                &memo,
            )
            .await?
            {
                woke = true;
            }
        }
        if audit_enabled
            && let Some(event) =
                build_expired_job_audit_event(host, service, plan, &id, timed_out, &input_blob, &memo)
        {
            timeout(step_timeout, crate::audit::insert_event_in_tx(&tx, &event))
                .await
                .map_err(|_| anyhow::anyhow!("durable expire audit insert timed out"))??;
        }
    }
    timeout(step_timeout, tx.commit())
        .await
        .map_err(|_| anyhow::anyhow!("durable expire tx commit timed out"))??;
    conn.release();
    if woke {
        host.engine.wake_consumers();
    }
    Ok(())
}

/// Promotes suspended durable workflows whose sleep timer or event-wait timeout
/// has elapsed back to `queued`, memoizing completed sleeps into `durable_steps`
/// and marking expired event waits `timed_out`. Uses `FOR UPDATE OF j, w SKIP
/// LOCKED` so concurrent consumers and event resolvers never deadlock or double-wake.
pub(crate) async fn wake_due_waits(
    host: &Host,
    plan: &Durable,
    client: &Arc<Client>,
    step_timeout: Duration,
) -> Result<()> {
    let reg = &plan.registration;
    let wake_result = timeout(
        step_timeout,
        client.execute(
            "WITH due AS (
                SELECT j.service, j.id AS job_id, w.step_name, w.kind
                FROM scenery.durable_jobs j
                JOIN scenery.durable_waits w
                  ON w.service = j.service AND w.job_id = j.id
                WHERE j.service = $1 AND j.task_name = $2
                  AND j.state = 'suspended'
                  AND w.status = 'waiting'
                  AND w.wake_at IS NOT NULL
                  AND w.wake_at <= now()
                FOR UPDATE OF j, w SKIP LOCKED
             ), resolved_waits AS (
                UPDATE scenery.durable_waits w
                SET status = CASE WHEN d.kind = 'sleep' THEN 'resolved' ELSE 'timed_out' END,
                    result_json = CASE
                        WHEN d.kind = 'sleep' THEN jsonb_build_object(
                            'woke_at',
                            to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS.MS\"Z\"')
                        )
                        ELSE NULL
                    END,
                    resolved_at = now()
                FROM due d
                WHERE w.service = d.service
                  AND w.job_id = d.job_id
                  AND w.step_name = d.step_name
                  AND w.status = 'waiting'
                RETURNING w.service, w.job_id, w.step_name, w.kind, w.result_json
             ), memoized AS (
                INSERT INTO scenery.durable_steps(service, job_id, step_name, output_json)
                SELECT service, job_id, step_name, result_json
                FROM resolved_waits
                WHERE kind = 'sleep' AND result_json IS NOT NULL
                ON CONFLICT (service, job_id, step_name) DO NOTHING
             ), resumed AS (
                UPDATE scenery.durable_jobs j
                SET state = 'queued', run_after = now(), updated_at = now()
                FROM (SELECT DISTINCT service, job_id FROM resolved_waits) d
                WHERE j.service = d.service AND j.id = d.job_id AND j.state = 'suspended'
                RETURNING j.service, j.id, j.attempt
             )
             INSERT INTO scenery.durable_job_events(service, job_id, attempt, event_type, payload_blob)
             SELECT service, id, attempt, 'job.resumed', '{}'::bytea FROM resumed",
            &[&reg.service, &reg.external_name],
        ),
    )
    .await;
    match wake_result {
        Ok(Ok(_)) => Ok(()),
        Ok(Err(error)) => {
            host.engine.reset_connection(client);
            Err(error.into())
        }
        Err(_) => {
            host.engine.reset_connection(client);
            Err(anyhow::anyhow!("durable wake due waits query timed out"))
        }
    }
}

fn build_expired_job_audit_event(
    host: &Host,
    service: &Service,
    plan: &Durable,
    job_id: &str,
    timed_out: bool,
    input_blob: &[u8],
    memo: &Value,
) -> Option<crate::audit::AuditEvent> {
    let generation = host.generation()?;
    let call = crate::durable::build_durable_call(generation, plan, job_id, memo).ok()?;
    let input = values::parse(input_blob).unwrap_or(Value::Null);
    let (outcome, detail) = if timed_out {
        ("timeout", "deadline_exceeded")
    } else {
        ("failure", "lease_expired")
    };
    let binding_ref = if call.caller.is_empty() {
        plan.registration.address.as_str()
    } else {
        call.caller.as_str()
    };
    Some(crate::audit::build_operation_audit_event(
        &call,
        service,
        &plan.operation,
        binding_ref,
        "durable",
        &input,
        outcome,
        Some(detail),
        Some(job_id),
        None,
    ))
}

#[allow(clippy::too_many_arguments)]
pub(crate) async fn record_attempt_completion(
    host: &Host,
    service: &Service,
    plan: &Durable,
    job: &Job,
    lease_ref: &str,
    lease_deadline: Instant,
    delay_ms: i64,
    completion: &AttemptCompletion,
    terminal_audit_event: Option<&crate::audit::AuditEvent>,
) -> Result<Option<String>> {
    let reg = &plan.registration;
    let job_id = job.id.as_str();
    match completion {
        AttemptCompletion::Succeeded(output) => {
            let confirmed = retry_lease_write(
                lease_deadline,
                Duration::from_millis(250),
                Duration::from_secs(2),
                |remaining| async move {
                    let connect_budget = Duration::from_secs(5).min(remaining);
                    let Some(audit_event) = terminal_audit_event else {
                        let client = match timeout(connect_budget, host.engine.connection()).await {
                            Ok(Ok(client)) => client,
                            Ok(Err(error)) => return LeaseAttempt::Retryable(error),
                            Err(_) => {
                                return LeaseAttempt::Retryable(anyhow::anyhow!(
                                    "durable completion connect timed out"
                                ));
                            }
                        };
                        let Some(query_budget) = lease_deadline
                            .checked_duration_since(Instant::now())
                            .filter(|d| !d.is_zero())
                            .map(|d| Duration::from_secs(5).min(d))
                        else {
                            return LeaseAttempt::Retryable(anyhow::anyhow!(
                                "durable completion budget exhausted"
                            ));
                        };
                        return match timeout(
                            query_budget,
                            client.execute(
                                "WITH completed AS (
                                    UPDATE scenery.durable_jobs SET
                                      state='succeeded',
                                      result_codec='json', result_blob=$4,
                                      error_codec=NULL, error_blob=NULL,
                                      lease_id=NULL, lease_owner=NULL, lease_token_hash=NULL, lease_until=NULL, timeout_at=NULL,
                                      completed_at=now(), updated_at=now()
                                    WHERE service=$1 AND id=$2 AND lease_id=$3 AND state='running' AND lease_until > now()
                                    RETURNING service, id, attempt
                                 ) INSERT INTO scenery.durable_job_events(service, job_id, attempt, event_type, payload_blob)
                                   SELECT service, id, attempt, 'job.succeeded', $4 FROM completed",
                                &[&reg.service, &job_id, &lease_ref, output],
                            ),
                        )
                        .await
                        {
                            Ok(Ok(updated)) if updated > 0 => LeaseAttempt::Confirmed(()),
                            Ok(Ok(_)) => LeaseAttempt::Lost,
                            Ok(Err(error)) => {
                                host.engine.reset_connection(&client);
                                LeaseAttempt::Retryable(error.into())
                            }
                            Err(_) => {
                                host.engine.reset_connection(&client);
                                LeaseAttempt::Retryable(anyhow::anyhow!(
                                    "durable completion query timed out"
                                ))
                            }
                        };
                    };
                    let mut conn = match timeout(connect_budget, host.engine.tx_pool.checkout()).await {
                        Ok(Ok(conn)) => conn,
                        Ok(Err(error)) => return LeaseAttempt::Retryable(error),
                        Err(_) => {
                            return LeaseAttempt::Retryable(anyhow::anyhow!(
                                "durable completion tx checkout timed out"
                            ));
                        }
                    };
                    let Some(tx_budget) = lease_deadline
                        .checked_duration_since(Instant::now())
                        .filter(|d| !d.is_zero())
                        .map(|d| Duration::from_secs(5).min(d))
                    else {
                        return LeaseAttempt::Retryable(anyhow::anyhow!(
                            "durable completion budget exhausted"
                        ));
                    };
                    let tx_result = timeout(tx_budget, async {
                        let tx = conn.client_mut().transaction().await?;
                        let updated = tx
                            .execute(
                                "WITH completed AS (
                                    UPDATE scenery.durable_jobs SET
                                      state='succeeded',
                                      result_codec='json', result_blob=$4,
                                      error_codec=NULL, error_blob=NULL,
                                      lease_id=NULL, lease_owner=NULL, lease_token_hash=NULL, lease_until=NULL, timeout_at=NULL,
                                      completed_at=now(), updated_at=now()
                                    WHERE service=$1 AND id=$2 AND lease_id=$3 AND state='running' AND lease_until > now()
                                    RETURNING service, id, attempt
                                 ) INSERT INTO scenery.durable_job_events(service, job_id, attempt, event_type, payload_blob)
                                   SELECT service, id, attempt, 'job.succeeded', $4 FROM completed",
                                &[&reg.service, &job_id, &lease_ref, output],
                            )
                            .await?;
                        if updated > 0 {
                            crate::audit::insert_event_in_tx(&tx, audit_event).await?;
                        }
                        tx.commit().await?;
                        Ok::<_, anyhow::Error>(updated > 0)
                    })
                    .await;
                    match tx_result {
                        Ok(Ok(true)) => {
                            conn.release();
                            LeaseAttempt::Confirmed(())
                        }
                        Ok(Ok(false)) => {
                            conn.release();
                            LeaseAttempt::Lost
                        }
                        Ok(Err(error)) => LeaseAttempt::Retryable(error),
                        Err(_) => LeaseAttempt::Retryable(anyhow::anyhow!(
                            "durable completion tx timed out"
                        )),
                    }
                },
            )
            .await?;
            Ok(confirmed.then(|| "succeeded".to_owned()))
        }
        AttemptCompletion::Suspended => {
            let final_state = Arc::new(std::sync::Mutex::new(None::<String>));
            let final_state_ref = final_state.clone();
            let confirmed = retry_lease_write(
                lease_deadline,
                Duration::from_millis(100),
                Duration::from_secs(2),
                |remaining| {
                    let final_state = final_state_ref.clone();
                    async move {
                        let step_budget = Duration::from_secs(5).min(remaining);
                        let mut conn =
                            match timeout(step_budget, host.engine.tx_pool.checkout()).await {
                                Ok(Ok(conn)) => conn,
                                Ok(Err(error)) => return LeaseAttempt::Retryable(error),
                                Err(_) => {
                                    return LeaseAttempt::Retryable(anyhow::anyhow!(
                                        "durable suspend tx checkout timed out"
                                    ));
                                }
                            };
                        let Some(tx_budget) = lease_deadline
                            .checked_duration_since(Instant::now())
                            .filter(|d| !d.is_zero())
                            .map(|d| Duration::from_secs(5).min(d))
                        else {
                            return LeaseAttempt::Retryable(anyhow::anyhow!(
                                "durable suspend budget exhausted"
                            ));
                        };
                        let tx_result = timeout(tx_budget, async {
                            let tx = conn.client_mut().transaction().await?;
                            // Acquire the job row lock FIRST so concurrent event
                            // resolvers (which also lock durable_jobs before
                            // updating durable_waits) strictly serialize with us.
                            let job_row = tx
                                .query_opt(
                                    "SELECT attempt FROM scenery.durable_jobs
                                     WHERE service = $1 AND id = $2 AND lease_id = $3
                                       AND state = 'running' AND lease_until > now()
                                     FOR UPDATE",
                                    &[&reg.service, &job_id, &lease_ref],
                                )
                                .await?;
                            if job_row.is_none() {
                                tx.commit().await?;
                                return Ok::<_, anyhow::Error>(None);
                            }
                            let wait_row = tx
                                .query_opt(
                                    "SELECT status, wake_at,
                                            (wake_at IS NOT NULL AND wake_at <= now()) AS due
                                     FROM scenery.durable_waits
                                     WHERE service = $1 AND job_id = $2
                                     ORDER BY (status = 'waiting') DESC, created_at DESC
                                     LIMIT 1",
                                    &[&reg.service, &job_id],
                                )
                                .await?;
                            let next_state = match wait_row {
                                Some(row) => {
                                    let status: String = row.get(0);
                                    let due: bool = row.get(2);
                                    if status == "waiting" && !due {
                                        "suspended"
                                    } else {
                                        // The wait resolved, timed out, or became due
                                        // between /durable/wait and worker exit; resume now.
                                        "queued"
                                    }
                                }
                                None => {
                                    // Worker returned 202 without registering a wait.
                                    // Re-queue without returning the attempt so a buggy
                                    // handler cannot spin indefinitely.
                                    "invalid"
                                }
                            };
                            if next_state == "invalid" {
                                let err_blob = br#"{"code":"SCN9000","message":"durable worker suspended without a registered wait"}"#;
                                let failed = update_failed_job(
                                    &tx,
                                    &reg.service,
                                    job_id,
                                    lease_ref,
                                    err_blob,
                                    true,
                                    false,
                                    true,
                                    delay_ms,
                                )
                                .await?;
                                tx.commit().await?;
                                return Ok(failed.map(|(_, st)| st));
                            }
                            let updated = tx
                                .query_opt(
                                    "WITH suspended AS (
                                        UPDATE scenery.durable_jobs j
                                        SET state = $4,
                                            attempt = GREATEST(j.attempt - 1, 0),
                                            run_after = CASE
                                                WHEN $4 = 'suspended' THEN COALESCE(
                                                    (SELECT w.wake_at FROM scenery.durable_waits w
                                                     WHERE w.service = j.service AND w.job_id = j.id
                                                       AND w.status = 'waiting'
                                                     ORDER BY w.created_at DESC LIMIT 1),
                                                    now()
                                                )
                                                ELSE now()
                                            END,
                                            lease_id = NULL,
                                            lease_owner = NULL,
                                            lease_token_hash = NULL,
                                            lease_until = NULL,
                                            timeout_at = NULL,
                                            updated_at = now()
                                        WHERE j.service = $1 AND j.id = $2 AND j.lease_id = $3
                                          AND j.state = 'running'
                                        RETURNING j.service, j.id, j.attempt, j.state
                                     ), ev AS (
                                        INSERT INTO scenery.durable_job_events(service, job_id, attempt, event_type, payload_blob)
                                        SELECT service, id, attempt,
                                               CASE WHEN state = 'suspended' THEN 'job.suspended' ELSE 'job.resumed' END,
                                               '{}'::bytea
                                        FROM suspended
                                     )
                                     SELECT state FROM suspended",
                                    &[&reg.service, &job_id, &lease_ref, &next_state],
                                )
                                .await?;
                            tx.commit().await?;
                            Ok(updated.map(|row| row.get::<_, String>(0)))
                        })
                        .await;
                        match tx_result {
                            Ok(Ok(Some(state))) => {
                                conn.release();
                                *final_state.lock().expect("final state lock") = Some(state);
                                LeaseAttempt::Confirmed(())
                            }
                            Ok(Ok(None)) => {
                                conn.release();
                                LeaseAttempt::Lost
                            }
                            Ok(Err(error)) => LeaseAttempt::Retryable(error),
                            Err(_) => LeaseAttempt::Retryable(anyhow::anyhow!(
                                "durable suspend tx timed out"
                            )),
                        }
                    }
                },
            )
            .await?;
            let recorded_state = final_state.lock().expect("final state lock").take();
            Ok(confirmed.then_some(recorded_state).flatten())
        }
        AttemptCompletion::Failed {
            error_blob,
            error_message,
            retryable,
            timed_out,
            reason,
        } => {
            let write_deadline = if *timed_out {
                lease_deadline.max(Instant::now() + Duration::from_secs(5))
            } else {
                lease_deadline
            };
            let has_hook = plan.on_failure_address().is_some();
            let needs_tx = has_hook || terminal_audit_event.is_some();
            let require_lease_unexpired = !*timed_out;
            let woke = Arc::new(std::sync::atomic::AtomicBool::new(false));
            let woke_ref = woke.clone();
            let final_state = Arc::new(std::sync::Mutex::new(None::<String>));
            let final_state_ref = final_state.clone();
            let confirmed = retry_lease_write(
                write_deadline,
                Duration::from_millis(250),
                Duration::from_secs(2),
                |remaining| {
                    let woke = woke_ref.clone();
                    let final_state = final_state_ref.clone();
                    async move {
                        let step_budget = Duration::from_secs(5).min(remaining);
                        if !needs_tx {
                            let client = match timeout(step_budget, host.engine.connection()).await {
                                Ok(Ok(client)) => client,
                                Ok(Err(error)) => return LeaseAttempt::Retryable(error),
                                Err(_) => {
                                    return LeaseAttempt::Retryable(anyhow::anyhow!(
                                        "durable completion connect timed out"
                                    ));
                                }
                            };
                            let Some(query_budget) = write_deadline
                                .checked_duration_since(Instant::now())
                                .filter(|d| !d.is_zero())
                                .map(|d| Duration::from_secs(5).min(d))
                            else {
                                return LeaseAttempt::Retryable(anyhow::anyhow!(
                                    "durable completion budget exhausted"
                                ));
                            };
                            match timeout(
                                query_budget,
                                update_failed_job(
                                    &*client,
                                    &reg.service,
                                    job_id,
                                    lease_ref,
                                    error_blob,
                                    *retryable,
                                    *timed_out,
                                    require_lease_unexpired,
                                    delay_ms,
                                ),
                            )
                            .await
                            {
                                Ok(Ok(Some((_, state)))) => {
                                    *final_state.lock().expect("final state lock") = Some(state);
                                    LeaseAttempt::Confirmed(())
                                }
                                Ok(Ok(None)) => LeaseAttempt::Lost,
                                Ok(Err(error)) => {
                                    host.engine.reset_connection(&client);
                                    LeaseAttempt::Retryable(error)
                                }
                                Err(_) => {
                                    host.engine.reset_connection(&client);
                                    LeaseAttempt::Retryable(anyhow::anyhow!(
                                        "durable completion query timed out"
                                    ))
                                }
                            }
                        } else {
                            let mut conn =
                                match timeout(step_budget, host.engine.tx_pool.checkout()).await {
                                    Ok(Ok(conn)) => conn,
                                    Ok(Err(error)) => return LeaseAttempt::Retryable(error),
                                    Err(_) => {
                                        return LeaseAttempt::Retryable(anyhow::anyhow!(
                                            "durable completion tx checkout timed out"
                                        ));
                                    }
                                };
                            let Some(tx_budget) = write_deadline
                                .checked_duration_since(Instant::now())
                                .filter(|d| !d.is_zero())
                                .map(|d| Duration::from_secs(5).min(d))
                            else {
                                return LeaseAttempt::Retryable(anyhow::anyhow!(
                                    "durable completion budget exhausted"
                                ));
                            };
                            let tx_result = timeout(tx_budget, async {
                                let tx = conn.client_mut().transaction().await?;
                                let Some((attempt, state)) = update_failed_job(
                                    &tx,
                                    &reg.service,
                                    job_id,
                                    lease_ref,
                                    error_blob,
                                    *retryable,
                                    *timed_out,
                                    require_lease_unexpired,
                                    delay_ms,
                                )
                                .await?
                                else {
                                    tx.commit().await?;
                                    return Ok::<_, anyhow::Error>(None);
                                };
                                let mut enqueued = false;
                                if state == "failed" {
                                    if has_hook {
                                        enqueued = enqueue_on_failure(
                                            &tx,
                                            host,
                                            service,
                                            plan,
                                            job_id,
                                            attempt,
                                            reason,
                                            error_message,
                                            &job.input,
                                            &job.memo,
                                        )
                                        .await?;
                                    }
                                    if let Some(audit_event) = terminal_audit_event {
                                        crate::audit::insert_event_in_tx(&tx, audit_event).await?;
                                    }
                                }
                                tx.commit().await?;
                                Ok(Some((enqueued, state)))
                            })
                            .await;
                            match tx_result {
                                Ok(Ok(Some((enqueued, state)))) => {
                                    conn.release();
                                    if enqueued {
                                        woke.store(true, std::sync::atomic::Ordering::SeqCst);
                                    }
                                    *final_state.lock().expect("final state lock") = Some(state);
                                    LeaseAttempt::Confirmed(())
                                }
                                Ok(Ok(None)) => {
                                    conn.release();
                                    LeaseAttempt::Lost
                                }
                                Ok(Err(error)) => LeaseAttempt::Retryable(error),
                                Err(_) => LeaseAttempt::Retryable(anyhow::anyhow!(
                                    "durable completion tx timed out"
                                )),
                            }
                        }
                    }
                },
            )
            .await?;
            if woke.load(std::sync::atomic::Ordering::SeqCst) {
                host.engine.wake_consumers();
            }
            let recorded_state = final_state.lock().expect("final state lock").take();
            Ok(confirmed.then_some(recorded_state).flatten())
        }
    }
}

#[allow(clippy::too_many_arguments)]
async fn update_failed_job(
    client: &impl tokio_postgres::GenericClient,
    service: &str,
    job_id: &str,
    lease_ref: &str,
    error_blob: &[u8],
    retryable: bool,
    timed_out: bool,
    require_lease_unexpired: bool,
    delay_ms: i64,
) -> Result<Option<(i32, String)>> {
    let row = client
        .query_opt(
            "WITH completed AS (
                UPDATE scenery.durable_jobs SET
                  state=CASE WHEN $5 AND attempt < max_attempts THEN 'queued' ELSE 'failed' END,
                  result_codec=NULL, result_blob=NULL,
                  error_codec='json', error_blob=$4,
                  lease_id=NULL, lease_owner=NULL, lease_token_hash=NULL, lease_until=NULL, timeout_at=NULL,
                  run_after=now() + ($6::bigint * interval '1 millisecond'),
                  completed_at=CASE WHEN NOT $5 OR attempt >= max_attempts THEN now() ELSE NULL END,
                  updated_at=now()
                WHERE service=$1 AND id=$2 AND lease_id=$3 AND state='running'
                  AND (NOT $7 OR lease_until > now())
                RETURNING service, id, attempt, state
             ), timeout_event AS (
                INSERT INTO scenery.durable_job_events(service, job_id, attempt, event_type, payload_blob)
                SELECT service, id, attempt, 'job.timed_out', $4 FROM completed WHERE $8
             ), outcome_event AS (
                INSERT INTO scenery.durable_job_events(service, job_id, attempt, event_type, payload_blob)
                SELECT service, id, attempt,
                       CASE WHEN state='queued' THEN 'job.retry_scheduled' ELSE 'job.' || state END,
                       $4
                FROM completed
             ) SELECT attempt, state FROM completed",
            &[
                &service,
                &job_id,
                &lease_ref,
                &error_blob,
                &retryable,
                &delay_ms,
                &require_lease_unexpired,
                &timed_out,
            ],
        )
        .await?;
    Ok(row.map(|r| (r.get(0), r.get(1))))
}
