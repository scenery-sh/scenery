use std::collections::BTreeMap;
use std::convert::Infallible;
use std::sync::Arc;
use std::time::Duration;

use http_body_util::BodyExt;
use hyper::header::HeaderValue;
use hyper::service::service_fn;
use hyper::{Method, Request, StatusCode};
use hyper_util::rt::{TokioExecutor, TokioIo};
use serde_json::{Value, json};
use tokio::net::TcpListener;
use tokio::sync::watch;
use tokio_util::sync::CancellationToken;

use crate::auth::Claims;
use crate::host::{Call, Host, Mode, Scope};
use crate::plan::{Bundle, HostPlan, ReportIdentity, Service};
use crate::supervisor::{Generation, WorkerSlot};

fn make_service(audit: bool) -> Service {
    serde_json::from_value(json!({
        "Address": "projects/service/projects",
        "Module": "projects",
        "Name": "projects",
        "Process": "projects",
        "Runtime": "go",
        "Operations": {
            "projects/operation/delete": {
                "Input": "json",
                "Outcomes": {"result.ok": "json"},
                "Audit": audit
            }
        },
        "Clients": {},
        "Bindings": [{
            "Address": "projects/binding/delete",
            "Operation": "projects/operation/delete",
            "Visibility": "",
            "Delivery": "call",
            "Execution": "",
            "HTTP": null,
            "MCP": false,
            "Policy": {
                "BindingAddress": "projects/binding/delete",
                "AuthorizationStrategy": "deny_unless_allowed",
                "AuthorizationRules": [
                    {"Effect": "allow", "Expression": "principal.authenticated"}
                ],
                "TotalInvocationTimeoutNanos": 5_000_000_000u64,
                "MaxRequestHeaderBytes": 0,
                "CORS": "none",
                "AllowedOrigins": [],
                "TransportStatuses": {}
            }
        }],
        "Durable": {},
        "Schedules": [],
        "Stores": {}
    }))
    .unwrap()
}

fn make_host(service: Service, generation: Arc<Generation>) -> Arc<Host> {
    let (_tx, rx) = watch::channel(Some(generation));
    let bundle = Bundle {
        version: 1,
        contract_revision: "contract".into(),
        host: HostPlan {
            name: "audit-e2e".into(),
            workers: vec![service],
            events: vec![],
            observability: Default::default(),
            security_headers: Default::default(),
            database_max_connections: 0,
            mcp_servers: Default::default(),
            assistants: vec![],
        },
        types: Default::default(),
        programs: vec![],
        frontend: None,
        assets: vec![],
        auth: None,
        host_config_keys: vec![],
        reports: ReportIdentity {
            schema_revision: "sha256:test".into(),
            producer_version: "v1.0.0".into(),
        },
    };
    Arc::new(
        Host::new(
            bundle,
            json!({}),
            Default::default(),
            "control".into(),
            Mode::Test,
            (
                CancellationToken::new(),
                crate::assistant::Gateway::new(None, None, &[]).unwrap(),
            ),
            rx,
        )
        .unwrap(),
    )
}

#[tokio::test]
async fn declarative_operation_audit_emits_records_for_success_and_denied() {
    let directory = tempfile::tempdir().unwrap();
    let worker_socket = directory.path().join("worker.sock");
    let listener = tokio::net::UnixListener::bind(&worker_socket).unwrap();

    let server_task = tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = listener.accept().await else {
                break;
            };
            tokio::spawn(async move {
                let svc = service_fn(move |req: Request<hyper::body::Incoming>| async move {
                    let _ = req.into_body().collect().await.unwrap();
                    let body = serde_json::to_vec(&json!({
                        "outcome": {"kind": "result", "name": "ok", "value": {"deleted": true}}
                    }))
                    .unwrap();
                    let mut resp =
                        hyper::Response::new(http_body_util::Full::new(bytes::Bytes::from(body)));
                    resp.headers_mut()
                        .insert("content-type", HeaderValue::from_static("application/json"));
                    resp.headers_mut().insert(
                        scenery_wire::CONTRACT_HEADER,
                        HeaderValue::from_static("contract"),
                    );
                    resp.headers_mut().insert(
                        scenery_wire::IMPLEMENTATION_HEADER,
                        HeaderValue::from_static("implementation"),
                    );
                    Ok::<_, Infallible>(resp)
                });
                let _ = hyper::server::conn::http2::Builder::new(TokioExecutor::new())
                    .serve_connection(TokioIo::new(stream), svc)
                    .await;
            });
        }
    });

    let warm_worker = Arc::new(crate::process::Worker::test_worker(directory.path()).unwrap());
    let generation = Arc::new(Generation {
        number: 1,
        identity: crate::process::BuildIdentity {
            contract_revision: "contract".into(),
            implementation_revision: "implementation".into(),
            build_input_digest: "inputs".into(),
            go_target: "test".into(),
        },
        workers: BTreeMap::from([(
            "projects".to_owned(),
            Arc::new(WorkerSlot::warm(
                directory.path().to_path_buf(),
                warm_worker.clone(),
            )),
        )]),
        retired: CancellationToken::new(),
    });
    let host = make_host(make_service(true), generation.clone());
    let svc = &host.bundle.host.workers[0];
    let binding = &svc.bindings[0];

    // 1. Authenticated invocation succeeds and emits a declarative audit record.
    let mut ok_call = Call::new(
        generation.clone(),
        &hyper::HeaderMap::new(),
        "DELETE",
        "/projects/proj_42",
        Duration::from_secs(5),
    )
    .unwrap();
    ok_call.principal = Some(Claims {
        user: "user-1".into(),
        tenant: "tenant-a".into(),
        session: "sess-1".into(),
        ..Claims::default()
    });
    let outcome = host
        .dispatch(&ok_call, svc, binding, json!({"id": "proj_42"}))
        .await
        .ok()
        .unwrap();
    assert_eq!(outcome.kind, "result");

    // 2. Unauthenticated invocation fails authorization and records a denied audit event.
    let denied_call = Call::new(
        generation,
        &hyper::HeaderMap::new(),
        "DELETE",
        "/projects/proj_42",
        Duration::from_secs(5),
    )
    .unwrap();
    let err = host
        .dispatch(&denied_call, svc, binding, json!({"id": "proj_42"}))
        .await
        .err()
        .unwrap();
    assert_eq!(err.status, StatusCode::FORBIDDEN);

    let tenant_events = host
        .audit
        .query(
            &host,
            &crate::audit::AuditQuery {
                tenant_id: Some("tenant-a".into()),
                limit: 10,
                ..Default::default()
            },
        )
        .await
        .ok()
        .unwrap();
    assert_eq!(tenant_events.events.len(), 1);
    let ev = &tenant_events.events[0];
    assert_eq!(ev.category, "app");
    assert_eq!(ev.action, "projects.delete");
    assert_eq!(ev.actor_id, "user-1");
    assert_eq!(ev.tenant_id, "tenant-a");
    assert_eq!(ev.resource_id, "proj_42");
    assert_eq!(ev.outcome, "success");
    assert_eq!(ev.request_id, ok_call.invocation_id);
    assert_eq!(ev.trace_id, ok_call.trace_id);

    // Operator query across all tenants also sees the denied event.
    let all_events = host
        .audit
        .query(
            &host,
            &crate::audit::AuditQuery {
                limit: 10,
                ..Default::default()
            },
        )
        .await
        .ok()
        .unwrap();
    assert_eq!(all_events.events.len(), 2);
    assert_eq!(all_events.events[0].outcome, "denied");

    warm_worker.stop_process();
    server_task.abort();
}

#[tokio::test]
async fn capability_endpoints_enforce_tenant_isolation_and_operator_telemetry_gate() {
    let directory = tempfile::tempdir().unwrap();
    let warm_worker = Arc::new(crate::process::Worker::test_worker(directory.path()).unwrap());
    let generation = Arc::new(Generation {
        number: 1,
        identity: crate::process::BuildIdentity {
            contract_revision: "contract".into(),
            implementation_revision: "implementation".into(),
            build_input_digest: "inputs".into(),
            go_target: "test".into(),
        },
        workers: BTreeMap::from([(
            "projects".to_owned(),
            Arc::new(WorkerSlot::warm(
                directory.path().to_path_buf(),
                warm_worker.clone(),
            )),
        )]),
        retired: CancellationToken::new(),
    });
    let host = make_host(make_service(false), generation.clone());
    host.worker_restarts.record_restart("projects");
    host.telemetry.record_http_metric(
        "projects",
        Duration::from_millis(25),
        200,
        Some("user-a"),
        Some("tenant-a"),
    );
    host.telemetry.record_http_metric(
        "projects",
        Duration::from_millis(80),
        500,
        Some("user-b"),
        Some("tenant-b"),
    );

    // Register two active capability scopes: a tenant-a user and an operator.
    let make_scope = |scope_id: &str, token: &str, claims: Claims| {
        let mut call = Call::new(
            generation.clone(),
            &hyper::HeaderMap::new(),
            "POST",
            "/projects",
            Duration::from_secs(5),
        )
        .unwrap();
        call.principal = Some(claims);
        host.insert_test_scope(
            scope_id.into(),
            Arc::new(Scope {
                call,
                service: "projects/service/projects".into(),
                operation: "projects/operation/delete".into(),
                endpoint: "projects/binding/delete".into(),
                token: token.into(),
                cancel: CancellationToken::new(),
            }),
        );
    };
    make_scope(
        "scope-user-a",
        "tok-a",
        Claims {
            user: "user-a".into(),
            tenant: "tenant-a".into(),
            session: "sess-a".into(),
            ..Claims::default()
        },
    );
    make_scope(
        "scope-operator",
        "tok-op",
        Claims {
            user: "admin-1".into(),
            tenant: "tenant-a".into(),
            session: "sess-op".into(),
            superadmin: true,
            operator_mode: true,
            ..Claims::default()
        },
    );

    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let server_host = host.clone();
    let cap_server = tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = listener.accept().await else {
                break;
            };
            let host = server_host.clone();
            tokio::spawn(async move {
                let svc = service_fn(move |req| {
                    let host = host.clone();
                    async move { Ok::<_, Infallible>(host.capability(req).await) }
                });
                let _ = hyper::server::conn::http1::Builder::new()
                    .serve_connection(TokioIo::new(stream), svc)
                    .await;
            });
        }
    });

    let client = reqwest::Client::builder().no_proxy().build().unwrap();
    let base = format!("http://{addr}");

    // Tenant-a user writes an audit event (tenant derived from scope).
    let resp = client
        .post(format!("{base}/host/v1/audit"))
        .header("authorization", "Bearer tok-a")
        .header(scenery_wire::SCOPE_HEADER, "scope-user-a")
        .json(&json!({
            "action": "document.exported",
            "resource_type": "document",
            "resource_id": "doc_1",
            "metadata": {"format": "pdf"}
        }))
        .send()
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::OK);
    let created: Value = resp.json().await.unwrap();
    assert_eq!(created["tenant_id"], "tenant-a");
    assert_eq!(created["actor_id"], "user-a");
    assert_eq!(created["category"], "app");

    // Tenant-a user cannot spoof tenant-b on write.
    let spoof = client
        .post(format!("{base}/host/v1/audit"))
        .header("authorization", "Bearer tok-a")
        .header(scenery_wire::SCOPE_HEADER, "scope-user-a")
        .json(&json!({"tenant_id": "tenant-b", "action": "spoof"}))
        .send()
        .await
        .unwrap();
    assert_eq!(spoof.status(), StatusCode::FORBIDDEN);

    // Operator can write an event for tenant-b.
    let op_write = client
        .post(format!("{base}/host/v1/audit"))
        .header("authorization", "Bearer tok-op")
        .header(scenery_wire::SCOPE_HEADER, "scope-operator")
        .json(&json!({"tenant_id": "tenant-b", "action": "tenant.suspended"}))
        .send()
        .await
        .unwrap();
    assert_eq!(op_write.status(), StatusCode::OK);

    // Tenant-a user cannot query tenant-b, and querying without tenant_id returns only tenant-a.
    let bad_query = client
        .get(format!("{base}/host/v1/audit?tenant_id=tenant-b"))
        .header("authorization", "Bearer tok-a")
        .header(scenery_wire::SCOPE_HEADER, "scope-user-a")
        .send()
        .await
        .unwrap();
    assert_eq!(bad_query.status(), StatusCode::FORBIDDEN);

    let a_query = client
        .get(format!("{base}/host/v1/audit"))
        .header("authorization", "Bearer tok-a")
        .header(scenery_wire::SCOPE_HEADER, "scope-user-a")
        .send()
        .await
        .unwrap();
    assert_eq!(a_query.status(), StatusCode::OK);
    let a_body: Value = a_query.json().await.unwrap();
    assert_eq!(a_body["events"].as_array().unwrap().len(), 1);
    assert_eq!(a_body["events"][0]["tenant_id"], "tenant-a");

    // Operator can query across all tenants.
    let op_query = client
        .get(format!("{base}/host/v1/audit"))
        .header("authorization", "Bearer tok-op")
        .header(scenery_wire::SCOPE_HEADER, "scope-operator")
        .send()
        .await
        .unwrap();
    assert_eq!(op_query.status(), StatusCode::OK);
    let op_body: Value = op_query.json().await.unwrap();
    assert_eq!(op_body["events"].as_array().unwrap().len(), 2);

    // Non-operator user is denied /host/v1/telemetry/summary.
    let user_summary = client
        .get(format!("{base}/host/v1/telemetry/summary?window=5m"))
        .header("authorization", "Bearer tok-a")
        .header(scenery_wire::SCOPE_HEADER, "scope-user-a")
        .send()
        .await
        .unwrap();
    assert_eq!(user_summary.status(), StatusCode::FORBIDDEN);

    // Operator receives complete telemetry summary.
    let op_summary = client
        .get(format!("{base}/host/v1/telemetry/summary?window=5m"))
        .header("authorization", "Bearer tok-op")
        .header(scenery_wire::SCOPE_HEADER, "scope-operator")
        .send()
        .await
        .unwrap();
    assert_eq!(op_summary.status(), StatusCode::OK);
    let summary: Value = op_summary.json().await.unwrap();
    assert_eq!(summary["window"], "5m");
    assert_eq!(summary["window_seconds"], 300);
    assert_eq!(summary["http"]["total_requests"], 2);
    assert_eq!(summary["http"]["status_2xx"], 1);
    assert_eq!(summary["http"]["status_5xx"], 1);
    assert_eq!(summary["activity"]["active_actors"], 2);
    assert_eq!(summary["activity"]["active_tenants"], 2);
    assert!(summary["host"]["rss_bytes"].as_u64().unwrap() > 0);
    assert_eq!(summary["workers"].as_array().unwrap().len(), 1);
    assert_eq!(summary["workers"][0]["process"], "projects");
    assert_eq!(summary["workers"][0]["state"], "ready");
    assert_eq!(summary["workers"][0]["restarts"], 1);
    assert_eq!(summary["durable"]["available"], false);

    // Invalid window is rejected with 400.
    let bad_window = client
        .request(Method::GET, format!("{base}/host/v1/telemetry/summary?window=2h"))
        .header("authorization", "Bearer tok-op")
        .header(scenery_wire::SCOPE_HEADER, "scope-operator")
        .send()
        .await
        .unwrap();
    assert_eq!(bad_window.status(), StatusCode::BAD_REQUEST);

    // Regular user cannot spoof actor_id, actor_type=operator/system, or category=auth.
    for payload in [
        json!({"action": "spoof.actor", "actor_id": "other-user"}),
        json!({"action": "spoof.type", "actor_type": "operator"}),
        json!({"action": "spoof.type", "actor_type": "system"}),
        json!({"action": "spoof.cat", "category": "auth"}),
    ] {
        let res = client
            .post(format!("{base}/host/v1/audit"))
            .header("authorization", "Bearer tok-a")
            .header(scenery_wire::SCOPE_HEADER, "scope-user-a")
            .json(&payload)
            .send()
            .await
            .unwrap();
        assert_eq!(res.status(), StatusCode::FORBIDDEN, "payload: {payload}");
    }

    // Even an operator cannot write reserved category='auth' via worker HTTP capability.
    let op_auth_cat = client
        .post(format!("{base}/host/v1/audit"))
        .header("authorization", "Bearer tok-op")
        .header(scenery_wire::SCOPE_HEADER, "scope-operator")
        .json(&json!({"tenant_id": "tenant-b", "category": "auth", "action": "fake_login"}))
        .send()
        .await
        .unwrap();
    assert_eq!(op_auth_cat.status(), StatusCode::FORBIDDEN);

    // Anonymous public HTTP scope cannot read/write arbitrary tenants or telemetry.
    let mut anon_call = Call::new(
        generation.clone(),
        &hyper::HeaderMap::new(),
        "GET",
        "/public",
        Duration::from_secs(5),
    )
    .unwrap();
    anon_call.origin = crate::host::CallOrigin::PublicHttp;
    host.insert_test_scope(
        "scope-anon-public".into(),
        Arc::new(Scope {
            call: anon_call,
            service: "projects/service/projects".into(),
            operation: "projects/operation/delete".into(),
            endpoint: "projects/binding/delete".into(),
            token: "tok-anon".into(),
            cancel: CancellationToken::new(),
        }),
    );
    let anon_write = client
        .post(format!("{base}/host/v1/audit"))
        .header("authorization", "Bearer tok-anon")
        .header(scenery_wire::SCOPE_HEADER, "scope-anon-public")
        .json(&json!({"tenant_id": "tenant-a", "actor_id": "admin", "action": "forged"}))
        .send()
        .await
        .unwrap();
    assert_eq!(anon_write.status(), StatusCode::FORBIDDEN);

    let anon_read = client
        .get(format!("{base}/host/v1/audit?tenant_id=tenant-a"))
        .header("authorization", "Bearer tok-anon")
        .header(scenery_wire::SCOPE_HEADER, "scope-anon-public")
        .send()
        .await
        .unwrap();
    assert_eq!(anon_read.status(), StatusCode::FORBIDDEN);

    let anon_telemetry = client
        .get(format!("{base}/host/v1/telemetry/summary?window=5m"))
        .header("authorization", "Bearer tok-anon")
        .header(scenery_wire::SCOPE_HEADER, "scope-anon-public")
        .send()
        .await
        .unwrap();
    assert_eq!(anon_telemetry.status(), StatusCode::FORBIDDEN);

    warm_worker.stop_process();
    cap_server.abort();
}

#[tokio::test]
async fn scheduled_and_durable_audited_operations_record_actual_outcomes() {
    let directory = tempfile::tempdir().unwrap();
    let worker_socket = directory.path().join("worker.sock");
    let listener = tokio::net::UnixListener::bind(&worker_socket).unwrap();

    let server_task = tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = listener.accept().await else {
                break;
            };
            tokio::spawn(async move {
                let svc = service_fn(move |req: Request<hyper::body::Incoming>| async move {
                    let _ = req.into_body().collect().await.unwrap();
                    let body = serde_json::to_vec(&json!({
                        "outcome": {"kind": "result", "name": "ok", "value": {"cleaned": true}}
                    }))
                    .unwrap();
                    let mut resp =
                        hyper::Response::new(http_body_util::Full::new(bytes::Bytes::from(body)));
                    resp.headers_mut()
                        .insert("content-type", HeaderValue::from_static("application/json"));
                    resp.headers_mut().insert(
                        scenery_wire::CONTRACT_HEADER,
                        HeaderValue::from_static("contract"),
                    );
                    resp.headers_mut().insert(
                        scenery_wire::IMPLEMENTATION_HEADER,
                        HeaderValue::from_static("implementation"),
                    );
                    Ok::<_, Infallible>(resp)
                });
                let _ = hyper::server::conn::http2::Builder::new(TokioExecutor::new())
                    .serve_connection(TokioIo::new(stream), svc)
                    .await;
            });
        }
    });

    let service: Service = serde_json::from_value(json!({
        "Address": "projects/service/projects",
        "Module": "projects",
        "Name": "projects",
        "Process": "projects",
        "Runtime": "go",
        "Operations": {
            "projects/operation/cleanup": {
                "Input": "json",
                "Outcomes": {"result.ok": "json"},
                "Audit": true
            }
        },
        "Clients": {},
        "Bindings": [{
            "Address": "projects/binding/cleanup",
            "Operation": "projects/operation/cleanup",
            "Visibility": "",
            "Delivery": "call",
            "Execution": "",
            "HTTP": null,
            "MCP": false,
            "Policy": {
                "BindingAddress": "projects/binding/cleanup",
                "AuthorizationStrategy": "public",
                "AuthorizationRules": [],
                "TotalInvocationTimeoutNanos": 5_000_000_000u64,
                "MaxRequestHeaderBytes": 0,
                "CORS": "none",
                "AllowedOrigins": [],
                "TransportStatuses": {}
            }
        }],
        "Durable": {
            "projects/execution/cleanup": {
                "Operation": "projects/operation/cleanup",
                "Registration": {
                    "Service": "projects",
                    "Address": "projects/execution/cleanup",
                    "EngineAddress": "scenery/durable",
                    "ExternalName": "projects.cleanup",
                    "Revision": 1,
                    "DefaultTimeout": 5_000_000_000u64,
                    "DefaultLease": 5_000_000_000u64,
                    "MaxAttempts": 1,
                    "MaxConcurrency": 1,
                    "PerKeyConcurrency": 0,
                    "DeduplicationRetention": 60_000_000_000i64,
                    "DeduplicationConflict": "return_existing",
                    "RetryInitial": 1_000_000_000i64,
                    "RetryMax": 5_000_000_000i64,
                    "RetryBackoff": 2.0,
                    "RetryJitter": 0.1,
                    "RetryOnTimeout": false,
                    "SuccessRetention": 60_000_000_000i64,
                    "FailureRetention": 60_000_000_000i64
                },
                "Dedupe": [],
                "Concurrency": []
            }
        },
        "Schedules": [{
            "Address": "projects/schedule/nightly_cleanup",
            "Operation": "projects/operation/cleanup",
            "Execution": "",
            "Every": 60_000_000_000u64,
            "Timeout": 5_000_000_000u64,
            "Overlap": "skip",
            "CatchupMaximumAge": 0,
            "Input": {"id": "batch_1"},
            "Authorization": "system",
            "Pipeline": "default",
            "Policy": {
                "BindingAddress": "projects/schedule/nightly_cleanup",
                "AuthorizationStrategy": "public",
                "AuthorizationRules": [],
                "TotalInvocationTimeoutNanos": 5_000_000_000u64,
                "MaxRequestHeaderBytes": 0,
                "CORS": "none",
                "AllowedOrigins": [],
                "TransportStatuses": {}
            }
        }],
        "Stores": {}
    }))
    .unwrap();

    let warm_worker = Arc::new(crate::process::Worker::test_worker(directory.path()).unwrap());
    let generation = Arc::new(Generation {
        number: 1,
        identity: crate::process::BuildIdentity {
            contract_revision: "contract".into(),
            implementation_revision: "implementation".into(),
            build_input_digest: "inputs".into(),
            go_target: "test".into(),
        },
        workers: BTreeMap::from([(
            "projects".to_owned(),
            Arc::new(WorkerSlot::warm(
                directory.path().to_path_buf(),
                warm_worker.clone(),
            )),
        )]),
        retired: CancellationToken::new(),
    });
    let host = make_host(service, generation.clone());
    let svc = &host.bundle.host.workers[0];
    let schedule = &svc.schedules[0];

    // 1. Direct scheduled run emits declarative audit event with system actor_type.
    crate::schedule::invoke(&host, svc, schedule)
        .await
        .ok()
        .unwrap();

    // 2. Staged dispatch on a non-enqueue binding emits a denied audit event.
    let stage_call = Call::new(
        generation.clone(),
        &hyper::HeaderMap::new(),
        "POST",
        "/stage",
        Duration::from_secs(5),
    )
    .unwrap();
    assert_eq!(
        host.dispatch_stage(&stage_call, svc, &svc.bindings[0], json!({"id": "job_0"}), None)
            .await
            .err()
            .unwrap()
            .status,
        StatusCode::FORBIDDEN
    );

    // 3. Durable terminal completion records failure & canceled (not falsely success).
    let plan = svc.durable.get("projects/execution/cleanup").unwrap();
    let mut job_call = Call::new(
        generation,
        &hyper::HeaderMap::new(),
        "DURABLE",
        "projects.cleanup",
        Duration::from_secs(5),
    )
    .unwrap();
    job_call.invocation_id = "job_fail_1".into();
    job_call.execution_id = Some("job_fail_1".into());
    job_call.principal = Some(Claims {
        user: "user-1".into(),
        tenant: "tenant-a".into(),
        ..Claims::default()
    });
    crate::durable::record_durable_terminal_audit(
        &host,
        &job_call,
        svc,
        plan,
        &json!({"id": "rec_99"}),
        "failure",
        Some("system.internal"),
    )
    .await;
    crate::durable::record_durable_terminal_audit(
        &host,
        &job_call,
        svc,
        plan,
        &json!({"id": "rec_99"}),
        "canceled",
        Some("job.canceled"),
    )
    .await;

    let all = host
        .audit
        .query(
            &host,
            &crate::audit::AuditQuery {
                limit: 10,
                ..Default::default()
            },
        )
        .await
        .ok()
        .unwrap();
    assert_eq!(all.events.len(), 4);
    assert_eq!(all.events[0].outcome, "canceled");
    assert_eq!(all.events[0].metadata["execution_id"], "job_fail_1");
    assert_eq!(all.events[0].metadata["delivery"], "durable");
    assert_eq!(all.events[1].outcome, "failure");
    assert_eq!(all.events[1].resource_id, "rec_99");
    assert_eq!(all.events[2].outcome, "denied");
    assert_eq!(all.events[2].metadata["delivery"], "stage");
    assert_eq!(all.events[3].outcome, "success");
    assert_eq!(all.events[3].actor_type, "system");
    assert_eq!(all.events[3].resource_id, "batch_1");
    assert_eq!(all.events[3].metadata["delivery"], "schedule");

    warm_worker.stop_process();
    server_task.abort();
}

#[tokio::test]
async fn http_pre_dispatch_auth_denial_and_timeout_are_audited_outside_deadline() {
    let directory = tempfile::tempdir().unwrap();
    let worker_socket = directory.path().join("worker.sock");
    let listener = tokio::net::UnixListener::bind(&worker_socket).unwrap();

    // Worker sleeps longer than the 100ms route timeout.
    let server_task = tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = listener.accept().await else {
                break;
            };
            tokio::spawn(async move {
                let svc = service_fn(move |req: Request<hyper::body::Incoming>| async move {
                    let _ = req.into_body().collect().await.unwrap();
                    tokio::time::sleep(Duration::from_millis(350)).await;
                    let body = serde_json::to_vec(&json!({
                        "outcome": {"kind": "result", "name": "ok", "value": {"ok": true}}
                    }))
                    .unwrap();
                    let mut resp =
                        hyper::Response::new(http_body_util::Full::new(bytes::Bytes::from(body)));
                    resp.headers_mut()
                        .insert("content-type", HeaderValue::from_static("application/json"));
                    resp.headers_mut().insert(
                        scenery_wire::CONTRACT_HEADER,
                        HeaderValue::from_static("contract"),
                    );
                    resp.headers_mut().insert(
                        scenery_wire::IMPLEMENTATION_HEADER,
                        HeaderValue::from_static("implementation"),
                    );
                    Ok::<_, Infallible>(resp)
                });
                let _ = hyper::server::conn::http2::Builder::new(TokioExecutor::new())
                    .serve_connection(TokioIo::new(stream), svc)
                    .await;
            });
        }
    });

    let service: Service = serde_json::from_value(json!({
        "Address": "projects/service/projects",
        "Module": "projects",
        "Name": "projects",
        "Process": "projects",
        "Runtime": "go",
        "Operations": {
            "projects/operation/protected": {
                "Input": "json",
                "Outcomes": {"result.ok": "json"},
                "Audit": true
            },
            "projects/operation/slow": {
                "Input": "json",
                "Outcomes": {"result.ok": "json"},
                "Audit": true
            }
        },
        "Clients": {},
        "Bindings": [
            {
                "Address": "projects/binding/protected",
                "Operation": "projects/operation/protected",
                "Visibility": "",
                "Delivery": "call",
                "Execution": "",
                "HTTP": {
                    "Method": "POST",
                    "Path": "/protected",
                    "Access": "auth",
                    "PathTail": null,
                    "Request": {"Mappings": [], "ContextMappings": [], "Body": null},
                    "Responses": {
                        "result.ok": {
                            "Status": 200,
                            "Codec": "json",
                            "Media": ["application/json"],
                            "Body": {"Path": [], "Optional": false, "DefaultEmpty": false},
                            "Stream": false,
                            "Events": false,
                            "Options": {"MaxBytes": 0, "CompressionAlgorithms": [], "CompressionThreshold": 0},
                            "Headers": [],
                            "Cookies": []
                        }
                    }
                },
                "MCP": false,
                "Policy": {
                    "BindingAddress": "projects/binding/protected",
                    "AuthorizationStrategy": "public",
                    "AuthorizationRules": [],
                    "TotalInvocationTimeoutNanos": 5_000_000_000u64,
                    "MaxRequestHeaderBytes": 0,
                    "CORS": "none",
                    "AllowedOrigins": [],
                    "TransportStatuses": {}
                }
            },
            {
                "Address": "projects/binding/slow",
                "Operation": "projects/operation/slow",
                "Visibility": "",
                "Delivery": "call",
                "Execution": "",
                "HTTP": {
                    "Method": "POST",
                    "Path": "/slow",
                    "Access": "public",
                    "PathTail": null,
                    "Request": {"Mappings": [], "ContextMappings": [], "Body": null},
                    "Responses": {
                        "result.ok": {
                            "Status": 200,
                            "Codec": "json",
                            "Media": ["application/json"],
                            "Body": {"Path": [], "Optional": false, "DefaultEmpty": false},
                            "Stream": false,
                            "Events": false,
                            "Options": {"MaxBytes": 0, "CompressionAlgorithms": [], "CompressionThreshold": 0},
                            "Headers": [],
                            "Cookies": []
                        }
                    }
                },
                "MCP": false,
                "Policy": {
                    "BindingAddress": "projects/binding/slow",
                    "AuthorizationStrategy": "public",
                    "AuthorizationRules": [],
                    "TotalInvocationTimeoutNanos": 100_000_000u64,
                    "MaxRequestHeaderBytes": 0,
                    "CORS": "none",
                    "AllowedOrigins": [],
                    "TransportStatuses": {}
                }
            }
        ],
        "Durable": {},
        "Schedules": [],
        "Stores": {}
    }))
    .unwrap();

    let warm_worker = Arc::new(crate::process::Worker::test_worker(directory.path()).unwrap());
    let generation = Arc::new(Generation {
        number: 1,
        identity: crate::process::BuildIdentity {
            contract_revision: "contract".into(),
            implementation_revision: "implementation".into(),
            build_input_digest: "inputs".into(),
            go_target: "test".into(),
        },
        workers: BTreeMap::from([(
            "projects".to_owned(),
            Arc::new(WorkerSlot::warm(
                directory.path().to_path_buf(),
                warm_worker.clone(),
            )),
        )]),
        retired: CancellationToken::new(),
    });
    let host = make_host(service, generation.clone());

    let http_listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = http_listener.local_addr().unwrap();
    let srv_host = host.clone();
    let srv_gen = generation.clone();
    let http_server = tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = http_listener.accept().await else {
                break;
            };
            let host = srv_host.clone();
            let generation = srv_gen.clone();
            tokio::spawn(async move {
                let svc = service_fn(move |req| {
                    let host = host.clone();
                    let generation = generation.clone();
                    async move {
                        Ok::<_, Infallible>(
                            crate::gateway::ingress(&host, generation, req, false).await,
                        )
                    }
                });
                let _ = hyper::server::conn::http1::Builder::new()
                    .serve_connection(TokioIo::new(stream), svc)
                    .await;
            });
        }
    });

    let client = reqwest::Client::builder().no_proxy().build().unwrap();
    let base = format!("http://{addr}");

    // 1. Pre-dispatch HTTP auth failure (401) records outcome='denied'.
    let unauth = client
        .post(format!("{base}/protected"))
        .send()
        .await
        .unwrap();
    assert_eq!(unauth.status(), StatusCode::UNAUTHORIZED);

    // 2. HTTP deadline expiry (504) still records outcome='timeout' outside bounded().
    let timed_out = client.post(format!("{base}/slow")).send().await.unwrap();
    assert_eq!(timed_out.status(), StatusCode::GATEWAY_TIMEOUT);

    let events = host
        .audit
        .query(
            &host,
            &crate::audit::AuditQuery {
                limit: 10,
                ..Default::default()
            },
        )
        .await
        .ok()
        .unwrap();
    assert_eq!(events.events.len(), 2);
    assert_eq!(events.events[0].action, "projects.slow");
    assert_eq!(events.events[0].outcome, "timeout");
    assert_eq!(events.events[0].metadata["detail"], "deadline_exceeded");
    assert_eq!(events.events[1].action, "projects.protected");
    assert_eq!(events.events[1].outcome, "denied");
    assert_eq!(events.events[1].metadata["detail"], "unauthenticated");

    warm_worker.stop_process();
    http_server.abort();
    server_task.abort();
}

#[tokio::test]
async fn mcp_pre_dispatch_approval_denial_is_audited() {
    use base64::{Engine as _, engine::general_purpose::URL_SAFE_NO_PAD};

    let service: Service = serde_json::from_value(json!({
        "Address": "projects/service/projects",
        "Module": "projects",
        "Name": "projects",
        "Process": "projects",
        "Runtime": "go",
        "Operations": {
            "projects/operation/delete": {
                "Input": "json",
                "Outcomes": {"result.ok": "json"},
                "Audit": true
            }
        },
        "Clients": {},
        "Bindings": [{
            "Address": "projects/binding/delete",
            "Operation": "projects/operation/delete",
            "Visibility": "",
            "Delivery": "call",
            "Execution": "",
            "HTTP": null,
            "MCP": true,
            "Policy": {
                "BindingAddress": "projects/binding/delete",
                "AuthorizationStrategy": "public",
                "AuthorizationRules": [],
                "TotalInvocationTimeoutNanos": 5_000_000_000u64,
                "MaxRequestHeaderBytes": 0,
                "CORS": "none",
                "AllowedOrigins": [],
                "TransportStatuses": {}
            }
        }],
        "Durable": {},
        "Schedules": [],
        "Stores": {}
    }))
    .unwrap();

    let assistant_plan: crate::assistant::Plan = serde_json::from_value(json!({
        "address": "app/assistant/ops",
        "path": "/assistants/ops",
        "mcp_server": "ops",
        "authentication": "required",
        "session_access": "initiator",
        "runtime_revision": "r1",
        "capability_revision": "cap-v1",
        "policy": {
            "BindingAddress": "app/assistant/ops",
            "AuthorizationStrategy": "public",
            "AuthorizationRules": [],
            "TotalInvocationTimeoutNanos": 5_000_000_000u64,
            "MaxRequestHeaderBytes": 0,
            "CORS": "none",
            "AllowedOrigins": [],
            "TransportStatuses": {}
        }
    }))
    .unwrap();
    let manifest: crate::mcp::Manifest = serde_json::from_value(json!({
        "protocol_version": "2025-11-25",
        "capabilities": [{
            "name": "delete_project",
            "input_schema": {"type": "object"},
            "output_schema": {"type": "object"},
            "operation_address": "projects/operation/delete",
            "execution_address": "",
            "origin": {"kind": "local", "address": "projects/binding/delete"},
            "limits": {"max_input_bytes": 65536, "max_result_bytes": 65536},
            "effect": {"read_only": false, "destructive": true, "idempotent": false, "open_world": false},
            "approval": "always"
        }]
    }))
    .unwrap();

    let generation = Arc::new(Generation {
        number: 1,
        identity: crate::process::BuildIdentity {
            contract_revision: "contract".into(),
            implementation_revision: "implementation".into(),
            build_input_digest: "inputs".into(),
            go_target: "test".into(),
        },
        workers: BTreeMap::new(),
        retired: CancellationToken::new(),
    });
    let (_tx, rx) = watch::channel(Some(generation.clone()));
    let bundle = Bundle {
        version: 1,
        contract_revision: "contract".into(),
        host: HostPlan {
            name: "mcp-audit-test".into(),
            workers: vec![service],
            events: vec![],
            observability: Default::default(),
            security_headers: Default::default(),
            database_max_connections: 0,
            mcp_servers: Default::default(),
            assistants: vec![assistant_plan],
        },
        types: Default::default(),
        programs: vec![],
        frontend: None,
        assets: vec![],
        auth: None,
        host_config_keys: vec![],
        reports: ReportIdentity {
            schema_revision: "sha256:test".into(),
            producer_version: "v1.0.0".into(),
        },
    };
    let host = Arc::new(
        Host::new(
            bundle,
            json!({}),
            Default::default(),
            "control".into(),
            Mode::Test,
            (
                CancellationToken::new(),
                crate::assistant::Gateway::new(None, None, &[]).unwrap(),
            ),
            rx,
        )
        .unwrap(),
    );
    let run_key = crate::assistant::RunKey::new(
        "app/assistant/ops",
        "user-mcp",
        "conv-digest-1",
        "run-1",
    );
    host.assistants.insert_test_run(
        run_key,
        generation,
        Some(Claims {
            user: "user-mcp".into(),
            tenant: "tenant-mcp".into(),
            ..Claims::default()
        }),
    );

    let secret = "mcp-test-secret";
    let descriptor = Arc::new(
        serde_json::from_value::<crate::assistant::Descriptor>(json!({
            "assistant_address": "app/assistant/ops",
            "control_address": "http://127.0.0.1:1",
            "control_token": "tok",
            "mcp_listen_address": "127.0.0.1:0",
            "mcp_bridge_secret": secret,
            "runtime_revision": "r1",
            "capability_revision": "cap-v1"
        }))
        .unwrap(),
    );
    let manifest = Arc::new(manifest);
    let mcp_gw = Arc::new(crate::mcp::Gateway::default());

    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let srv_host = host.clone();
    let srv_desc = descriptor.clone();
    let srv_manifest = manifest.clone();
    let srv_gw = mcp_gw.clone();
    let mcp_server = tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = listener.accept().await else {
                break;
            };
            let host = srv_host.clone();
            let desc = srv_desc.clone();
            let manifest = srv_manifest.clone();
            let gw = srv_gw.clone();
            tokio::spawn(async move {
                let svc = service_fn(move |req| {
                    let host = host.clone();
                    let desc = desc.clone();
                    let manifest = manifest.clone();
                    let gw = gw.clone();
                    async move {
                        Ok::<_, Infallible>(gw.serve(&host, &desc, &manifest, req).await)
                    }
                });
                let _ = hyper::server::conn::http1::Builder::new()
                    .serve_connection(TokioIo::new(stream), svc)
                    .await;
            });
        }
    });

    let now = time::OffsetDateTime::now_utc().unix_timestamp();
    let claims_json = serde_json::to_vec(&json!({
        "audience": "scenery",
        "assistant_address": "app/assistant/ops",
        "principal": "user-mcp",
        "conversation_digest": "conv-digest-1",
        "capability_revision": "cap-v1",
        "run_id": "run-1",
        "expires_at": now + 60,
        "not_before": now - 5,
        "nonce": "n1"
    }))
    .unwrap();
    let encoded = URL_SAFE_NO_PAD.encode(claims_json);
    let key = ring::hmac::Key::new(ring::hmac::HMAC_SHA256, secret.as_bytes());
    let sig = URL_SAFE_NO_PAD.encode(ring::hmac::sign(&key, encoded.as_bytes()).as_ref());
    let assertion = format!("{encoded}.{sig}");

    let client = reqwest::Client::builder().no_proxy().build().unwrap();
    let base = format!("http://{addr}/");
    let init = client
        .post(&base)
        .header("accept", "application/json, text/event-stream")
        .header("mcp-protocol-version", "2025-11-25")
        .header("scenery-assistant-assertion", &assertion)
        .json(&json!({
            "jsonrpc": "2.0",
            "id": 1,
            "method": "initialize",
            "params": {"protocolVersion": "2025-11-25"}
        }))
        .send()
        .await
        .unwrap();
    assert_eq!(init.status(), StatusCode::OK);
    let session = init.headers()["mcp-session-id"].to_str().unwrap().to_owned();

    let _ = client
        .post(&base)
        .header("accept", "application/json, text/event-stream")
        .header("mcp-protocol-version", "2025-11-25")
        .header("mcp-session-id", &session)
        .header("scenery-assistant-assertion", &assertion)
        .json(&json!({
            "jsonrpc": "2.0",
            "method": "notifications/initialized",
            "params": {}
        }))
        .send()
        .await
        .unwrap();

    // Call tool requiring Approval::Always without granting approval -> denied & audited.
    let call_resp: Value = client
        .post(&base)
        .header("accept", "application/json, text/event-stream")
        .header("mcp-protocol-version", "2025-11-25")
        .header("mcp-session-id", &session)
        .header("scenery-assistant-assertion", &assertion)
        .json(&json!({
            "jsonrpc": "2.0",
            "id": 2,
            "method": "tools/call",
            "params": {"name": "delete_project", "arguments": {"id": "proj_77"}}
        }))
        .send()
        .await
        .unwrap()
        .json()
        .await
        .unwrap();
    assert_eq!(call_resp["result"]["isError"], true);

    let events = host
        .audit
        .query(
            &host,
            &crate::audit::AuditQuery {
                tenant_id: Some("tenant-mcp".into()),
                limit: 10,
                ..Default::default()
            },
        )
        .await
        .ok()
        .unwrap();
    assert_eq!(events.events.len(), 1);
    assert_eq!(events.events[0].action, "projects.delete");
    assert_eq!(events.events[0].actor_id, "user-mcp");
    assert_eq!(events.events[0].resource_id, "proj_77");
    assert_eq!(events.events[0].outcome, "denied");
    assert_eq!(events.events[0].metadata["delivery"], "mcp");
    assert_eq!(events.events[0].metadata["detail"], "approval_required");

    mcp_server.abort();
}

#[test]
fn durable_enqueue_audits_accepted_instead_of_success() {
    let guard = crate::host::ScopeGuard::test();
    let call = &guard.scope.call;
    let enqueued = Ok(crate::abi::Outcome {
        kind: "result".into(),
        name: "dispatch.enqueued".into(),
        payload: json!({"execution_id": "job_1"}),
        stream: None,
        object: None,
        events: None,
        worker: None,
    });
    assert_eq!(
        crate::host::classify_dispatch_audit_outcome(&enqueued, call, true, "enqueue"),
        Some(("accepted", Some("dispatch.enqueued".into())))
    );
    let wait_ok = Ok(crate::abi::Outcome {
        kind: "result".into(),
        name: "ok".into(),
        payload: json!({}),
        stream: None,
        object: None,
        events: None,
        worker: None,
    });
    assert_eq!(
        crate::host::classify_dispatch_audit_outcome(&wait_ok, call, true, "wait"),
        None
    );
    assert_eq!(
        crate::host::classify_dispatch_audit_outcome(&wait_ok, call, false, "direct"),
        Some(("success", Some("ok".into())))
    );
    let wait_timeout = Err(crate::host::Fault::wait_timeout());
    assert_eq!(
        crate::host::classify_dispatch_audit_outcome(&wait_timeout, call, true, "wait"),
        Some(("timeout", Some("dispatch.wait_timeout".into())))
    );
}
