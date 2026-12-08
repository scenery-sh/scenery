use super::*;

#[test]
fn active_jobs_of_another_revision_require_a_migration() {
    let declared = BTreeMap::from([(("orders", "ship"), 2), (("orders", "bill"), 1)]);
    let active =
        |name: &str, revision: i32| vec![("orders".to_owned(), name.to_owned(), revision, 3)];
    assert!(migration_required(&declared, &[]).is_ok());
    assert!(migration_required(&declared, &active("ship", 2)).is_ok());
    assert!(migration_required(&declared, &active("bill", 1)).is_ok());
    // A bumped revision with jobs still queued at the previous one.
    let error = migration_required(&declared, &active("ship", 1)).unwrap_err();
    assert_eq!(
        error.to_string(),
        "durable store: migration_required: task \"ship\" has 3 active jobs at revision 1 but runtime provides revision 2"
    );
    // A removed execution, and the same name in another service.
    assert!(migration_required(&declared, &active("refund", 1)).is_err());
    let other = vec![("billing".to_owned(), "ship".to_owned(), 2, 1)];
    assert!(migration_required(&declared, &other).is_err());
}

/// Jobs already in a database carry the keys Go's
/// `contract.EncodeContractCompositeKey` built, which the shared corpus pins.
#[test]
fn dispatch_keys_match_the_go_corpus() {
    use base64::Engine;
    use base64::engine::general_purpose::URL_SAFE_NO_PAD;

    #[derive(Deserialize)]
    struct Case {
        name: String,
        fields: Vec<Key>,
        input: String,
        #[serde(default)]
        canonical: String,
        #[serde(default)]
        reject: bool,
    }
    let cases: Vec<Case> = serde_json::from_str(include_str!(
        "../../../../internal/contract/testdata/worker-keys-v1.json"
    ))
    .unwrap();
    assert!(cases.len() >= 15);
    for case in cases {
        let input = values::parse(case.input.as_bytes()).unwrap();
        let key = dispatch_key(&input, &case.fields);
        if case.reject {
            assert!(key.is_err(), "accepted {}", case.name);
            continue;
        }
        let expected = format!("scenery-key-v1.{}", URL_SAFE_NO_PAD.encode(&case.canonical));
        assert_eq!(key.unwrap(), expected, "{}", case.name);
    }
    // The exponent form Go's wire gives a float is keyed as its exact decimal.
    let amount: Vec<Key> =
        serde_json::from_value(json!([{"Name":"amount","Type":"float64"}])).unwrap();
    assert_eq!(
        dispatch_key(&values::parse(br#"{"amount":1e+06}"#).unwrap(), &amount).unwrap(),
        "scenery-key-v1.W3sic3RhdGUiOiJ2YWx1ZSIsInR5cGUiOiJmbG9hdDY0IiwidmFsdWUiOjEwMDAwMDB9XQ"
    );
    assert_eq!(dispatch_key(&json!({}), &[]).unwrap(), "");
}

fn registration(name: &str, revision: u32) -> Registration {
    serde_json::from_value(json!({
        "Address": format!("orders/execution/{name}"), "EngineAddress": "orders/engine/main",
        "ExternalName": name, "Service": "orders-probe", "Revision": revision,
        "DefaultTimeout": 60_000_000_000_u64, "DefaultLease": 30_000_000_000_u64,
        "MaxAttempts": 3, "RetryInitial": 1_000_000_000, "RetryMax": 2_000_000_000,
        "RetryBackoff": 2.0, "RetryJitter": 0.0, "SuccessRetention": 0, "FailureRetention": 0,
        "MaxConcurrency": 1, "DeduplicationRetention": 0, "DeduplicationConflict": "return_existing",
    }))
    .unwrap()
}

/// Runs the statements this module adds against a real server.
#[tokio::test]
#[ignore = "requires a local PostgreSQL database in DATABASE_URL"]
async fn postgres_guards_revisions_and_releases_leases() -> Result<()> {
    let (mut client, _driver) = connect().await?;
    let first = registration("ship", 1);
    reconcile(&mut client, &[&first]).await?;
    client
        .execute(
            "DELETE FROM scenery.durable_jobs WHERE service='orders-probe'",
            &[],
        )
        .await?;
    client.execute(
        "INSERT INTO scenery.durable_jobs (service,id,task_name,task_version,state,input_blob,memo_json,max_attempts)
         VALUES ('orders-probe','job-1','ship',1,'queued','{}'::bytea,'{}'::jsonb,3)", &[]).await?;

    // The same revision reconciles again; a bumped one must not strand
    // the queued job, and neither may dropping the execution.
    reconcile(&mut client, &[&first]).await?;
    let bumped = registration("ship", 2);
    let error = reconcile(&mut client, &[&bumped]).await.unwrap_err();
    assert!(
        error.to_string().contains("migration_required"),
        "{error:#}"
    );
    let other = registration("bill", 1);
    assert!(reconcile(&mut client, &[&other]).await.is_err());
    let enabled: bool = client
        .query_one(
            "SELECT enabled FROM scenery.durable_tasks WHERE service='orders-probe' AND name='ship'",
            &[],
        )
        .await?
        .get(0);
    assert!(enabled, "a refused reconciliation changes nothing");

    // A lease handed back at shutdown returns the job and its attempt.
    client.execute(
        "UPDATE scenery.durable_jobs SET state='running', attempt=1, lease_id='lease-1',
            lease_owner='host', lease_until=now()+interval '1 minute', timeout_at=now()+interval '1 minute'
         WHERE service='orders-probe' AND id='job-1'", &[]).await?;
    release(&client, &first, "job-1", "another-lease").await?;
    async fn state(client: &Client) -> Result<(String, i32, bool)> {
        let row = client
            .query_one(
                "SELECT state, attempt, lease_id IS NULL FROM scenery.durable_jobs
                 WHERE service='orders-probe' AND id='job-1'",
                &[],
            )
            .await?;
        Ok((row.get(0), row.get(1), row.get(2)))
    }
    assert_eq!(state(&client).await?, ("running".into(), 1, false));
    release(&client, &first, "job-1", "lease-1").await?;
    assert_eq!(state(&client).await?, ("queued".into(), 0, true));
    let released: i64 = client
        .query_one(
            "SELECT count(*) FROM scenery.durable_job_events
             WHERE service='orders-probe' AND job_id='job-1' AND event_type='job.lease_released'",
            &[],
        )
        .await?
        .get(0);
    assert_eq!(released, 1);

    // Once the job is gone the revision may move on, and the task the
    // deployment stopped declaring is disabled.
    client
        .execute(
            "DELETE FROM scenery.durable_jobs WHERE service='orders-probe'",
            &[],
        )
        .await?;
    reconcile(&mut client, &[&other]).await?;
    let rows = client
        .query(
            "SELECT name, enabled FROM scenery.durable_tasks WHERE service='orders-probe' ORDER BY name",
            &[],
        )
        .await?;
    let tasks: Vec<(String, bool)> = rows.iter().map(|row| (row.get(0), row.get(1))).collect();
    assert_eq!(tasks, [("bill".into(), true), ("ship".into(), false)]);
    client
        .execute(
            "DELETE FROM scenery.durable_tasks WHERE service='orders-probe'",
            &[],
        )
        .await?;
    Ok(())
}

#[tokio::test]
#[ignore = "requires a local PostgreSQL database in DATABASE_URL"]
async fn install_schema_skips_ddl_once_current_version_is_installed() -> Result<()> {
    let (mut holder, _holder_driver) = connect().await?;
    install_schema(&mut holder).await?;
    let tx = holder.transaction().await?;
    tx.batch_execute(
        "LOCK TABLE scenery.durable_jobs, scenery.durable_tasks IN ROW EXCLUSIVE MODE",
    )
    .await?;
    let (mut starter, _starter_driver) = connect().await?;
    tokio::time::timeout(Duration::from_secs(2), install_schema(&mut starter))
        .await
        .context("install_schema blocked on live table locks")??;
    tx.rollback().await?;
    Ok(())
}

#[tokio::test]
async fn execute_next_returns_immediately_when_stop_is_cancelled() -> Result<()> {
    let (_sender, receiver) = tokio::sync::watch::channel(None);
    let bundle: crate::plan::Bundle = serde_json::from_value(json!({
        "version": 1, "contract_revision": "contract", "programs": [],
        "reports": {"schema_revision": "sha256:fixture", "producer_version": "test"},
        "host": {"Name": "test", "Workers": []}, "types": {},
        "host_config_keys": [],
    }))?;
    let host = Host::new(
        bundle,
        Value::Null,
        Default::default(),
        "control".into(),
        crate::host::Mode::Production,
        (
            CancellationToken::new(),
            crate::assistant::Gateway::new(None, None, &[])?,
        ),
        receiver,
    )?;
    let service: Service = serde_json::from_value(json!({
        "Address": "orders/service/orders", "Module": "orders", "Name": "orders",
        "Process": "worker-orders", "Runtime": "go",
        "Operations": {}, "Clients": {}, "Bindings": [], "Durable": {},
        "Schedules": [], "Stores": {},
    }))?;
    let plan: Durable = serde_json::from_value(json!({
        "Operation": "orders/operation/ship",
        "Registration": {
            "Address": "orders/execution/ship", "EngineAddress": "orders/engine/main",
            "ExternalName": "ship", "Service": "orders", "Revision": 1,
            "DefaultTimeout": 0, "DefaultLease": 30_000_000_000_u64,
            "MaxAttempts": 3, "RetryInitial": 1_000_000_000, "RetryMax": 2_000_000_000,
            "RetryBackoff": 2.0, "RetryJitter": 0.0, "SuccessRetention": 0, "FailureRetention": 0,
            "MaxConcurrency": 1, "DeduplicationRetention": 0, "DeduplicationConflict": "return_existing"
        },
        "Dedupe": [], "Concurrency": []
    }))?;
    let stop = CancellationToken::new();
    stop.cancel();
    // Even without DATABASE_URL or a published generation, a cancelled stop
    // token must exit before touching Postgres.
    assert!(!execute_next(&host, &service, &plan, &stop).await?);
    Ok(())
}

#[test]
fn effective_timeout_and_lease_normalize_zero_and_clamp_lease_to_timeout() {
    let make = |timeout: u64, lease: u64| Registration {
        address: "orders/execution/ship".into(),
        engine_address: "orders/engine/main".into(),
        external_name: "ship".into(),
        service: "orders".into(),
        revision: 1,
        default_timeout: timeout,
        default_lease: lease,
        max_attempts: 3,
        retry_initial: 1_000_000_000,
        retry_max: 2_000_000_000,
        retry_backoff: 2.0,
        retry_jitter: 0.0,
        retry_on_timeout: false,
        success_retention: 0,
        failure_retention: 0,
        max_concurrency: 1,
        per_key_concurrency: 0,
        fairness: String::new(),
        deduplication_retention: 0,
        deduplication_conflict: "return_existing".into(),
    };

    let zero_both = make(0, 0);
    assert_eq!(effective_timeout(&zero_both), Duration::from_secs(60));
    assert_eq!(effective_lease(&zero_both), Duration::from_secs(60));

    let zero_timeout_positive_lease = make(0, 5_000_000_000);
    assert_eq!(
        effective_timeout(&zero_timeout_positive_lease),
        Duration::from_secs(60)
    );
    assert_eq!(
        effective_lease(&zero_timeout_positive_lease),
        Duration::from_secs(5)
    );

    let lease_exceeding_timeout = make(10_000_000_000, 90_000_000_000);
    assert_eq!(
        effective_timeout(&lease_exceeding_timeout),
        Duration::from_secs(10)
    );
    assert_eq!(
        effective_lease(&lease_exceeding_timeout),
        Duration::from_secs(10)
    );

    let sub_ms_lease = make(1_000_000_000, 500_000);
    assert_eq!(effective_lease_ms(&sub_ms_lease), 1);
    assert_eq!(effective_lease(&sub_ms_lease), Duration::from_millis(1));

    let sub_ms_timeout = make(500_000, 0);
    assert_eq!(effective_timeout_ms(&sub_ms_timeout), 1);
    assert_eq!(effective_lease_ms(&sub_ms_timeout), 1);
    assert_eq!(effective_timeout(&sub_ms_timeout), Duration::from_millis(1));
    assert_eq!(effective_lease(&sub_ms_timeout), Duration::from_millis(1));
}

#[tokio::test]
async fn durable_heartbeats_survive_transient_db_failures_and_cancel_only_when_lease_lost() {
    use std::sync::atomic::{AtomicUsize, Ordering};

    // 1. Two transient heartbeat errors followed by recovery keep the handler running until completion.
    let attempts = Arc::new(AtomicUsize::new(0));
    let recovered = Arc::new(Notify::new());
    let attempts_renew = attempts.clone();
    let recovered_renew = recovered.clone();
    let now = Instant::now();
    let outcome = run_with_lease_heartbeats(
        async {
            recovered.notified().await;
            "ok"
        },
        std::future::pending::<()>(),
        |_| {},
        Duration::from_millis(15),
        Duration::from_millis(200),
        now + Duration::from_millis(200),
        now + Duration::from_secs(5),
        move |remaining| {
            let attempts = attempts_renew.clone();
            let recovered = recovered_renew.clone();
            async move {
                assert!(!remaining.is_zero());
                let n = attempts.fetch_add(1, Ordering::SeqCst) + 1;
                if n <= 2 {
                    LeaseAttempt::Retryable(anyhow::anyhow!("connection terminated"))
                } else {
                    recovered.notify_one();
                    LeaseAttempt::Confirmed(())
                }
            }
        },
    )
    .await;
    match outcome {
        LeaseRunOutcome::Finished(value, _) => assert_eq!(value, "ok"),
        _ => panic!("expected handler to finish after transient heartbeat errors"),
    }
    assert!(attempts.load(Ordering::SeqCst) >= 3);

    // 2. Confirmed lease loss (0 rows affected) cancels immediately with LeaseLost.
    let now = Instant::now();
    let cancel_token = CancellationToken::new();
    let seen_cause = Arc::new(std::sync::Mutex::new(None));
    let cancel_for_cb = cancel_token.clone();
    let cause_for_cb = seen_cause.clone();
    let lost = run_with_lease_heartbeats(
        async move {
            cancel_token.cancelled().await;
        },
        std::future::pending::<()>(),
        move |cause| {
            *cause_for_cb.lock().unwrap() = Some(cause);
            cancel_for_cb.cancel();
        },
        Duration::from_millis(15),
        Duration::from_secs(5),
        now + Duration::from_secs(5),
        now + Duration::from_secs(10),
        |_| async { LeaseAttempt::Lost },
    )
    .await;
    assert!(matches!(lost, LeaseRunOutcome::LeaseLost));
    assert_eq!(*seen_cause.lock().unwrap(), Some(CancelCause::LeaseLost));

    // 3. Unrecovered DB failures cancel with LeaseLost when the last confirmed lease_deadline elapses.
    let now = Instant::now();
    let cancel_token = CancellationToken::new();
    let seen_cause = Arc::new(std::sync::Mutex::new(None));
    let cancel_for_cb = cancel_token.clone();
    let cause_for_cb = seen_cause.clone();
    let expired = run_with_lease_heartbeats(
        async move {
            cancel_token.cancelled().await;
        },
        std::future::pending::<()>(),
        move |cause| {
            *cause_for_cb.lock().unwrap() = Some(cause);
            cancel_for_cb.cancel();
        },
        Duration::from_millis(15),
        Duration::from_millis(60),
        now + Duration::from_millis(60),
        now + Duration::from_secs(5),
        |_| async { LeaseAttempt::Retryable(anyhow::anyhow!("db down")) },
    )
    .await;
    assert!(matches!(expired, LeaseRunOutcome::LeaseLost));
    assert_eq!(*seen_cause.lock().unwrap(), Some(CancelCause::LeaseLost));

    // 4. Timeout deadline cancels with Timeout (not LeaseLost) and returns TimedOut.
    let now = Instant::now();
    let cancel_token = CancellationToken::new();
    let seen_cause = Arc::new(std::sync::Mutex::new(None));
    let cancel_for_cb = cancel_token.clone();
    let cause_for_cb = seen_cause.clone();
    let timed_out = run_with_lease_heartbeats(
        async move {
            cancel_token.cancelled().await;
        },
        std::future::pending::<()>(),
        move |cause| {
            *cause_for_cb.lock().unwrap() = Some(cause);
            cancel_for_cb.cancel();
        },
        Duration::from_secs(5),
        Duration::from_millis(50),
        now + Duration::from_millis(50),
        now + Duration::from_millis(50),
        |_| async { LeaseAttempt::Confirmed(()) },
    )
    .await;
    assert!(matches!(timed_out, LeaseRunOutcome::TimedOut(_)));
    assert_eq!(*seen_cause.lock().unwrap(), Some(CancelCause::Timeout));

    // 5. Graceful drain cancels with Shutdown and returns Drained.
    let now = Instant::now();
    let cancel_token = CancellationToken::new();
    let seen_cause = Arc::new(std::sync::Mutex::new(None));
    let cancel_for_cb = cancel_token.clone();
    let cause_for_cb = seen_cause.clone();
    let drained = run_with_lease_heartbeats(
        async move {
            cancel_token.cancelled().await;
        },
        async {
            sleep(Duration::from_millis(20)).await;
        },
        move |cause| {
            *cause_for_cb.lock().unwrap() = Some(cause);
            cancel_for_cb.cancel();
        },
        Duration::from_secs(5),
        Duration::from_secs(5),
        now + Duration::from_secs(5),
        now + Duration::from_secs(10),
        |_| async { LeaseAttempt::Confirmed(()) },
    )
    .await;
    assert!(matches!(drained, LeaseRunOutcome::Drained(_)));
    assert_eq!(*seen_cause.lock().unwrap(), Some(CancelCause::Shutdown));
}

#[tokio::test]
async fn durable_completion_write_retries_until_lease_deadline_and_stops_on_loss() -> Result<()> {
    use std::sync::atomic::{AtomicUsize, Ordering};

    // Transient failures retry and succeed before lease deadline.
    let attempts = Arc::new(AtomicUsize::new(0));
    let attempts_op = attempts.clone();
    let confirmed = retry_lease_write(
        Instant::now() + Duration::from_secs(1),
        Duration::from_millis(10),
        Duration::from_millis(40),
        move |remaining| {
            let attempts = attempts_op.clone();
            async move {
                assert!(!remaining.is_zero());
                if attempts.fetch_add(1, Ordering::SeqCst) < 2 {
                    LeaseAttempt::Retryable(anyhow::anyhow!("pg restart"))
                } else {
                    LeaseAttempt::Confirmed(())
                }
            }
        },
    )
    .await?;
    assert!(confirmed);
    assert_eq!(attempts.load(Ordering::SeqCst), 3);

    // Confirmed lease loss stops immediately after 1 attempt without waiting for deadline.
    let lost_attempts = Arc::new(AtomicUsize::new(0));
    let lost_op = lost_attempts.clone();
    let confirmed = retry_lease_write(
        Instant::now() + Duration::from_secs(10),
        Duration::from_millis(10),
        Duration::from_millis(40),
        move |_| {
            let lost_attempts = lost_op.clone();
            async move {
                lost_attempts.fetch_add(1, Ordering::SeqCst);
                LeaseAttempt::Lost
            }
        },
    )
    .await?;
    assert!(!confirmed);
    assert_eq!(lost_attempts.load(Ordering::SeqCst), 1);

    // Exhausting the deadline returns the last retryable error without starting a write past deadline.
    let expired_calls = Arc::new(AtomicUsize::new(0));
    let expired_calls_op = expired_calls.clone();
    let deadline = Instant::now() + Duration::from_millis(35);
    let failed = retry_lease_write(
        deadline,
        Duration::from_millis(10),
        Duration::from_millis(20),
        move |remaining| {
            let expired_calls = expired_calls_op.clone();
            async move {
                expired_calls.fetch_add(1, Ordering::SeqCst);
                assert!(Instant::now() < deadline && !remaining.is_zero());
                LeaseAttempt::Retryable(anyhow::anyhow!("still down"))
            }
        },
    )
    .await;
    assert!(failed.is_err());
    assert!(expired_calls.load(Ordering::SeqCst) >= 1);

    // An already-expired deadline does not start any write.
    let zero_calls = Arc::new(AtomicUsize::new(0));
    let zero_op = zero_calls.clone();
    let ran = retry_lease_write(
        Instant::now(),
        Duration::from_millis(10),
        Duration::from_millis(20),
        move |_| {
            let zero_calls = zero_op.clone();
            async move {
                zero_calls.fetch_add(1, Ordering::SeqCst);
                LeaseAttempt::Confirmed(())
            }
        },
    )
    .await?;
    assert!(!ran);
    assert_eq!(zero_calls.load(Ordering::SeqCst), 0);
    Ok(())
}

#[test]
fn verify_durable_validates_on_failure_targets() {
    let make_plan = |addr: &str, on_failure: Option<&str>| -> Durable {
        serde_json::from_value(json!({
            "Operation": "orders/operation/ship",
            "Registration": {
                "Address": addr, "EngineAddress": "orders/engine/main",
                "ExternalName": addr, "Service": "orders", "Revision": 1,
                "DefaultTimeout": 60_000_000_000_u64, "DefaultLease": 30_000_000_000_u64,
                "MaxAttempts": 3, "RetryInitial": 1_000_000_000, "RetryMax": 2_000_000_000,
                "RetryBackoff": 2.0, "RetryJitter": 0.0, "SuccessRetention": 0, "FailureRetention": 0,
                "MaxConcurrency": 1, "DeduplicationRetention": 0, "DeduplicationConflict": "return_existing"
            },
            "Dedupe": [], "Concurrency": [],
            "OnFailure": on_failure,
        }))
        .unwrap()
    };
    let make_service = |plans: Vec<(&str, Option<&str>)>| -> Service {
        let mut service: Service = serde_json::from_value(json!({
            "Address": "orders/service/orders", "Module": "orders", "Name": "orders",
            "Process": "worker-orders", "Runtime": "go",
            "Operations": {}, "Clients": {}, "Bindings": [], "Durable": {},
            "Schedules": [], "Stores": {},
        }))
        .unwrap();
        for (addr, hook) in plans {
            service
                .durable
                .insert(addr.to_owned(), make_plan(addr, hook));
        }
        service
    };

    // Valid target without chained hook succeeds.
    assert!(
        crate::durable_lifecycle::verify_durable(&[make_service(vec![
            ("orders/execution/work", Some("orders/execution/failed")),
            ("orders/execution/failed", None),
        ])])
        .is_ok()
    );
    // Self-target fails.
    assert!(
        crate::durable_lifecycle::verify_durable(&[make_service(vec![(
            "orders/execution/work",
            Some("orders/execution/work")
        )])])
        .is_err()
    );
    // Missing target fails.
    assert!(
        crate::durable_lifecycle::verify_durable(&[make_service(vec![(
            "orders/execution/work",
            Some("orders/execution/missing")
        )])])
        .is_err()
    );
    // Chained on_failure fails.
    assert!(
        crate::durable_lifecycle::verify_durable(&[make_service(vec![
            ("orders/execution/a", Some("orders/execution/b")),
            ("orders/execution/b", Some("orders/execution/c")),
            ("orders/execution/c", None),
        ])])
        .is_err()
    );
}

#[test]
fn staged_helpers_hash_tokens_and_bound_ttl() {
    assert_eq!(
        stage_token_hash("abc"),
        "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
    );
    assert_eq!(normalize_stage_ttl_ms(None), 60_000);
    assert_eq!(normalize_stage_ttl_ms(Some(0)), 60_000);
    assert_eq!(normalize_stage_ttl_ms(Some(15)), 15_000);
    assert_eq!(normalize_stage_ttl_ms(Some(999)), 300_000);
    assert!(SCHEMA.contains("scenery.commit_staged_job"));
    assert!(SCHEMA.contains("scenery.commit_staged_event"));
}

#[test]
fn incremental_v7_schema_does_not_touch_live_durable_tables() {
    assert_eq!(SCHEMA_V7_VERSION, 7);
    assert_eq!(SCHEMA_V8_VERSION, 8);
    assert_eq!(SCHEMA_VERSION, 9);
    assert_eq!(SCHEMA_LOCK_TIMEOUT_SQL, "SET LOCAL lock_timeout = '5s'");
    for expected in [
        "scenery.live_events",
        "live_events_created_at_seq_idx",
        "scenery.assistant_conversations",
        "scenery.assistant_runs",
        "generation_digest",
        "scenery.assistant_approvals",
        "delivery_claimed_at",
        "scenery.assistant_commands",
        "assistant_commands_status_check",
        "scenery.rate_limit_buckets",
        "scenery.durable_concurrency_fairness",
        "scenery.durable_steps",
    ] {
        assert!(
            DURABLE_SCHEMA_V7_SQL.contains(expected),
            "DURABLE_SCHEMA_V7_SQL missing {expected}"
        );
        assert!(
            !SCHEMA.contains(expected),
            "base v1..v6 SCHEMA must not contain v7 object {expected}"
        );
    }
    assert!(
        DURABLE_SCHEMA_V7_SQL
            .contains("CHECK (status IN ('pending', 'running', 'completed', 'failed'))")
    );
    assert!(
        DURABLE_SCHEMA_V7_SQL
            .contains("ADD COLUMN IF NOT EXISTS updated_at TIMESTAMPTZ NOT NULL DEFAULT now()")
    );
    for live_table in [
        "durable_jobs",
        "durable_tasks",
        "durable_job_events",
        "durable_worker_tokens",
        "schedule_slots",
        "domain_events",
    ] {
        assert!(
            !DURABLE_SCHEMA_V7_SQL.contains(live_table),
            "incremental v7 migration must not touch live table {live_table}"
        );
    }
    // Every statement in DURABLE_SCHEMA_V7_SQL must be strictly idempotent.
    let statements: Vec<String> = DURABLE_SCHEMA_V7_SQL
        .split(';')
        .map(|stmt| stmt.split_whitespace().collect::<Vec<_>>().join(" "))
        .filter(|stmt| !stmt.is_empty())
        .collect();
    assert!(!statements.is_empty());
    for stmt in &statements {
        let idempotent = stmt.starts_with("CREATE TABLE IF NOT EXISTS ")
            || stmt.starts_with("CREATE INDEX IF NOT EXISTS ")
            || (stmt.starts_with("ALTER TABLE ")
                && (stmt.contains("ADD COLUMN IF NOT EXISTS ")
                    || stmt.contains("DROP CONSTRAINT IF EXISTS ")));
        assert!(
            idempotent,
            "v7 DDL statement is not strictly idempotent: {stmt}"
        );
    }
    // Checksum must be deterministic and content-addressed to DURABLE_SCHEMA_V7_SQL.
    let checksum = durable_schema_v7_checksum();
    assert_eq!(checksum, durable_schema_v7_checksum());
    let hex_digest = checksum
        .strip_prefix("durable-postgres-v7:")
        .expect("v7 checksum prefix");
    assert_eq!(hex_digest.len(), 64);
    assert!(hex_digest.bytes().all(|b| b.is_ascii_hexdigit()));
}

#[tokio::test]
async fn notification_wakeup_coalesces_high_volume_signals_without_blocking() {
    let wakeup = NotificationWakeup::new();
    // Burst of 10,000 rapid NOTIFY signals must never block or deadlock even with no active waiter.
    for _ in 0..10_000 {
        wakeup.signal();
    }
    // All 10,000 signals coalesce into a single pending wakeup permit.
    assert!(
        tokio::time::timeout(Duration::from_millis(50), wakeup.notified())
            .await
            .expect("coalesced wakeup must fire immediately")
    );
    // No queued backlog remains after the single coalesced wakeup.
    assert!(
        tokio::time::timeout(Duration::from_millis(20), wakeup.notified())
            .await
            .is_err(),
        "signals must coalesce instead of queuing"
    );
    // Closing wakes a blocked consumer with `false` and stays closed for future calls.
    let closer = wakeup.clone();
    let waiter = tokio::spawn(async move { wakeup.notified().await });
    tokio::task::yield_now().await;
    closer.close();
    assert!(!waiter.await.unwrap());
    assert!(!closer.notified().await);
}

#[tokio::test]
#[ignore = "requires a local PostgreSQL database in DATABASE_URL"]
async fn postgres_staged_jobs_and_events_commit_and_rollback_atomically() -> Result<()> {
    let (mut client, _driver) = connect().await?;
    let reg = registration("stage-worker", 1);
    reconcile(&mut client, &[&reg]).await?;
    client
        .execute("DELETE FROM scenery.durable_jobs WHERE service = 'orders-probe'", &[])
        .await?;
    client
        .execute("DELETE FROM scenery.domain_events WHERE event_name = 'stage.test.created'", &[])
        .await?;

    let plan: Durable = serde_json::from_value(json!({
        "Operation": "orders/operation/stage",
        "Registration": {
            "Address": "orders/execution/stage-worker",
            "EngineAddress": "orders/engine/main",
            "ExternalName": "stage-worker",
            "Service": "orders-probe",
            "Revision": 1,
            "DefaultTimeout": 60_000_000_000_u64,
            "DefaultLease": 30_000_000_000_u64,
            "MaxAttempts": 3,
            "RetryInitial": 1_000_000_000,
            "RetryMax": 2_000_000_000,
            "RetryBackoff": 2.0,
            "RetryJitter": 0.0,
            "SuccessRetention": 0,
            "FailureRetention": 0,
            "MaxConcurrency": 1,
            "DeduplicationRetention": 60_000_000_000_i64,
            "DeduplicationConflict": "return_existing",
        },
        "Dedupe": [{"Name": "id", "Type": "string"}],
        "Concurrency": [],
    }))?;
    let memo = json!({"principal": "u1"});
    let token = "secret-stage-token-1";
    let token_hash = stage_token_hash(token);

    // 1. Stage durable job -> stays staged, wrong token rejected, rollback keeps staged, commit promotes.
    let (job, inserted, _) = stage_job(
        &client,
        &plan,
        &json!({"id": "k1"}),
        &memo,
        None,
        &token_hash,
        60_000,
        None,
    )
    .await?;
    assert!(inserted);
    assert_eq!(job.state, "staged");

    // Wrong token fails.
    let wrong: bool = client
        .query_one(
            "SELECT scenery.commit_staged_job($1, $2, $3)",
            &[&"orders-probe", &job.id, &stage_token_hash("wrong")],
        )
        .await?
        .get(0);
    assert!(!wrong);

    // Rolled-back transaction leaves job staged.
    {
        let tx = client.transaction().await?;
        let ok: bool = tx
            .query_one(
                "SELECT scenery.commit_staged_job($1, $2, $3)",
                &[&"orders-probe", &job.id, &token_hash],
            )
            .await?
            .get(0);
        assert!(ok);
        tx.rollback().await?;
    }
    let st: String = client
        .query_one(
            "SELECT state FROM scenery.durable_jobs WHERE service = 'orders-probe' AND id = $1",
            &[&job.id],
        )
        .await?
        .get(0);
    assert_eq!(st, "staged");

    // Committed transaction promotes to queued and makes token single-use.
    {
        let tx = client.transaction().await?;
        let ok: bool = tx
            .query_one(
                "SELECT scenery.commit_staged_job($1, $2, $3)",
                &[&"orders-probe", &job.id, &token_hash],
            )
            .await?
            .get(0);
        assert!(ok);
        tx.commit().await?;
    }
    let st: String = client
        .query_one(
            "SELECT state FROM scenery.durable_jobs WHERE service = 'orders-probe' AND id = $1",
            &[&job.id],
        )
        .await?
        .get(0);
    assert_eq!(st, "queued");
    let second_commit: bool = client
        .query_one(
            "SELECT scenery.commit_staged_job($1, $2, $3)",
            &[&"orders-probe", &job.id, &token_hash],
        )
        .await?
        .get(0);
    assert!(!second_commit);

    // 2. Expired staged job releases dedupe key automatically on re-stage.
    let (expired_job, ins_exp, _) = stage_job(
        &client,
        &plan,
        &json!({"id": "k-exp"}),
        &memo,
        None,
        &stage_token_hash("tok-exp-1"),
        -1_000,
        None,
    )
    .await?;
    assert!(ins_exp);
    let (fresh_job, ins_fresh, _) = stage_job(
        &client,
        &plan,
        &json!({"id": "k-exp"}),
        &memo,
        None,
        &stage_token_hash("tok-exp-2"),
        60_000,
        None,
    )
    .await?;
    assert!(ins_fresh);
    assert_ne!(expired_job.id, fresh_job.id);

    // 3. Staged domain event + pre-staged subscriber job commit atomically via commit_staged_event.
    let ev_id = "ev-staged-1";
    let ev_token_hash = stage_token_hash("ev-tok-1");
    client
        .execute(
            "INSERT INTO scenery.domain_events(
                id, event_name, event_address, publisher_service, state,
                staged_expires_at, stage_token_hash, payload_blob, metadata_json, delivery_count
             ) VALUES ($1, 'stage.test.created', 'orders/event/created', 'orders/service/orders',
                'staged', now() + interval '60 seconds', $2, '{}'::bytea, '{}'::jsonb, 1)",
            &[&ev_id, &ev_token_hash],
        )
        .await?;
    let (sub_job, sub_ins, _) = stage_job(
        &client,
        &plan,
        &json!({"id": "k-ev-sub"}),
        &memo,
        None,
        &ev_token_hash,
        60_000,
        Some(ev_id),
    )
    .await?;
    assert!(sub_ins);
    assert_eq!(sub_job.state, "staged");

    // Wrong token returns -1.
    let bad_ev: i32 = client
        .query_one(
            "SELECT scenery.commit_staged_event($1, $2)",
            &[&ev_id, &stage_token_hash("wrong")],
        )
        .await?
        .get(0);
    assert_eq!(bad_ev, -1);

    // Correct token atomically publishes event and promotes subscriber job.
    let promoted: i32 = client
        .query_one(
            "SELECT scenery.commit_staged_event($1, $2)",
            &[&ev_id, &ev_token_hash],
        )
        .await?
        .get(0);
    assert_eq!(promoted, 1);

    let ev_state: String = client
        .query_one("SELECT state FROM scenery.domain_events WHERE id = $1", &[&ev_id])
        .await?
        .get(0);
    assert_eq!(ev_state, "published");
    let sub_state: String = client
        .query_one(
            "SELECT state FROM scenery.durable_jobs WHERE service = 'orders-probe' AND id = $1",
            &[&sub_job.id],
        )
        .await?
        .get(0);
    assert_eq!(sub_state, "queued");
    Ok(())
}

#[tokio::test]
async fn queue_depth_snapshot_uses_active_filter_index_and_ttl_cache() {
    assert!(
        QUEUE_DEPTH_SQL.contains("WHERE state <> 'succeeded'"),
        "queue depth query must exclude completed succeeded history"
    );
    assert!(
        !SCHEMA.contains("durable_jobs_active_state_idx"),
        "v1..v6 durable_schema.sql must not build durable_jobs_active_state_idx inside the base DDL transaction"
    );
    assert!(
        ACTIVE_STATE_INDEX_SQL.contains("durable_jobs_active_state_idx")
            && ACTIVE_STATE_INDEX_SQL.contains("WHERE state <> 'succeeded'"),
        "fresh durable schema install must define partial index for active states"
    );
    assert!(
        ACTIVE_STATE_INDEX_CONCURRENTLY_SQL.contains("CREATE INDEX CONCURRENTLY IF NOT EXISTS durable_jobs_active_state_idx")
            && ACTIVE_STATE_INDEX_CONCURRENTLY_SQL.contains("WHERE state <> 'succeeded'"),
        "v6->v7 upgrade must build partial index CONCURRENTLY"
    );

    let engine = Engine::new();
    let now = Instant::now();
    let cached = crate::telemetry_summary::DurableQueueSummary {
        available: true,
        staged: 1,
        queued: 4,
        running: 2,
        suspended: 3,
        failed: 1,
        dead_letter: 1,
        canceled: 0,
    };
    engine.store_queue_depth_cache(now, cached.clone());

    // Within TTL, queue_depth_snapshot returns the cached snapshot directly
    // without touching the durable heartbeat connection or opening a DB session.
    let sessions = crate::database::Pool::new();
    let hit = engine.queue_depth_snapshot(&sessions).await;
    assert!(hit.available);
    assert_eq!(hit.queued, 4);
    assert_eq!(hit.running, 2);
    assert_eq!(hit.dead_letter, 1);

    // After TTL expires, cached_queue_depth returns None so a fresh isolated query runs.
    let after_ttl = now + QUEUE_DEPTH_CACHE_TTL + Duration::from_millis(1);
    assert!(engine.cached_queue_depth(after_ttl).is_none());
}

#[test]
fn durable_v6_and_v7_to_v9_upgrades_use_concurrent_index_without_alter_table() {
    assert_eq!(
        plan_durable_migration(true, true, true, Some(9), true),
        DurableMigrationPlan::UpToDate
    );
    assert_eq!(
        plan_durable_migration(false, false, false, None, false),
        DurableMigrationPlan::BootstrapFresh
    );
    assert_eq!(
        plan_durable_migration(false, true, true, Some(8), true),
        DurableMigrationPlan::UpgradeV8ToV9
    );
    assert_eq!(
        plan_durable_migration(false, false, true, Some(7), true),
        DurableMigrationPlan::UpgradeV7ToV9Concurrently
    );
    assert_eq!(
        plan_durable_migration(false, false, false, Some(6), true),
        DurableMigrationPlan::UpgradeV6ToV9Concurrently
    );
    assert_eq!(
        plan_durable_migration(false, true, false, Some(8), true),
        DurableMigrationPlan::UpgradeV6ToV9Concurrently
    );
    assert_eq!(
        plan_durable_migration(false, false, false, Some(5), true),
        DurableMigrationPlan::UpgradePreV6
    );

    for plan in [
        DurableMigrationPlan::UpgradeV7ToV9Concurrently,
        DurableMigrationPlan::UpgradeV6ToV9Concurrently,
    ] {
        let upgrade_sql = concurrent_upgrade_sql(plan).unwrap();
        assert!(
            upgrade_sql.starts_with(
                "CREATE INDEX CONCURRENTLY IF NOT EXISTS durable_jobs_active_state_idx"
            ),
            "upgrade SQL must use CREATE INDEX CONCURRENTLY: {upgrade_sql}"
        );
        assert!(
            !upgrade_sql.to_ascii_uppercase().contains("ALTER TABLE"),
            "upgrade SQL must not re-execute v1..v6 ALTER TABLE statements: {upgrade_sql}"
        );
    }
    assert!(concurrent_upgrade_sql(DurableMigrationPlan::BootstrapFresh).is_none());
    assert!(concurrent_upgrade_sql(DurableMigrationPlan::UpToDate).is_none());
    assert!(concurrent_upgrade_sql(DurableMigrationPlan::UpgradeV8ToV9).is_none());

    // v9 durable workflows migration DDL and deterministic checksum.
    for expected in [
        "scenery.durable_waits",
        "durable_waits_due_idx",
        "durable_waits_event_idx",
        "'suspended'",
        "NOT VALID",
        "scenery.resolve_durable_event_waits",
        "scenery.commit_staged_event",
    ] {
        assert!(
            DURABLE_SCHEMA_V9_SQL.contains(expected),
            "DURABLE_SCHEMA_V9_SQL missing {expected}"
        );
    }
    assert!(VALIDATE_STATE_CHECK_SQL.contains("VALIDATE CONSTRAINT durable_jobs_state_check"));
    let v9_checksum = durable_schema_v9_checksum();
    assert_eq!(v9_checksum, durable_schema_v9_checksum());
    assert!(v9_checksum.starts_with("durable-postgres-v9:"));

    // Upgrade lock must poll with pg_try_advisory_lock (never blocking pg_advisory_lock
    // inside SQL, which holds a snapshot and can deadlock CREATE INDEX CONCURRENTLY).
    assert!(
        DURABLE_SCHEMA_TRY_LOCK_SQL.contains("pg_try_advisory_lock"),
        "upgrade lock SQL must use pg_try_advisory_lock: {DURABLE_SCHEMA_TRY_LOCK_SQL}"
    );
    assert!(
        !DURABLE_SCHEMA_TRY_LOCK_SQL.contains("pg_advisory_lock("),
        "upgrade lock SQL must not use blocking pg_advisory_lock: {DURABLE_SCHEMA_TRY_LOCK_SQL}"
    );
    assert!(
        DURABLE_SCHEMA_UNLOCK_SQL.contains("pg_advisory_unlock"),
        "upgrade unlock SQL must release session advisory lock: {DURABLE_SCHEMA_UNLOCK_SQL}"
    );

    // Invalid partial index from an aborted CONCURRENTLY build must be detected
    // via pg_index.indisvalid and dropped concurrently before rebuilding.
    assert!(
        ACTIVE_STATE_INDEX_VALIDITY_SQL.contains("indisvalid")
            && ACTIVE_STATE_INDEX_VALIDITY_SQL.contains("durable_jobs_active_state_idx"),
        "validity query must inspect pg_index.indisvalid: {ACTIVE_STATE_INDEX_VALIDITY_SQL}"
    );
    assert!(
        DROP_INVALID_ACTIVE_STATE_INDEX_CONCURRENTLY_SQL
            .contains("DROP INDEX CONCURRENTLY IF EXISTS scenery.durable_jobs_active_state_idx"),
        "invalid index cleanup must use DROP INDEX CONCURRENTLY: {DROP_INVALID_ACTIVE_STATE_INDEX_CONCURRENTLY_SQL}"
    );
    assert_eq!(
        plan_active_state_index_action(Some(true)),
        ActiveStateIndexAction::AlreadyValid
    );
    assert_eq!(
        plan_active_state_index_action(Some(false)),
        ActiveStateIndexAction::DropAndRebuild
    );
    assert_eq!(
        plan_active_state_index_action(None),
        ActiveStateIndexAction::Create
    );
}

#[test]
fn postgres_server_version_enforces_minimum_major_19() {
    assert_eq!(MIN_POSTGRES_MAJOR, 19);
    for valid in ["190000", "190001", "200000", " 190005 "] {
        assert!(
            validate_postgres_server_version_num(valid).is_ok(),
            "expected {valid:?} to pass"
        );
    }
    for invalid in ["", " ", "abc", "0", "140020", "170005", "180004", "189999"] {
        assert!(
            validate_postgres_server_version_num(invalid).is_err(),
            "expected {invalid:?} to fail"
        );
    }
}

#[tokio::test]
#[ignore = "requires a local PostgreSQL database in DATABASE_URL"]
async fn postgres_durable_workflows_sleep_event_signal_and_staged_commit() -> Result<()> {
    let (mut client, _driver) = connect().await?;
    let reg = registration("wf-worker", 1);
    reconcile(&mut client, &[&reg]).await?;
    for stmt in [
        "DELETE FROM scenery.durable_waits WHERE service = 'orders-probe'",
        "DELETE FROM scenery.durable_steps WHERE service = 'orders-probe'",
        "DELETE FROM scenery.durable_jobs WHERE service = 'orders-probe'",
        "DELETE FROM scenery.domain_events WHERE event_name = 'wf.payment.settled'",
    ] {
        client.execute(stmt, &[]).await?;
    }

    // 1. Sleep workflow: max_attempts = 1 survives suspend & wake without exhausting attempts.
    client
        .execute(
            "INSERT INTO scenery.durable_jobs(service, id, task_name, task_version, state, input_blob, memo_json, max_attempts, attempt, lease_id, lease_until)
             VALUES('orders-probe', 'wf-sleep-1', 'wf-worker', 1, 'running', '{}'::bytea, '{\"tenant_id\":\"tenant-a\"}'::jsonb, 1, 1, 'lease-sleep-1', now() + interval '60 seconds')",
            &[],
        )
        .await?;
    client
        .execute(
            "INSERT INTO scenery.durable_waits(service, job_id, step_name, kind, status, wake_at, tenant_id)
             VALUES('orders-probe', 'wf-sleep-1', 'cooldown', 'sleep', 'waiting', now() - interval '1 second', 'tenant-a')",
            &[],
        )
        .await?;
    client
        .execute(
            "UPDATE scenery.durable_jobs
             SET state = 'suspended', attempt = GREATEST(attempt - 1, 0), lease_id = NULL, lease_until = NULL
             WHERE service = 'orders-probe' AND id = 'wf-sleep-1'",
            &[],
        )
        .await?;
    client
        .execute(
            "WITH due AS (
                SELECT j.service, j.id AS job_id, w.step_name, w.kind
                FROM scenery.durable_jobs j
                JOIN scenery.durable_waits w ON w.service = j.service AND w.job_id = j.id
                WHERE j.service = 'orders-probe' AND j.task_name = 'wf-worker'
                  AND j.state = 'suspended' AND w.status = 'waiting'
                  AND w.wake_at IS NOT NULL AND w.wake_at <= now()
                FOR UPDATE OF j, w SKIP LOCKED
             ), resolved_waits AS (
                UPDATE scenery.durable_waits w
                SET status = CASE WHEN d.kind = 'sleep' THEN 'resolved' ELSE 'timed_out' END,
                    result_json = CASE WHEN d.kind = 'sleep' THEN jsonb_build_object('woke_at', '2026-12-08T00:00:00Z') ELSE NULL END,
                    resolved_at = now()
                FROM due d
                WHERE w.service = d.service AND w.job_id = d.job_id AND w.step_name = d.step_name AND w.status = 'waiting'
                RETURNING w.service, w.job_id, w.step_name, w.kind, w.result_json
             ), memoized AS (
                INSERT INTO scenery.durable_steps(service, job_id, step_name, output_json)
                SELECT service, job_id, step_name, result_json FROM resolved_waits
                WHERE kind = 'sleep' AND result_json IS NOT NULL
                ON CONFLICT (service, job_id, step_name) DO NOTHING
             )
             UPDATE scenery.durable_jobs j
             SET state = 'queued', run_after = now(), updated_at = now()
             FROM (SELECT DISTINCT service, job_id FROM resolved_waits) d
             WHERE j.service = d.service AND j.id = d.job_id AND j.state = 'suspended'",
            &[],
        )
        .await?;
    let sleep_row = client
        .query_one(
            "SELECT j.state, j.attempt, w.status, s.output_json->>'woke_at'
             FROM scenery.durable_jobs j
             JOIN scenery.durable_waits w ON w.service = j.service AND w.job_id = j.id
             JOIN scenery.durable_steps s ON s.service = j.service AND s.job_id = j.id AND s.step_name = w.step_name
             WHERE j.service = 'orders-probe' AND j.id = 'wf-sleep-1'",
            &[],
        )
        .await?;
    assert_eq!(sleep_row.get::<_, String>(0), "queued");
    assert_eq!(sleep_row.get::<_, i32>(1), 0);
    assert_eq!(sleep_row.get::<_, String>(2), "resolved");
    assert_eq!(sleep_row.get::<_, String>(3), "2026-12-08T00:00:00Z");

    // 2. Event wait + tenant isolation + staged event commit atomicity.
    client
        .execute(
            "INSERT INTO scenery.durable_jobs(service, id, task_name, task_version, state, input_blob, memo_json, max_attempts)
             VALUES('orders-probe', 'wf-ev-1', 'wf-worker', 1, 'suspended', '{}'::bytea, '{\"tenant_id\":\"tenant-a\"}'::jsonb, 1)",
            &[],
        )
        .await?;
    client
        .execute(
            "INSERT INTO scenery.durable_waits(service, job_id, step_name, kind, status, event_name, match_field, match_value, tenant_id)
             VALUES('orders-probe', 'wf-ev-1', 'wait-pay', 'event', 'waiting', 'wf.payment.settled', 'order_id', 'ord-42', 'tenant-a')",
            &[],
        )
        .await?;

    let wrong_tenant: i32 = client
        .query_one(
            "SELECT scenery.resolve_durable_event_waits('ev-wrong-t', 'wf.payment.settled', 'tenant-b', '', '{\"order_id\":\"ord-42\"}'::jsonb, NULL)",
            &[],
        )
        .await?
        .get(0);
    assert_eq!(wrong_tenant, 0);

    let wrong_key: i32 = client
        .query_one(
            "SELECT scenery.resolve_durable_event_waits('ev-wrong-k', 'wf.payment.settled', 'tenant-a', '', '{\"order_id\":\"ord-99\"}'::jsonb, NULL)",
            &[],
        )
        .await?
        .get(0);
    assert_eq!(wrong_key, 0);

    let ev_id = "ev-wf-staged-1";
    let ev_tok_hash = stage_token_hash("wf-stage-token-1");
    client
        .execute(
            "INSERT INTO scenery.domain_events(
                id, event_name, event_address, publisher_service, state,
                staged_expires_at, stage_token_hash, payload_blob, metadata_json, delivery_count
             ) VALUES (
                $1, 'wf.payment.settled', 'orders/event/settled', 'orders/service/orders',
                'staged', now() + interval '60 seconds', $2,
                '{\"order_id\":\"ord-42\",\"amount\":500}'::bytea,
                '{\"tenant_id\":\"tenant-a\"}'::jsonb, 0
             )",
            &[&ev_id, &ev_tok_hash],
        )
        .await?;
    {
        let tx = client.transaction().await?;
        let woken: i32 = tx
            .query_one(
                "SELECT scenery.commit_staged_event($1, $2)",
                &[&ev_id, &ev_tok_hash],
            )
            .await?
            .get(0);
        assert_eq!(woken, 1);
        tx.rollback().await?;
    }
    let still_suspended: String = client
        .query_one(
            "SELECT state FROM scenery.durable_jobs WHERE service = 'orders-probe' AND id = 'wf-ev-1'",
            &[],
        )
        .await?
        .get(0);
    assert_eq!(still_suspended, "suspended");

    {
        let tx = client.transaction().await?;
        let woken: i32 = tx
            .query_one(
                "SELECT scenery.commit_staged_event($1, $2)",
                &[&ev_id, &ev_tok_hash],
            )
            .await?
            .get(0);
        assert_eq!(woken, 1);
        tx.commit().await?;
    }
    let ev_row = client
        .query_one(
            "SELECT j.state, w.status, w.matched_event_id, (s.output_json->>'amount')::int
             FROM scenery.durable_jobs j
             JOIN scenery.durable_waits w ON w.service = j.service AND w.job_id = j.id
             JOIN scenery.durable_steps s ON s.service = j.service AND s.job_id = j.id AND s.step_name = w.step_name
             WHERE j.service = 'orders-probe' AND j.id = 'wf-ev-1'",
            &[],
        )
        .await?;
    assert_eq!(ev_row.get::<_, String>(0), "queued");
    assert_eq!(ev_row.get::<_, String>(1), "resolved");
    assert_eq!(ev_row.get::<_, String>(2), ev_id);
    assert_eq!(ev_row.get::<_, i32>(3), 500);

    // 3. Signal with service isolation (p_service) wakes matching service only.
    client
        .execute(
            "INSERT INTO scenery.durable_jobs(service, id, task_name, task_version, state, input_blob, memo_json, max_attempts)
             VALUES('orders-probe', 'wf-sig-1', 'wf-worker', 1, 'suspended', '{}'::bytea, '{}'::jsonb, 1)",
            &[],
        )
        .await?;
    client
        .execute(
            "INSERT INTO scenery.durable_waits(service, job_id, step_name, kind, status, event_name, match_value, tenant_id)
             VALUES('orders-probe', 'wf-sig-1', 'wait-approve', 'event', 'waiting', 'order.approved', 'ord-77', '')",
            &[],
        )
        .await?;
    let wrong_svc: i32 = client
        .query_one(
            "SELECT scenery.resolve_durable_event_waits('', 'order.approved', '', 'ord-77', '{\"by\":\"alice\"}'::jsonb, 'other-service')",
            &[],
        )
        .await?
        .get(0);
    assert_eq!(wrong_svc, 0);
    let right_svc: i32 = client
        .query_one(
            "SELECT scenery.resolve_durable_event_waits('', 'order.approved', '', 'ord-77', '{\"by\":\"alice\"}'::jsonb, 'orders-probe')",
            &[],
        )
        .await?
        .get(0);
    assert_eq!(right_svc, 1);
    let sig_state: String = client
        .query_one(
            "SELECT state FROM scenery.durable_jobs WHERE service = 'orders-probe' AND id = 'wf-sig-1'",
            &[],
        )
        .await?
        .get(0);
    assert_eq!(sig_state, "queued");

    // 4. Expired event wait transitions wait to timed_out and resumes job for compensation.
    client
        .execute(
            "INSERT INTO scenery.durable_jobs(service, id, task_name, task_version, state, input_blob, memo_json, max_attempts)
             VALUES('orders-probe', 'wf-to-1', 'wf-worker', 1, 'suspended', '{}'::bytea, '{}'::jsonb, 1)",
            &[],
        )
        .await?;
    client
        .execute(
            "INSERT INTO scenery.durable_waits(service, job_id, step_name, kind, status, wake_at, event_name, tenant_id)
             VALUES('orders-probe', 'wf-to-1', 'wait-exp', 'event', 'waiting', now() - interval '1 second', 'never.arrives', '')",
            &[],
        )
        .await?;
    client
        .execute(
            "WITH due AS (
                SELECT j.service, j.id AS job_id, w.step_name, w.kind
                FROM scenery.durable_jobs j
                JOIN scenery.durable_waits w ON w.service = j.service AND w.job_id = j.id
                WHERE j.service = 'orders-probe' AND j.task_name = 'wf-worker'
                  AND j.state = 'suspended' AND w.status = 'waiting'
                  AND w.wake_at IS NOT NULL AND w.wake_at <= now()
                FOR UPDATE OF j, w SKIP LOCKED
             ), resolved_waits AS (
                UPDATE scenery.durable_waits w
                SET status = CASE WHEN d.kind = 'sleep' THEN 'resolved' ELSE 'timed_out' END,
                    resolved_at = now()
                FROM due d
                WHERE w.service = d.service AND w.job_id = d.job_id AND w.step_name = d.step_name AND w.status = 'waiting'
                RETURNING w.service, w.job_id
             )
             UPDATE scenery.durable_jobs j
             SET state = 'queued', run_after = now(), updated_at = now()
             FROM (SELECT DISTINCT service, job_id FROM resolved_waits) d
             WHERE j.service = d.service AND j.id = d.job_id AND j.state = 'suspended'",
            &[],
        )
        .await?;
    let to_row = client
        .query_one(
            "SELECT j.state, w.status
             FROM scenery.durable_jobs j
             JOIN scenery.durable_waits w ON w.service = j.service AND w.job_id = j.id
             WHERE j.service = 'orders-probe' AND j.id = 'wf-to-1'",
            &[],
        )
        .await?;
    assert_eq!(to_row.get::<_, String>(0), "queued");
    assert_eq!(to_row.get::<_, String>(1), "timed_out");

    // Clean up test rows so subsequent Postgres tests sharing orders-probe reconcile cleanly.
    for stmt in [
        "DELETE FROM scenery.durable_waits WHERE service = 'orders-probe'",
        "DELETE FROM scenery.durable_steps WHERE service = 'orders-probe'",
        "DELETE FROM scenery.durable_jobs WHERE service = 'orders-probe'",
        "DELETE FROM scenery.durable_tasks WHERE service = 'orders-probe' AND name = 'wf-worker'",
        "DELETE FROM scenery.domain_events WHERE event_name = 'wf.payment.settled'",
    ] {
        client.execute(stmt, &[]).await?;
    }
    Ok(())
}
