use std::collections::BTreeMap;
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};

use anyhow::Result;
use bytes::Bytes;
use http_body_util::{BodyExt, Full};
use hyper::header::HeaderValue;
use hyper::service::service_fn;
use hyper::{Method, Request, StatusCode};
use hyper_util::rt::{TokioExecutor, TokioIo};
use serde_json::{Value, json};
use tokio::net::{TcpListener, TcpStream, UnixListener};
use tokio::sync::watch;
use tokio_util::sync::CancellationToken;

use super::*;
use crate::plan::Bundle;
use crate::supervisor::{Generation, WorkerSlot};

const TEST_CONTROL_TOKEN: &str = "Bearer test-dev-mcp-secret";

fn sample_bundle() -> Bundle {
    serde_json::from_str(
        r#"{
        "version": 1,
        "contract_revision": "rev-dev-mcp-1",
        "host": {
            "Name": "shop",
            "Workers": [{
                "Address": "orders/service/orders",
                "Module": "orders",
                "Name": "orders",
                "Process": "orders",
                "Runtime": "go",
                "Operations": {
                    "orders/operation/create_order": {
                        "Input": "orders/record/create_order_input",
                        "Outcomes": {
                            "result.ok": "orders/record/order"
                        },
                        "Audit": false
                    }
                },
                "Clients": {},
                "Publishers": {},
                "Bindings": [{
                    "Address": "orders/binding/create_order_http",
                    "Operation": "orders/operation/create_order",
                    "Visibility": "public",
                    "Delivery": "call",
                    "Execution": "",
                    "HTTP": {
                        "Path": "/orders",
                        "Method": "POST",
                        "Access": "public",
                        "PathTail": null,
                        "Request": {
                            "Mappings": [],
                            "ContextMappings": [],
                            "Body": {
                                "Codec": "json",
                                "Target": "",
                                "Include": [],
                                "Except": [],
                                "AcceptedMediaTypes": ["application/json"],
                                "SupportedContentEncoding": [],
                                "MaxCompressedBytes": 1048576,
                                "MaxDecompressedBytes": 1048576,
                                "Fields": [],
                                "MultipartParts": [],
                                "MaxMultipartParts": 0
                            }
                        },
                        "Responses": {
                            "result.ok": {
                                "Status": 200,
                                "Codec": "json",
                                "Media": ["application/json"],
                                "Body": { "Path": [], "Optional": false, "DefaultEmpty": false },
                                "Stream": false,
                                "Options": {
                                    "MaxBytes": 0,
                                    "CompressionAlgorithms": [],
                                    "CompressionThreshold": 0
                                },
                                "Headers": [],
                                "Cookies": []
                            }
                        }
                    },
                    "Policy": {
                        "BindingAddress": "orders/binding/create_order_http",
                        "AuthorizationStrategy": "deny_unless_allowed",
                        "AuthorizationRules": [{ "Effect": "allow", "Expression": "true" }],
                        "TotalInvocationTimeoutNanos": 5000000000,
                        "MaxRequestHeaderBytes": 0,
                        "CORS": "none",
                        "AllowedOrigins": [],
                        "TransportStatuses": {}
                    }
                }],
                "Durable": {},
                "Schedules": [],
                "Stores": {}
            }],
            "Events": [],
            "Observability": {
                "Logs": { "IncludeEndpoints": [], "ExcludeEndpoints": [] },
                "Tracing": { "IncludeEndpoints": [], "ExcludeEndpoints": [] }
            }
        },
        "types": {
            "orders/record/create_order_input": {
                "Kind": "record",
                "Fields": [
                    { "Name": "sku", "Type": "string", "Constraints": { "Minimum": null, "Maximum": null, "MinLength": null, "MaxLength": null, "Pattern": "", "Format": "", "MinItems": null, "MaxItems": null, "UniqueItems": false } },
                    { "Name": "quantity", "Type": "int32", "Constraints": { "Minimum": null, "Maximum": null, "MinLength": null, "MaxLength": null, "Pattern": "", "Format": "", "MinItems": null, "MaxItems": null, "UniqueItems": false } }
                ],
                "UnknownFields": "reject",
                "Open": false,
                "Values": [],
                "Discriminator": "",
                "Variants": {}
            },
            "orders/record/order": {
                "Kind": "record",
                "Fields": [
                    { "Name": "order_id", "Type": "string", "Constraints": { "Minimum": null, "Maximum": null, "MinLength": null, "MaxLength": null, "Pattern": "", "Format": "", "MinItems": null, "MaxItems": null, "UniqueItems": false } },
                    { "Name": "sku", "Type": "string", "Constraints": { "Minimum": null, "Maximum": null, "MinLength": null, "MaxLength": null, "Pattern": "", "Format": "", "MinItems": null, "MaxItems": null, "UniqueItems": false } }
                ],
                "UnknownFields": "reject",
                "Open": false,
                "Values": [],
                "Discriminator": "",
                "Variants": {}
            }
        },
        "programs": [{
            "service": "orders/service/orders",
            "process": "orders",
            "binary": "orders-bin",
            "digest": "digest-1",
            "runtime": "go",
            "identity": {
                "contract_revision": "rev-dev-mcp-1",
                "implementation_revision": "impl-1",
                "build_input_digest": "build-1",
                "go_target": "host"
            },
            "databases": {
                "orders": "orders"
            }
        }],
        "frontend": null,
        "auth": null,
        "reports": {
            "schema_revision": "sha256:test",
            "producer_version": "v0.0.0-test"
        }
    }"#,
    )
    .unwrap()
}

fn build_test_host(
    development: bool,
    generation: Option<Arc<Generation>>,
    report_dir: Option<std::path::PathBuf>,
) -> Arc<Host> {
    let (_tx, rx) = watch::channel(generation);
    let stop = CancellationToken::new();
    let assistants = crate::assistant::Gateway::new(None, None, &[]).unwrap();
    let mode = if development {
        host::Mode::Test
    } else {
        host::Mode::Production
    };
    let mut host = Host::new(
        sample_bundle(),
        json!({"revision": "cfg-1", "values": {}, "public": []}),
        crate::otlp::Export::default(),
        TEST_CONTROL_TOKEN.into(),
        mode,
        (stop, assistants),
        rx,
    )
    .unwrap();
    if let Some(dir) = report_dir {
        host.telemetry.set_report_dir_for_test(dir);
    }
    Arc::new(host)
}

async fn send_raw_http(
    addr: std::net::SocketAddr,
    method: Method,
    path: &str,
    headers: &[(&str, &str)],
    body: Bytes,
) -> (StatusCode, HeaderMap, Bytes) {
    let stream = TcpStream::connect(addr).await.unwrap();
    let (mut sender, conn) = hyper::client::conn::http1::handshake(TokioIo::new(stream))
        .await
        .unwrap();
    tokio::spawn(async move {
        let _ = conn.await;
    });
    let mut req = Request::builder()
        .method(method)
        .uri(path)
        .header("host", addr.to_string());
    for (name, value) in headers {
        req = req.header(*name, *value);
    }
    let response = sender
        .send_request(req.body(Full::new(body)).unwrap())
        .await
        .unwrap();
    let status = response.status();
    let resp_headers = response.headers().clone();
    let bytes = response.into_body().collect().await.unwrap().to_bytes();
    (status, resp_headers, bytes)
}

async fn mcp_initialize(addr: std::net::SocketAddr) -> (String, Value) {
    let body = serde_json::to_vec(&json!({
        "jsonrpc": "2.0",
        "id": 1,
        "method": "initialize",
        "params": {
            "protocolVersion": PROTOCOL,
            "capabilities": {},
            "clientInfo": { "name": "test-agent", "version": "1" }
        }
    }))
    .unwrap();
    let (status, headers, raw) = send_raw_http(
        addr,
        Method::POST,
        "/mcp",
        &[
            ("authorization", TEST_CONTROL_TOKEN),
            ("content-type", "application/json"),
            ("accept", "application/json, text/event-stream"),
        ],
        Bytes::from(body),
    )
    .await;
    assert_eq!(status, StatusCode::OK);
    let session = headers
        .get("mcp-session-id")
        .and_then(|v| v.to_str().ok())
        .expect("mcp-session-id header")
        .to_owned();
    let payload: Value = serde_json::from_slice(&raw).unwrap();
    (session, payload)
}

async fn mcp_call_rpc(
    addr: std::net::SocketAddr,
    session: &str,
    id: u64,
    method: &str,
    params: Value,
) -> (StatusCode, Value) {
    let body = serde_json::to_vec(&json!({
        "jsonrpc": "2.0",
        "id": id,
        "method": method,
        "params": params,
    }))
    .unwrap();
    let (status, _headers, raw) = send_raw_http(
        addr,
        Method::POST,
        "/mcp",
        &[
            ("authorization", TEST_CONTROL_TOKEN),
            ("content-type", "application/json"),
            ("accept", "application/json, text/event-stream"),
            ("mcp-session-id", session),
            ("mcp-protocol-version", PROTOCOL),
        ],
        Bytes::from(body),
    )
    .await;
    let payload = if raw.is_empty() {
        Value::Null
    } else {
        serde_json::from_slice(&raw).unwrap()
    };
    (status, payload)
}

#[tokio::test]
async fn dev_mcp_security_and_protocol_lifecycle() {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let stop = CancellationToken::new();
    let host = build_test_host(true, None, None);
    let server = tokio::spawn(serve_listener(listener, host, stop.clone()));

    // Missing authorization -> 401.
    let (status, _, _) = send_raw_http(
        addr,
        Method::POST,
        "/mcp",
        &[("content-type", "application/json")],
        Bytes::from_static(b"{}"),
    )
    .await;
    assert_eq!(status, StatusCode::UNAUTHORIZED);

    // Non-loopback Origin -> 403.
    let (status, _, _) = send_raw_http(
        addr,
        Method::POST,
        "/mcp",
        &[
            ("authorization", TEST_CONTROL_TOKEN),
            ("origin", "https://evil.example"),
            ("content-type", "application/json"),
        ],
        Bytes::from_static(b"{}"),
    )
    .await;
    assert_eq!(status, StatusCode::FORBIDDEN);

    // Wrong path -> 404.
    let (status, _, _) = send_raw_http(
        addr,
        Method::POST,
        "/other",
        &[("authorization", TEST_CONTROL_TOKEN)],
        Bytes::new(),
    )
    .await;
    assert_eq!(status, StatusCode::NOT_FOUND);

    // Initialize + tools/list + resources/list + DELETE session.
    let (session, init) = mcp_initialize(addr).await;
    assert_eq!(init["result"]["protocolVersion"], PROTOCOL);
    assert_eq!(init["result"]["serverInfo"]["name"], "scenery-dev");

    let (status, list) = mcp_call_rpc(addr, &session, 2, "tools/list", json!({})).await;
    assert_eq!(status, StatusCode::OK);
    let tool_names: Vec<&str> = list["result"]["tools"]
        .as_array()
        .unwrap()
        .iter()
        .filter_map(|t| t["name"].as_str())
        .collect();
    assert_eq!(
        tool_names,
        vec![
            "scenery_graph",
            "scenery_db_schema",
            "scenery_call",
            "scenery_replay",
            "scenery_trace",
            "scenery_status",
        ]
    );

    let (status, resources) = mcp_call_rpc(addr, &session, 3, "resources/list", json!({})).await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(
        resources["result"]["resources"].as_array().unwrap().len(),
        4
    );

    // Delete session -> 204, then reusing it -> 404 so client re-initializes.
    let (status, _, _) = send_raw_http(
        addr,
        Method::DELETE,
        "/mcp",
        &[
            ("authorization", TEST_CONTROL_TOKEN),
            ("mcp-session-id", &session),
        ],
        Bytes::new(),
    )
    .await;
    assert_eq!(status, StatusCode::NO_CONTENT);

    let (status, _) = mcp_call_rpc(addr, &session, 4, "ping", json!({})).await;
    assert_eq!(status, StatusCode::NOT_FOUND);

    stop.cancel();
    server.await.unwrap().unwrap();
}

#[tokio::test]
async fn production_host_never_serves_dev_mcp() {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let stop = CancellationToken::new();
    let host = build_test_host(false, None, None);
    let server = tokio::spawn(serve_listener(listener, host, stop.clone()));

    let (status, _, _) = send_raw_http(
        addr,
        Method::POST,
        "/mcp",
        &[
            ("authorization", TEST_CONTROL_TOKEN),
            ("content-type", "application/json"),
        ],
        Bytes::from_static(b"{}"),
    )
    .await;
    assert_eq!(status, StatusCode::NOT_FOUND);

    stop.cancel();
    server.await.unwrap().unwrap();
}

#[tokio::test]
async fn dev_mcp_graph_call_otel_sql_trace_tree_and_replay_end_to_end() {
    let tmp = tempfile::tempdir().unwrap();
    let report_dir = tmp.path().join("reports");
    let worker_socket = tmp.path().join("worker.sock");
    let worker_listener = UnixListener::bind(&worker_socket).unwrap();

    let should_fail = Arc::new(AtomicBool::new(true));
    let warm_worker = Arc::new(crate::process::Worker::test_worker(tmp.path()).unwrap());
    let workers_map = BTreeMap::from([(
        "orders".to_owned(),
        Arc::new(WorkerSlot::warm(tmp.path().to_path_buf(), warm_worker)),
    )]);
    let generation = Arc::new(Generation {
        number: 3,
        identity: crate::process::BuildIdentity {
            contract_revision: "rev-dev-mcp-1".into(),
            implementation_revision: "impl-1".into(),
            build_input_digest: "build-1".into(),
            go_target: "host".into(),
        },
        workers: workers_map,
        retired: CancellationToken::new(),
    });

    let host = build_test_host(true, Some(generation), Some(report_dir));

    // Mock worker emits a DB SQL trace span into host.telemetry and fails until
    // `should_fail` is flipped to false (simulating a live bug fix + replay).
    let worker_host = host.clone();
    let worker_fail = should_fail.clone();
    let worker_task = tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = worker_listener.accept().await else {
                break;
            };
            let host = worker_host.clone();
            let fail = worker_fail.clone();
            tokio::spawn(async move {
                let svc = service_fn(move |req: Request<Incoming>| {
                    let host = host.clone();
                    let fail = fail.clone();
                    async move {
                        let raw = req.into_body().collect().await.unwrap().to_bytes();
                        let inv: Value = serde_json::from_slice(&raw).unwrap();
                        let traceparent =
                            inv["context"]["traceparent"].as_str().unwrap_or_default();
                        let parts: Vec<&str> = traceparent.split('-').collect();
                        let trace_id = parts.get(1).copied().unwrap_or_default().to_owned();
                        let parent_span_id = parts.get(2).copied().unwrap_or_default().to_owned();
                        let db_span_id = process::random_hex::<8>().unwrap();

                        // Ingest realistic Go runtime DB trace events + summary for this trace.
                        let reports = json!({
                            "reports": [
                                {
                                    "type": "trace-event",
                                    "app_id": host.telemetry.app_id(),
                                    "session_id": "",
                                    "reporter_pid": 999999u64,
                                    "trace_event": {
                                        "trace_id": trace_id,
                                        "span_id": db_span_id,
                                        "event_id": 1,
                                        "event_time": "2026-12-07T22:00:00.001Z",
                                        "event": {
                                            "span_start": {
                                                "db": {
                                                    "service_name": "orders",
                                                    "endpoint_name": "orders/operation/create_order",
                                                    "operation": "InsertOrder",
                                                    "query": "-- name: InsertOrder :one\nINSERT INTO orders (sku, quantity) VALUES ($1, $2) RETURNING id",
                                                    "args_count": 2
                                                }
                                            }
                                        }
                                    }
                                },
                                {
                                    "type": "trace-event",
                                    "app_id": host.telemetry.app_id(),
                                    "session_id": "",
                                    "reporter_pid": 999999u64,
                                    "trace_event": {
                                        "trace_id": trace_id,
                                        "span_id": db_span_id,
                                        "event_id": 2,
                                        "event_time": "2026-12-07T22:00:00.004Z",
                                        "event": {
                                            "span_end": {
                                                "duration_nanos": 3_000_000u64,
                                                "status_code": "OK",
                                                "db": {
                                                    "operation": "InsertOrder",
                                                    "query": "-- name: InsertOrder :one\nINSERT INTO orders (sku, quantity) VALUES ($1, $2) RETURNING id",
                                                    "command_tag": "INSERT 0 1",
                                                    "rows_affected": 1
                                                }
                                            }
                                        }
                                    }
                                },
                                {
                                    "type": "trace-summary",
                                    "app_id": host.telemetry.app_id(),
                                    "session_id": "",
                                    "reporter_pid": 999999u64,
                                    "trace_summary": {
                                        "app_id": host.telemetry.app_id(),
                                        "session_id": "",
                                        "type": "DB",
                                        "trace_id": trace_id,
                                        "span_id": db_span_id,
                                        "parent_span_id": parent_span_id,
                                        "service_name": "orders",
                                        "endpoint_name": "InsertOrder",
                                        "is_root": false,
                                        "started_at": "2026-12-07T22:00:00.001Z",
                                        "duration_nanos": 3_000_000u64,
                                        "is_error": false,
                                        "error_code": ""
                                    }
                                }
                            ]
                        });
                        let _ = host
                            .telemetry
                            .ingest(&serde_json::to_vec(&reports).unwrap());

                        let (status, payload) = if fail.load(Ordering::SeqCst) {
                            (
                                StatusCode::INTERNAL_SERVER_ERROR,
                                json!({ "error": "panic: division by zero in pricing" }),
                            )
                        } else {
                            let sku = inv["input"]["sku"].as_str().unwrap_or("unknown");
                            (
                                StatusCode::OK,
                                json!({
                                    "outcome": {
                                        "kind": "result",
                                        "name": "ok",
                                        "value": { "order_id": "ord_1", "sku": sku }
                                    }
                                }),
                            )
                        };
                        let mut resp = hyper::Response::new(Full::new(Bytes::from(
                            serde_json::to_vec(&payload).unwrap(),
                        )));
                        *resp.status_mut() = status;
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
                    }
                });
                let _ = hyper::server::conn::http2::Builder::new(TokioExecutor::new())
                    .serve_connection(TokioIo::new(stream), svc)
                    .await;
            });
        }
    });

    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let stop = CancellationToken::new();
    let server = tokio::spawn(serve_listener(listener, host.clone(), stop.clone()));
    let (session, _) = mcp_initialize(addr).await;

    // 1. Instant live graph inspection.
    let (status, graph_resp) = mcp_call_rpc(
        addr,
        &session,
        10,
        "tools/call",
        json!({ "name": "scenery_graph", "arguments": { "module": "orders" } }),
    )
    .await;
    assert_eq!(status, StatusCode::OK);
    let graph = &graph_resp["result"]["structuredContent"];
    assert_eq!(graph["app"]["name"], "shop");
    assert_eq!(graph["app"]["generation"]["number"], 3);
    assert_eq!(graph["routes"][0]["method"], "POST");
    assert_eq!(graph["routes"][0]["path"], "/orders");
    assert_eq!(
        graph["operations"][0]["input_schema"]["fields"]["sku"],
        "string"
    );
    assert_eq!(graph["databases"][0]["databases"]["orders"], "orders");

    // 2. Call failing operation -> gets response + nested OTel+SQL trace tree + failure_report in ONE tool call.
    let (status, call_resp) = mcp_call_rpc(
        addr,
        &session,
        11,
        "tools/call",
        json!({
            "name": "scenery_call",
            "arguments": {
                "target": "POST /orders",
                "input": { "sku": "widget-9", "quantity": 2 }
            }
        }),
    )
    .await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(call_resp["result"]["isError"], true);
    let call_data = &call_resp["result"]["structuredContent"];
    assert_eq!(call_data["ok"], false, "call_data: {call_data}");
    assert_eq!(call_data["http_status"], 500, "call_data: {call_data}");
    let report_token = call_data["report_token"]
        .as_str()
        .expect("captured failure report token");
    assert!(report_token.starts_with("rpt_"));
    assert_eq!(call_data["failure_report"]["replayable"], true);
    assert_eq!(call_data["sql_summary"]["query_count"], 1);
    assert_eq!(
        call_data["sql_summary"]["queries"][0]["operation"],
        "InsertOrder"
    );
    assert_eq!(call_data["sql_summary"]["queries"][0]["rows_affected"], 1);
    // Verify hierarchical tree: REQUEST -> WORKER -> DB.
    let root_spans = call_data["trace"]["root_spans"].as_array().unwrap();
    assert_eq!(root_spans.len(), 1);
    assert_eq!(root_spans[0]["type"], "REQUEST");
    let worker_span = &root_spans[0]["children"][0];
    assert_eq!(worker_span["type"], "WORKER");
    let db_span = &worker_span["children"][0];
    assert_eq!(db_span["type"], "DB");
    assert_eq!(db_span["sql"]["operation"], "InsertOrder");
    assert_eq!(db_span["sql"]["command_tag"], "INSERT 0 1");

    // 3. Replay while bug is still present -> status == "reproduced".
    let (status, replay_repro) = mcp_call_rpc(
        addr,
        &session,
        12,
        "tools/call",
        json!({
            "name": "scenery_replay",
            "arguments": { "report_token": report_token }
        }),
    )
    .await;
    assert_eq!(status, StatusCode::OK);
    let repro = &replay_repro["result"]["structuredContent"];
    assert_eq!(repro["ok"], false);
    assert_eq!(repro["status"], "reproduced");
    assert_eq!(repro["sql_summary"]["query_count"], 1);

    // 4. Fix the bug, then call `scenery_replay` with NO token (auto-selects latest replayable failure) -> status == "fixed"!
    should_fail.store(false, Ordering::SeqCst);
    let (status, replay_fixed) = mcp_call_rpc(
        addr,
        &session,
        13,
        "tools/call",
        json!({
            "name": "scenery_replay",
            "arguments": {}
        }),
    )
    .await;
    assert_eq!(status, StatusCode::OK);
    assert!(replay_fixed["result"].get("isError").is_none());
    let fixed = &replay_fixed["result"]["structuredContent"];
    assert_eq!(fixed["ok"], true);
    assert_eq!(fixed["status"], "fixed");
    assert_eq!(fixed["http_status"], 200);
    assert_eq!(fixed["body"]["order_id"], "ord_1");
    assert_eq!(fixed["body"]["sku"], "widget-9");
    assert_eq!(fixed["sql_summary"]["query_count"], 1);

    // 5. Inspect recent traces & status.
    let (status, traces_resp) = mcp_call_rpc(
        addr,
        &session,
        14,
        "tools/call",
        json!({ "name": "scenery_trace", "arguments": { "limit": 10 } }),
    )
    .await;
    assert_eq!(status, StatusCode::OK);
    let traces = &traces_resp["result"]["structuredContent"];
    assert!(traces["traces"].as_array().unwrap().len() >= 3);
    assert!(!traces["recent_failures"].as_array().unwrap().is_empty());

    let (status, status_resp) = mcp_call_rpc(
        addr,
        &session,
        15,
        "tools/call",
        json!({ "name": "scenery_status", "arguments": {} }),
    )
    .await;
    assert_eq!(status, StatusCode::OK);
    let host_status = &status_resp["result"]["structuredContent"];
    assert_eq!(host_status["app"], "shop");
    assert_eq!(host_status["generation"]["number"], 3);
    assert_eq!(host_status["development"], true);

    stop.cancel();
    worker_task.abort();
    server.await.unwrap().unwrap();
}

/// Runs against `DATABASE_URL`, via `./scripts/test-postgres.sh`.
#[tokio::test]
#[ignore = "requires a local PostgreSQL database in DATABASE_URL"]
async fn dev_mcp_db_schema_introspects_live_postgres() -> Result<()> {
    let host = build_test_host(true, None, None);
    let schema_name = format!("dev_mcp_test_{}", process::random_hex::<4>()?);

    {
        let session = host.sessions.acquire().await?;
        session
            .batch_execute(&format!(
                r#"
                CREATE SCHEMA "{schema_name}";
                CREATE TYPE "{schema_name}".order_status AS ENUM ('pending', 'paid', 'shipped');
                CREATE TABLE "{schema_name}".customers (
                    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
                    email text NOT NULL UNIQUE
                );
                CREATE TABLE "{schema_name}".orders (
                    id bigserial PRIMARY KEY,
                    customer_id uuid NOT NULL REFERENCES "{schema_name}".customers(id) ON DELETE CASCADE,
                    status "{schema_name}".order_status NOT NULL DEFAULT 'pending',
                    note text
                );
                CREATE INDEX orders_status_idx ON "{schema_name}".orders (status);
                "#
            ))
            .await?;
    }

    let listener = TcpListener::bind("127.0.0.1:0").await?;
    let addr = listener.local_addr()?;
    let stop = CancellationToken::new();
    let server = tokio::spawn(serve_listener(listener, host.clone(), stop.clone()));
    let (session_id, _) = mcp_initialize(addr).await;

    let (status, resp) = mcp_call_rpc(
        addr,
        &session_id,
        20,
        "tools/call",
        json!({
            "name": "scenery_db_schema",
            "arguments": { "schema": schema_name }
        }),
    )
    .await;
    assert_eq!(status, StatusCode::OK);
    let data = &resp["result"]["structuredContent"];
    assert_eq!(data["configured"], true);
    assert!(
        data["schemas"]
            .as_array()
            .unwrap()
            .iter()
            .any(|s| s.as_str() == Some(schema_name.as_str()))
    );

    let tables = data["tables"].as_array().unwrap();
    assert_eq!(tables.len(), 2);
    let orders = tables
        .iter()
        .find(|t| t["name"] == "orders")
        .expect("orders table");
    assert_eq!(orders["kind"], "table");
    let cols = orders["columns"].as_array().unwrap();
    assert_eq!(cols.len(), 4);
    assert_eq!(cols[0]["name"], "id");
    assert_eq!(cols[0]["primary_key"], true);
    assert_eq!(cols[3]["name"], "note");
    assert_eq!(cols[3]["nullable"], true);

    let fks = orders["foreign_keys"].as_array().unwrap();
    assert_eq!(fks.len(), 1);
    assert_eq!(fks[0]["references_table"], "customers");
    assert_eq!(fks[0]["on_delete"], "CASCADE");

    let indexes = orders["indexes"].as_array().unwrap();
    assert!(indexes.iter().any(|i| i["name"] == "orders_status_idx"));

    let enums = data["enums"].as_array().unwrap();
    assert_eq!(enums.len(), 1);
    assert_eq!(enums[0]["name"], "order_status");
    assert_eq!(enums[0]["values"], json!(["pending", "paid", "shipped"]));

    // Cleanup temporary schema.
    {
        let session = host.sessions.acquire().await?;
        session
            .batch_execute(&format!(r#"DROP SCHEMA IF EXISTS "{schema_name}" CASCADE"#))
            .await?;
    }

    stop.cancel();
    server.await??;
    Ok(())
}
