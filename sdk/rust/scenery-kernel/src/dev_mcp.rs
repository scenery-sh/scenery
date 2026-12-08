//! Live development MCP (Streamable HTTP) server embedded directly in `scenery-kernel`.
//!
//! Exposes instant read-only introspection (live application graph, PostgreSQL
//! schema, traces, host status) and active execution (operation/route/durable
//! invocation with inline OTel + SQL trace trees and failure replay) over a
//! single local endpoint so coding agents do not need to spawn separate CLI
//! commands for each step.
//!
//! Strictly gated to development hosts (`host.development`), bound to loopback
//! only, and authenticated with the host's control bearer token.

use std::collections::{BTreeMap, HashMap};
use std::convert::Infallible;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use anyhow::Result;
use base64::Engine;
use base64::engine::general_purpose::STANDARD;
use bytes::Bytes;
use http_body_util::{BodyExt, Full, StreamBody};
use hyper::body::{Frame, Incoming};
use hyper::header::{HeaderName, HeaderValue};
use hyper::service::service_fn;
use hyper::{HeaderMap, Method, Request, Response, StatusCode};
use hyper_util::rt::TokioIo;
use serde::Deserialize;
use serde_json::{Map, Value, json, value::RawValue};
use tokio::net::TcpListener;
use tokio::task::JoinSet;
use tokio_postgres::{Client, NoTls};
use tokio_util::sync::CancellationToken;

use crate::durable::DevRequest;
use crate::host::{self, Fault, Host, Reply, authorized, empty, header, json_reply};
use crate::plan::{Binding, Service};
use crate::replay::ReplayInvocation;
use crate::supervisor::Generation;
use crate::{gateway, process, transport, values};

const PROTOCOL: &str = "2025-11-25";
const SUPPORTED_PROTOCOLS: &[&str] = &["2025-11-25", "2025-06-18", "2025-03-26"];
const MAX_BODY: usize = 16 << 20;
const MAX_CALL_RESPONSE_BYTES: usize = 8 << 20;
const SESSION_LIMIT: usize = 1024;
const SESSION_TTL: Duration = Duration::from_secs(3600);
const DEFAULT_WAIT_TIMEOUT_MS: u64 = 15_000;
const DEFAULT_DURABLE_TIMEOUT_NS: u64 = 60_000_000_000;
const DB_SCHEMA_QUERY_TIMEOUT: Duration = Duration::from_secs(5);

#[derive(Deserialize)]
struct Message {
    jsonrpc: String,
    method: String,
    id: Option<Value>,
    params: Option<Box<RawValue>>,
}

#[derive(Deserialize)]
struct ToolCall {
    name: String,
    arguments: Option<Value>,
}

#[derive(Deserialize)]
struct ResourceRead {
    uri: String,
}

struct Session {
    last_used: Instant,
}

#[derive(Default)]
pub(crate) struct Gateway {
    sessions: Mutex<HashMap<String, Session>>,
}

/// Serves the development MCP Streamable HTTP endpoint on a loopback TCP
/// listener until `stop` is cancelled.
pub(crate) async fn serve_listener(
    listener: TcpListener,
    host: Arc<Host>,
    stop: CancellationToken,
) -> Result<()> {
    let mut connections = JoinSet::new();
    loop {
        tokio::select! {
            () = stop.cancelled() => break,
            result = listener.accept() => {
                let (socket, _) = match result {
                    Ok(pair) => pair,
                    Err(error) => {
                        transport::accept_failed(error).await?;
                        continue;
                    }
                };
                let host = host.clone();
                let stop = stop.clone();
                connections.spawn(async move {
                    let service = service_fn(move |request: Request<Incoming>| {
                        let host = host.clone();
                        async move {
                            Ok::<_, Infallible>(host.dev_mcp.serve(&host, request, true).await)
                        }
                    });
                    let conn = hyper::server::conn::http1::Builder::new()
                        .serve_connection(TokioIo::new(socket), service);
                    tokio::pin!(conn);
                    tokio::select! {
                        _ = &mut conn => {}
                        () = stop.cancelled() => {
                            conn.as_mut().graceful_shutdown();
                            let _ = tokio::time::timeout(Duration::from_secs(2), conn).await;
                        }
                    }
                });
            }
            _ = connections.join_next(), if !connections.is_empty() => {}
        }
    }
    while connections.join_next().await.is_some() {}
    Ok(())
}

impl Gateway {
    /// Handles one MCP Streamable HTTP request. When `check_loopback` is true
    /// (the dedicated TCP listener), enforces loopback Host/Origin, path
    /// `/mcp` (or `/`), and control bearer token authentication.
    pub(crate) async fn serve(
        &self,
        host: &Arc<Host>,
        request: Request<Incoming>,
        check_loopback: bool,
    ) -> Reply {
        if !host.development {
            return empty(StatusCode::NOT_FOUND);
        }
        let (parts, body) = request.into_parts();
        let headers = &parts.headers;
        if check_loopback {
            if parts.uri.path() != "/mcp" && parts.uri.path() != "/" {
                return empty(StatusCode::NOT_FOUND);
            }
            if !loopback_request(headers) {
                return empty(StatusCode::FORBIDDEN);
            }
            if !authorized(headers, host.control_token()) {
                return empty(StatusCode::UNAUTHORIZED);
            }
        }
        if let Some(version) = headers
            .get("mcp-protocol-version")
            .and_then(|value| value.to_str().ok())
            && !SUPPORTED_PROTOCOLS.contains(&version)
        {
            return empty(StatusCode::BAD_REQUEST);
        }
        let session = headers
            .get("mcp-session-id")
            .and_then(|value| value.to_str().ok());
        if let Some(id) = session
            && let Err(status) = self.check_session(id, parts.method == Method::DELETE)
        {
            return empty(status);
        }
        match parts.method {
            Method::DELETE if session.is_some() => return empty(StatusCode::NO_CONTENT),
            Method::GET if session.is_some() => {
                if !accepts_media(headers, "text/event-stream") {
                    return empty(StatusCode::NOT_ACCEPTABLE);
                }
                let mut response = empty(StatusCode::OK);
                header(response.headers_mut(), "content-type", "text/event-stream");
                header(response.headers_mut(), "cache-control", "no-store");
                let stop = host.stop.clone();
                let stream = futures_util::stream::once(async move {
                    Ok(Frame::data(Bytes::from_static(b": connected\n\n")))
                });
                let lifetime = futures_util::stream::once(async move {
                    stop.cancelled().await;
                    Ok(Frame::data(Bytes::new()))
                });
                use futures_util::StreamExt;
                *response.body_mut() = StreamBody::new(stream.chain(lifetime)).boxed_unsync();
                return response;
            }
            Method::GET | Method::DELETE => return empty(StatusCode::BAD_REQUEST),
            Method::POST => {}
            _ => return empty(StatusCode::METHOD_NOT_ALLOWED),
        }
        if headers.contains_key("accept")
            && !accepts_media(headers, "application/json")
            && !accepts_media(headers, "*/*")
        {
            return empty(StatusCode::NOT_ACCEPTABLE);
        }
        if !headers
            .get("content-type")
            .and_then(|value| value.to_str().ok())
            .is_some_and(|value| {
                value
                    .split(';')
                    .next()
                    .is_some_and(|mime| mime.trim().eq_ignore_ascii_case("application/json"))
            })
        {
            return empty(StatusCode::UNSUPPORTED_MEDIA_TYPE);
        }
        let input = match transport::read(body, MAX_BODY).await {
            Ok(input) => input,
            Err(_) => return empty(StatusCode::PAYLOAD_TOO_LARGE),
        };
        let Ok(message) = serde_json::from_slice::<Message>(&input) else {
            return rpc_error(Value::Null, -32700, "invalid JSON-RPC message");
        };
        let id = message.id.unwrap_or(Value::Null);
        if message.jsonrpc != "2.0" || !(id.is_null() || id.is_string() || id.is_number()) {
            return rpc_error(Value::Null, -32600, "invalid JSON-RPC request");
        }
        let params = message.params.as_deref().map_or("{}", RawValue::get);
        if message.method == "initialize" {
            if session.is_some() || id.is_null() {
                return empty(StatusCode::BAD_REQUEST);
            }
            let requested = serde_json::from_str::<Value>(params)
                .ok()
                .and_then(|value| value["protocolVersion"].as_str().map(str::to_owned));
            let negotiated = requested
                .as_deref()
                .and_then(|version| {
                    SUPPORTED_PROTOCOLS
                        .iter()
                        .copied()
                        .find(|supported| *supported == version)
                })
                .unwrap_or(PROTOCOL);
            let Some(session_id) = self.initialize_session() else {
                return empty(StatusCode::SERVICE_UNAVAILABLE);
            };
            let mut reply = rpc_result(
                id,
                json!({
                    "protocolVersion": negotiated,
                    "serverInfo": {
                        "name": "scenery-dev",
                        "version": "1",
                    },
                    "capabilities": {
                        "tools": {},
                        "resources": {},
                    },
                }),
            );
            header(reply.headers_mut(), "mcp-session-id", &session_id);
            return reply;
        }
        if id.is_null() {
            return empty(StatusCode::ACCEPTED);
        }
        if session.is_none() {
            return empty(StatusCode::BAD_REQUEST);
        }
        match message.method.as_str() {
            "ping" => rpc_result(id, json!({})),
            "tools/list" => rpc_result(id, json!({ "tools": tool_definitions() })),
            "tools/call" => {
                let Ok(call) = serde_json::from_str::<ToolCall>(params) else {
                    return rpc_error(id, -32602, "invalid tool parameters");
                };
                let args = call.arguments.unwrap_or_else(|| json!({}));
                if !args.is_object() {
                    return rpc_error(id, -32602, "tool arguments must be a JSON object");
                }
                match execute_tool(host, &call.name, &args).await {
                    Ok(result) => rpc_result(id, result),
                    Err(ToolDispatchError::UnknownTool) => rpc_error(id, -32602, "unknown tool"),
                    Err(ToolDispatchError::InvalidParams(message)) => {
                        rpc_error(id, -32602, &message)
                    }
                    Err(ToolDispatchError::Execution(value)) => {
                        rpc_result(id, tool_result(value, true))
                    }
                }
            }
            "resources/list" => rpc_result(id, json!({ "resources": resource_definitions() })),
            "resources/read" => {
                let Ok(read) = serde_json::from_str::<ResourceRead>(params) else {
                    return rpc_error(id, -32602, "invalid resource parameters");
                };
                match read_resource(host, &read.uri).await {
                    Ok(content) => rpc_result(
                        id,
                        json!({
                            "contents": [{
                                "uri": read.uri,
                                "mimeType": "application/json",
                                "text": values::encode(&content),
                            }]
                        }),
                    ),
                    Err(message) => rpc_error(id, -32602, &message),
                }
            }
            _ => rpc_error(id, -32601, "unknown method"),
        }
    }

    fn initialize_session(&self) -> Option<String> {
        let mut sessions = self.sessions.lock().expect("dev mcp sessions");
        let now = Instant::now();
        sessions.retain(|_, session| now.duration_since(session.last_used) < SESSION_TTL);
        if sessions.len() >= SESSION_LIMIT {
            return None;
        }
        let id = process::random_hex::<16>().ok()?;
        sessions.insert(id.clone(), Session { last_used: now });
        Some(id)
    }

    fn check_session(&self, id: &str, delete: bool) -> Result<(), StatusCode> {
        let mut sessions = self.sessions.lock().expect("dev mcp sessions");
        let session = sessions.get_mut(id).ok_or(StatusCode::NOT_FOUND)?;
        if session.last_used.elapsed() >= SESSION_TTL {
            sessions.remove(id);
            return Err(StatusCode::NOT_FOUND);
        }
        session.last_used = Instant::now();
        if delete {
            sessions.remove(id);
        }
        Ok(())
    }
}

enum ToolDispatchError {
    UnknownTool,
    InvalidParams(String),
    Execution(Value),
}

fn tool_definitions() -> Value {
    json!([
        {
            "name": "scenery_graph",
            "title": "Application Graph",
            "description": "Return the live application graph directly from the running Host: services, operations with expanded input/outcome schemas, HTTP routes, internal bindings, durable executions, schedules, events, types, and declared service databases.",
            "inputSchema": {
                "type": "object",
                "properties": {
                    "module": { "type": "string", "description": "Optional module name filter." },
                    "service": { "type": "string", "description": "Optional service name or address filter." },
                    "kind": {
                        "type": "string",
                        "enum": ["all", "services", "operations", "routes", "bindings", "durable", "schedules", "events", "types", "databases"],
                        "description": "Optional section filter (defaults to 'all')."
                    }
                },
                "additionalProperties": false
            },
            "annotations": {
                "readOnlyHint": true,
                "destructiveHint": false,
                "idempotentHint": true,
                "openWorldHint": false
            }
        },
        {
            "name": "scenery_db_schema",
            "title": "Database Schema",
            "description": "Inspect the live PostgreSQL schema of the running application (schemas, tables, views, columns, primary keys, defaults, indexes, foreign keys, and enums) in a read-only transaction.",
            "inputSchema": {
                "type": "object",
                "properties": {
                    "schema": { "type": "string", "description": "Optional PostgreSQL schema filter (for example 'public' or a service schema)." },
                    "table": { "type": "string", "description": "Optional table or view name filter." },
                    "include_internal": { "type": "boolean", "description": "Include internal 'scenery' framework tables (defaults to false unless schema='scenery')." },
                    "test_branch": { "type": "string", "description": "Optional dev test database branch ID to inspect." }
                },
                "additionalProperties": false
            },
            "annotations": {
                "readOnlyHint": true,
                "destructiveHint": false,
                "idempotentHint": true,
                "openWorldHint": false
            }
        },
        {
            "name": "scenery_call",
            "title": "Call Operation with Trace",
            "description": "Invoke an HTTP route ('METHOD /path'), binding address, operation address/name, or durable/schedule target directly on the running Host, returning the response, hierarchical OTel + SQL trace tree, SQL query summary, logs, and any captured failure report token in a single tool call.",
            "inputSchema": {
                "type": "object",
                "required": ["target"],
                "properties": {
                    "target": {
                        "type": "string",
                        "description": "Target to invoke: HTTP route ('POST /orders'), binding address ('orders/binding/create_http'), operation address or short name ('orders/operation/create', 'orders.create'), or durable/schedule address."
                    },
                    "input": { "description": "Optional JSON request body or operation input." },
                    "headers": {
                        "type": "object",
                        "additionalProperties": { "type": "string" },
                        "description": "Optional HTTP headers for route invocations."
                    },
                    "as_user": { "type": "string", "description": "Optional user ID/principal to mint via local dev bootstrap." },
                    "tenant_id": { "type": "string", "description": "Optional tenant ID for dev principal minting." },
                    "wait_for_source": { "type": "boolean", "description": "Wait for any in-flight dev rebuild before calling (defaults to true)." },
                    "wait_timeout_ms": { "type": "integer", "minimum": 0, "maximum": 120000, "description": "Maximum wait time in milliseconds for source rebuild." },
                    "test_branch": { "type": "string", "description": "Optional dev test database branch ID." },
                    "include_telemetry": { "type": "boolean", "description": "Collect and return the OTel + SQL trace tree and logs (defaults to true)." }
                },
                "additionalProperties": false
            },
            "annotations": {
                "readOnlyHint": false,
                "destructiveHint": false,
                "idempotentHint": false,
                "openWorldHint": false
            }
        },
        {
            "name": "scenery_replay",
            "title": "Replay Failure Report",
            "description": "Replay a captured runtime failure report directly against the live Host (waiting for hot-rebuilds if requested) and return whether it is fixed, reproduced, or changed_error along with the full OTel + SQL trace tree and logs.",
            "inputSchema": {
                "type": "object",
                "properties": {
                    "report_token": { "type": "string", "description": "Failure report token (rpt_...). When omitted, replays the most recent replayable failure for this app." },
                    "wait_for_source": { "type": "boolean", "description": "Wait for any in-flight dev rebuild before replaying (defaults to true)." },
                    "wait_timeout_ms": { "type": "integer", "minimum": 0, "maximum": 120000, "description": "Maximum wait time in milliseconds for source rebuild." },
                    "override_input": { "description": "Optional JSON input overriding the captured replay payload." },
                    "test_branch": { "type": "string", "description": "Optional dev test database branch ID." }
                },
                "additionalProperties": false
            },
            "annotations": {
                "readOnlyHint": false,
                "destructiveHint": false,
                "idempotentHint": false,
                "openWorldHint": false
            }
        },
        {
            "name": "scenery_trace",
            "title": "Inspect Traces & Failures",
            "description": "Inspect one trace's hierarchical OTel + SQL span tree, SQL summary, and logs by trace_id, or list recent traces and replayable failure reports captured by the running Host.",
            "inputSchema": {
                "type": "object",
                "properties": {
                    "trace_id": { "type": "string", "description": "Specific 32-hex trace ID to inspect in full." },
                    "limit": { "type": "integer", "minimum": 1, "maximum": 100, "description": "Maximum number of recent traces/failures to list when trace_id is omitted (defaults to 20)." },
                    "errors_only": { "type": "boolean", "description": "Only return traces containing an error span when listing." }
                },
                "additionalProperties": false
            },
            "annotations": {
                "readOnlyHint": true,
                "destructiveHint": false,
                "idempotentHint": true,
                "openWorldHint": false
            }
        },
        {
            "name": "scenery_status",
            "title": "Host & Build Status",
            "description": "Return live Host status, active generation identity, source/build freshness (with optional wait for rebuild completion and compile errors), active services, and recent HTTP metrics.",
            "inputSchema": {
                "type": "object",
                "properties": {
                    "wait_for_source": { "type": "boolean", "description": "Wait until current source edits finish building or fail (defaults to false)." },
                    "timeout_ms": { "type": "integer", "minimum": 0, "maximum": 120000, "description": "Maximum wait time in milliseconds when wait_for_source is true (defaults to 15000)." }
                },
                "additionalProperties": false
            },
            "annotations": {
                "readOnlyHint": true,
                "destructiveHint": false,
                "idempotentHint": true,
                "openWorldHint": false
            }
        }
    ])
}

fn resource_definitions() -> Value {
    json!([
        {
            "uri": "scenery://graph",
            "name": "Application Graph",
            "description": "Live application graph of the running development Host.",
            "mimeType": "application/json"
        },
        {
            "uri": "scenery://db/schema",
            "name": "Database Schema",
            "description": "Live PostgreSQL schema of the running application.",
            "mimeType": "application/json"
        },
        {
            "uri": "scenery://status",
            "name": "Host Status",
            "description": "Live Host status, active generation, and build freshness.",
            "mimeType": "application/json"
        },
        {
            "uri": "scenery://failures",
            "name": "Recent Failure Reports",
            "description": "Recent replayable runtime failure reports.",
            "mimeType": "application/json"
        }
    ])
}

async fn read_resource(host: &Arc<Host>, uri: &str) -> Result<Value, String> {
    match uri {
        "scenery://graph" => Ok(build_graph(host, None, None, "all")),
        "scenery://db/schema" => introspect_db_schema(host, None, None, false, None)
            .await
            .map_err(|err| err.to_string()),
        "scenery://status" => Ok(build_status(host, false, 0).await),
        "scenery://failures" => Ok(json!({
            "failures": summarize_failures(&host.telemetry.list_failure_reports(20)),
        })),
        _ => Err(format!("unknown resource URI: {uri}")),
    }
}

async fn execute_tool(
    host: &Arc<Host>,
    name: &str,
    args: &Value,
) -> Result<Value, ToolDispatchError> {
    match name {
        "scenery_graph" => {
            let module = args.get("module").and_then(Value::as_str);
            let service = args.get("service").and_then(Value::as_str);
            let kind = args.get("kind").and_then(Value::as_str).unwrap_or("all");
            Ok(tool_result(build_graph(host, module, service, kind), false))
        }
        "scenery_db_schema" => {
            let schema = args.get("schema").and_then(Value::as_str);
            let table = args.get("table").and_then(Value::as_str);
            let include_internal = args
                .get("include_internal")
                .and_then(Value::as_bool)
                .unwrap_or(false);
            let test_branch = args.get("test_branch").and_then(Value::as_str);
            match introspect_db_schema(host, schema, table, include_internal, test_branch).await {
                Ok(data) => Ok(tool_result(data, false)),
                Err(error) => Err(ToolDispatchError::Execution(json!({
                    "ok": false,
                    "error": error.to_string(),
                }))),
            }
        }
        "scenery_call" => {
            let target = args
                .get("target")
                .and_then(Value::as_str)
                .map(str::trim)
                .filter(|value| !value.is_empty())
                .ok_or_else(|| ToolDispatchError::InvalidParams("target is required".into()))?;
            let result = execute_call_tool(host, target, args).await?;
            let is_error = !result["ok"].as_bool().unwrap_or(false);
            Ok(tool_result(result, is_error))
        }
        "scenery_replay" => {
            let result = execute_replay_tool(host, args).await?;
            let is_error = !result["ok"].as_bool().unwrap_or(false);
            Ok(tool_result(result, is_error))
        }
        "scenery_trace" => {
            let trace_id = args
                .get("trace_id")
                .and_then(Value::as_str)
                .map(str::trim)
                .filter(|value| !value.is_empty());
            let limit = args
                .get("limit")
                .and_then(Value::as_u64)
                .unwrap_or(20)
                .clamp(1, 100) as usize;
            let errors_only = args
                .get("errors_only")
                .and_then(Value::as_bool)
                .unwrap_or(false);
            let payload = if let Some(trace_id) = trace_id {
                let snapshot = host.telemetry.snapshot(Some(trace_id));
                let mut view = build_trace_view(&snapshot, trace_id);
                if let Some(failure) = find_failure_for_trace(host, trace_id) {
                    view["failure_report"] = failure;
                }
                view
            } else {
                build_recent_traces_view(host, limit, errors_only)
            };
            Ok(tool_result(payload, false))
        }
        "scenery_status" => {
            let wait = args
                .get("wait_for_source")
                .and_then(Value::as_bool)
                .unwrap_or(false);
            let timeout_ms = args
                .get("timeout_ms")
                .and_then(Value::as_u64)
                .unwrap_or(DEFAULT_WAIT_TIMEOUT_MS)
                .min(120_000);
            Ok(tool_result(
                build_status(host, wait, timeout_ms).await,
                false,
            ))
        }
        _ => Err(ToolDispatchError::UnknownTool),
    }
}

// ============================================================================
// Graph projection (`scenery_graph`)
// ============================================================================

fn build_graph(
    host: &Host,
    module: Option<&str>,
    service_filter: Option<&str>,
    kind: &str,
) -> Value {
    let want = |section: &str| kind == "all" || kind == section;
    let service_matches = |service: &Service| {
        module.is_none_or(|m| service.module == m)
            && service_filter.is_none_or(|s| service.matches_selector(s))
    };

    let mut declared_databases = Vec::new();
    let mut service_databases: HashMap<&str, &BTreeMap<String, String>> = HashMap::new();
    for artifact in &host.bundle.programs {
        if !artifact.databases.is_empty() {
            service_databases.insert(artifact.service.as_str(), &artifact.databases);
            for svc in &artifact.services {
                service_databases.insert(svc.as_str(), &artifact.databases);
            }
            if service_filter.is_none_or(|f| artifact.covers_service(f) || artifact.process == f) {
                declared_databases.push(json!({
                    "service": artifact.service,
                    "process": artifact.process,
                    "runtime": artifact.runtime,
                    "databases": artifact.databases,
                }));
            }
        }
    }

    let mut services = Vec::new();
    let mut operations = Vec::new();
    let mut routes = Vec::new();
    let mut internal_bindings = Vec::new();
    let mut durable_executions = Vec::new();
    let mut schedules = Vec::new();

    for service in &host.bundle.host.workers {
        if !service_matches(service) {
            continue;
        }
        if want("services") {
            let clients: BTreeMap<_, _> = service
                .clients
                .iter()
                .map(|(name, client)| {
                    (
                        name.clone(),
                        json!({
                            "binding": client.binding,
                            "enqueue": client.enqueue,
                        }),
                    )
                })
                .collect();
            let mut svc = json!({
                "address": service.address,
                "module": service.module,
                "name": service.name,
                "process": service.process,
                "runtime": service.runtime,
                "active": host.service_active(&service.address),
                "stores": service.stores,
                "clients": clients,
                "publishers": service.publishers,
            });
            if let Some(dbs) = service_databases.get(service.address.as_str()) {
                svc["databases"] = json!(dbs);
            }
            if let Some(egress) = &service.egress {
                svc["egress"] = json!({
                    "allowed_hosts": egress.allowed_hosts,
                    "allow_http": egress.allow_http,
                });
            }
            services.push(svc);
        }

        if want("operations") {
            for (op_addr, op) in &service.operations {
                let mut outcomes = Map::new();
                for (outcome_name, outcome_ty) in &op.outcomes {
                    outcomes.insert(
                        outcome_name.clone(),
                        json!({
                            "type": outcome_ty,
                            "schema": values::describe_type(&host.bundle.types, outcome_ty),
                        }),
                    );
                }
                operations.push(json!({
                    "address": op_addr,
                    "service": service.address,
                    "module": service.module,
                    "runtime": service.runtime,
                    "input_type": op.input,
                    "input_schema": values::describe_type(&host.bundle.types, &op.input),
                    "outcomes": outcomes,
                    "audit": op.audit,
                }));
            }
        }

        for binding in &service.bindings {
            if let Some(route) = &binding.http {
                if want("routes") {
                    let mut item = json!({
                        "binding": binding.address,
                        "operation": binding.operation,
                        "service": service.address,
                        "module": service.module,
                        "method": route.method,
                        "path": route.path,
                        "access": route.access,
                        "delivery": binding.delivery,
                        "visibility": binding.visibility,
                    });
                    if !binding.policy.auth_scheme.is_empty() {
                        item["auth_scheme"] = json!(binding.policy.auth_scheme);
                    }
                    if !route.tenant_param.is_empty() {
                        item["tenant_param"] = json!(route.tenant_param);
                    }
                    if let Some(limit) = &binding.policy.rate_limit {
                        item["rate_limit"] = json!({
                            "limit": limit.effective_limit(),
                            "window_seconds": limit.effective_window_seconds(),
                            "burst": limit.burst,
                            "key": limit.key,
                        });
                    }
                    routes.push(item);
                }
            } else if !binding.mcp && want("bindings") {
                internal_bindings.push(json!({
                    "binding": binding.address,
                    "operation": binding.operation,
                    "service": service.address,
                    "module": service.module,
                    "visibility": binding.visibility,
                    "delivery": binding.delivery,
                    "execution": binding.execution,
                }));
            }
        }

        if want("durable") {
            for durable in service.durable.values() {
                let reg = &durable.registration;
                durable_executions.push(json!({
                    "address": reg.address,
                    "external_name": reg.external_name,
                    "operation": durable.operation,
                    "service": service.address,
                    "module": service.module,
                    "process": durable.target_process(service),
                    "max_attempts": reg.max_attempts,
                    "max_concurrency": reg.max_concurrency,
                    "per_key_concurrency": reg.per_key_concurrency,
                    "fairness": reg.fairness,
                    "dedupe_keys": durable.dedupe.iter().map(|k| &k.name).collect::<Vec<_>>(),
                    "concurrency_keys": durable.concurrency.iter().map(|k| &k.name).collect::<Vec<_>>(),
                    "on_failure": durable.on_failure_address(),
                }));
            }
        }

        if want("schedules") {
            for schedule in &service.schedules {
                schedules.push(json!({
                    "address": schedule.address,
                    "operation": schedule.operation,
                    "execution": schedule.execution,
                    "service": service.address,
                    "module": service.module,
                    "every_ns": schedule.every,
                    "overlap": schedule.overlap,
                    "input": schedule.input,
                }));
            }
        }
    }

    let mut out = Map::new();
    out.insert(
        "app".into(),
        json!({
            "name": host.bundle.host.name,
            "app_id": host.telemetry.app_id(),
            "contract_revision": host.bundle.contract_revision,
            "role": host.role.as_str(),
            "generation": generation_summary(host.generation().as_deref()),
        }),
    );

    if want("services") {
        out.insert("services".into(), Value::Array(services));
    }
    if want("operations") {
        out.insert("operations".into(), Value::Array(operations));
    }
    if want("routes") {
        out.insert("routes".into(), Value::Array(routes));
    }
    if want("bindings") {
        out.insert("internal_bindings".into(), Value::Array(internal_bindings));
    }
    if want("durable") {
        out.insert(
            "durable_executions".into(),
            Value::Array(durable_executions),
        );
    }
    if want("schedules") {
        out.insert("schedules".into(), Value::Array(schedules));
    }
    if want("events") {
        let events: Vec<Value> = host
            .bundle
            .host
            .events
            .iter()
            .filter(|event| {
                module.is_none_or(|m| event.address.starts_with(&format!("{m}/")))
            })
            .map(|event| {
                json!({
                    "address": event.address,
                    "payload_type": event.payload_type,
                    "payload_schema": values::describe_type(&host.bundle.types, &event.payload_type),
                    "subscriptions": event.subscriptions.iter().map(|sub| json!({
                        "address": sub.address,
                        "service": sub.service,
                        "operation": sub.operation,
                        "execution": sub.execution,
                    })).collect::<Vec<_>>(),
                })
            })
            .collect();
        out.insert("events".into(), Value::Array(events));
    }
    if want("databases") {
        out.insert("databases".into(), Value::Array(declared_databases));
    }
    if want("types") {
        let mut types = Map::new();
        for (name, shape) in &host.bundle.types {
            if module.is_some_and(|m| {
                !name.starts_with(&format!("{m}/")) && !name.starts_with(&format!("{m}."))
            }) {
                continue;
            }
            types.insert(name.clone(), values::describe_shape(shape));
        }
        out.insert("types".into(), Value::Object(types));
    }

    Value::Object(out)
}

fn generation_summary(generation: Option<&Generation>) -> Value {
    match generation {
        Some(generation) => json!({
            "number": generation.number,
            "contract_revision": generation.identity.contract_revision,
            "implementation_revision": generation.identity.implementation_revision,
            "build_input_digest": generation.identity.build_input_digest,
        }),
        None => Value::Null,
    }
}

// ============================================================================
// Live PostgreSQL schema introspection (`scenery_db_schema`)
// ============================================================================

async fn introspect_db_schema(
    host: &Host,
    schema_filter: Option<&str>,
    table_filter: Option<&str>,
    include_internal: bool,
    test_branch: Option<&str>,
) -> Result<Value> {
    let declared_databases: Vec<Value> = host
        .bundle
        .programs
        .iter()
        .filter(|artifact| !artifact.databases.is_empty())
        .map(|artifact| {
            json!({
                "service": artifact.service,
                "process": artifact.process,
                "databases": artifact.databases,
            })
        })
        .collect();

    let include_scenery = include_internal || schema_filter == Some("scenery");

    if let Some(branch_id) = test_branch.map(str::trim).filter(|s| !s.is_empty()) {
        let branch_url = host
            .test_branches
            .resolve_url(branch_id)
            .ok_or_else(|| anyhow::anyhow!("unknown test branch {branch_id:?}"))?;
        let (client, conn) = tokio::time::timeout(
            DB_SCHEMA_QUERY_TIMEOUT,
            tokio_postgres::connect(&branch_url, NoTls),
        )
        .await
        .map_err(|_| anyhow::anyhow!("timed out connecting to test branch database"))??;
        let driver = tokio::spawn(async move {
            let _ = conn.await;
        });
        let result = query_postgres_schema(
            &client,
            schema_filter,
            table_filter,
            include_scenery,
            declared_databases,
            Some(branch_id),
        )
        .await;
        driver.abort();
        return result;
    }

    let configured =
        crate::plan::resolve_optional_app_database_url_from(|key| std::env::var(key).ok())?
            .is_some();
    if !configured {
        return Ok(json!({
            "configured": false,
            "declared_databases": declared_databases,
            "schemas": [],
            "tables": [],
            "enums": [],
        }));
    }

    let mut session = host.sessions.acquire().await?;
    session.hold_session_state();
    let result = tokio::time::timeout(
        DB_SCHEMA_QUERY_TIMEOUT,
        query_postgres_schema(
            &session,
            schema_filter,
            table_filter,
            include_scenery,
            declared_databases,
            None,
        ),
    )
    .await;
    match result {
        Ok(Ok(value)) => {
            session.mark_reusable();
            Ok(value)
        }
        Ok(Err(error)) => {
            session.discard();
            Err(error)
        }
        Err(_) => {
            session.discard();
            anyhow::bail!("timed out introspecting PostgreSQL schema")
        }
    }
}

pub(crate) async fn query_postgres_schema(
    client: &Client,
    schema_filter: Option<&str>,
    table_filter: Option<&str>,
    include_scenery: bool,
    declared_databases: Vec<Value>,
    test_branch: Option<&str>,
) -> Result<Value> {
    client
        .batch_execute("BEGIN TRANSACTION READ ONLY; SET LOCAL statement_timeout = '5000';")
        .await?;

    let outcome = async {
        let schema_rows = client
            .query(
                "SELECT nspname
                 FROM pg_namespace
                 WHERE nspname NOT LIKE 'pg_%'
                   AND nspname <> 'information_schema'
                 ORDER BY nspname",
                &[],
            )
            .await?;
        let schemas: Vec<String> = schema_rows
            .iter()
            .map(|row| row.get::<_, String>(0))
            .filter(|name| include_scenery || name != "scenery")
            .collect();

        let table_rows = client
            .query(
                "SELECT n.nspname, c.relname, c.relkind::text,
                        GREATEST(c.reltuples::bigint, 0) AS estimated_rows
                 FROM pg_class c
                 JOIN pg_namespace n ON n.oid = c.relnamespace
                 WHERE c.relkind IN ('r', 'p', 'v', 'm')
                   AND n.nspname NOT LIKE 'pg_%'
                   AND n.nspname <> 'information_schema'
                   AND ($1::text IS NULL OR n.nspname = $1)
                   AND ($2::text IS NULL OR c.relname = $2)
                   AND ($3::bool OR n.nspname <> 'scenery')
                 ORDER BY n.nspname, c.relname",
                &[&schema_filter, &table_filter, &include_scenery],
            )
            .await?;

        let column_rows = client
            .query(
                "SELECT n.nspname, c.relname, a.attname,
                        format_type(a.atttypid, a.atttypmod) AS data_type,
                        NOT a.attnotnull AS nullable,
                        pg_get_expr(ad.adbin, ad.adrelid) AS column_default,
                        EXISTS (
                            SELECT 1 FROM pg_index i
                            WHERE i.indrelid = c.oid
                              AND i.indisprimary
                              AND a.attnum = ANY(i.indkey)
                        ) AS is_primary_key
                 FROM pg_attribute a
                 JOIN pg_class c ON c.oid = a.attrelid
                 JOIN pg_namespace n ON n.oid = c.relnamespace
                 LEFT JOIN pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum
                 WHERE a.attnum > 0
                   AND NOT a.attisdropped
                   AND c.relkind IN ('r', 'p', 'v', 'm')
                   AND n.nspname NOT LIKE 'pg_%'
                   AND n.nspname <> 'information_schema'
                   AND ($1::text IS NULL OR n.nspname = $1)
                   AND ($2::text IS NULL OR c.relname = $2)
                   AND ($3::bool OR n.nspname <> 'scenery')
                 ORDER BY n.nspname, c.relname, a.attnum",
                &[&schema_filter, &table_filter, &include_scenery],
            )
            .await?;

        let index_rows = client
            .query(
                "SELECT n.nspname, t.relname, i.relname, ix.indisunique, ix.indisprimary,
                        pg_get_indexdef(ix.indexrelid) AS definition
                 FROM pg_index ix
                 JOIN pg_class t ON t.oid = ix.indrelid
                 JOIN pg_class i ON i.oid = ix.indexrelid
                 JOIN pg_namespace n ON n.oid = t.relnamespace
                 WHERE t.relkind IN ('r', 'p', 'm')
                   AND n.nspname NOT LIKE 'pg_%'
                   AND n.nspname <> 'information_schema'
                   AND ($1::text IS NULL OR n.nspname = $1)
                   AND ($2::text IS NULL OR t.relname = $2)
                   AND ($3::bool OR n.nspname <> 'scenery')
                 ORDER BY n.nspname, t.relname, i.relname",
                &[&schema_filter, &table_filter, &include_scenery],
            )
            .await?;

        let fk_rows = client
            .query(
                "SELECT n.nspname, c.relname, con.conname,
                        ARRAY(
                            SELECT a.attname
                            FROM unnest(con.conkey) WITH ORDINALITY AS k(attnum, ord)
                            JOIN pg_attribute a ON a.attrelid = con.conrelid AND a.attnum = k.attnum
                            ORDER BY k.ord
                        ) AS columns,
                        fn.nspname AS ref_schema,
                        fc.relname AS ref_table,
                        ARRAY(
                            SELECT a.attname
                            FROM unnest(con.confkey) WITH ORDINALITY AS k(attnum, ord)
                            JOIN pg_attribute a ON a.attrelid = con.confrelid AND a.attnum = k.attnum
                            ORDER BY k.ord
                        ) AS ref_columns,
                        con.confdeltype::text AS on_delete,
                        con.confupdtype::text AS on_update
                 FROM pg_constraint con
                 JOIN pg_class c ON c.oid = con.conrelid
                 JOIN pg_namespace n ON n.oid = c.relnamespace
                 JOIN pg_class fc ON fc.oid = con.confrelid
                 JOIN pg_namespace fn ON fn.oid = fc.relnamespace
                 WHERE con.contype = 'f'
                   AND n.nspname NOT LIKE 'pg_%'
                   AND n.nspname <> 'information_schema'
                   AND ($1::text IS NULL OR n.nspname = $1)
                   AND ($2::text IS NULL OR c.relname = $2)
                   AND ($3::bool OR n.nspname <> 'scenery')
                 ORDER BY n.nspname, c.relname, con.conname",
                &[&schema_filter, &table_filter, &include_scenery],
            )
            .await?;

        let enum_rows = client
            .query(
                "SELECT n.nspname, t.typname,
                        ARRAY(
                            SELECT e.enumlabel
                            FROM pg_enum e
                            WHERE e.enumtypid = t.oid
                            ORDER BY e.enumsortorder
                        ) AS labels
                 FROM pg_type t
                 JOIN pg_namespace n ON n.oid = t.typnamespace
                 WHERE t.typtype = 'e'
                   AND n.nspname NOT LIKE 'pg_%'
                   AND n.nspname <> 'information_schema'
                   AND ($1::text IS NULL OR n.nspname = $1)
                   AND ($2::bool OR n.nspname <> 'scenery')
                 ORDER BY n.nspname, t.typname",
                &[&schema_filter, &include_scenery],
            )
            .await?;

        let mut columns_by_table: HashMap<(String, String), Vec<Value>> = HashMap::new();
        for row in column_rows {
            let schema: String = row.get(0);
            let table: String = row.get(1);
            let mut col = json!({
                "name": row.get::<_, String>(2),
                "type": row.get::<_, String>(3),
                "nullable": row.get::<_, bool>(4),
                "primary_key": row.get::<_, bool>(6),
            });
            if let Some(default) = row.get::<_, Option<String>>(5) {
                col["default"] = json!(default);
            }
            columns_by_table.entry((schema, table)).or_default().push(col);
        }

        let mut indexes_by_table: HashMap<(String, String), Vec<Value>> = HashMap::new();
        for row in index_rows {
            let schema: String = row.get(0);
            let table: String = row.get(1);
            indexes_by_table.entry((schema, table)).or_default().push(json!({
                "name": row.get::<_, String>(2),
                "unique": row.get::<_, bool>(3),
                "primary": row.get::<_, bool>(4),
                "definition": row.get::<_, String>(5),
            }));
        }

        let mut fks_by_table: HashMap<(String, String), Vec<Value>> = HashMap::new();
        for row in fk_rows {
            let schema: String = row.get(0);
            let table: String = row.get(1);
            fks_by_table.entry((schema, table)).or_default().push(json!({
                "name": row.get::<_, String>(2),
                "columns": row.get::<_, Vec<String>>(3),
                "references_schema": row.get::<_, String>(4),
                "references_table": row.get::<_, String>(5),
                "references_columns": row.get::<_, Vec<String>>(6),
                "on_delete": fk_action_name(&row.get::<_, String>(7)),
                "on_update": fk_action_name(&row.get::<_, String>(8)),
            }));
        }

        let tables: Vec<Value> = table_rows
            .into_iter()
            .map(|row| {
                let schema: String = row.get(0);
                let name: String = row.get(1);
                let kind_code: String = row.get(2);
                let estimated_rows: i64 = row.get(3);
                let key = (schema.clone(), name.clone());
                json!({
                    "schema": schema,
                    "name": name,
                    "kind": match kind_code.as_str() {
                        "v" => "view",
                        "m" => "materialized_view",
                        "p" => "partitioned_table",
                        _ => "table",
                    },
                    "estimated_rows": estimated_rows,
                    "columns": columns_by_table.remove(&key).unwrap_or_default(),
                    "indexes": indexes_by_table.remove(&key).unwrap_or_default(),
                    "foreign_keys": fks_by_table.remove(&key).unwrap_or_default(),
                })
            })
            .collect();

        let enums: Vec<Value> = enum_rows
            .into_iter()
            .map(|row| {
                json!({
                    "schema": row.get::<_, String>(0),
                    "name": row.get::<_, String>(1),
                    "values": row.get::<_, Vec<String>>(2),
                })
            })
            .collect();

        let mut response = json!({
            "configured": true,
            "declared_databases": declared_databases,
            "schemas": schemas,
            "tables": tables,
            "enums": enums,
        });
        if let Some(branch) = test_branch {
            response["test_branch"] = json!(branch);
        }
        Ok::<Value, anyhow::Error>(response)
    }
    .await;

    let _ = client.batch_execute("ROLLBACK").await;
    outcome
}

fn fk_action_name(code: &str) -> &'static str {
    match code {
        "a" => "NO ACTION",
        "r" => "RESTRICT",
        "c" => "CASCADE",
        "n" => "SET NULL",
        "d" => "SET DEFAULT",
        _ => "UNKNOWN",
    }
}

// ============================================================================
// Operation / Route / Durable invocation with trace tree (`scenery_call`)
// ============================================================================

enum ResolvedTarget {
    Http {
        method: Method,
        path: String,
        binding: Option<String>,
    },
    Binding {
        address: String,
        allow_all: bool,
    },
    Durable {
        target: String,
        is_schedule: bool,
    },
}

struct ExecutedCall {
    status: u16,
    ok: bool,
    headers: HeaderMap,
    body_json: Option<Value>,
    body_text: Option<String>,
    body_base64: Option<String>,
    outcome: Option<Value>,
    duration_ms: u128,
    generation: u64,
    worker_pid: Option<u32>,
    trace_id: String,
    report_token: Option<String>,
    problem_code: Option<String>,
}

async fn execute_call_tool(
    host: &Arc<Host>,
    target: &str,
    args: &Value,
) -> Result<Value, ToolDispatchError> {
    let wait_for_source = args
        .get("wait_for_source")
        .and_then(Value::as_bool)
        .unwrap_or(true);
    let wait_timeout_ms = args
        .get("wait_timeout_ms")
        .and_then(Value::as_u64)
        .unwrap_or(DEFAULT_WAIT_TIMEOUT_MS)
        .min(120_000);
    let include_telemetry = args
        .get("include_telemetry")
        .and_then(Value::as_bool)
        .unwrap_or(true);
    let as_user = args
        .get("as_user")
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|s| !s.is_empty());
    let tenant_id = args
        .get("tenant_id")
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|s| !s.is_empty());
    let test_branch = args
        .get("test_branch")
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|s| !s.is_empty());

    if wait_for_source && let Some(status) = host.dev_status() {
        let source = status
            .inspect(wait_timeout_ms, host.generation_receiver())
            .await
            .map_err(|err| {
                ToolDispatchError::Execution(json!({ "ok": false, "error": err.to_string() }))
            })?;
        if !source["ok"].as_bool().unwrap_or(false) {
            return Ok(json!({
                "ok": false,
                "target": target,
                "source_wait": source,
            }));
        }
    }

    let Some(generation) = host.generation() else {
        return Err(ToolDispatchError::Execution(json!({
            "ok": false,
            "target": target,
            "error": "host has no published generation yet",
        })));
    };

    let resolved = resolve_call_target(host, target, as_user.is_some() || tenant_id.is_some())
        .map_err(ToolDispatchError::InvalidParams)?;

    let mut headers = HeaderMap::new();
    if let Some(extra) = args.get("headers").and_then(Value::as_object) {
        for (name, value) in extra {
            let Some(val) = value.as_str() else {
                continue;
            };
            if let (Ok(hname), Ok(hval)) = (
                HeaderName::from_bytes(name.as_bytes()),
                HeaderValue::from_str(val),
            ) {
                headers.append(hname, hval);
            }
        }
    }
    if let Some(branch) = test_branch {
        header(&mut headers, "x-scenery-test-branch", branch);
    }
    if as_user.is_some() || tenant_id.is_some() {
        let bearer = mint_dev_bearer(host, &generation, as_user, tenant_id)
            .await
            .map_err(|err| {
                ToolDispatchError::Execution(json!({
                    "ok": false,
                    "target": target,
                    "error": err,
                }))
            })?;
        header(&mut headers, "authorization", &bearer);
    }

    let input = args.get("input").cloned();
    let (executed, dispatch_mode, binding_addr, expected_root_span) = match resolved {
        ResolvedTarget::Http {
            method,
            path,
            binding,
        } => {
            let body = input
                .map(|val| Bytes::from(values::encode(&val)))
                .unwrap_or_default();
            if !body.is_empty() && !headers.contains_key("content-type") {
                header(&mut headers, "content-type", "application/json");
            }
            let exec = invoke_http(host, &generation, method, &path, headers, body)
                .await
                .map_err(|fault| {
                    ToolDispatchError::Execution(json!({
                        "ok": false,
                        "target": target,
                        "problem": fault.envelope(),
                    }))
                })?;
            (exec, "http", binding, "REQUEST")
        }
        ResolvedTarget::Binding { address, allow_all } => {
            let payload = input.unwrap_or_else(|| json!({}));
            let exec = invoke_binding(host, &generation, &headers, &address, payload, allow_all)
                .await
                .map_err(|fault| {
                    ToolDispatchError::Execution(json!({
                        "ok": false,
                        "target": target,
                        "problem": fault.envelope(),
                    }))
                })?;
            (exec, "binding", Some(address), "REQUEST")
        }
        ResolvedTarget::Durable {
            target: durable_target,
            is_schedule,
        } => {
            let exec = invoke_durable(host, &headers, &durable_target, input, false)
                .await
                .map_err(|fault| {
                    ToolDispatchError::Execution(json!({
                        "ok": false,
                        "target": target,
                        "problem": fault.envelope(),
                    }))
                })?;
            let root_type = if is_schedule { "SCHEDULE" } else { "DURABLE" };
            (exec, "durable", Some(durable_target), root_type)
        }
    };

    let mut result =
        format_executed_call(target, dispatch_mode, binding_addr.as_deref(), &executed);
    if include_telemetry {
        attach_trace_and_failure(
            host,
            &mut result,
            &executed.trace_id,
            expected_root_span,
            executed.report_token.as_deref(),
        )
        .await;
    }
    Ok(result)
}

fn resolve_call_target(
    host: &Host,
    target: &str,
    as_principal: bool,
) -> Result<ResolvedTarget, String> {
    if let Some((service, binding)) = host.binding(target) {
        return Ok(binding_to_target(service, binding));
    }
    if let Some((method_raw, path_raw)) = target.split_once(' ') {
        let method = Method::from_bytes(method_raw.trim().to_ascii_uppercase().as_bytes())
            .map_err(|_| format!("invalid HTTP method in target {target:?}"))?;
        let path = path_raw.trim();
        if !path.starts_with('/') {
            return Err(format!("HTTP route target {target:?} must start with '/'"));
        }
        let binding = match_http_binding(host, method.as_str(), path);
        return Ok(ResolvedTarget::Http {
            method,
            path: path.to_owned(),
            binding,
        });
    }
    // Check durable executions and schedules.
    if let Some(durable) = find_durable_or_schedule(host, target) {
        return Ok(durable);
    }
    // Match operation address or short names (`module.op`, `service.op`, `service.OpMethod`).
    let mut matched_ops = Vec::new();
    for service in &host.bundle.host.workers {
        for op_addr in service.operations.keys() {
            let op_tail = op_addr.rsplit('/').next().unwrap_or(op_addr);
            if target == op_addr
                || target == format!("{}.{}", service.module, op_tail)
                || target == format!("{}.{}", service.name, op_tail)
                || target.eq_ignore_ascii_case(&format!(
                    "{}.{}",
                    service.name,
                    snake_to_pascal(op_tail)
                ))
            {
                matched_ops.push((service, op_addr.as_str()));
            }
        }
    }
    if matched_ops.len() == 1 {
        let (service, op_addr) = matched_ops[0];
        let mut candidates: Vec<(&Binding, usize)> = Vec::new();
        for binding in &service.bindings {
            if binding.operation != op_addr || binding.mcp {
                continue;
            }
            let rank = if let Some(route) = &binding.http {
                let auth_mismatch = usize::from((route.access == "auth") != as_principal);
                let has_param = usize::from(route.path.contains('{'));
                auth_mismatch * 2 + has_param
            } else {
                4
            };
            candidates.push((binding, rank));
        }
        candidates.sort_by_key(|(binding, rank)| {
            (
                *rank,
                binding.http.as_ref().map_or(usize::MAX, |r| r.path.len()),
            )
        });
        if let Some((binding, _)) = candidates.first() {
            return Ok(binding_to_target(service, binding));
        }
        return Err(format!(
            "operation {op_addr:?} has no HTTP or internal binding"
        ));
    }
    if matched_ops.len() > 1 {
        return Err(format!(
            "target {target:?} matches multiple operations; use the full operation or binding address"
        ));
    }
    Err(format!(
        "target {target:?} did not match any HTTP route, binding, operation, or durable execution"
    ))
}

fn binding_to_target(_service: &Service, binding: &Binding) -> ResolvedTarget {
    if let Some(route) = &binding.http
        && !route.path.contains('{')
        && let Ok(method) = Method::from_bytes(route.method.as_bytes())
    {
        return ResolvedTarget::Http {
            method,
            path: route.path.clone(),
            binding: Some(binding.address.clone()),
        };
    }
    ResolvedTarget::Binding {
        address: binding.address.clone(),
        allow_all: binding.http.is_some(),
    }
}

fn find_durable_or_schedule(host: &Host, target: &str) -> Option<ResolvedTarget> {
    let mut matches = Vec::new();
    for service in &host.bundle.host.workers {
        for plan in service.durable.values() {
            let reg = &plan.registration;
            let reg_tail = reg.address.rsplit('/').next().unwrap_or(&reg.address);
            let op_tail = plan.operation.rsplit('/').next().unwrap_or(&plan.operation);
            if target == reg.address
                || target == reg.external_name
                || target == format!("{}.{}", service.module, reg_tail)
                || target == format!("{}.{}", service.module, op_tail)
            {
                matches.push((reg.address.clone(), false));
            }
        }
        for schedule in &service.schedules {
            let sched_tail = schedule
                .address
                .rsplit('/')
                .next()
                .unwrap_or(&schedule.address);
            if target == schedule.address
                || target == sched_tail
                || target == format!("{}.{}", service.module, sched_tail)
            {
                matches.push((schedule.address.clone(), true));
            }
        }
    }
    if matches.len() == 1 {
        let (addr, is_schedule) = matches.pop().unwrap();
        Some(ResolvedTarget::Durable {
            target: addr,
            is_schedule,
        })
    } else {
        None
    }
}

fn match_http_binding(host: &Host, method: &str, path_and_query: &str) -> Option<String> {
    let path = path_and_query.split('?').next().unwrap_or(path_and_query);
    for service in &host.bundle.host.workers {
        for binding in &service.bindings {
            if let Some(route) = &binding.http
                && route.method.eq_ignore_ascii_case(method)
                && route_pattern_matches(&route.path, path)
            {
                return Some(binding.address.clone());
            }
        }
    }
    None
}

fn route_pattern_matches(pattern: &str, path: &str) -> bool {
    let want: Vec<&str> = pattern.split('/').collect();
    let actual: Vec<&str> = path.split('/').collect();
    for (index, part) in want.iter().enumerate() {
        if index >= actual.len() {
            return false;
        }
        if part.starts_with('*') || part.ends_with("...}") {
            return true;
        }
        let is_param = part.starts_with('{') && part.ends_with('}');
        if *part != actual[index] && (!is_param || actual[index].is_empty()) {
            return false;
        }
    }
    want.len() == actual.len()
}

fn snake_to_pascal(name: &str) -> String {
    name.split(['_', '-'])
        .filter(|part| !part.is_empty())
        .flat_map(|part| {
            let mut chars = part.chars();
            chars
                .next()
                .into_iter()
                .flat_map(char::to_uppercase)
                .chain(chars)
        })
        .collect()
}

// ============================================================================
// Failure replay (`scenery_replay`)
// ============================================================================

async fn execute_replay_tool(host: &Arc<Host>, args: &Value) -> Result<Value, ToolDispatchError> {
    let wait_for_source = args
        .get("wait_for_source")
        .and_then(Value::as_bool)
        .unwrap_or(true);
    let wait_timeout_ms = args
        .get("wait_timeout_ms")
        .and_then(Value::as_u64)
        .unwrap_or(DEFAULT_WAIT_TIMEOUT_MS)
        .min(120_000);
    let test_branch = args
        .get("test_branch")
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|s| !s.is_empty());

    let report = if let Some(token) = args
        .get("report_token")
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        host.telemetry
            .read_failure_report(token)
            .map_err(|err| ToolDispatchError::InvalidParams(err.to_string()))?
            .ok_or_else(|| {
                ToolDispatchError::Execution(json!({
                    "ok": false,
                    "error": format!("failure report {token} not found"),
                }))
            })?
    } else {
        host.telemetry
            .list_failure_reports(50)
            .into_iter()
            .find(|record| {
                record["origin"].as_str() == Some("runtime")
                    && record["invocation"].is_object()
                    && !record["invocation"]["input_truncated"]
                        .as_bool()
                        .unwrap_or(false)
            })
            .ok_or_else(|| {
                ToolDispatchError::Execution(json!({
                    "ok": false,
                    "error": "no replayable runtime failure report found",
                }))
            })?
    };

    let report_token = report["report_token"]
        .as_str()
        .unwrap_or_default()
        .to_owned();
    let original_cause = report["cause"].as_str().unwrap_or_default().to_owned();
    if report["origin"].as_str() != Some("runtime") || !report["invocation"].is_object() {
        return Err(ToolDispatchError::Execution(json!({
            "ok": false,
            "report_token": report_token,
            "error": format!("report {report_token} does not contain a replayable runtime invocation"),
        })));
    }
    let invocation: ReplayInvocation = serde_json::from_value(report["invocation"].clone())
        .map_err(|err| {
            ToolDispatchError::Execution(json!({
                "ok": false,
                "report_token": report_token,
                "error": format!("invalid replay invocation metadata: {err}"),
            }))
        })?;
    if invocation.input_truncated && args.get("override_input").is_none() {
        return Err(ToolDispatchError::Execution(json!({
            "ok": false,
            "report_token": report_token,
            "error": format!("report {report_token} omitted its input because it exceeded the 256 KiB replay bound; pass override_input to replay"),
        })));
    }

    if wait_for_source && let Some(status) = host.dev_status() {
        let source = status
            .inspect(wait_timeout_ms, host.generation_receiver())
            .await
            .map_err(|err| {
                ToolDispatchError::Execution(json!({ "ok": false, "error": err.to_string() }))
            })?;
        if !source["ok"].as_bool().unwrap_or(false) {
            return Ok(json!({
                "ok": false,
                "status": "changed_error",
                "report_token": report_token,
                "original_cause": original_cause,
                "invocation": invocation,
                "source_wait": source,
            }));
        }
    }

    let Some(generation) = host.generation() else {
        return Err(ToolDispatchError::Execution(json!({
            "ok": false,
            "report_token": report_token,
            "error": "host has no published generation yet",
        })));
    };

    let mut headers = HeaderMap::new();
    for (name, vals) in &invocation.headers {
        let lower = name.to_ascii_lowercase();
        if matches!(
            lower.as_str(),
            "accept-encoding"
                | "content-encoding"
                | "content-length"
                | "transfer-encoding"
                | "connection"
        ) || lower.starts_with("x-forwarded-")
        {
            continue;
        }
        if let Ok(hname) = HeaderName::from_bytes(name.as_bytes()) {
            for val in vals {
                if let Ok(hval) = HeaderValue::from_str(val) {
                    headers.append(hname.clone(), hval);
                }
            }
        }
    }
    if let Some(branch) = test_branch {
        header(&mut headers, "x-scenery-test-branch", branch);
    }

    let principal = invocation
        .principal
        .as_deref()
        .filter(|p| !p.is_empty() && !p.starts_with("workload:"));
    let tenant = invocation.tenant_id.as_deref().filter(|t| !t.is_empty());
    if principal.is_some() || tenant.is_some() {
        let bearer = mint_dev_bearer(host, &generation, principal, tenant)
            .await
            .map_err(|err| {
                ToolDispatchError::Execution(json!({
                    "ok": false,
                    "report_token": report_token,
                    "error": err,
                }))
            })?;
        header(&mut headers, "authorization", &bearer);
    }

    let override_input = args.get("override_input").cloned();
    let is_http = invocation.http_method.is_some() && invocation.http_path.is_some();
    let is_durable = !is_http && invocation.binding.is_none();

    let (executed, expected_root_span) = if is_http {
        let method = Method::from_bytes(
            invocation
                .http_method
                .as_deref()
                .unwrap_or("GET")
                .as_bytes(),
        )
        .map_err(|_| ToolDispatchError::InvalidParams("invalid captured HTTP method".into()))?;
        let path = invocation.http_path.as_deref().unwrap_or("/");
        let body_val = override_input.or_else(|| invocation.http_body.clone());
        let body = body_val
            .map(|val| Bytes::from(values::encode(&val)))
            .unwrap_or_default();
        if !body.is_empty() && !headers.contains_key("content-type") {
            header(&mut headers, "content-type", "application/json");
        }
        let exec = invoke_http(host, &generation, method, path, headers, body)
            .await
            .map_err(|fault| {
                ToolDispatchError::Execution(json!({
                    "ok": false,
                    "report_token": report_token,
                    "problem": fault.envelope(),
                }))
            })?;
        (exec, "REQUEST")
    } else if let Some(binding_addr) = invocation.binding.as_deref() {
        let payload = override_input
            .or_else(|| invocation.input.clone())
            .unwrap_or_else(|| json!({}));
        let exec = invoke_binding(host, &generation, &headers, binding_addr, payload, true)
            .await
            .map_err(|fault| {
                ToolDispatchError::Execution(json!({
                    "ok": false,
                    "report_token": report_token,
                    "problem": fault.envelope(),
                }))
            })?;
        (exec, "REQUEST")
    } else {
        let target = resolve_durable_replay_target(host, &invocation);
        let payload = override_input.or_else(|| invocation.input.clone());
        let exec = invoke_durable(host, &headers, &target, payload, true)
            .await
            .map_err(|fault| {
                ToolDispatchError::Execution(json!({
                    "ok": false,
                    "report_token": report_token,
                    "problem": fault.envelope(),
                }))
            })?;
        let root_span = if invocation.mode == "schedule" {
            "SCHEDULE"
        } else {
            "DURABLE"
        };
        (exec, root_span)
    };

    let mut result = json!({
        "report_token": report_token,
        "original_cause": original_cause,
        "invocation": invocation,
        "http_status": executed.status,
        "duration_ms": executed.duration_ms,
        "generation": executed.generation,
        "trace_id": executed.trace_id,
    });
    if let Some(pid) = executed.worker_pid {
        result["worker_pid"] = json!(pid);
    }
    if let Some(outcome) = &executed.outcome {
        result["outcome"] = outcome.clone();
    } else if let Some(body) = &executed.body_json {
        result["body"] = body.clone();
    } else if let Some(text) = &executed.body_text {
        result["body"] = json!(text);
    } else if let Some(b64) = &executed.body_base64 {
        result["body"] = json!(b64);
        result["body_encoding"] = json!("base64");
    }

    attach_trace_and_failure(
        host,
        &mut result,
        &executed.trace_id,
        expected_root_span,
        executed.report_token.as_deref(),
    )
    .await;

    let new_cause = result
        .get("failure_report")
        .and_then(|r| r["cause"].as_str())
        .map(str::trim);
    let (ok, status) = if is_durable {
        let durable_state = executed
            .body_json
            .as_ref()
            .and_then(|body| body["state"].as_str())
            .unwrap_or_default();
        if executed.status == 200 && durable_state == "succeeded" {
            (true, "fixed")
        } else if new_cause.is_some_and(|cause| cause == original_cause.trim()) {
            (false, "reproduced")
        } else {
            (false, "changed_error")
        }
    } else {
        let problem_code = executed.problem_code.as_deref().unwrap_or_default();
        let internal_failed = executed.status >= 500
            || executed.report_token.is_some()
            || problem_code == "system.internal";
        let route_not_found =
            executed.status == 404 && executed.worker_pid.is_none() && executed.trace_id.is_empty();
        let transport_or_admission = route_not_found
            || problem_code.starts_with("transport.")
            || problem_code.starts_with("admission.");
        if !internal_failed && !transport_or_admission {
            (true, "fixed")
        } else if internal_failed && new_cause.is_some_and(|cause| cause == original_cause.trim()) {
            (false, "reproduced")
        } else {
            (false, "changed_error")
        }
    };

    result["ok"] = json!(ok);
    result["status"] = json!(status);
    Ok(result)
}

fn resolve_durable_replay_target(host: &Host, inv: &ReplayInvocation) -> String {
    if let Some(target) = inv
        .target
        .as_deref()
        .map(str::trim)
        .filter(|t| !t.is_empty())
    {
        return target.to_owned();
    }
    for service in &host.bundle.host.workers {
        if inv.mode == "durable" {
            for durable in service.durable.values() {
                if durable.operation == inv.operation {
                    return durable.registration.address.clone();
                }
            }
        }
        for schedule in &service.schedules {
            if schedule.operation == inv.operation {
                return schedule.address.clone();
            }
        }
        for durable in service.durable.values() {
            if durable.operation == inv.operation {
                return durable.registration.address.clone();
            }
        }
    }
    let tail = inv.operation.rsplit('/').next().unwrap_or(&inv.operation);
    format!("{}.{}", inv.module, tail)
}

// ============================================================================
// In-process invocation helpers (HTTP ingress, binding, durable, dev auth)
// ============================================================================

async fn mint_dev_bearer(
    host: &Arc<Host>,
    generation: &Arc<Generation>,
    as_user: Option<&str>,
    tenant_id: Option<&str>,
) -> Result<String, String> {
    let mut payload = Map::new();
    if let Some(user) = as_user {
        payload.insert("user_id".into(), json!(user));
    }
    if let Some(tenant) = tenant_id {
        payload.insert("tenant_id".into(), json!(tenant));
    }
    let body_value = Value::Object(payload);
    if let Ok(crate::auth::DevBootstrap::Token(token)) = host.auth.bootstrap(&body_value) {
        return Ok(format!("Bearer {token}"));
    }
    // Fall back to the private `/users/dev-bootstrap` path (handles email-backed dev sessions).
    let mut headers = HeaderMap::new();
    header(&mut headers, "content-type", "application/json");
    let body = Bytes::from(values::encode(&body_value));
    let executed = invoke_http(
        host,
        generation,
        Method::POST,
        "/users/dev-bootstrap",
        headers,
        body,
    )
    .await
    .map_err(|fault| format!("local dev session minting failed: {}", fault.code))?;
    let token = executed
        .body_json
        .as_ref()
        .and_then(|value| value["token"].as_str())
        .filter(|value| !value.is_empty())
        .ok_or_else(|| {
            format!(
                "local development session minting failed (HTTP {})",
                executed.status
            )
        })?;
    Ok(format!("Bearer {token}"))
}

async fn invoke_http(
    host: &Arc<Host>,
    generation: &Arc<Generation>,
    method: Method,
    path: &str,
    headers: HeaderMap,
    body: Bytes,
) -> Result<ExecutedCall, Fault> {
    let started = Instant::now();
    let mut builder = Request::builder().method(method).uri(path);
    for (name, value) in &headers {
        builder = builder.header(name, value);
    }
    if !headers.contains_key("host") {
        builder = builder.header("host", "127.0.0.1");
    }
    let request = builder
        .body(Full::new(body))
        .map_err(|_| Fault::invalid())?;
    let reply = dispatch_ingress(host, generation.clone(), request).await?;
    collect_reply(reply, started.elapsed(), true, generation.number).await
}

async fn invoke_binding(
    host: &Arc<Host>,
    generation: &Arc<Generation>,
    headers: &HeaderMap,
    address: &str,
    input: Value,
    allow_all: bool,
) -> Result<ExecutedCall, Fault> {
    let started = Instant::now();
    let reply = gateway::dev_binding_value(
        host,
        generation.clone(),
        headers,
        "/__scenery/process/v1/dev-mcp",
        address,
        input,
        allow_all,
    )
    .await;
    collect_reply(reply, started.elapsed(), false, generation.number).await
}

async fn invoke_durable(
    host: &Arc<Host>,
    headers: &HeaderMap,
    target: &str,
    input: Option<Value>,
    replay: bool,
) -> Result<ExecutedCall, Fault> {
    let started = Instant::now();
    let generation_num = host.generation().map_or(0, |g| g.number);
    let command = DevRequest {
        target: target.to_owned(),
        input,
        wait: true,
        replay,
        timeout_ns: DEFAULT_DURABLE_TIMEOUT_NS,
    };
    let reply = host.engine.dev_run_command(host, headers, command).await;
    collect_reply(reply, started.elapsed(), true, generation_num).await
}

/// Runs a synthetic HTTP/1.1 request through `gateway::ingress(..., private = true)`
/// over an in-memory `tokio::io::duplex` pipe so dev MCP calls exercise the exact
/// ingress pipeline without opening sockets or duplicating codec logic.
async fn dispatch_ingress(
    host: &Arc<Host>,
    generation: Arc<Generation>,
    request: Request<Full<Bytes>>,
) -> Result<Reply, Fault> {
    let (client_io, server_io) = tokio::io::duplex(256 * 1024);
    let host_srv = host.clone();
    let gen_srv = generation.clone();
    let server = tokio::spawn(async move {
        let service = service_fn(move |req: Request<Incoming>| {
            let host = host_srv.clone();
            let generation = gen_srv.clone();
            async move { Ok::<_, Infallible>(gateway::ingress(&host, generation, req, true).await) }
        });
        let _ = hyper::server::conn::http1::Builder::new()
            .serve_connection(TokioIo::new(server_io), service)
            .await;
    });
    let (mut sender, conn) = hyper::client::conn::http1::handshake(TokioIo::new(client_io))
        .await
        .map_err(Fault::internal)?;
    tokio::spawn(async move {
        let _ = conn.await;
    });
    let response = sender
        .send_request(request)
        .await
        .map_err(Fault::internal)?;
    let (parts, body) = response.into_parts();
    let bytes = transport::read(body, MAX_CALL_RESPONSE_BYTES)
        .await
        .map_err(|_| Fault::new(502, "response_too_large", "response exceeds 8 MiB"))?;
    drop(sender);
    let _ = server.await;
    Ok(Response::from_parts(parts, host::body(bytes)))
}

async fn collect_reply(
    reply: Reply,
    elapsed: Duration,
    is_http: bool,
    fallback_generation: u64,
) -> Result<ExecutedCall, Fault> {
    let (parts, body) = reply.into_parts();
    let bytes = body.collect().await.map_err(Fault::internal)?.to_bytes();
    if bytes.len() > MAX_CALL_RESPONSE_BYTES {
        return Err(Fault::new(
            502,
            "response_too_large",
            "response exceeds 8 MiB",
        ));
    }
    let status = parts.status.as_u16();
    let mut ok = (200..300).contains(&status);
    let mut trace_id = parts
        .headers
        .get("x-trace-id")
        .and_then(|v| v.to_str().ok())
        .unwrap_or_default()
        .to_owned();
    let generation = parts
        .headers
        .get("x-app-generation")
        .and_then(|v| v.to_str().ok())
        .and_then(|v| v.parse::<u64>().ok())
        .unwrap_or(fallback_generation);
    let worker_pid = parts
        .headers
        .get("x-app-worker-pid")
        .and_then(|v| v.to_str().ok())
        .and_then(|v| v.parse::<u32>().ok());
    let mut report_token = parts
        .headers
        .get("x-report-token")
        .and_then(|v| v.to_str().ok())
        .filter(|v| !v.is_empty())
        .map(str::to_owned);
    let mut problem_code = None;
    let mut body_json = None;
    let mut body_text = None;
    let mut body_base64 = None;
    let mut outcome = None;

    if !bytes.is_empty() {
        if let Ok(parsed) = serde_json::from_slice::<Value>(&bytes) {
            if trace_id.is_empty()
                && let Some(id) = parsed.get("trace_id").and_then(Value::as_str)
            {
                trace_id = id.to_owned();
            }
            if report_token.is_none()
                && let Some(token) = parsed
                    .get("report_token")
                    .and_then(Value::as_str)
                    .filter(|s| !s.is_empty())
            {
                report_token = Some(token.to_owned());
            }
            if let Some(code) = parsed.get("code").and_then(Value::as_str) {
                problem_code = Some(code.to_owned());
            }
            if !is_http && ok {
                if parsed.get("kind").and_then(Value::as_str) == Some("error") {
                    ok = false;
                }
                outcome = Some(parsed);
            } else {
                body_json = Some(parsed);
            }
        } else if parts
            .headers
            .get("content-type")
            .and_then(|v| v.to_str().ok())
            .is_some_and(|ct| ct.starts_with("text/"))
        {
            body_text = Some(String::from_utf8_lossy(&bytes).into_owned());
        } else {
            body_base64 = Some(STANDARD.encode(&bytes));
        }
    }

    Ok(ExecutedCall {
        status,
        ok,
        headers: parts.headers,
        body_json,
        body_text,
        body_base64,
        outcome,
        duration_ms: elapsed.as_millis(),
        generation,
        worker_pid,
        trace_id,
        report_token,
        problem_code,
    })
}

fn format_executed_call(
    target: &str,
    dispatch_mode: &str,
    binding: Option<&str>,
    executed: &ExecutedCall,
) -> Value {
    let mut headers = Map::new();
    for (name, value) in &executed.headers {
        if let Ok(text) = value.to_str() {
            headers.insert(name.as_str().to_owned(), json!(text));
        }
    }
    let mut out = json!({
        "ok": executed.ok,
        "target": target,
        "dispatch_mode": dispatch_mode,
        "http_status": executed.status,
        "duration_ms": executed.duration_ms,
        "generation": executed.generation,
        "host_pid": std::process::id(),
        "trace_id": executed.trace_id,
        "headers": headers,
    });
    if let Some(binding) = binding {
        out["binding"] = json!(binding);
    }
    if let Some(pid) = executed.worker_pid {
        out["worker_pid"] = json!(pid);
    }
    if let Some(outcome) = &executed.outcome {
        out["outcome"] = outcome.clone();
    } else if let Some(body) = &executed.body_json {
        out["body"] = body.clone();
    } else if let Some(text) = &executed.body_text {
        out["body"] = json!(text);
    } else if let Some(b64) = &executed.body_base64 {
        out["body"] = json!(b64);
        out["body_encoding"] = json!("base64");
    }
    if let Some(token) = &executed.report_token {
        out["report_token"] = json!(token);
    }
    out
}

// ============================================================================
// OTel + SQL Trace Tree construction & telemetry settle (`scenery_trace`)
// ============================================================================

async fn attach_trace_and_failure(
    host: &Host,
    out: &mut Value,
    trace_id: &str,
    expected_root_span: &str,
    report_token: Option<&str>,
) {
    let snapshot = if !trace_id.is_empty() {
        wait_for_trace_settle(host, trace_id, expected_root_span).await
    } else {
        json!({"logs": [], "spans": [], "metrics": []})
    };
    let trace_view = build_trace_view(&snapshot, trace_id);
    out["trace"] = trace_view["trace"].clone();
    out["sql_summary"] = trace_view["sql_summary"].clone();
    out["logs"] = trace_view["logs"].clone();
    if !trace_view["metrics"].as_array().is_none_or(Vec::is_empty) {
        out["metrics"] = trace_view["metrics"].clone();
    }
    if let Some(token) = report_token
        && let Ok(Some(report)) = host.telemetry.read_failure_report(token)
    {
        out["failure_report"] = enrich_failure_report(report);
    }
}

/// Waits briefly for async worker reports (such as DB query spans arriving over
/// loopback `serve_reports`) to settle for `trace_id`, returning immediately
/// once the root span is present and no new telemetry records arrive during a
/// short quiet window.
async fn wait_for_trace_settle(host: &Host, trace_id: &str, expected_root_span: &str) -> Value {
    let deadline = Instant::now() + Duration::from_millis(1200);
    let mut last_seq = host.telemetry.report_sequence();
    let mut settled_since: Option<Instant> = None;
    loop {
        let snapshot = host.telemetry.snapshot(Some(trace_id));
        let has_root = snapshot["spans"].as_array().is_some_and(|spans| {
            spans.iter().any(|span| {
                span["is_root"].as_bool().unwrap_or(false)
                    || span["type"].as_str() == Some(expected_root_span)
            })
        });
        let seq = host.telemetry.report_sequence();
        if seq != last_seq {
            last_seq = seq;
            settled_since = None;
        } else if has_root {
            let since = *settled_since.get_or_insert_with(Instant::now);
            if since.elapsed() >= Duration::from_millis(40) {
                return snapshot;
            }
        }
        if Instant::now() >= deadline {
            return snapshot;
        }
        tokio::time::sleep(Duration::from_millis(20)).await;
    }
}

/// Builds a hierarchical OTel + SQL trace tree and a flat SQL query summary
/// from a raw `telemetry::Sink::snapshot` payload.
pub(crate) fn build_trace_view(snapshot: &Value, trace_id: &str) -> Value {
    let raw_spans = snapshot["spans"].as_array().cloned().unwrap_or_default();
    let logs = snapshot["logs"].as_array().cloned().unwrap_or_default();
    let metrics = snapshot["metrics"].as_array().cloned().unwrap_or_default();

    let mut nodes: HashMap<String, Value> = HashMap::new();
    let mut parent_of: HashMap<String, String> = HashMap::new();
    let mut order: Vec<String> = Vec::new();
    let mut sql_queries: Vec<Value> = Vec::new();
    let mut sql_total_ns: u64 = 0;
    let mut sql_error_count: usize = 0;

    for (idx, span) in raw_spans.iter().enumerate() {
        let span_id = span["span_id"]
            .as_str()
            .filter(|s| !s.is_empty())
            .map(str::to_owned)
            .unwrap_or_else(|| format!("span_{idx}"));
        let parent_id = span["parent_span_id"]
            .as_str()
            .filter(|s| !s.is_empty())
            .map(str::to_owned);
        let span_type = span["type"].as_str().unwrap_or("WORK");
        let duration_ns = span["duration_nanos"].as_u64().unwrap_or(0);
        let duration_ms = round_ms(duration_ns);
        let is_error = span["is_error"].as_bool().unwrap_or(false);
        let error_code = span["error_code"].as_str().unwrap_or_default();

        let mut node = json!({
            "span_id": span_id,
            "type": span_type,
            "service": span["service_name"].as_str().unwrap_or_default(),
            "name": span["endpoint_name"].as_str().unwrap_or_default(),
            "started_at": span["started_at"].as_str().unwrap_or_default(),
            "duration_ms": duration_ms,
            "duration_nanos": duration_ns,
            "is_error": is_error,
            "children": [],
        });
        if let Some(parent) = &parent_id {
            node["parent_span_id"] = json!(parent);
            parent_of.insert(span_id.clone(), parent.clone());
        }
        if let Some(module) = span["module"].as_str().filter(|s| !s.is_empty()) {
            node["module"] = json!(module);
        }
        if let Some(runtime) = span["runtime"].as_str().filter(|s| !s.is_empty()) {
            node["runtime"] = json!(runtime);
        }
        if !error_code.is_empty() {
            node["error_code"] = json!(error_code);
        }
        if let Some(method) = span["http_method"].as_str() {
            node["http"] = json!({
                "method": method,
                "path": span["http_path"].as_str().unwrap_or_default(),
                "status_code": span["http_status_code"],
            });
        }
        if let Some(sql) = extract_sql_info(span) {
            sql_total_ns = sql_total_ns.saturating_add(duration_ns);
            if is_error || sql.get("error").is_some_and(|e| !e.is_null()) {
                sql_error_count += 1;
            }
            let mut summary_entry = json!({
                "span_id": span_id,
                "service": span["service_name"].as_str().unwrap_or_default(),
                "operation": sql["operation"].as_str().unwrap_or_else(|| span["endpoint_name"].as_str().unwrap_or_default()),
                "query": sql["query"].as_str().unwrap_or_default(),
                "duration_ms": duration_ms,
                "is_error": is_error,
            });
            if let Some(rows) = sql.get("rows_affected") {
                summary_entry["rows_affected"] = rows.clone();
            }
            if let Some(tag) = sql.get("command_tag") {
                summary_entry["command_tag"] = tag.clone();
            }
            if let Some(err) = sql.get("error").filter(|v| !v.is_null()) {
                summary_entry["error"] = err.clone();
            }
            sql_queries.push(summary_entry);
            node["sql"] = sql;
        }
        if let Some(events) = span["events"].as_array().filter(|e| !e.is_empty()) {
            for event in events {
                if let Some(egress) = event["data"].get("egress") {
                    node["egress"] = egress.clone();
                }
                if let Some(ws) = event["data"].get("worker_start") {
                    node["worker_start"] = ws.clone();
                }
            }
            node["events"] = Value::Array(events.clone());
        }
        if !nodes.contains_key(&span_id) {
            order.push(span_id.clone());
        }
        nodes.insert(span_id, node);
    }

    // Group children under their parents while keeping chronological order.
    let mut children_map: HashMap<String, Vec<String>> = HashMap::new();
    let mut roots: Vec<String> = Vec::new();
    for id in &order {
        if let Some(parent) = parent_of.get(id)
            && parent != id
            && nodes.contains_key(parent)
        {
            children_map
                .entry(parent.clone())
                .or_default()
                .push(id.clone());
        } else {
            roots.push(id.clone());
        }
    }

    let sort_ids = |ids: &mut Vec<String>, nodes: &HashMap<String, Value>| {
        ids.sort_by(|a, b| {
            let a_ts = nodes
                .get(a)
                .and_then(|v| v["started_at"].as_str())
                .unwrap_or_default();
            let b_ts = nodes
                .get(b)
                .and_then(|v| v["started_at"].as_str())
                .unwrap_or_default();
            a_ts.cmp(b_ts)
        });
    };
    sort_ids(&mut roots, &nodes);
    for child_ids in children_map.values_mut() {
        sort_ids(child_ids, &nodes);
    }

    fn materialize_tree(
        id: &str,
        nodes: &HashMap<String, Value>,
        children_map: &HashMap<String, Vec<String>>,
        depth: usize,
    ) -> Value {
        let mut node = nodes.get(id).cloned().unwrap_or(Value::Null);
        if depth < 64
            && let Some(kids) = children_map.get(id)
        {
            let built: Vec<Value> = kids
                .iter()
                .map(|kid| materialize_tree(kid, nodes, children_map, depth + 1))
                .collect();
            node["children"] = Value::Array(built);
        }
        node
    }

    let root_spans: Vec<Value> = roots
        .iter()
        .map(|id| materialize_tree(id, &nodes, &children_map, 0))
        .collect();

    json!({
        "trace_id": trace_id,
        "trace": {
            "trace_id": trace_id,
            "span_count": nodes.len(),
            "root_spans": root_spans,
        },
        "sql_summary": {
            "query_count": sql_queries.len(),
            "total_duration_ms": round_ms(sql_total_ns),
            "error_count": sql_error_count,
            "queries": sql_queries,
        },
        "logs": logs,
        "metrics": metrics,
    })
}

fn extract_sql_info(span: &Value) -> Option<Value> {
    let is_db_span = span["type"].as_str() == Some("DB");
    let mut operation: Option<String> = None;
    let mut query: Option<String> = None;
    let mut args_count: Option<Value> = None;
    let mut command_tag: Option<String> = None;
    let mut rows_affected: Option<Value> = None;
    let mut error: Option<Value> = None;

    if let Some(events) = span["events"].as_array() {
        for event in events {
            let data = &event["data"];
            // Go runtime `dbtrace.go` format: `span_start.db` and `span_end.db`.
            if let Some(db) = data.get("span_start").and_then(|s| s.get("db")) {
                if let Some(op) = db.get("operation").and_then(Value::as_str) {
                    operation = Some(op.to_owned());
                }
                if let Some(q) = db.get("query").and_then(Value::as_str) {
                    query = Some(q.to_owned());
                }
                if let Some(args) = db.get("args_count") {
                    args_count = Some(args.clone());
                }
            }
            if let Some(end) = data.get("span_end") {
                if let Some(db) = end.get("db") {
                    if operation.is_none()
                        && let Some(op) = db.get("operation").and_then(Value::as_str)
                    {
                        operation = Some(op.to_owned());
                    }
                    if query.is_none()
                        && let Some(q) = db.get("query").and_then(Value::as_str)
                    {
                        query = Some(q.to_owned());
                    }
                    if let Some(tag) = db.get("command_tag").and_then(Value::as_str) {
                        command_tag = Some(tag.to_owned());
                    }
                    if let Some(rows) = db.get("rows_affected") {
                        rows_affected = Some(rows.clone());
                    }
                }
                if let Some(err) = end.get("error").filter(|v| !v.is_null()) {
                    error = Some(err.clone());
                }
            }
            // Worker telemetry capability flat attributes format (Rust/TS/Python).
            if query.is_none()
                && let Some(q) = data
                    .get("query")
                    .or_else(|| data.get("db.statement"))
                    .or_else(|| data.get("sql"))
                    .and_then(Value::as_str)
            {
                query = Some(q.to_owned());
            }
            if operation.is_none()
                && let Some(op) = data
                    .get("operation")
                    .or_else(|| data.get("db.operation"))
                    .and_then(Value::as_str)
            {
                operation = Some(op.to_owned());
            }
            if command_tag.is_none()
                && let Some(tag) = data.get("command_tag").and_then(Value::as_str)
            {
                command_tag = Some(tag.to_owned());
            }
            if rows_affected.is_none()
                && let Some(rows) = data.get("rows_affected")
            {
                rows_affected = Some(rows.clone());
            }
            if args_count.is_none()
                && let Some(args) = data.get("args_count")
            {
                args_count = Some(args.clone());
            }
        }
    }

    if !is_db_span && query.is_none() {
        return None;
    }
    let mut sql = Map::new();
    sql.insert(
        "operation".into(),
        json!(
            operation
                .unwrap_or_else(|| span["endpoint_name"].as_str().unwrap_or("QUERY").to_owned())
        ),
    );
    if let Some(q) = query {
        sql.insert("query".into(), json!(q));
    }
    if let Some(args) = args_count {
        sql.insert("args_count".into(), args);
    }
    if let Some(tag) = command_tag {
        sql.insert("command_tag".into(), json!(tag));
    }
    if let Some(rows) = rows_affected {
        sql.insert("rows_affected".into(), rows);
    }
    if let Some(err) = error {
        sql.insert("error".into(), err);
    }
    Some(Value::Object(sql))
}

fn build_recent_traces_view(host: &Host, limit: usize, errors_only: bool) -> Value {
    let snapshot = host.telemetry.snapshot(None);
    let spans = snapshot["spans"].as_array().cloned().unwrap_or_default();
    let mut by_trace: HashMap<String, Vec<Value>> = HashMap::new();
    for span in spans {
        if let Some(tid) = span["trace_id"].as_str().filter(|s| !s.is_empty()) {
            by_trace.entry(tid.to_owned()).or_default().push(span);
        }
    }
    let mut summaries = Vec::new();
    for (trace_id, trace_spans) in by_trace {
        let has_error = trace_spans
            .iter()
            .any(|s| s["is_error"].as_bool().unwrap_or(false));
        if errors_only && !has_error {
            continue;
        }
        let root = trace_spans
            .iter()
            .find(|s| s["is_root"].as_bool().unwrap_or(false))
            .or_else(|| trace_spans.first());
        let sql_count = trace_spans
            .iter()
            .filter(|s| s["type"].as_str() == Some("DB"))
            .count();
        let started_at = trace_spans
            .iter()
            .filter_map(|s| s["started_at"].as_str())
            .min()
            .unwrap_or_default()
            .to_owned();
        let duration_ns = root.and_then(|r| r["duration_nanos"].as_u64()).unwrap_or(0);
        let mut entry = json!({
            "trace_id": trace_id,
            "type": root.and_then(|r| r["type"].as_str()).unwrap_or_default(),
            "service": root.and_then(|r| r["service_name"].as_str()).unwrap_or_default(),
            "endpoint": root.and_then(|r| r["endpoint_name"].as_str()).unwrap_or_default(),
            "started_at": started_at,
            "duration_ms": round_ms(duration_ns),
            "span_count": trace_spans.len(),
            "sql_count": sql_count,
            "is_error": has_error,
        });
        if let Some(root) = root
            && let Some(method) = root["http_method"].as_str()
        {
            entry["http_method"] = json!(method);
            entry["http_path"] = root["http_path"].clone();
            entry["http_status_code"] = root["http_status_code"].clone();
        }
        summaries.push(entry);
    }
    summaries.sort_by(|a, b| {
        let a_ts = a["started_at"].as_str().unwrap_or_default();
        let b_ts = b["started_at"].as_str().unwrap_or_default();
        b_ts.cmp(a_ts)
    });
    summaries.truncate(limit);

    let failures = summarize_failures(&host.telemetry.list_failure_reports(limit));
    json!({
        "traces": summaries,
        "recent_failures": failures,
    })
}

fn find_failure_for_trace(host: &Host, trace_id: &str) -> Option<Value> {
    host.telemetry
        .list_failure_reports(50)
        .into_iter()
        .find(|report| report["invocation"]["trace_id"].as_str() == Some(trace_id))
        .map(enrich_failure_report)
}

fn enrich_failure_report(mut report: Value) -> Value {
    let replayable = report["origin"].as_str() == Some("runtime")
        && report["invocation"].is_object()
        && !report["invocation"]["input_truncated"]
            .as_bool()
            .unwrap_or(false);
    report["replayable"] = json!(replayable);
    report
}

fn summarize_failures(reports: &[Value]) -> Vec<Value> {
    reports
        .iter()
        .map(|report| {
            let inv = &report["invocation"];
            let replayable = report["origin"].as_str() == Some("runtime")
                && inv.is_object()
                && !inv["input_truncated"].as_bool().unwrap_or(false);
            json!({
                "report_token": report["report_token"],
                "code": report["code"],
                "cause": report["cause"],
                "recorded_at": report["recorded_at"],
                "operation": inv["operation"],
                "binding": inv["binding"],
                "http_method": inv["http_method"],
                "http_path": inv["http_path"],
                "trace_id": inv["trace_id"],
                "replayable": replayable,
            })
        })
        .collect()
}

// ============================================================================
// Live Host & Source Status (`scenery_status`)
// ============================================================================

async fn build_status(host: &Host, wait_for_source: bool, timeout_ms: u64) -> Value {
    let source_status = if let Some(status) = host.dev_status() {
        let wait = if wait_for_source { timeout_ms } else { 0 };
        status.inspect(wait, host.generation_receiver()).await.ok()
    } else {
        None
    };
    let (http_summary, activity) = host
        .telemetry
        .window_summary(crate::telemetry_summary::Window::M1);
    let mut out = json!({
        "app": host.bundle.host.name,
        "app_id": host.telemetry.app_id(),
        "development": host.development,
        "host_pid": std::process::id(),
        "uptime_ms": host.started_at.elapsed().as_millis(),
        "role": host.role.as_str(),
        "active_services": host.active_services.iter().collect::<Vec<_>>(),
        "generation": generation_summary(host.generation().as_deref()),
        "http_1m_summary": {
            "total_requests": http_summary.total_requests,
            "error_rate_4xx": http_summary.error_rate_4xx,
            "error_rate_5xx": http_summary.error_rate_5xx,
            "p50_ms": http_summary.latency.p50_ms,
            "p95_ms": http_summary.latency.p95_ms,
            "p99_ms": http_summary.latency.p99_ms,
            "active_actors": activity.active_actors,
            "active_tenants": activity.active_tenants,
        },
        "recent_failure_count": host.telemetry.list_failure_reports(50).len(),
    });
    if let Some(source) = source_status {
        out["source_status"] = source;
    }
    out
}

// ============================================================================
// MCP HTTP helpers
// ============================================================================

fn round_ms(nanos: u64) -> f64 {
    ((nanos as f64 / 1_000_000.0) * 1000.0).round() / 1000.0
}

fn accepts_media(headers: &HeaderMap, media: &str) -> bool {
    headers
        .get_all("accept")
        .iter()
        .filter_map(|value| value.to_str().ok())
        .flat_map(|value| value.split(','))
        .any(|value| {
            value
                .split(';')
                .next()
                .is_some_and(|value| value.trim().eq_ignore_ascii_case(media))
        })
}

fn loopback_request(headers: &HeaderMap) -> bool {
    let allowed = |host: &str| {
        host.eq_ignore_ascii_case("localhost")
            || host
                .trim_matches(['[', ']'])
                .parse::<std::net::IpAddr>()
                .is_ok_and(|ip| ip.is_loopback())
    };
    headers
        .get("host")
        .and_then(|value| value.to_str().ok())
        .and_then(|value| value.parse::<hyper::http::uri::Authority>().ok())
        .is_some_and(|host| allowed(host.host()))
        && headers.get("origin").is_none_or(|value| {
            value
                .to_str()
                .ok()
                .and_then(|value| url::Url::parse(value).ok())
                .is_some_and(|origin| origin.host_str().is_some_and(allowed))
        })
}

fn rpc_result(id: Value, result: Value) -> Reply {
    json_reply(
        StatusCode::OK,
        &json!({ "jsonrpc": "2.0", "id": id, "result": result }),
    )
}

fn rpc_error(id: Value, code: i32, message: &str) -> Reply {
    json_reply(
        StatusCode::OK,
        &json!({ "jsonrpc": "2.0", "id": id, "error": { "code": code, "message": message } }),
    )
}

fn tool_result(content: Value, is_error: bool) -> Value {
    let mut result = json!({
        "content": [{ "type": "text", "text": values::encode(&content) }],
        "structuredContent": content,
    });
    if is_error {
        result["isError"] = json!(true);
    }
    result
}

#[cfg(test)]
#[path = "dev_mcp_test.rs"]
mod tests;
