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

    warm_worker.stop_process();
    cap_server.abort();
}
