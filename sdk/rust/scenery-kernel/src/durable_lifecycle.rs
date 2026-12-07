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
    let memo = json!({
        "origin": original_memo.get("origin").cloned().unwrap_or(Value::Null),
        "trace_id": original_memo.get("trace_id").cloned().unwrap_or(Value::Null),
        "traceparent": original_memo.get("traceparent").cloned().unwrap_or(Value::Null),
        "caller_binding": format!("{}:on_failure", plan.registration.address),
        "principal": original_memo.get("principal").cloned().unwrap_or(Value::Null),
        "workload": original_memo.get("workload").cloned().unwrap_or(Value::Null),
        "tenant_id": original_memo.get("tenant_id").cloned().unwrap_or(Value::Null),
        "session_id": original_memo.get("session_id").cloned().unwrap_or(Value::Null),
        "actor_id": original_memo.get("actor_id").cloned().unwrap_or(Value::Null),
        "auth_method": original_memo.get("auth_method").cloned().unwrap_or(Value::Null),
        "api_key_id": original_memo.get("api_key_id").cloned().unwrap_or(Value::Null),
        "scopes": original_memo.get("scopes").cloned().unwrap_or(Value::Null),
        "failed_job_id": job_id,
        "failure_reason": reason,
        "event_depth": original_memo["event_depth"].as_u64().unwrap_or(0),
    });
    let key = format!("on_failure:{job_id}");
    let (_, inserted) = enqueue_job(tx, target, &payload, &memo, Some(key)).await?;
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
    if plan.on_failure_address().is_none() {
        let expire_result = timeout(
            step_timeout,
            client.query(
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
                 ) SELECT id, state, timed_out, input_blob, memo_json FROM expired",
                &[&reg.service, &reg.external_name, &reg.retry_on_timeout],
            ),
        )
        .await;
        return match expire_result {
            Ok(Ok(rows)) => {
                if audit_enabled {
                    for row in rows {
                        let state: String = row.get(1);
                        if state == "failed" {
                            let id: String = row.get(0);
                            let timed_out: bool = row.get(2);
                            let input_blob: Vec<u8> = row.get(3);
                            let memo: Value = row.get(4);
                            audit_expired_job(host, service, plan, &id, timed_out, &input_blob, &memo).await;
                        }
                    }
                }
                Ok(())
            }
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

    // Fast path when on_failure is configured: avoid checking out a dedicated
    // transaction connection unless at least one stale row exists.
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
    let mut failed_for_audit: Vec<(String, bool, Vec<u8>, Value)> = Vec::new();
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
        let (reason, message) = if timed_out {
            ("timeout", "durable attempt timed out")
        } else {
            ("lease_expired", "durable lease expired")
        };
        if enqueue_on_failure(
            &tx,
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
        if audit_enabled {
            failed_for_audit.push((id, timed_out, input_blob, memo));
        }
    }
    timeout(step_timeout, tx.commit())
        .await
        .map_err(|_| anyhow::anyhow!("durable expire tx commit timed out"))??;
    conn.release();
    if woke {
        host.engine.wake_consumers();
    }
    for (id, timed_out, input_blob, memo) in failed_for_audit {
        audit_expired_job(host, service, plan, &id, timed_out, &input_blob, &memo).await;
    }
    Ok(())
}

async fn audit_expired_job(
    host: &Host,
    service: &Service,
    plan: &Durable,
    job_id: &str,
    timed_out: bool,
    input_blob: &[u8],
    memo: &Value,
) {
    let Some(generation) = host.generation() else {
        return;
    };
    let mut headers = hyper::HeaderMap::new();
    if let Some(parent) = memo["traceparent"].as_str() {
        crate::host::header(&mut headers, "traceparent", parent);
    }
    let Ok(mut call) = crate::host::Call::new(
        generation,
        &headers,
        "DURABLE",
        &plan.registration.external_name,
        Duration::from_secs(5),
    ) else {
        return;
    };
    call.invocation_id = job_id.to_owned();
    call.execution_id = Some(job_id.to_owned());
    crate::durable::restore_call_from_memo(&mut call, memo);
    let input = values::parse(input_blob).unwrap_or(Value::Null);
    let (outcome, detail) = if timed_out {
        ("timeout", "deadline_exceeded")
    } else {
        ("failure", "lease_expired")
    };
    crate::durable::record_durable_terminal_audit(
        host,
        &call,
        service,
        plan,
        &input,
        outcome,
        Some(detail),
    )
    .await;
}

pub(crate) async fn record_attempt_completion(
    host: &Host,
    service: &Service,
    plan: &Durable,
    job: &Job,
    lease_ref: &str,
    lease_deadline: Instant,
    delay_ms: i64,
    completion: &AttemptCompletion,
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
                    match timeout(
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
                    }
                },
            )
            .await?;
            Ok(confirmed.then(|| "succeeded".to_owned()))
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
                        if !has_hook {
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
                                    enqueued = enqueue_on_failure(
                                        &tx,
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
