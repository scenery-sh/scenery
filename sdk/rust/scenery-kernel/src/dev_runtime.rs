//! Native development runtime JSON-RPC 2.0 WebSocket (`/runtime`, `/__scenery`),
//! `/runtime/storage` transfer endpoint, and `control.sock` `/__scenery/process/v1/status`.
//!
//! Replaces the Go `dashboardServer` + `agentDashboardRuntime` + SQLite `devdash.Store`
//! in worktree mode while preserving the full documented `/runtime` contract and
//! A19 admission, deadline, result-budget, and statement-cancellation bounds.

use std::collections::{BTreeMap, HashMap};
use std::io;
use std::pin::Pin;
use std::sync::{Arc, LazyLock, Mutex};
use std::time::{Duration, Instant};

use anyhow::anyhow;
use base64::Engine as _;
use base64::engine::general_purpose::STANDARD as BASE64;
use bytes::{BufMut, BytesMut};
use futures_util::StreamExt;
use http_body_util::{BodyExt, StreamBody};
use hyper::body::{Frame, Incoming};
use hyper::header::{HeaderName, HeaderValue};
use hyper::{HeaderMap, Method, Request, Response, StatusCode};
use hyper_util::rt::TokioIo;
use ring::digest::{SHA1_FOR_LEGACY_USE_ONLY, digest};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use time::format_description::well_known::Rfc3339;
use time::{Date, OffsetDateTime};
use tokio::io::{AsyncBufReadExt, AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt, BufReader};
use tokio::process::Command;
use tokio::sync::Semaphore;
use tokio_postgres::types::{Format, FromSql, IsNull, ToSql, Type};
use tokio_util::io::ReaderStream;
use tokio_util::sync::CancellationToken;

use crate::dev_router::{RuntimeSnapshot, is_allowed_ws_origin};
use crate::host::{Host, Reply, body, empty, header, json_reply};

pub(crate) const DEFAULT_STATUS_SCHEMA: &str =
    "sha256:55fe0512941b2ce1487c3c5784fb7ff59935abe0ca0055d084d258551a655071";

const WS_GUID: &str = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11";
const WS_WRITE_TIMEOUT: Duration = Duration::from_secs(1);
const MAX_WS_MESSAGE_BYTES: usize = 1 << 20;
const MAX_STORAGE_RPC_BYTES: usize = 64 << 10;
const MAX_TRACE_FETCH_BYTES: usize = 8 << 20;
const MAX_WAIT_TIMEOUT_MS: i64 = 120_000;
const DEFAULT_TRACE_SINCE_SECS: i64 = 15 * 60;
const MAX_JAEGER_TRACE_LIMIT: usize = 1000;

static TRACE_HTTP_CLIENT: LazyLock<reqwest::Client> = LazyLock::new(|| {
    reqwest::Client::builder()
        .timeout(Duration::from_secs(5))
        .build()
        .expect("trace http client")
});

#[derive(Clone, Copy, Debug)]
pub(crate) struct RuntimeLimits {
    pub connection_work: usize,
    pub connection_control: usize,
    pub connection_wait: usize,
    pub app_work: usize,
    pub control_deadline: Duration,
    pub work_deadline: Duration,
    pub wait_deadline: Duration,
    pub query_rows: usize,
    pub result_bytes: usize,
}

impl Default for RuntimeLimits {
    fn default() -> Self {
        Self {
            connection_work: 6,
            connection_control: 4,
            connection_wait: 2,
            app_work: 12,
            control_deadline: Duration::from_secs(5),
            work_deadline: Duration::from_secs(30),
            wait_deadline: Duration::from_millis((MAX_WAIT_TIMEOUT_MS as u64) + 5_000),
            query_rows: 5000,
            result_bytes: 4 << 20,
        }
    }
}

impl RuntimeLimits {
    fn query_budget(self) -> ResultBudget {
        ResultBudget {
            max_rows: self.query_rows,
            max_bytes: self.result_bytes,
            remedy: "narrow the statement, for example with LIMIT",
        }
    }

    fn page_budget(self, limit: usize) -> ResultBudget {
        ResultBudget {
            max_rows: limit,
            max_bytes: self.result_bytes,
            remedy: "request fewer rows",
        }
    }

    fn trace_budget(self) -> ResultBudget {
        ResultBudget {
            max_rows: 5000,
            max_bytes: self.result_bytes,
            remedy: "select a smaller trace or narrow the trace filters",
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum CallClass {
    Control,
    Work,
    Wait,
}

impl CallClass {
    fn of(method: &str) -> Self {
        if method == "wait" {
            return Self::Wait;
        }
        if matches!(
            method,
            "traces/list"
                | "traces/get"
                | "postgres/tables"
                | "postgres/schema"
                | "postgres/rows"
                | "db/query"
        ) || method.starts_with("storage/")
        {
            return Self::Work;
        }
        Self::Control
    }

    fn as_str(self) -> &'static str {
        match self {
            Self::Control => "control",
            Self::Work => "work",
            Self::Wait => "wait",
        }
    }
}

#[derive(Clone, Copy, Debug)]
struct ResultBudget {
    max_rows: usize,
    max_bytes: usize,
    remedy: &'static str,
}

/// Per-host admission state enforcing per-connection and per-app slot bounds.
pub(crate) struct RuntimeAdmission {
    limits: RuntimeLimits,
    app_work: Mutex<HashMap<String, usize>>,
}

impl RuntimeAdmission {
    pub(crate) fn new(limits: RuntimeLimits) -> Self {
        Self {
            limits,
            app_work: Mutex::new(HashMap::new()),
        }
    }

    fn connection_slots(&self) -> Arc<ConnectionSlots> {
        Arc::new(ConnectionSlots {
            work: Arc::new(Semaphore::new(self.limits.connection_work)),
            control: Arc::new(Semaphore::new(self.limits.connection_control)),
            wait: Arc::new(Semaphore::new(self.limits.connection_wait)),
        })
    }

    fn try_admit(
        self: &Arc<Self>,
        slots: &ConnectionSlots,
        method: &str,
        canonical_app: &str,
    ) -> std::result::Result<AdmittedCall, RuntimeFailure> {
        let class = CallClass::of(method);
        let (sem, limit, deadline) = match class {
            CallClass::Control => (
                &slots.control,
                self.limits.connection_control,
                self.limits.control_deadline,
            ),
            CallClass::Work => (
                &slots.work,
                self.limits.connection_work,
                self.limits.work_deadline,
            ),
            CallClass::Wait => (
                &slots.wait,
                self.limits.connection_wait,
                self.limits.wait_deadline,
            ),
        };
        let Ok(conn_permit) = sem.clone().try_acquire_owned() else {
            return Err(RuntimeFailure::capacity_exhausted(
                class,
                "connection",
                limit,
            ));
        };
        let app_key = if class == CallClass::Work {
            // Single-worktree kernel: account all work under one canonical
            // worktree key regardless of whether callers pass session_id,
            // base app_id, or omit app_id.
            let app = canonical_app.to_owned();
            if !self.acquire_app_work(&app) {
                drop(conn_permit);
                return Err(RuntimeFailure::capacity_exhausted(
                    class,
                    "app",
                    self.limits.app_work,
                ));
            }
            Some(app)
        } else {
            None
        };
        Ok(AdmittedCall {
            deadline,
            _conn_permit: conn_permit,
            app_key,
            admission: self.clone(),
        })
    }

    fn acquire_app_work(&self, app: &str) -> bool {
        let mut guard = self.app_work.lock().expect("runtime admission");
        let count = guard.get(app).copied().unwrap_or(0);
        if count >= self.limits.app_work {
            return false;
        }
        guard.insert(app.to_owned(), count + 1);
        true
    }

    fn release_app_work(&self, app: &str) {
        let mut guard = self.app_work.lock().expect("runtime admission");
        match guard.get_mut(app) {
            Some(count) if *count > 1 => *count -= 1,
            Some(_) => {
                guard.remove(app);
            }
            None => {}
        }
    }
}

struct ConnectionSlots {
    work: Arc<Semaphore>,
    control: Arc<Semaphore>,
    wait: Arc<Semaphore>,
}

struct AdmittedCall {
    deadline: Duration,
    _conn_permit: tokio::sync::OwnedSemaphorePermit,
    app_key: Option<String>,
    admission: Arc<RuntimeAdmission>,
}

impl Drop for AdmittedCall {
    fn drop(&mut self) {
        if let Some(app) = self.app_key.take() {
            self.admission.release_app_work(&app);
        }
    }
}

#[derive(Clone, Debug, Serialize, Deserialize)]
pub(crate) struct RuntimeFailure {
    pub code: String,
    pub diagnostic: String,
    pub message: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub details: Option<Value>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub report_token: Option<String>,
}

impl RuntimeFailure {
    fn error_string(&self) -> String {
        format!("{}: {}", self.diagnostic, self.message)
    }

    fn capacity_exhausted(class: CallClass, scope: &str, limit: usize) -> Self {
        let calls = match class {
            CallClass::Control => "control calls",
            CallClass::Work => "database or storage calls",
            CallClass::Wait => "wait calls",
        };
        let where_text = if scope == "app" {
            "for this app"
        } else {
            "on this connection"
        };
        Self {
            code: "capacity_exhausted".into(),
            diagnostic: "SCN8011".into(),
            message: format!(
                "the development runtime is already running {limit} {calls} {where_text}; retry after one completes"
            ),
            details: Some(json!({
                "class": class.as_str(),
                "scope": scope,
                "limit": limit,
            })),
            report_token: None,
        }
    }

    fn deadline_exceeded(method: &str, deadline: Duration) -> Self {
        Self {
            code: "deadline_exceeded".into(),
            diagnostic: "SCN8012".into(),
            message: format!(
                "{method} did not complete within its {} deadline",
                format_go_duration(deadline)
            ),
            details: Some(json!({
                "deadline_ms": deadline.as_millis() as u64,
            })),
            report_token: None,
        }
    }

    fn result_too_large(budget: ResultBudget, rows_within_budget: usize) -> Self {
        let size = if budget.max_bytes.is_multiple_of(1 << 20) {
            format!("{} MiB", budget.max_bytes >> 20)
        } else {
            format!("{} bytes", budget.max_bytes)
        };
        Self {
            code: "result_too_large".into(),
            diagnostic: "SCN8013".into(),
            message: format!(
                "the result exceeds {} rows or {size}; {}",
                budget.max_rows, budget.remedy
            ),
            details: Some(json!({
                "max_rows": budget.max_rows,
                "max_bytes": budget.max_bytes,
                "rows_within_budget": rows_within_budget,
            })),
            report_token: None,
        }
    }

    fn capability_unavailable(message: impl Into<String>) -> Self {
        Self {
            code: "capability_unavailable".into(),
            diagnostic: "SCN8004".into(),
            message: message.into(),
            details: None,
            report_token: None,
        }
    }

    fn storage_invalid(message: impl Into<String>) -> Self {
        Self {
            code: "invalid_request".into(),
            diagnostic: "SCN8001".into(),
            message: message.into(),
            details: None,
            report_token: None,
        }
    }

    fn internal(message: impl Into<String>, report_token: Option<String>) -> Self {
        Self {
            code: "internal".into(),
            diagnostic: "SCN9000".into(),
            message: message.into(),
            details: None,
            report_token,
        }
    }

    fn describes_outcome(&self) -> bool {
        self.code != "canceled"
    }
}

fn format_go_duration(d: Duration) -> String {
    let ms = d.as_millis();
    if ms.is_multiple_of(1000) {
        let secs = ms / 1000;
        if secs >= 60 && secs.is_multiple_of(60) {
            return format!("{}m0s", secs / 60);
        }
        return format!("{secs}s");
    }
    format!("{ms}ms")
}

#[derive(Debug)]
enum RpcErr {
    Structured(RuntimeFailure),
    Plain(String),
}

impl RpcErr {
    fn plain(msg: impl Into<String>) -> Self {
        Self::Plain(msg.into())
    }

    fn describes_outcome(&self) -> bool {
        match self {
            Self::Structured(failure) => failure.describes_outcome(),
            Self::Plain(_) => false,
        }
    }

    fn to_response(&self, id: Value) -> Value {
        match self {
            Self::Structured(failure) => json!({
                "jsonrpc": "2.0",
                "id": id,
                "error": {
                    "code": -32000,
                    "message": failure.error_string(),
                    "data": failure,
                }
            }),
            Self::Plain(message) => json!({
                "jsonrpc": "2.0",
                "id": id,
                "error": {
                    "code": -32000,
                    "message": message,
                }
            }),
        }
    }
}

#[derive(Deserialize)]
struct RpcRequest {
    #[serde(default)]
    jsonrpc: String,
    #[serde(default)]
    id: Value,
    #[serde(default)]
    method: String,
    #[serde(default)]
    params: Option<Value>,
}

/// Serves `GET /__scenery/process/v1/status` on `control.sock`.
pub(crate) async fn handle_control_status(host: &Arc<Host>) -> Reply {
    if host.dev_router.is_none() {
        return empty(StatusCode::NOT_FOUND);
    }
    let cancel = host.stop.child_token();
    match build_status(host, cancel).await {
        Ok(value) => json_reply(StatusCode::OK, &value),
        Err(_) => empty(StatusCode::SERVICE_UNAVAILABLE),
    }
}

/// Handles a WebSocket JSON-RPC 2.0 connection at `/runtime` or `/__scenery`.
pub(crate) async fn handle_ws(host: &Arc<Host>, mut request: Request<Incoming>) -> Reply {
    let Some(router) = &host.dev_router else {
        return empty(StatusCode::NOT_FOUND);
    };
    let snap = router.runtime_snapshot();
    if request.method() != Method::GET {
        let mut reply = text_reply(StatusCode::METHOD_NOT_ALLOWED, "method not allowed\n");
        header(reply.headers_mut(), "allow", "GET");
        return reply;
    }
    let req_host = extract_host(&request);
    let origin = request
        .headers()
        .get("origin")
        .and_then(|v| v.to_str().ok());
    if !is_allowed_ws_origin(&req_host, origin, snap.lease_port, &snap.allowed_hosts) {
        return text_reply(
            StatusCode::FORBIDDEN,
            "scenery: origin is not allowed on loopback router\n",
        );
    }
    let upgrade_ok = header_has_token(request.headers(), "upgrade", "websocket")
        && header_has_token(request.headers(), "connection", "upgrade");
    let version_ok = request
        .headers()
        .get("sec-websocket-version")
        .and_then(|v| v.to_str().ok())
        .is_some_and(|v| v.trim() == "13");
    let Some(key) = request
        .headers()
        .get("sec-websocket-key")
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .filter(|v| !v.is_empty())
        .map(str::to_owned)
    else {
        return text_reply(
            StatusCode::BAD_REQUEST,
            "bad request: websocket upgrade required\n",
        );
    };
    if !upgrade_ok || !version_ok {
        return text_reply(
            StatusCode::BAD_REQUEST,
            "bad request: websocket upgrade required\n",
        );
    }
    let accept = websocket_accept_key(&key);
    let upgrade = hyper::upgrade::on(&mut request);
    let host_clone = host.clone();
    let admission = router.admission();
    tokio::spawn(async move {
        if let Ok(upgraded) = upgrade.await {
            serve_ws_connection(TokioIo::new(upgraded), host_clone, admission).await;
        }
    });
    let mut reply = empty(StatusCode::SWITCHING_PROTOCOLS);
    header(reply.headers_mut(), "upgrade", "websocket");
    header(reply.headers_mut(), "connection", "Upgrade");
    header(reply.headers_mut(), "sec-websocket-accept", &accept);
    reply
}

fn websocket_accept_key(client_key: &str) -> String {
    let mut input = String::with_capacity(client_key.len() + WS_GUID.len());
    input.push_str(client_key);
    input.push_str(WS_GUID);
    let hash = digest(&SHA1_FOR_LEGACY_USE_ONLY, input.as_bytes());
    BASE64.encode(hash.as_ref())
}

fn header_has_token(headers: &HeaderMap, name: &str, token: &str) -> bool {
    headers.get_all(name).iter().any(|value| {
        value.to_str().is_ok_and(|raw| {
            raw.split(',')
                .any(|part| part.trim().eq_ignore_ascii_case(token))
        })
    })
}

fn extract_host<B>(request: &Request<B>) -> String {
    if let Some(host) = request
        .headers()
        .get("host")
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .filter(|v| !v.is_empty())
    {
        return host.to_owned();
    }
    request
        .uri()
        .authority()
        .map(|a| a.as_str().to_owned())
        .unwrap_or_default()
}

fn text_reply(status: StatusCode, message: &str) -> Reply {
    let mut reply = empty(status);
    header(
        reply.headers_mut(),
        "content-type",
        "text/plain; charset=utf-8",
    );
    *reply.body_mut() = body(message.to_owned());
    reply
}

async fn serve_ws_connection<S>(stream: S, host: Arc<Host>, admission: Arc<RuntimeAdmission>)
where
    S: AsyncRead + AsyncWrite + Unpin + Send + 'static,
{
    let (mut reader, writer) = tokio::io::split(stream);
    let writer = Arc::new(tokio::sync::Mutex::new(writer));
    let conn_cancel = host.stop.child_token();
    let slots = admission.connection_slots();
    let mut in_flight = tokio::task::JoinSet::new();

    loop {
        while in_flight.try_join_next().is_some() {}
        let message = tokio::select! {
            biased;
            () = conn_cancel.cancelled() => break,
            msg = read_ws_message(&mut reader, &writer, MAX_WS_MESSAGE_BYTES) => msg,
        };
        let payload = match message {
            Ok(Some(data)) => data,
            Ok(None) => break,
            Err(WsReadError::MessageTooBig) => {
                let _ = write_ws_close(&writer, 1009, "message exceeds 1 MiB").await;
                let _ = tokio::time::timeout(WS_WRITE_TIMEOUT, async {
                    let _ = writer.lock().await.shutdown().await;
                })
                .await;
                break;
            }
            Err(WsReadError::Protocol) => {
                let _ = write_ws_close(&writer, 1002, "protocol error").await;
                let _ = tokio::time::timeout(WS_WRITE_TIMEOUT, async {
                    let _ = writer.lock().await.shutdown().await;
                })
                .await;
                break;
            }
            Err(WsReadError::Io) => break,
        };

        let req: RpcRequest = match serde_json::from_slice(&payload) {
            Ok(req) => req,
            Err(_) => {
                let err = json!({
                    "jsonrpc": "2.0",
                    "id": Value::Null,
                    "error": { "code": -32700, "message": "parse error" }
                });
                if write_ws_json(&writer, &err).await.is_err() {
                    break;
                }
                continue;
            }
        };
        if req.jsonrpc != "2.0" || req.method.is_empty() {
            let err = json!({
                "jsonrpc": "2.0",
                "id": req.id,
                "error": { "code": -32600, "message": "invalid request" }
            });
            if write_ws_json(&writer, &err).await.is_err() {
                break;
            }
            continue;
        }

        let canonical_app = host
            .dev_router
            .as_ref()
            .map(|r| r.runtime_snapshot().default_app_id())
            .unwrap_or_default();

        let admitted = match admission.try_admit(&slots, &req.method, &canonical_app) {
            Ok(admitted) => admitted,
            Err(failure) => {
                let response = RpcErr::Structured(failure).to_response(req.id);
                if write_ws_json(&writer, &response).await.is_err() {
                    break;
                }
                continue;
            }
        };

        let host_clone = host.clone();
        let writer_clone = writer.clone();
        let conn_cancel_clone = conn_cancel.clone();
        let call_cancel = conn_cancel.child_token();
        in_flight.spawn(async move {
            let deadline = admitted.deadline;
            let deadline_cancel = call_cancel.child_token();
            let timer_cancel = deadline_cancel.clone();
            let timer = tokio::spawn(async move {
                tokio::time::sleep(deadline).await;
                timer_cancel.cancel();
            });
            let started = Instant::now();
            let outcome = dispatch_rpc(
                &host_clone,
                &req.method,
                req.params,
                deadline_cancel.clone(),
            )
            .await;
            timer.abort();
            let timed_out = !call_cancel.is_cancelled()
                && deadline_cancel.is_cancelled()
                && started.elapsed() >= deadline.saturating_sub(Duration::from_millis(5));
            let response = match outcome {
                Ok(result) => json!({
                    "jsonrpc": "2.0",
                    "id": req.id,
                    "result": result,
                }),
                Err(err) => {
                    let final_err = if timed_out && !err.describes_outcome() {
                        RpcErr::Structured(RuntimeFailure::deadline_exceeded(&req.method, deadline))
                    } else {
                        err
                    };
                    final_err.to_response(req.id)
                }
            };
            if !call_cancel.is_cancelled() && write_ws_json(&writer_clone, &response).await.is_err()
            {
                // A stalled or broken client cannot pin slots: close the
                // connection and cancel every remaining call on it.
                conn_cancel_clone.cancel();
            }
            drop(admitted);
        });
    }

    conn_cancel.cancel();
    drop(reader);
    while in_flight.join_next().await.is_some() {}
    let _ = tokio::time::timeout(Duration::from_millis(100), async {
        let _ = writer.lock().await.shutdown().await;
    })
    .await;
}

enum WsReadError {
    MessageTooBig,
    Protocol,
    Io,
}

async fn read_ws_message<R, W>(
    reader: &mut R,
    writer: &Arc<tokio::sync::Mutex<W>>,
    max_bytes: usize,
) -> std::result::Result<Option<Vec<u8>>, WsReadError>
where
    R: AsyncRead + Unpin,
    W: AsyncWrite + Unpin,
{
    let mut assembled = Vec::new();
    let mut in_fragment = false;
    loop {
        let mut head = [0u8; 2];
        match reader.read_exact(&mut head).await {
            Ok(_) => {}
            Err(e) if e.kind() == io::ErrorKind::UnexpectedEof => return Ok(None),
            Err(_) => return Err(WsReadError::Io),
        }
        let fin = (head[0] & 0x80) != 0;
        let rsv = head[0] & 0x70;
        let opcode = head[0] & 0x0f;
        let masked = (head[1] & 0x80) != 0;
        let len7 = head[1] & 0x7f;
        if rsv != 0 || !masked {
            return Err(WsReadError::Protocol);
        }
        let payload_len: usize = match len7 {
            0..=125 => len7 as usize,
            126 => {
                let mut ext = [0u8; 2];
                reader
                    .read_exact(&mut ext)
                    .await
                    .map_err(|_| WsReadError::Io)?;
                u16::from_be_bytes(ext) as usize
            }
            127 => {
                let mut ext = [0u8; 8];
                reader
                    .read_exact(&mut ext)
                    .await
                    .map_err(|_| WsReadError::Io)?;
                let raw = u64::from_be_bytes(ext);
                if raw > (max_bytes as u64) + 1 {
                    return Err(WsReadError::MessageTooBig);
                }
                raw as usize
            }
            _ => return Err(WsReadError::Protocol),
        };
        let is_control = opcode >= 0x8;
        if is_control && (!fin || payload_len > 125) {
            return Err(WsReadError::Protocol);
        }
        if !is_control && assembled.len().saturating_add(payload_len) > max_bytes {
            return Err(WsReadError::MessageTooBig);
        }
        let mut mask = [0u8; 4];
        reader
            .read_exact(&mut mask)
            .await
            .map_err(|_| WsReadError::Io)?;
        let mut payload = vec![0u8; payload_len];
        if payload_len > 0 {
            reader
                .read_exact(&mut payload)
                .await
                .map_err(|_| WsReadError::Io)?;
            for (i, byte) in payload.iter_mut().enumerate() {
                *byte ^= mask[i & 3];
            }
        }
        match opcode {
            0x8 => {
                // Echo Close frame.
                let _ = write_ws_frame(writer, 0x8, &payload).await;
                return Ok(None);
            }
            0x9 => {
                // Ping -> Pong.
                if write_ws_frame(writer, 0xA, &payload).await.is_err() {
                    return Err(WsReadError::Io);
                }
            }
            0xA => {
                // Unsolicited Pong -> ignore.
            }
            0x1 | 0x2 => {
                if in_fragment {
                    return Err(WsReadError::Protocol);
                }
                assembled = payload;
                if fin {
                    return Ok(Some(assembled));
                }
                in_fragment = true;
            }
            0x0 => {
                if !in_fragment {
                    return Err(WsReadError::Protocol);
                }
                assembled.extend_from_slice(&payload);
                if fin {
                    return Ok(Some(assembled));
                }
            }
            _ => return Err(WsReadError::Protocol),
        }
    }
}

async fn write_ws_json<W: AsyncWrite + Unpin>(
    writer: &Arc<tokio::sync::Mutex<W>>,
    value: &Value,
) -> io::Result<()> {
    let encoded = serde_json::to_vec(value).map_err(io::Error::other)?;
    write_ws_frame(writer, 0x1, &encoded).await
}

async fn write_ws_close<W: AsyncWrite + Unpin>(
    writer: &Arc<tokio::sync::Mutex<W>>,
    code: u16,
    reason: &str,
) -> io::Result<()> {
    let mut payload = Vec::with_capacity(2 + reason.len());
    payload.extend_from_slice(&code.to_be_bytes());
    payload.extend_from_slice(reason.as_bytes());
    write_ws_frame(writer, 0x8, &payload).await
}

async fn write_ws_frame<W: AsyncWrite + Unpin>(
    writer: &Arc<tokio::sync::Mutex<W>>,
    opcode: u8,
    payload: &[u8],
) -> io::Result<()> {
    write_ws_frame_with_timeout(writer, opcode, payload, WS_WRITE_TIMEOUT).await
}

async fn write_ws_frame_with_timeout<W: AsyncWrite + Unpin>(
    writer: &Arc<tokio::sync::Mutex<W>>,
    opcode: u8,
    payload: &[u8],
    timeout: Duration,
) -> io::Result<()> {
    let mut frame = BytesMut::with_capacity(10 + payload.len());
    frame.put_u8(0x80 | (opcode & 0x0f));
    let len = payload.len();
    if len <= 125 {
        frame.put_u8(len as u8);
    } else if len <= u16::MAX as usize {
        frame.put_u8(126);
        frame.put_u16(len as u16);
    } else {
        frame.put_u8(127);
        frame.put_u64(len as u64);
    }
    frame.put_slice(payload);
    tokio::time::timeout(timeout, async {
        let mut guard = writer.lock().await;
        guard.write_all(&frame).await?;
        guard.flush().await
    })
    .await
    .map_err(|_| io::Error::new(io::ErrorKind::TimedOut, "websocket write deadline exceeded"))?
}

// ---------------------------------------------------------------------------
// JSON-RPC 2.0 dispatch
// ---------------------------------------------------------------------------

async fn dispatch_rpc(
    host: &Arc<Host>,
    method: &str,
    raw_params: Option<Value>,
    cancel: CancellationToken,
) -> std::result::Result<Value, RpcErr> {
    if method.starts_with("storage/") {
        return handle_storage_rpc(host, method, raw_params, cancel).await;
    }
    match method {
        "status" => {
            #[derive(Default, Deserialize)]
            #[serde(deny_unknown_fields)]
            struct Params {
                #[serde(default)]
                app_id: String,
            }
            let params: Params = decode_params(raw_params)?;
            validate_app_id(host, &params.app_id, false)?;
            build_status(host, cancel).await
        }
        "wait" => {
            #[derive(Default, Deserialize)]
            #[serde(deny_unknown_fields)]
            struct Params {
                #[serde(default)]
                app_id: String,
                #[serde(default)]
                timeout_ms: i64,
            }
            let params: Params = decode_params(raw_params)?;
            if params.timeout_ms < 0 || params.timeout_ms > MAX_WAIT_TIMEOUT_MS {
                return Err(RpcErr::plain(format!(
                    "invalid params: timeout_ms must be between 0 and {MAX_WAIT_TIMEOUT_MS}"
                )));
            }
            validate_app_id(host, &params.app_id, false)?;
            let Some(dev_status) = host.dev_status() else {
                return Err(RpcErr::plain(
                    "the selected app is not served by this worktree's running scenery up",
                ));
            };
            tokio::select! {
                biased;
                () = cancel.cancelled() => Err(RpcErr::plain("context canceled")),
                res = dev_status.inspect(params.timeout_ms as u64, host.generation_receiver()) => {
                    res.map_err(|e| RpcErr::plain(e.to_string()))
                }
            }
        }
        "postgres/tables" => {
            #[derive(Default, Deserialize)]
            #[serde(deny_unknown_fields)]
            struct Params {
                #[serde(default)]
                app_id: String,
                #[serde(default)]
                #[allow(dead_code)]
                schema: String,
                #[serde(default)]
                #[allow(dead_code)]
                table: String,
            }
            let params: Params = decode_params(raw_params)?;
            validate_app_id(host, &params.app_id, false)?;
            handle_postgres_tables(cancel).await
        }
        "postgres/schema" => {
            #[derive(Default, Deserialize)]
            #[serde(deny_unknown_fields)]
            struct Params {
                #[serde(default)]
                app_id: String,
                #[serde(default)]
                schema: String,
                #[serde(default)]
                table: String,
            }
            let params: Params = decode_params(raw_params)?;
            validate_app_id(host, &params.app_id, false)?;
            let (schema, table) = parse_pg_target(&params.schema, &params.table)?;
            handle_postgres_schema(&schema, &table, cancel).await
        }
        "postgres/rows" => {
            #[derive(Default, Deserialize)]
            #[serde(deny_unknown_fields)]
            struct Params {
                #[serde(default)]
                app_id: String,
                #[serde(default)]
                schema: String,
                #[serde(default)]
                table: String,
                #[serde(default)]
                limit: i64,
                #[serde(default)]
                offset: i64,
            }
            let params: Params = decode_params(raw_params)?;
            validate_app_id(host, &params.app_id, false)?;
            let (schema, table) = parse_pg_target(&params.schema, &params.table)?;
            let limit = if params.limit <= 0 {
                100usize
            } else {
                (params.limit as usize).min(500)
            };
            let offset = params.offset.max(0);
            let limits = host
                .dev_router
                .as_ref()
                .map(|r| r.admission().limits)
                .unwrap_or_default();
            handle_postgres_rows(
                &schema,
                &table,
                limit,
                offset,
                limits.page_budget(limit),
                cancel,
            )
            .await
        }
        "db/query" => {
            #[derive(Default, Deserialize)]
            #[serde(deny_unknown_fields)]
            struct Params {
                #[serde(default)]
                app_id: String,
                #[serde(default)]
                query: String,
                #[serde(default)]
                params: Vec<Value>,
            }
            let params: Params = decode_params(raw_params)?;
            validate_app_id(host, &params.app_id, false)?;
            let limits = host
                .dev_router
                .as_ref()
                .map(|r| r.admission().limits)
                .unwrap_or_default();
            handle_db_query(&params.query, &params.params, limits.query_budget(), cancel).await
        }
        "traces/list" | "traces/get" => handle_traces_rpc(host, method, raw_params, cancel).await,
        _ => Err(RpcErr::plain(format!("method not found: {method}"))),
    }
}

fn decode_params<T: for<'de> Deserialize<'de>>(
    raw: Option<Value>,
) -> std::result::Result<T, RpcErr> {
    let value = match raw {
        None | Some(Value::Null) => Value::Object(serde_json::Map::new()),
        Some(v) => v,
    };
    serde_json::from_value(value).map_err(|err| RpcErr::plain(format!("invalid params: {err}")))
}

fn validate_app_id(
    host: &Host,
    requested: &str,
    required: bool,
) -> std::result::Result<RuntimeSnapshot, RpcErr> {
    let Some(router) = &host.dev_router else {
        return Err(RpcErr::plain("development runtime is unavailable"));
    };
    let snap = router.runtime_snapshot();
    let trimmed = requested.trim();
    if trimmed.is_empty() {
        if required {
            return Err(RpcErr::plain("select a registered app"));
        }
        return Ok(snap);
    }
    if trimmed == snap.session_id || trimmed == snap.app {
        return Ok(snap);
    }
    Err(RpcErr::plain(format!("app not found: {trimmed}")))
}

// ---------------------------------------------------------------------------
// status
// ---------------------------------------------------------------------------

async fn build_status(
    host: &Arc<Host>,
    cancel: CancellationToken,
) -> std::result::Result<Value, RpcErr> {
    let Some(router) = &host.dev_router else {
        return Err(RpcErr::plain("development runtime is unavailable"));
    };
    let snap = router.runtime_snapshot();
    let pid = std::process::id().to_string();
    let generation = host.generation();
    let running = generation.is_some();

    let mut routes = serde_json::Map::new();
    for route in &snap.routes {
        if !route.url.is_empty() && route.name != "dashboard" {
            routes.insert(route.name.clone(), Value::String(route.url.clone()));
        }
    }

    let mut service_processes = Vec::new();
    if let Some(active) = &generation {
        for (name, slot) in &active.workers {
            let (state, worker_pid) = slot.telemetry_state();
            let mut proc_obj = json!({
                "name": name,
                "generation": active.number,
                "state": state,
            });
            if worker_pid > 0 {
                proc_obj["pid"] = Value::String(worker_pid.to_string());
            }
            if !slot.program.identity.implementation_revision.is_empty() {
                proc_obj["implementation_revision"] =
                    Value::String(slot.program.identity.implementation_revision.clone());
            }
            service_processes.push(proc_obj);
        }
    }

    let mut source_freshness = "unknown".to_owned();
    let mut compiling = false;
    let mut compile_error = String::new();
    let mut serving: Option<Value> = None;
    let mut rebuild_timing: Option<Value> = None;
    let mut build_failure: Option<Value> = None;

    if let Some(dev_status) = host.dev_status() {
        let inspected = tokio::select! {
            biased;
            () = cancel.cancelled() => Err(anyhow!("canceled")),
            res = dev_status.inspect(0, host.generation_receiver()) => res,
        };
        if let Ok(wait_val) = inspected {
            if let Some(freshness) = wait_val.get("source_freshness").and_then(Value::as_str) {
                source_freshness = freshness.to_owned();
            }
            if wait_val.get("outcome").and_then(Value::as_str) == Some("building") {
                compiling = true;
            }
            if let Some(err) = wait_val.get("compile_error").and_then(Value::as_str) {
                compile_error = err.to_owned();
            }
            serving = wait_val.get("serving").cloned();
            rebuild_timing = wait_val.get("rebuild_timing").cloned();
            build_failure = wait_val.get("build_failure").cloned();
        }
    } else if let Some(active) = &generation {
        serving = Some(json!({
            "generation": active.number,
            "pid": pid,
            "contract_revision": active.identity.contract_revision,
            "implementation_revision": active.identity.implementation_revision,
            "build_input_digest": active.identity.build_input_digest,
            "framework_source_digest": "",
            "source_snapshot_digest": "",
            "published_at": crate::host::stamp(OffsetDateTime::now_utc()),
        }));
    }

    let schema_revision = if snap.status_schema.is_empty() {
        DEFAULT_STATUS_SCHEMA
    } else {
        snap.status_schema.as_str()
    };
    let app_id = snap.default_app_id();
    let session_status = if running { "running" } else { "starting" };

    let mut out = json!({
        "kind": "scenery.dev-runtime.status",
        "schema_revision": schema_revision,
        "app_id": app_id,
        "app_root": snap.app_root,
        "running": running,
        "session_status": session_status,
        "compiling": compiling,
        "pid": pid,
        "routes": routes,
        "service_processes": service_processes,
        "source_freshness": source_freshness,
    });
    if !snap.app.is_empty() {
        out["base_app_id"] = Value::String(snap.app.clone());
    }
    if !snap.session_id.is_empty() {
        out["session_id"] = Value::String(snap.session_id.clone());
    }
    if !compile_error.is_empty() {
        out["compile_error"] = Value::String(compile_error);
    }
    if let Some(serving) = serving {
        out["serving"] = serving;
    }
    if let Some(timing) = rebuild_timing {
        out["rebuild_timing"] = timing;
    }
    if let Some(failure) = build_failure {
        out["build_failure"] = failure;
    }
    let signal = |name: &str| {
        let available = snap.victoria_enabled
            && snap
                .victoria_urls
                .get(name)
                .is_some_and(|u| !u.trim().is_empty());
        json!({
            "enabled": snap.victoria_enabled,
            "available": available,
            "status": if available { "ready" } else if snap.victoria_enabled { "unavailable" } else { "disabled" },
        })
    };
    out["observability"] = json!({
        "enabled": snap.victoria_enabled,
        "metrics": signal("metrics"),
        "logs": signal("logs"),
        "traces": signal("traces"),
        "export": {
            "dropped": 0,
            "failed": 0,
            "trace_buffer_dropped_events": 0,
        }
    });
    Ok(out)
}

// ---------------------------------------------------------------------------
// PostgreSQL inspection & db/query
// ---------------------------------------------------------------------------

fn parse_pg_target(schema: &str, table: &str) -> std::result::Result<(String, String), RpcErr> {
    let mut table = table.trim().to_owned();
    let mut schema = schema.trim().to_owned();
    if schema.is_empty()
        && let Some((s, t)) = table.split_once('.')
    {
        schema = s.to_owned();
        table = t.to_owned();
    }
    if schema.is_empty() {
        schema = "scenery".to_owned();
    }
    if table.is_empty() {
        return Err(RpcErr::plain("postgres table is required"));
    }
    Ok((schema, table))
}

fn quote_pg_ident(value: &str) -> String {
    format!("\"{}\"", value.replace('"', "\"\""))
}

async fn connect_pg(
    cancel: &CancellationToken,
) -> std::result::Result<(tokio_postgres::Client, tokio::task::JoinHandle<()>), RpcErr> {
    tokio::select! {
        biased;
        () = cancel.cancelled() => Err(RpcErr::plain("context canceled")),
        res = crate::durable::connect() => res.map_err(|e| RpcErr::plain(e.to_string())),
    }
}

async fn cancel_pg_query(token: tokio_postgres::CancelToken) {
    let use_tls = std::env::var("DATABASE_URL")
        .ok()
        .and_then(|url| url.parse::<tokio_postgres::Config>().ok())
        .is_some_and(|cfg| cfg.get_ssl_mode() != tokio_postgres::config::SslMode::Disable);
    let _ = tokio::time::timeout(Duration::from_secs(2), async move {
        if use_tls {
            let tls = tokio_postgres_rustls::MakeRustlsConnect::with_native_certs()
                .map(|(connector, _)| connector)
                .unwrap_or_else(|_| tokio_postgres_rustls::MakeRustlsConnect::with_webpki_roots());
            let _ = token.cancel_query(tls).await;
        } else {
            let _ = token.cancel_query(tokio_postgres::NoTls).await;
        }
    })
    .await;
}

async fn handle_postgres_tables(cancel: CancellationToken) -> std::result::Result<Value, RpcErr> {
    let (client, driver) = connect_pg(&cancel).await?;
    let cancel_token = client.cancel_token();
    let sql = "SELECT n.nspname,
       c.relname,
       CASE c.relkind WHEN 'v' THEN 'view' WHEN 'm' THEN 'materialized_view' ELSE 'table' END,
       GREATEST(c.reltuples::bigint, 0)
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p', 'v', 'm')
  AND (n.nspname = 'scenery' OR n.nspname NOT LIKE 'pg_%' AND n.nspname <> 'information_schema' AND n.nspname <> 'public')
ORDER BY n.nspname, c.relname";
    let res = tokio::select! {
        biased;
        () = cancel.cancelled() => {
            cancel_pg_query(cancel_token).await;
            driver.abort();
            return Err(RpcErr::plain("context canceled"));
        }
        rows = client.query(sql, &[]) => rows,
    };
    driver.abort();
    let rows = res.map_err(|e| RpcErr::plain(e.to_string()))?;
    let mut out = Vec::with_capacity(rows.len());
    for row in rows {
        let schema: String = row.get(0);
        let relname: String = row.get(1);
        let kind: String = row.get(2);
        let row_count: i64 = row.get(3);
        let mut item = json!({
            "schema": schema,
            "name": format!("{schema}.{relname}"),
            "type": kind,
        });
        if row_count != 0 {
            item["row_count"] = json!(row_count);
        }
        out.push(item);
    }
    Ok(Value::Array(out))
}

async fn handle_postgres_schema(
    schema: &str,
    table: &str,
    cancel: CancellationToken,
) -> std::result::Result<Value, RpcErr> {
    let (client, driver) = connect_pg(&cancel).await?;
    let cancel_token = client.cancel_token();
    let sql = "SELECT c.column_name,
       c.data_type,
       c.is_nullable = 'NO',
       EXISTS (
         SELECT 1
         FROM information_schema.table_constraints tc
         JOIN information_schema.key_column_usage kcu
           ON kcu.constraint_name = tc.constraint_name
          AND kcu.table_schema = tc.table_schema
          AND kcu.table_name = tc.table_name
         WHERE tc.constraint_type = 'PRIMARY KEY'
           AND tc.table_schema = c.table_schema
           AND tc.table_name = c.table_name
           AND kcu.column_name = c.column_name
       )
FROM information_schema.columns c
WHERE c.table_schema = $1 AND c.table_name = $2
ORDER BY c.ordinal_position";
    let query_params: &[&(dyn ToSql + Sync)] = &[&schema, &table];
    let res = tokio::select! {
        biased;
        () = cancel.cancelled() => {
            cancel_pg_query(cancel_token).await;
            driver.abort();
            return Err(RpcErr::plain("context canceled"));
        }
        rows = client.query(sql, query_params) => rows,
    };
    driver.abort();
    let rows = res.map_err(|e| RpcErr::plain(e.to_string()))?;
    let mut out = Vec::with_capacity(rows.len());
    for row in rows {
        let name: String = row.get(0);
        let data_type: String = row.get(1);
        let not_null: bool = row.get(2);
        let primary_key: bool = row.get(3);
        out.push(json!({
            "name": name,
            "type": data_type,
            "not_null": not_null,
            "primary_key": primary_key,
        }));
    }
    Ok(Value::Array(out))
}

async fn handle_postgres_rows(
    schema: &str,
    table: &str,
    limit: usize,
    offset: i64,
    budget: ResultBudget,
    cancel: CancellationToken,
) -> std::result::Result<Value, RpcErr> {
    let sql = format!(
        "SELECT * FROM {}.{} LIMIT $1 OFFSET $2",
        quote_pg_ident(schema),
        quote_pg_ident(table)
    );
    let params = vec![json!(limit as i64), json!(offset)];
    let (columns, rows) = run_budgeted_query(&sql, &params, budget, cancel).await?;
    Ok(json!({
        "columns": columns,
        "rows": rows,
        "limit": limit,
        "offset": offset,
    }))
}

async fn handle_db_query(
    query: &str,
    params: &[Value],
    budget: ResultBudget,
    cancel: CancellationToken,
) -> std::result::Result<Value, RpcErr> {
    let (columns, rows) = run_budgeted_query(query, params, budget, cancel).await?;
    Ok(json!({
        "columns": columns,
        "rows": rows,
    }))
}

async fn run_budgeted_query(
    sql: &str,
    params: &[Value],
    budget: ResultBudget,
    cancel: CancellationToken,
) -> std::result::Result<(Vec<String>, Vec<Value>), RpcErr> {
    let (client, driver) = connect_pg(&cancel).await?;
    let cancel_token = client.cancel_token();

    let stmt = tokio::select! {
        biased;
        () = cancel.cancelled() => {
            cancel_pg_query(cancel_token).await;
            driver.abort();
            return Err(RpcErr::plain("context canceled"));
        }
        res = client.prepare(sql) => match res {
            Ok(stmt) => stmt,
            Err(err) => {
                driver.abort();
                return Err(RpcErr::plain(err.to_string()));
            }
        }
    };

    let columns: Vec<String> = stmt
        .columns()
        .iter()
        .map(|col| col.name().to_owned())
        .collect();
    let expected_types = stmt.params();
    if params.len() != expected_types.len() {
        driver.abort();
        return Err(RpcErr::plain(format!(
            "query expected {} parameter(s), got {}",
            expected_types.len(),
            params.len()
        )));
    }
    let bound: Vec<JsonSqlParam> = params
        .iter()
        .map(|value| JsonSqlParam(value.clone()))
        .collect();

    let stream = tokio::select! {
        biased;
        () = cancel.cancelled() => {
            cancel_pg_query(cancel_token).await;
            driver.abort();
            return Err(RpcErr::plain("context canceled"));
        }
        res = client.query_raw(&stmt, bound.iter()) => match res {
            Ok(stream) => stream,
            Err(err) => {
                driver.abort();
                return Err(RpcErr::plain(err.to_string()));
            }
        }
    };

    let mut stream = Pin::from(Box::new(stream));
    let mut rows = Vec::new();
    let mut encoded_bytes = 2usize; // "[]"
    let mut cancelled_or_overflowed = false;
    let mut error_result: Option<RpcErr> = None;

    loop {
        let next = tokio::select! {
            biased;
            () = cancel.cancelled() => {
                cancelled_or_overflowed = true;
                error_result = Some(RpcErr::plain("context canceled"));
                break;
            }
            item = stream.next() => item,
        };
        let Some(row_res) = next else {
            break;
        };
        let row = match row_res {
            Ok(row) => row,
            Err(err) => {
                error_result = Some(RpcErr::plain(err.to_string()));
                break;
            }
        };
        if rows.len() == budget.max_rows {
            cancelled_or_overflowed = true;
            error_result = Some(RpcErr::Structured(RuntimeFailure::result_too_large(
                budget,
                rows.len(),
            )));
            break;
        }
        let mut values = Vec::with_capacity(columns.len());
        for idx in 0..columns.len() {
            match row.try_get::<_, PgJsonValue>(idx) {
                Ok(PgJsonValue(val)) => values.push(val),
                Err(err) => {
                    error_result = Some(RpcErr::plain(err.to_string()));
                    break;
                }
            }
        }
        if error_result.is_some() {
            break;
        }
        let row_val = Value::Array(values);
        let encoded_len = serde_json::to_vec(&row_val)
            .map(|v| v.len())
            .map_err(|e| RpcErr::plain(e.to_string()))?;
        encoded_bytes += encoded_len;
        if !rows.is_empty() {
            encoded_bytes += 1;
        }
        if encoded_bytes > budget.max_bytes {
            cancelled_or_overflowed = true;
            error_result = Some(RpcErr::Structured(RuntimeFailure::result_too_large(
                budget,
                rows.len(),
            )));
            break;
        }
        rows.push(row_val);
    }

    drop(stream);
    if cancelled_or_overflowed {
        cancel_pg_query(cancel_token).await;
    }
    driver.abort();

    if let Some(err) = error_result {
        return Err(err);
    }
    Ok((columns, rows))
}

#[derive(Debug)]
struct JsonSqlParam(Value);

impl ToSql for JsonSqlParam {
    fn to_sql(
        &self,
        _ty: &Type,
        out: &mut BytesMut,
    ) -> std::result::Result<IsNull, Box<dyn std::error::Error + Sync + Send>> {
        match &self.0 {
            Value::Null => Ok(IsNull::Yes),
            Value::Bool(b) => {
                out.extend_from_slice(if *b { b"true" } else { b"false" });
                Ok(IsNull::No)
            }
            Value::Number(n) => {
                out.extend_from_slice(n.to_string().as_bytes());
                Ok(IsNull::No)
            }
            Value::String(s) => {
                out.extend_from_slice(s.as_bytes());
                Ok(IsNull::No)
            }
            Value::Array(_) | Value::Object(_) => {
                let encoded = serde_json::to_string(&self.0)?;
                out.extend_from_slice(encoded.as_bytes());
                Ok(IsNull::No)
            }
        }
    }

    fn accepts(_ty: &Type) -> bool {
        true
    }

    fn encode_format(&self, _ty: &Type) -> Format {
        Format::Text
    }

    tokio_postgres::types::to_sql_checked!();
}

struct PgJsonValue(Value);

impl<'a> FromSql<'a> for PgJsonValue {
    fn from_sql(
        ty: &Type,
        raw: &'a [u8],
    ) -> std::result::Result<Self, Box<dyn std::error::Error + Sync + Send>> {
        let value = match *ty {
            Type::BOOL => Value::Bool(<bool as FromSql>::from_sql(ty, raw)?),
            Type::INT2 => json!(<i16 as FromSql>::from_sql(ty, raw)?),
            Type::INT4 => json!(<i32 as FromSql>::from_sql(ty, raw)?),
            Type::INT8 => json!(<i64 as FromSql>::from_sql(ty, raw)?),
            Type::OID => json!(<u32 as FromSql>::from_sql(ty, raw)?),
            Type::FLOAT4 => {
                let v = <f32 as FromSql>::from_sql(ty, raw)?;
                if v.is_finite() {
                    json!(v)
                } else {
                    Value::String(v.to_string())
                }
            }
            Type::FLOAT8 => {
                let v = <f64 as FromSql>::from_sql(ty, raw)?;
                if v.is_finite() {
                    json!(v)
                } else {
                    Value::String(v.to_string())
                }
            }
            Type::JSON | Type::JSONB => <Value as FromSql>::from_sql(ty, raw)?,
            Type::UUID if raw.len() == 16 => Value::String(format_uuid(raw)),
            Type::DATE if raw.len() == 4 => {
                let days = i32::from_be_bytes([raw[0], raw[1], raw[2], raw[3]]);
                let base = Date::from_calendar_date(2000, time::Month::January, 1)?;
                let date = base
                    .checked_add(time::Duration::days(i64::from(days)))
                    .ok_or("date out of range")?;
                Value::String(date.to_string())
            }
            Type::TIMESTAMP | Type::TIMESTAMPTZ if raw.len() == 8 => {
                let micros = i64::from_be_bytes([
                    raw[0], raw[1], raw[2], raw[3], raw[4], raw[5], raw[6], raw[7],
                ]);
                let base = OffsetDateTime::from_unix_timestamp(946_684_800)?; // 2000-01-01T00:00:00Z
                let ts = base + time::Duration::microseconds(micros);
                Value::String(ts.format(&Rfc3339)?)
            }
            Type::NUMERIC => Value::String(decode_pg_numeric(raw)?),
            Type::BOOL_ARRAY => json!(<Vec<Option<bool>> as FromSql>::from_sql(ty, raw)?),
            Type::INT2_ARRAY => json!(<Vec<Option<i16>> as FromSql>::from_sql(ty, raw)?),
            Type::INT4_ARRAY => json!(<Vec<Option<i32>> as FromSql>::from_sql(ty, raw)?),
            Type::INT8_ARRAY => json!(<Vec<Option<i64>> as FromSql>::from_sql(ty, raw)?),
            Type::FLOAT4_ARRAY => json!(<Vec<Option<f32>> as FromSql>::from_sql(ty, raw)?),
            Type::FLOAT8_ARRAY => json!(<Vec<Option<f64>> as FromSql>::from_sql(ty, raw)?),
            Type::TEXT_ARRAY | Type::VARCHAR_ARRAY | Type::NAME_ARRAY | Type::BPCHAR_ARRAY => {
                json!(<Vec<Option<String>> as FromSql>::from_sql(ty, raw)?)
            }
            Type::JSON_ARRAY | Type::JSONB_ARRAY => {
                json!(<Vec<Option<Value>> as FromSql>::from_sql(ty, raw)?)
            }
            _ => Value::String(String::from_utf8_lossy(raw).into_owned()),
        };
        Ok(Self(value))
    }

    fn from_sql_null(
        _ty: &Type,
    ) -> std::result::Result<Self, Box<dyn std::error::Error + Sync + Send>> {
        Ok(Self(Value::Null))
    }

    fn accepts(_ty: &Type) -> bool {
        true
    }
}

fn format_uuid(bytes: &[u8]) -> String {
    format!(
        "{:02x}{:02x}{:02x}{:02x}-{:02x}{:02x}-{:02x}{:02x}-{:02x}{:02x}-{:02x}{:02x}{:02x}{:02x}{:02x}{:02x}",
        bytes[0],
        bytes[1],
        bytes[2],
        bytes[3],
        bytes[4],
        bytes[5],
        bytes[6],
        bytes[7],
        bytes[8],
        bytes[9],
        bytes[10],
        bytes[11],
        bytes[12],
        bytes[13],
        bytes[14],
        bytes[15],
    )
}

fn decode_pg_numeric(raw: &[u8]) -> std::result::Result<String, String> {
    if raw.len() < 8 {
        return Err("invalid numeric payload".into());
    }
    let ndigits = u16::from_be_bytes([raw[0], raw[1]]) as usize;
    let weight = i16::from_be_bytes([raw[2], raw[3]]) as i32;
    let sign = u16::from_be_bytes([raw[4], raw[5]]);
    let dscale = u16::from_be_bytes([raw[6], raw[7]]) as usize;
    match sign {
        0xC000 => return Ok("NaN".into()),
        0xD000 => return Ok("Infinity".into()),
        0xF000 => return Ok("-Infinity".into()),
        0x0000 | 0x4000 => {}
        _ => return Err("unknown numeric sign".into()),
    }
    if raw.len() < 8 + ndigits * 2 {
        return Err("truncated numeric payload".into());
    }
    let mut digits = Vec::with_capacity(ndigits);
    for i in 0..ndigits {
        let off = 8 + i * 2;
        digits.push(u16::from_be_bytes([raw[off], raw[off + 1]]));
    }
    let mut out = String::new();
    if sign == 0x4000 {
        out.push('-');
    }
    if ndigits == 0 {
        out.push('0');
        if dscale > 0 {
            out.push('.');
            for _ in 0..dscale {
                out.push('0');
            }
        }
        return Ok(out);
    }
    if weight < 0 {
        out.push('0');
    } else {
        for idx in 0..=(weight as usize) {
            let group = digits.get(idx).copied().unwrap_or(0);
            if idx == 0 {
                out.push_str(&group.to_string());
            } else {
                out.push_str(&format!("{group:04}"));
            }
        }
    }
    if dscale > 0 {
        out.push('.');
        let mut frac = String::new();
        if weight < -1 {
            for _ in 0..((-weight - 1) as usize) {
                frac.push_str("0000");
            }
        }
        let start = if weight < 0 { 0 } else { (weight + 1) as usize };
        for &group in digits.iter().skip(start) {
            frac.push_str(&format!("{group:04}"));
        }
        while frac.len() < dscale {
            frac.push('0');
        }
        frac.truncate(dscale);
        out.push_str(&frac);
    }
    Ok(out)
}

// ---------------------------------------------------------------------------
// Traces RPC (VictoriaTraces Jaeger API)
// ---------------------------------------------------------------------------

#[derive(Default, Deserialize)]
#[serde(deny_unknown_fields)]
struct TraceRpcParams {
    #[serde(default)]
    app_id: String,
    #[serde(default)]
    trace_id: String,
    #[serde(default)]
    since: String,
    #[serde(default)]
    limit: i64,
    #[serde(default)]
    service: String,
    #[serde(default)]
    endpoint: String,
    #[serde(default)]
    status: String,
}

#[derive(Deserialize)]
struct JaegerResponse {
    #[serde(default)]
    data: Vec<JaegerTrace>,
}

#[derive(Deserialize)]
struct JaegerTrace {
    #[serde(default, rename = "traceID")]
    trace_id: String,
    #[serde(default)]
    spans: Vec<JaegerSpan>,
    #[serde(default)]
    processes: HashMap<String, JaegerProcess>,
}

#[derive(Deserialize)]
struct JaegerProcess {
    #[serde(default, rename = "serviceName")]
    service_name: String,
}

#[derive(Deserialize)]
struct JaegerSpan {
    #[serde(default, rename = "traceID")]
    trace_id: String,
    #[serde(default, rename = "spanID")]
    span_id: String,
    #[serde(default, rename = "operationName")]
    operation_name: String,
    #[serde(default)]
    references: Vec<JaegerReference>,
    #[serde(default, rename = "startTime")]
    start_time: i64,
    #[serde(default)]
    duration: i64,
    #[serde(default, rename = "processID")]
    process_id: String,
    #[serde(default)]
    tags: Vec<JaegerTag>,
    #[serde(default)]
    logs: Vec<JaegerLog>,
}

#[derive(Deserialize)]
struct JaegerReference {
    #[serde(default, rename = "spanID")]
    span_id: String,
}

#[derive(Deserialize)]
struct JaegerTag {
    #[serde(default)]
    key: String,
    #[serde(default)]
    value: Value,
}

#[derive(Deserialize)]
struct JaegerLog {
    #[serde(default)]
    timestamp: i64,
    #[serde(default)]
    fields: Vec<JaegerTag>,
}

#[derive(Clone, Serialize)]
struct TraceSummary {
    #[serde(skip_serializing_if = "String::is_empty")]
    invocation_id: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    execution_id: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    module: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    runtime: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    error_code: String,
    trace_id: String,
    span_id: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    session_id: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    app_root_hash: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    branch: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    worktree: String,
    #[serde(rename = "type")]
    trace_type: String,
    is_root: bool,
    is_error: bool,
    started_at: String,
    duration_nanos: u64,
    #[serde(skip_serializing_if = "String::is_empty")]
    service_name: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    endpoint_name: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    message_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    parent_span_id: Option<String>,
    #[serde(skip_serializing_if = "is_zero_u64")]
    generation: u64,
    #[serde(skip_serializing_if = "String::is_empty")]
    build_input_digest: String,
    #[serde(skip)]
    started_micros: i64,
}

fn is_zero_u64(v: &u64) -> bool {
    *v == 0
}

#[derive(Serialize)]
struct TraceDetailEvent {
    time: String,
    name: String,
    data: Value,
}

#[derive(Serialize)]
struct TraceSpanDetail {
    #[serde(flatten)]
    summary: TraceSummary,
    events: Vec<TraceDetailEvent>,
}

async fn handle_traces_rpc(
    host: &Arc<Host>,
    method: &str,
    raw_params: Option<Value>,
    cancel: CancellationToken,
) -> std::result::Result<Value, RpcErr> {
    let params: TraceRpcParams = decode_params(raw_params)?;
    if params.app_id.trim().is_empty() {
        return Err(RpcErr::plain("select a registered app"));
    }
    if params.limit < 0
        || params.limit > 500
        || (!params.status.is_empty() && params.status != "ok" && params.status != "error")
    {
        return Err(RpcErr::plain(
            "invalid trace filters: limit must be 1-500 and status ok or error",
        ));
    }
    if method == "traces/get" {
        if params.trace_id.len() != 32 || !params.trace_id.bytes().all(|b| b.is_ascii_hexdigit()) {
            return Err(RpcErr::plain("trace_id must be 32 hexadecimal characters"));
        }
    } else if !params.trace_id.is_empty() {
        return Err(RpcErr::plain("use traces/get to select a trace"));
    }
    let since_dt = if params.since.trim().is_empty() {
        None
    } else {
        Some(
            OffsetDateTime::parse(params.since.trim(), &Rfc3339)
                .map_err(|e| RpcErr::plain(format!("invalid params: {e}")))?,
        )
    };
    let snap = validate_app_id(host, &params.app_id, true)?;
    if snap.session_id.is_empty() {
        return Err(RpcErr::plain("selected application has no runtime session"));
    }
    if snap.victoria_traces_url.trim().is_empty() {
        return Err(RpcErr::Structured(RuntimeFailure::capability_unavailable(
            "trace backend unavailable",
        )));
    }
    let limits = host
        .dev_router
        .as_ref()
        .map(|r| r.admission().limits)
        .unwrap_or_default();
    let budget = limits.trace_budget();
    let app_id = if !snap.app.is_empty() {
        snap.app.as_str()
    } else {
        snap.session_id.as_str()
    };
    let limit = if params.limit == 0 {
        100usize
    } else {
        params.limit as usize
    };
    let base_url = snap.victoria_traces_url.trim_end_matches('/');

    let result = if method == "traces/get" {
        let url = format!(
            "{base_url}/select/jaeger/api/traces/{}",
            percent_encoding::utf8_percent_encode(
                &params.trace_id,
                percent_encoding::NON_ALPHANUMERIC
            )
        );
        let traces = match fetch_jaeger(&url, budget, &cancel).await {
            Ok(Some(traces)) => traces,
            Ok(None) => {
                return Ok(json!({
                    "trace_id": params.trace_id,
                    "spans": [],
                }));
            }
            Err(err) => return Err(err),
        };
        let mut spans = Vec::new();
        for trace in &traces {
            for span in &trace.spans {
                if !jaeger_span_app_matches(app_id, trace, span) {
                    continue;
                }
                let Some(summary) = summary_from_jaeger_span(trace, span) else {
                    continue;
                };
                if summary.trace_id != params.trace_id || summary.session_id != snap.session_id {
                    continue;
                }
                let mut events = Vec::new();
                for entry in &span.logs {
                    let fields = jaeger_tags_map(&entry.fields);
                    let data = match fields.get("scenery.event") {
                        Some(Value::Object(obj)) => Value::Object(obj.clone()),
                        Some(Value::String(raw)) => match serde_json::from_str::<Value>(raw) {
                            Ok(Value::Object(obj)) => Value::Object(obj),
                            _ => continue,
                        },
                        _ => json!({}),
                    };
                    let time_str = format_micros_rfc3339(entry.timestamp);
                    events.push(TraceDetailEvent {
                        time: time_str,
                        name: tag_string(&fields, "event"),
                        data,
                    });
                }
                spans.push(TraceSpanDetail { summary, events });
            }
        }
        spans.sort_by_key(|s| s.summary.started_micros);
        if spans.len() > budget.max_rows {
            return Err(RpcErr::Structured(RuntimeFailure::result_too_large(
                budget, 0,
            )));
        }
        json!({
            "trace_id": params.trace_id,
            "spans": spans,
        })
    } else {
        let start_dt = since_dt.unwrap_or_else(|| {
            OffsetDateTime::now_utc() - time::Duration::seconds(DEFAULT_TRACE_SINCE_SECS)
        });
        let start_us = (start_dt.unix_timestamp_nanos() / 1_000) as i64;
        let end_us = (OffsetDateTime::now_utc().unix_timestamp_nanos() / 1_000) as i64;
        let fetch_limit = limit.min(MAX_JAEGER_TRACE_LIMIT);
        let mut url = url::Url::parse(&format!("{base_url}/select/jaeger/api/traces"))
            .map_err(|e| RpcErr::plain(e.to_string()))?;
        {
            let mut pairs = url.query_pairs_mut();
            if !app_id.is_empty() {
                pairs.append_pair("service", app_id);
            }
            pairs.append_pair("limit", &fetch_limit.to_string());
            pairs.append_pair("start", &start_us.to_string());
            pairs.append_pair("end", &end_us.to_string());
        }
        let traces = match fetch_jaeger(url.as_str(), budget, &cancel).await {
            Ok(Some(traces)) => traces,
            Ok(None) => return Ok(json!({ "traces": [] })),
            Err(err) => return Err(err),
        };
        let since_us = since_dt.map(|dt| (dt.unix_timestamp_nanos() / 1_000) as i64);
        let mut items = Vec::new();
        for trace in &traces {
            for span in &trace.spans {
                if !jaeger_span_app_matches(app_id, trace, span) {
                    continue;
                }
                let Some(summary) = summary_from_jaeger_span(trace, span) else {
                    continue;
                };
                if summary.session_id != snap.session_id {
                    continue;
                }
                if !params.service.is_empty() && summary.service_name != params.service {
                    continue;
                }
                if !params.endpoint.is_empty()
                    && summary.endpoint_name.as_deref() != Some(params.endpoint.as_str())
                {
                    continue;
                }
                if params.status == "ok" && summary.is_error {
                    continue;
                }
                if params.status == "error" && !summary.is_error {
                    continue;
                }
                if let Some(min_us) = since_us
                    && summary.started_micros < min_us
                {
                    continue;
                }
                if !summary.is_root {
                    continue;
                }
                items.push(summary);
            }
        }
        items.sort_by(|a, b| b.started_micros.cmp(&a.started_micros));
        items.truncate(limit);
        json!({ "traces": items })
    };

    let encoded_len = serde_json::to_vec(&result)
        .map(|v| v.len())
        .map_err(|e| RpcErr::plain(e.to_string()))?;
    if encoded_len > budget.max_bytes {
        return Err(RpcErr::Structured(RuntimeFailure::result_too_large(
            budget, 0,
        )));
    }
    Ok(result)
}

async fn fetch_jaeger(
    url: &str,
    budget: ResultBudget,
    cancel: &CancellationToken,
) -> std::result::Result<Option<Vec<JaegerTrace>>, RpcErr> {
    let response = tokio::select! {
        biased;
        () = cancel.cancelled() => return Err(RpcErr::plain("context canceled")),
        res = TRACE_HTTP_CLIENT.get(url).send() => match res {
            Ok(resp) => resp,
            Err(err) => {
                return Err(RpcErr::Structured(RuntimeFailure::internal(
                    format!("trace backend query failed: {err}"),
                    None,
                )));
            }
        }
    };
    if response.status() == reqwest::StatusCode::NOT_FOUND {
        return Ok(None);
    }
    if !response.status().is_success() {
        return Err(RpcErr::Structured(RuntimeFailure::internal(
            format!("VictoriaTraces query failed: {}", response.status()),
            None,
        )));
    }
    let mut buf = Vec::new();
    let mut stream = response.bytes_stream();
    loop {
        let next = tokio::select! {
            biased;
            () = cancel.cancelled() => return Err(RpcErr::plain("context canceled")),
            item = stream.next() => item,
        };
        let Some(chunk) = next else { break };
        let chunk = chunk.map_err(|e| {
            RpcErr::Structured(RuntimeFailure::internal(
                format!("read VictoriaTraces response: {e}"),
                None,
            ))
        })?;
        if buf.len().saturating_add(chunk.len()) > MAX_TRACE_FETCH_BYTES {
            return Err(RpcErr::Structured(RuntimeFailure::result_too_large(
                budget, 0,
            )));
        }
        buf.extend_from_slice(&chunk);
    }
    let payload: JaegerResponse = serde_json::from_slice(&buf).map_err(|e| {
        RpcErr::Structured(RuntimeFailure::internal(
            format!("decode VictoriaTraces response: {e}"),
            None,
        ))
    })?;
    if payload.data.is_empty() {
        return Ok(None);
    }
    Ok(Some(payload.data))
}

fn jaeger_tags_map(tags: &[JaegerTag]) -> HashMap<&str, &Value> {
    let mut map = HashMap::with_capacity(tags.len());
    for tag in tags {
        map.insert(tag.key.as_str(), &tag.value);
    }
    map
}

fn tag_string(tags: &HashMap<&str, &Value>, key: &str) -> String {
    match tags.get(key) {
        Some(Value::String(s)) => s.clone(),
        Some(Value::Number(n)) => n.to_string(),
        Some(Value::Bool(b)) => b.to_string(),
        _ => String::new(),
    }
}

fn tag_bool(tags: &HashMap<&str, &Value>, key: &str) -> bool {
    match tags.get(key) {
        Some(Value::Bool(b)) => *b,
        Some(Value::String(s)) => s.eq_ignore_ascii_case("true"),
        _ => false,
    }
}

fn jaeger_span_app_matches(app_id: &str, trace: &JaegerTrace, span: &JaegerSpan) -> bool {
    if app_id.is_empty() {
        return true;
    }
    let tags = jaeger_tags_map(&span.tags);
    tag_string(&tags, "scenery.application_id") == app_id
        && trace
            .processes
            .get(&span.process_id)
            .is_some_and(|p| p.service_name == app_id)
}

fn format_micros_rfc3339(micros: i64) -> String {
    let nanos = i128::from(micros) * 1_000;
    OffsetDateTime::from_unix_timestamp_nanos(nanos)
        .ok()
        .and_then(|dt| dt.format(&Rfc3339).ok())
        .unwrap_or_else(|| "1970-01-01T00:00:00Z".into())
}

fn summary_from_jaeger_span(trace: &JaegerTrace, span: &JaegerSpan) -> Option<TraceSummary> {
    let trace_id = if !span.trace_id.is_empty() {
        span.trace_id.clone()
    } else {
        trace.trace_id.clone()
    };
    if trace_id.is_empty() || span.span_id.is_empty() {
        return None;
    }
    let tags = jaeger_tags_map(&span.tags);
    let mut service_name = tag_string(&tags, "scenery.service");
    if service_name.is_empty()
        && let Some(proc) = trace.processes.get(&span.process_id)
    {
        service_name = proc.service_name.clone();
    }
    let endpoint_raw = {
        let explicit = tag_string(&tags, "scenery.endpoint");
        if !explicit.is_empty() {
            explicit
        } else {
            span.operation_name
                .rsplit_once('.')
                .map(|(_, tail)| tail.to_owned())
                .unwrap_or_default()
        }
    };
    let endpoint_name = (!endpoint_raw.is_empty()).then_some(endpoint_raw);
    let message_raw = tag_string(&tags, "scenery.message_id");
    let message_id = (!message_raw.is_empty()).then_some(message_raw);
    let generation = tag_string(&tags, "scenery.generation")
        .parse::<u64>()
        .unwrap_or(0);
    let mut is_root = tag_bool(&tags, "scenery.is_root") || span.references.is_empty();
    let mut parent_span_id = None;
    for r in &span.references {
        if !r.span_id.is_empty() {
            parent_span_id = Some(r.span_id.clone());
            is_root = tag_bool(&tags, "scenery.is_root");
            break;
        }
    }
    let trace_type = {
        let t = tag_string(&tags, "scenery.trace.type");
        if t.is_empty() { "REQUEST".into() } else { t }
    };
    let is_error = tag_bool(&tags, "scenery.is_error")
        || tag_bool(&tags, "error")
        || tag_string(&tags, "otel.status_code") == "ERROR";

    Some(TraceSummary {
        invocation_id: tag_string(&tags, "invocation_id"),
        execution_id: tag_string(&tags, "execution_id"),
        module: tag_string(&tags, "module"),
        runtime: tag_string(&tags, "runtime"),
        error_code: tag_string(&tags, "error_code"),
        trace_id,
        span_id: span.span_id.clone(),
        session_id: tag_string(&tags, "scenery.session_id"),
        app_root_hash: tag_string(&tags, "scenery.app_root_hash"),
        branch: tag_string(&tags, "scenery.branch"),
        worktree: tag_string(&tags, "scenery.worktree"),
        trace_type,
        is_root,
        is_error,
        started_at: format_micros_rfc3339(span.start_time),
        duration_nanos: (span.duration.max(0) as u64).saturating_mul(1_000),
        service_name,
        endpoint_name,
        message_id,
        parent_span_id,
        generation,
        build_input_digest: tag_string(&tags, "scenery.build_input_digest"),
        started_micros: span.start_time,
    })
}

// ---------------------------------------------------------------------------
// Storage RPC (`storage/*`) & HTTP transfer (`/runtime/storage`)
// ---------------------------------------------------------------------------

#[derive(Deserialize)]
struct StorageCliEnvelope {
    ok: bool,
    #[serde(default)]
    result: Value,
    #[serde(default)]
    failure: Option<RuntimeFailure>,
}

async fn handle_storage_rpc(
    host: &Arc<Host>,
    method: &str,
    raw_params: Option<Value>,
    cancel: CancellationToken,
) -> std::result::Result<Value, RpcErr> {
    let Some(router) = &host.dev_router else {
        return Err(RpcErr::Structured(RuntimeFailure::storage_invalid(
            "storage runtime is unavailable",
        )));
    };
    let snap = router.runtime_snapshot();
    let Some(params_val) = raw_params.filter(|v| v.is_object()) else {
        return Err(RpcErr::Structured(RuntimeFailure::storage_invalid(
            "malformed storage request",
        )));
    };
    let encoded = serde_json::to_vec(&params_val).map_err(|_| {
        RpcErr::Structured(RuntimeFailure::storage_invalid("malformed storage request"))
    })?;
    if encoded.len() > MAX_STORAGE_RPC_BYTES {
        return Err(RpcErr::Structured(RuntimeFailure::storage_invalid(
            "storage request exceeds 64 KiB",
        )));
    }
    let app_id = params_val
        .get("app_id")
        .and_then(Value::as_str)
        .map(str::trim)
        .unwrap_or("");
    if app_id.is_empty() {
        return Err(RpcErr::Structured(RuntimeFailure::storage_invalid(
            "select a registered app",
        )));
    }
    if app_id != snap.session_id && app_id != snap.app {
        return Err(RpcErr::Structured(RuntimeFailure {
            code: "ownership".into(),
            diagnostic: "SCN8005".into(),
            message: "selected dashboard app is unavailable".into(),
            details: None,
            report_token: None,
        }));
    }
    if snap.cli.trim().is_empty() {
        return Err(RpcErr::Structured(RuntimeFailure::internal(
            "storage CLI helper is not configured",
            None,
        )));
    }

    let mut cmd = Command::new(&snap.cli);
    cmd.arg("worker-storage-rpc")
        .arg(&snap.app_root)
        .arg(method)
        .stdin(std::process::Stdio::piped())
        .stdout(std::process::Stdio::piped())
        .stderr(std::process::Stdio::piped())
        .kill_on_drop(true);
    apply_cli_env(&mut cmd, &snap.cli_environment);

    let mut child = cmd.spawn().map_err(|e| {
        RpcErr::Structured(RuntimeFailure::internal(
            format!("spawn storage helper: {e}"),
            None,
        ))
    })?;
    if let Some(mut stdin) = child.stdin.take() {
        let _ = stdin.write_all(&encoded).await;
        let _ = stdin.shutdown().await;
    }

    let output = tokio::select! {
        biased;
        () = cancel.cancelled() => {
            return Err(RpcErr::plain("context canceled"));
        }
        res = child.wait_with_output() => res.map_err(|e| {
            RpcErr::Structured(RuntimeFailure::internal(
                format!("storage helper failed: {e}"),
                None,
            ))
        })?,
    };

    let envelope: StorageCliEnvelope = serde_json::from_slice(&output.stdout).map_err(|e| {
        let stderr = String::from_utf8_lossy(&output.stderr);
        RpcErr::Structured(RuntimeFailure::internal(
            format!("storage helper output invalid ({e}): {}", stderr.trim()),
            None,
        ))
    })?;
    if envelope.ok {
        Ok(envelope.result)
    } else if let Some(failure) = envelope.failure {
        Err(RpcErr::Structured(failure))
    } else {
        Err(RpcErr::Structured(RuntimeFailure::internal(
            "storage helper returned an error without details",
            None,
        )))
    }
}

#[derive(Serialize)]
struct StorageHttpRequestHeader {
    protocol_version: u32,
    method: String,
    query: String,
    headers: BTreeMap<String, Vec<String>>,
    session_id: String,
    base_app_id: String,
}

#[derive(Deserialize)]
struct StorageHttpResponseHeader {
    status: u16,
    #[serde(default)]
    headers: BTreeMap<String, Vec<String>>,
}

/// Handles `/runtime/storage` and `/__scenery/storage` (`GET`, `HEAD`, `PUT`) natively.
pub(crate) async fn handle_storage_transfer(host: &Arc<Host>, request: Request<Incoming>) -> Reply {
    let Some(router) = &host.dev_router else {
        return empty(StatusCode::NOT_FOUND);
    };
    let snap = router.runtime_snapshot();
    let req_host = extract_host(&request);
    let origin = request
        .headers()
        .get("origin")
        .and_then(|v| v.to_str().ok());
    let custom_header_ok = request
        .headers()
        .get("x-app-storage-request")
        .and_then(|v| v.to_str().ok())
        == Some("1");
    if !is_allowed_ws_origin(&req_host, origin, snap.lease_port, &snap.allowed_hosts)
        || !custom_header_ok
    {
        return storage_permission_denied_reply();
    }
    let method = request.method().clone();
    if method != Method::GET && method != Method::HEAD && method != Method::PUT {
        let mut reply = empty(StatusCode::METHOD_NOT_ALLOWED);
        header(reply.headers_mut(), "cache-control", "no-store");
        header(reply.headers_mut(), "x-content-type-options", "nosniff");
        header(reply.headers_mut(), "allow", "GET, HEAD, PUT");
        return reply;
    }
    if snap.cli.trim().is_empty() {
        let mut reply = json_reply(
            StatusCode::INTERNAL_SERVER_ERROR,
            &json!({
                "code": "internal",
                "message": "storage CLI helper is not configured",
            }),
        );
        header(reply.headers_mut(), "cache-control", "no-store");
        header(reply.headers_mut(), "x-content-type-options", "nosniff");
        return reply;
    }

    let mut req_headers: BTreeMap<String, Vec<String>> = BTreeMap::new();
    for (name, value) in request.headers() {
        if let Ok(val) = value.to_str() {
            req_headers
                .entry(name.as_str().to_owned())
                .or_default()
                .push(val.to_owned());
        }
    }
    let meta = StorageHttpRequestHeader {
        protocol_version: 2,
        method: method.as_str().to_owned(),
        query: request.uri().query().unwrap_or("").to_owned(),
        headers: req_headers,
        session_id: snap.session_id.clone(),
        base_app_id: snap.app.clone(),
    };
    let Ok(mut header_line) = serde_json::to_vec(&meta) else {
        return storage_internal_reply("encode storage transfer header");
    };
    header_line.push(b'\n');

    let mut cmd = Command::new(&snap.cli);
    cmd.arg("worker-storage-http-v2")
        .arg(&snap.app_root)
        .stdin(std::process::Stdio::piped())
        .stdout(std::process::Stdio::piped())
        .stderr(std::process::Stdio::null())
        .kill_on_drop(true);
    apply_cli_env(&mut cmd, &snap.cli_environment);

    let mut child = match cmd.spawn() {
        Ok(child) => child,
        Err(err) => return storage_internal_reply(&format!("spawn storage transfer: {err}")),
    };
    let Some(mut stdin) = child.stdin.take() else {
        return storage_internal_reply("storage transfer missing stdin");
    };
    let Some(stdout) = child.stdout.take() else {
        return storage_internal_reply("storage transfer missing stdout");
    };

    let mut incoming_body = request.into_body();
    tokio::spawn(async move {
        if stdin.write_all(&header_line).await.is_err() {
            return;
        }
        // Length-prefixed body chunks with an explicit 0-length end marker so
        // an aborted HTTP upload closes stdin without the terminator and causes
        // worker-storage-http to reject the truncated stream before committing.
        let mut complete = true;
        while let Some(frame) = incoming_body.frame().await {
            let Ok(frame) = frame else {
                complete = false;
                break;
            };
            if let Ok(data) = frame.into_data()
                && !data.is_empty()
            {
                let mut offset = 0usize;
                while offset < data.len() {
                    let end = (offset + (1 << 20)).min(data.len());
                    let chunk = &data[offset..end];
                    let len = (chunk.len() as u32).to_be_bytes();
                    if stdin.write_all(&len).await.is_err() || stdin.write_all(chunk).await.is_err()
                    {
                        complete = false;
                        break;
                    }
                    offset = end;
                }
                if !complete {
                    break;
                }
            }
        }
        if complete {
            let _ = stdin.write_all(&0u32.to_be_bytes()).await;
        }
        let _ = stdin.shutdown().await;
    });

    let mut reader = BufReader::new(stdout);
    let mut line = String::new();
    match reader.read_line(&mut line).await {
        Ok(0) | Err(_) => {
            let _ = child.kill().await;
            return storage_internal_reply("storage transfer helper exited without response");
        }
        Ok(_) => {}
    }
    let resp_meta: StorageHttpResponseHeader = match serde_json::from_str(&line) {
        Ok(meta) => meta,
        Err(err) => {
            let _ = child.kill().await;
            return storage_internal_reply(&format!("decode storage transfer header: {err}"));
        }
    };
    let status =
        StatusCode::from_u16(resp_meta.status).unwrap_or(StatusCode::INTERNAL_SERVER_ERROR);

    let stream = ReaderStream::new(ChildStdoutReader {
        reader,
        _child: child,
    })
    .map(|chunk| chunk.map(Frame::data));
    let mut reply = Response::new(StreamBody::new(stream).boxed_unsync());
    *reply.status_mut() = status;
    for (name, values) in resp_meta.headers {
        if let Ok(header_name) = HeaderName::from_bytes(name.as_bytes()) {
            for val in values {
                if let Ok(header_val) = HeaderValue::from_str(&val) {
                    reply.headers_mut().append(header_name.clone(), header_val);
                }
            }
        }
    }
    header(reply.headers_mut(), "cache-control", "no-store");
    header(reply.headers_mut(), "x-content-type-options", "nosniff");
    reply
}

struct ChildStdoutReader {
    reader: BufReader<tokio::process::ChildStdout>,
    _child: tokio::process::Child,
}

impl AsyncRead for ChildStdoutReader {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut std::task::Context<'_>,
        buf: &mut tokio::io::ReadBuf<'_>,
    ) -> std::task::Poll<io::Result<()>> {
        Pin::new(&mut self.reader).poll_read(cx, buf)
    }
}

fn storage_permission_denied_reply() -> Reply {
    let mut reply = json_reply(
        StatusCode::FORBIDDEN,
        &json!({
            "code": "permission_denied",
            "message": "permission denied",
        }),
    );
    header(reply.headers_mut(), "cache-control", "no-store");
    header(reply.headers_mut(), "x-content-type-options", "nosniff");
    reply
}

fn storage_internal_reply(message: &str) -> Reply {
    let mut reply = json_reply(
        StatusCode::INTERNAL_SERVER_ERROR,
        &json!({
            "code": "internal",
            "message": message,
        }),
    );
    header(reply.headers_mut(), "cache-control", "no-store");
    header(reply.headers_mut(), "x-content-type-options", "nosniff");
    reply
}

fn apply_cli_env(cmd: &mut Command, entries: &[String]) {
    if entries.is_empty() {
        return;
    }
    cmd.env_clear();
    for entry in entries {
        if let Some((k, v)) = entry.split_once('=') {
            cmd.env(k, v);
        }
    }
}

/// Extracts `scheme://host[:port]` from an OTLP endpoint URL.
pub(crate) fn origin_from_endpoint(raw: &str) -> Option<String> {
    let url = url::Url::parse(raw.trim()).ok()?;
    let host = url.host_str()?;
    let origin = match url.port() {
        Some(port) => format!("{}://{host}:{port}", url.scheme()),
        None => format!("{}://{host}", url.scheme()),
    };
    Some(origin)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::dev_router::{Config, DevRouter, RouteEntry, serve};
    use crate::host::Mode;
    use crate::plan::Bundle;
    use tokio::net::{TcpListener, TcpStream};
    use tokio::sync::watch;

    fn test_host_with_runtime(config: Config) -> Arc<Host> {
        let bundle: Bundle = serde_json::from_value(json!({
            "version": 1,
            "contract_revision": "rev-1",
            "programs": [],
            "reports": { "schema_revision": "sha256:fixture", "producer_version": "test" },
            "host": { "Name": "test-app", "Workers": [] },
            "types": {},
            "host_config_keys": []
        }))
        .expect("bundle");
        let (_, generation) = watch::channel(None);
        let router = Arc::new(DevRouter::new(config).expect("dev router"));
        let host = Host::new(
            bundle,
            json!({}),
            crate::otlp::Export::local(Default::default()).expect("export"),
            "Bearer test".into(),
            Mode::Test,
            (
                CancellationToken::new(),
                crate::assistant::Gateway::new(None, None, &[]).expect("gateway"),
            ),
            generation,
        )
        .expect("host")
        .with_dev_router(router);
        Arc::new(host)
    }

    async fn spawn_router(config: Config) -> (String, Arc<Host>, CancellationToken) {
        let listener = TcpListener::bind("127.0.0.1:0").await.expect("bind");
        let port = listener.local_addr().expect("addr").port();
        let mut cfg = config;
        cfg.lease_port = port;
        cfg.base_url = format!("http://localhost:{port}");
        let host = test_host_with_runtime(cfg);
        let stop = CancellationToken::new();
        let h = host.clone();
        let s = stop.clone();
        tokio::spawn(async move {
            let _ = serve(listener, h, s).await;
        });
        (format!("127.0.0.1:{port}"), host, stop)
    }

    fn base_config() -> Config {
        Config {
            fd: -1,
            lease_port: 0,
            base_url: String::new(),
            session_id: "sess-123".into(),
            app: "demo".into(),
            app_root: "/tmp/demo".into(),
            worktree: "main".into(),
            redirect_url: String::new(),
            allowed_hosts: vec![],
            dashboard_addr: String::new(),
            spec_revision: "1".into(),
            producer: Value::Null,
            frontend_csp: None,
            routes: vec![RouteEntry {
                name: "api".into(),
                kind: "api".into(),
                path: "/api".into(),
                strip_prefix: "/api".into(),
                url: "http://localhost:4920/api".into(),
                backend: "api".into(),
                upstream: String::new(),
            }],
            status_schema: DEFAULT_STATUS_SCHEMA.into(),
            victoria_traces_url: String::new(),
            victoria_urls: BTreeMap::new(),
            victoria_enabled: false,
            cli: String::new(),
            cli_environment: vec![],
        }
    }

    async fn connect_ws(addr: &str, path: &str, origin: Option<&str>) -> (TcpStream, String) {
        let mut stream = TcpStream::connect(addr).await.expect("connect");
        let (_, port) = addr.rsplit_once(':').expect("port");
        let origin_line = origin
            .map(|o| format!("Origin: {o}\r\n"))
            .unwrap_or_default();
        let req = format!(
            "GET {path} HTTP/1.1\r\nHost: localhost:{port}\r\n{origin_line}Connection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"
        );
        stream.write_all(req.as_bytes()).await.expect("write");
        let mut header_buf = Vec::new();
        let mut byte = [0u8; 1];
        while !header_buf.ends_with(b"\r\n\r\n") {
            stream.read_exact(&mut byte).await.expect("read header");
            header_buf.push(byte[0]);
        }
        (stream, String::from_utf8_lossy(&header_buf).into_owned())
    }

    async fn send_client_text(stream: &mut TcpStream, text: &str) {
        let payload = text.as_bytes();
        let mask = [0x12u8, 0x34, 0x56, 0x78];
        let mut frame = BytesMut::new();
        frame.put_u8(0x81);
        let len = payload.len();
        if len <= 125 {
            frame.put_u8(0x80 | (len as u8));
        } else if len <= u16::MAX as usize {
            frame.put_u8(0x80 | 126);
            frame.put_u16(len as u16);
        } else {
            frame.put_u8(0x80 | 127);
            frame.put_u64(len as u64);
        }
        frame.put_slice(&mask);
        for (i, b) in payload.iter().enumerate() {
            frame.put_u8(*b ^ mask[i & 3]);
        }
        stream.write_all(&frame).await.expect("write frame");
    }

    async fn read_server_frame(stream: &mut TcpStream) -> (u8, Vec<u8>) {
        let mut head = [0u8; 2];
        stream.read_exact(&mut head).await.expect("frame head");
        let opcode = head[0] & 0x0f;
        let len7 = head[1] & 0x7f;
        let len = match len7 {
            0..=125 => len7 as usize,
            126 => {
                let mut b = [0u8; 2];
                stream.read_exact(&mut b).await.expect("len16");
                u16::from_be_bytes(b) as usize
            }
            127 => {
                let mut b = [0u8; 8];
                stream.read_exact(&mut b).await.expect("len64");
                u64::from_be_bytes(b) as usize
            }
            _ => unreachable!(),
        };
        let mut payload = vec![0u8; len];
        if len > 0 {
            stream.read_exact(&mut payload).await.expect("payload");
        }
        (opcode, payload)
    }

    #[tokio::test]
    async fn ws_origin_rejection_and_status_rpc() {
        let (addr, host, stop) = spawn_router(base_config()).await;
        let (_, port) = addr.rsplit_once(':').unwrap();

        // Cross-origin rejected with 403.
        let (_, resp) = connect_ws(&addr, "/runtime", Some("http://evil.example")).await;
        assert!(resp.starts_with("HTTP/1.1 403"), "got: {resp}");

        // Same-origin upgrades to 101 and answers `status`.
        let (mut stream, resp) =
            connect_ws(&addr, "/runtime", Some(&format!("http://localhost:{port}"))).await;
        assert!(resp.starts_with("HTTP/1.1 101"), "got: {resp}");
        assert!(
            resp.contains("s3pPLMBiTxaQ9kYGzzhZRbK+xOo="),
            "missing RFC6455 accept key: {resp}"
        );

        send_client_text(
            &mut stream,
            r#"{"jsonrpc":"2.0","id":1,"method":"status","params":{"app_id":"sess-123"}}"#,
        )
        .await;
        let (opcode, payload) = read_server_frame(&mut stream).await;
        assert_eq!(opcode, 0x1);
        let msg: Value = serde_json::from_slice(&payload).expect("json");
        assert_eq!(msg["id"], 1);
        assert_eq!(msg["result"]["kind"], "scenery.dev-runtime.status");
        assert_eq!(msg["result"]["schema_revision"], DEFAULT_STATUS_SCHEMA);
        assert_eq!(msg["result"]["session_id"], "sess-123");
        assert_eq!(msg["result"]["app_root"], "/tmp/demo");
        assert_eq!(msg["result"]["pid"], std::process::id().to_string());

        // Unknown params are rejected strictly.
        send_client_text(
            &mut stream,
            r#"{"jsonrpc":"2.0","id":2,"method":"status","params":{"bogus":1}}"#,
        )
        .await;
        let (_, payload) = read_server_frame(&mut stream).await;
        let msg: Value = serde_json::from_slice(&payload).expect("json");
        assert_eq!(msg["error"]["code"], -32000);
        assert!(
            msg["error"]["message"]
                .as_str()
                .unwrap()
                .contains("invalid params")
        );

        // `/__scenery` alias also works.
        let (mut alias, resp) = connect_ws(&addr, "/__scenery", None).await;
        assert!(resp.starts_with("HTTP/1.1 101"), "got: {resp}");
        send_client_text(
            &mut alias,
            r#"{"jsonrpc":"2.0","id":"a1","method":"status"}"#,
        )
        .await;
        let (_, payload) = read_server_frame(&mut alias).await;
        let msg: Value = serde_json::from_slice(&payload).expect("json");
        assert_eq!(msg["id"], "a1");
        assert_eq!(msg["result"]["kind"], "scenery.dev-runtime.status");

        // Control socket helper returns the same status document.
        let reply = handle_control_status(&host).await;
        assert_eq!(reply.status(), StatusCode::OK);
        let bytes = reply.into_body().collect().await.unwrap().to_bytes();
        let ctrl: Value = serde_json::from_slice(&bytes).expect("ctrl status");
        assert_eq!(ctrl["kind"], "scenery.dev-runtime.status");
        assert_eq!(ctrl["session_id"], "sess-123");

        stop.cancel();
    }

    #[tokio::test]
    async fn ws_oversized_message_closes_with_1009() {
        let (addr, _host, stop) = spawn_router(base_config()).await;
        let (mut stream, resp) = connect_ws(&addr, "/runtime", None).await;
        assert!(resp.starts_with("HTTP/1.1 101"), "got: {resp}");

        let huge = "a".repeat(MAX_WS_MESSAGE_BYTES + 16);
        let payload = huge.as_bytes();
        let mask = [0x12u8, 0x34, 0x56, 0x78];
        let mut frame = BytesMut::new();
        frame.put_u8(0x81);
        frame.put_u8(0x80 | 127);
        frame.put_u64(payload.len() as u64);
        frame.put_slice(&mask);
        // Server rejects as soon as the frame header declares > 1 MiB.
        let _ = stream.write_all(&frame).await;
        let (opcode, close_payload) = read_server_frame(&mut stream).await;
        assert_eq!(opcode, 0x8, "expected close frame");
        assert!(close_payload.len() >= 2);
        let code = u16::from_be_bytes([close_payload[0], close_payload[1]]);
        assert_eq!(code, 1009);
        stop.cancel();
    }

    #[tokio::test]
    async fn storage_rpc_and_wait_param_validation() {
        let (addr, _host, stop) = spawn_router(base_config()).await;
        let (mut stream, _) = connect_ws(&addr, "/runtime", None).await;

        // Non-object storage params rejected with SCN8001.
        send_client_text(
            &mut stream,
            r#"{"jsonrpc":"2.0","id":1,"method":"storage/inspect","params":[1,2]}"#,
        )
        .await;
        let (_, payload) = read_server_frame(&mut stream).await;
        let msg: Value = serde_json::from_slice(&payload).expect("json");
        assert_eq!(msg["error"]["data"]["diagnostic"], "SCN8001");

        // Oversized > 64 KiB storage params rejected with SCN8001.
        let big_prefix = "x".repeat(MAX_STORAGE_RPC_BYTES + 128);
        let req = json!({
            "jsonrpc": "2.0",
            "id": 2,
            "method": "storage/list",
            "params": { "app_id": "sess-123", "prefix": big_prefix }
        });
        send_client_text(&mut stream, &req.to_string()).await;
        let (_, payload) = read_server_frame(&mut stream).await;
        let msg: Value = serde_json::from_slice(&payload).expect("json");
        assert_eq!(msg["error"]["data"]["diagnostic"], "SCN8001");

        // wait timeout_ms out of bounds rejected.
        send_client_text(
            &mut stream,
            r#"{"jsonrpc":"2.0","id":3,"method":"wait","params":{"timeout_ms":999999}}"#,
        )
        .await;
        let (_, payload) = read_server_frame(&mut stream).await;
        let msg: Value = serde_json::from_slice(&payload).expect("json");
        assert_eq!(msg["error"]["code"], -32000);
        assert!(
            msg["error"]["message"]
                .as_str()
                .unwrap()
                .contains("timeout_ms")
        );

        stop.cancel();
    }

    #[test]
    fn admission_enforces_connection_and_app_limits() {
        let admission = Arc::new(RuntimeAdmission::new(RuntimeLimits {
            connection_work: 2,
            connection_control: 1,
            connection_wait: 1,
            app_work: 3,
            ..RuntimeLimits::default()
        }));
        let conn1 = admission.connection_slots();
        let conn2 = admission.connection_slots();

        let p1 = admission.try_admit(&conn1, "db/query", "app1").unwrap();
        let p2 = admission.try_admit(&conn1, "db/query", "app1").unwrap();
        // 3rd work call on conn1 hits connection limit.
        let err = admission
            .try_admit(&conn1, "db/query", "app1")
            .err()
            .expect("connection limit");
        assert_eq!(err.diagnostic, "SCN8011");
        assert_eq!(err.code, "capacity_exhausted");
        assert_eq!(err.details.as_ref().unwrap()["scope"], "connection");
        assert_eq!(err.details.as_ref().unwrap()["limit"], 2);

        // Control call on conn1 still succeeds while work slots are saturated.
        let c1 = admission.try_admit(&conn1, "status", "app1").unwrap();
        drop(c1);

        // conn2 takes 3rd app slot; 4th hits app limit.
        let p3 = admission.try_admit(&conn2, "db/query", "app1").unwrap();
        let err = admission
            .try_admit(&conn2, "db/query", "app1")
            .err()
            .expect("app limit");
        assert_eq!(err.diagnostic, "SCN8011");
        assert_eq!(err.details.as_ref().unwrap()["scope"], "app");
        assert_eq!(err.details.as_ref().unwrap()["limit"], 3);

        drop(p1);
        drop(p2);
        drop(p3);
        let p4 = admission.try_admit(&conn2, "db/query", "app1").unwrap();
        drop(p4);
    }

    #[tokio::test]
    async fn traces_rpc_capability_unavailable_and_mock_victoria() {
        // Without Victoria configured, traces/list returns SCN8004.
        let (addr, _host, stop) = spawn_router(base_config()).await;
        let (mut stream, _) = connect_ws(&addr, "/runtime", None).await;
        send_client_text(
            &mut stream,
            r#"{"jsonrpc":"2.0","id":1,"method":"traces/list","params":{"app_id":"sess-123"}}"#,
        )
        .await;
        let (_, payload) = read_server_frame(&mut stream).await;
        let msg: Value = serde_json::from_slice(&payload).expect("json");
        assert_eq!(msg["error"]["data"]["diagnostic"], "SCN8004");
        assert_eq!(msg["error"]["data"]["code"], "capability_unavailable");
        stop.cancel();

        // With a mock VictoriaTraces server, traces/list and traces/get project spans.
        let mock_listener = TcpListener::bind("127.0.0.1:0").await.expect("bind mock");
        let mock_addr = mock_listener.local_addr().unwrap();
        let mock_stop = CancellationToken::new();
        let ms = mock_stop.clone();
        tokio::spawn(async move {
            let trace_id = "0123456789abcdef0123456789abcdef";
            let payload = json!({
                "data": [{
                    "traceID": trace_id,
                    "processes": {
                        "p1": { "serviceName": "demo" }
                    },
                    "spans": [{
                        "traceID": trace_id,
                        "spanID": "aaaaaaaaaaaaaaaa",
                        "operationName": "orders.Create",
                        "references": [],
                        "startTime": 1_700_000_000_000_000i64,
                        "duration": 25_000i64,
                        "processID": "p1",
                        "tags": [
                            { "key": "scenery.application_id", "type": "string", "value": "demo" },
                            { "key": "scenery.session_id", "type": "string", "value": "sess-123" },
                            { "key": "scenery.service", "type": "string", "value": "orders" },
                            { "key": "scenery.endpoint", "type": "string", "value": "Create" },
                            { "key": "scenery.is_root", "type": "bool", "value": true }
                        ],
                        "logs": [{
                            "timestamp": 1_700_000_000_005_000i64,
                            "fields": [
                                { "key": "event", "type": "string", "value": "db.query" },
                                { "key": "scenery.event", "type": "string", "value": "{\"rows\":3}" }
                            ]
                        }]
                    }]
                }]
            });
            loop {
                tokio::select! {
                    () = ms.cancelled() => break,
                    Ok((sock, _)) = mock_listener.accept() => {
                        let body_bytes = serde_json::to_vec(&payload).unwrap();
                        tokio::spawn(async move {
                            let svc = hyper::service::service_fn(move |_req: Request<Incoming>| {
                                let b = body_bytes.clone();
                                async move {
                                    Ok::<_, std::convert::Infallible>(
                                        Response::builder()
                                            .status(StatusCode::OK)
                                            .header("content-type", "application/json")
                                            .body(body(b))
                                            .unwrap(),
                                    )
                                }
                            });
                            let _ = hyper::server::conn::http1::Builder::new()
                                .serve_connection(TokioIo::new(sock), svc)
                                .await;
                        });
                    }
                }
            }
        });

        let mut cfg = base_config();
        cfg.victoria_traces_url = format!("http://{mock_addr}");
        cfg.victoria_enabled = true;
        cfg.victoria_urls
            .insert("traces".into(), format!("http://{mock_addr}"));
        let (addr, _host, stop) = spawn_router(cfg).await;
        let (mut stream, _) = connect_ws(&addr, "/runtime", None).await;

        send_client_text(
            &mut stream,
            r#"{"jsonrpc":"2.0","id":10,"method":"traces/list","params":{"app_id":"sess-123"}}"#,
        )
        .await;
        let (_, payload) = read_server_frame(&mut stream).await;
        let msg: Value = serde_json::from_slice(&payload).expect("json");
        assert_eq!(msg["result"]["traces"].as_array().unwrap().len(), 1);
        assert_eq!(
            msg["result"]["traces"][0]["trace_id"],
            "0123456789abcdef0123456789abcdef"
        );
        assert_eq!(msg["result"]["traces"][0]["service_name"], "orders");
        assert_eq!(msg["result"]["traces"][0]["endpoint_name"], "Create");

        send_client_text(
            &mut stream,
            r#"{"jsonrpc":"2.0","id":11,"method":"traces/get","params":{"app_id":"sess-123","trace_id":"0123456789abcdef0123456789abcdef"}}"#,
        )
        .await;
        let (_, payload) = read_server_frame(&mut stream).await;
        let msg: Value = serde_json::from_slice(&payload).expect("json");
        assert_eq!(msg["result"]["spans"].as_array().unwrap().len(), 1);
        assert_eq!(msg["result"]["spans"][0]["events"][0]["name"], "db.query");
        assert_eq!(msg["result"]["spans"][0]["events"][0]["data"]["rows"], 3);

        stop.cancel();
        mock_stop.cancel();
    }

    #[tokio::test]
    async fn storage_http_enforces_origin_header_and_methods() {
        let (addr, _host, stop) = spawn_router(base_config()).await;
        let (_, port) = addr.rsplit_once(':').unwrap();
        let client = reqwest::Client::new();

        // Missing X-App-Storage-Request header -> 403 + no-store + nosniff.
        let resp = client
            .get(format!("http://localhost:{port}/runtime/storage?key=a.txt"))
            .send()
            .await
            .unwrap();
        assert_eq!(resp.status(), reqwest::StatusCode::FORBIDDEN);
        assert_eq!(resp.headers()["cache-control"], "no-store");
        assert_eq!(resp.headers()["x-content-type-options"], "nosniff");

        // Cross-origin with header -> 403.
        let resp = client
            .get(format!("http://localhost:{port}/runtime/storage?key=a.txt"))
            .header("origin", "http://evil.example")
            .header("x-app-storage-request", "1")
            .send()
            .await
            .unwrap();
        assert_eq!(resp.status(), reqwest::StatusCode::FORBIDDEN);

        // Disallowed method DELETE -> 405 with Allow header.
        let resp = client
            .delete(format!("http://localhost:{port}/runtime/storage?key=a.txt"))
            .header("origin", format!("http://localhost:{port}"))
            .header("x-app-storage-request", "1")
            .send()
            .await
            .unwrap();
        assert_eq!(resp.status(), reqwest::StatusCode::METHOD_NOT_ALLOWED);
        assert_eq!(resp.headers()["allow"], "GET, HEAD, PUT");

        stop.cancel();
    }

    #[test]
    fn numeric_decoding_covers_integers_fractions_negative_and_nan() {
        // 123.4500 => ndigits=2, weight=0, sign=0, dscale=4, digits=[123, 4500]
        let raw = [
            0u8, 2, 0, 0, 0, 0, 0, 4, // header
            0, 123, 0x11, 0x94, // 123, 4500
        ];
        assert_eq!(decode_pg_numeric(&raw).unwrap(), "123.4500");

        // -0.0042 => ndigits=1, weight=-1, sign=0x4000, dscale=4, digits=[42]
        let neg = [0u8, 1, 0xff, 0xff, 0x40, 0x00, 0, 4, 0, 42];
        assert_eq!(decode_pg_numeric(&neg).unwrap(), "-0.0042");

        // NaN
        let nan = [0u8, 0, 0, 0, 0xC0, 0x00, 0, 0];
        assert_eq!(decode_pg_numeric(&nan).unwrap(), "NaN");
    }

    #[tokio::test]
    async fn ws_write_deadline_fails_fast_when_client_stalls() {
        let (_client, server) = tokio::io::duplex(32);
        let writer = Arc::new(tokio::sync::Mutex::new(server));
        let large_payload = vec![b'x'; 4096];
        let err =
            write_ws_frame_with_timeout(&writer, 0x1, &large_payload, Duration::from_millis(40))
                .await
                .expect_err("stalled client write must time out");
        assert_eq!(err.kind(), io::ErrorKind::TimedOut);
    }
}
