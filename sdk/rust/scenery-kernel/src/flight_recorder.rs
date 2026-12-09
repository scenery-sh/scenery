//! Bounded in-memory production flight recorder for `SCN9000` runtime failures.
//!
//! Captures redacted `scenery.failure.report` records (including bounded
//! invocation inputs and host capability transcripts) in a fixed-capacity
//! ring buffer so operators can fetch and replay production failures locally
//! via `scenery replay prod://<report-token> --emit-test`.
//!
//! Security invariants:
//! - In-memory only by default (zero unexpected disk writes in production
//!   containers); optional `0600` disk export only when `SCENERY_FLIGHT_RECORDER_DIR`
//!   is explicitly configured.
//! - Gateway retrieval (`GET /__scenery/operator/flight-records[/{token}]`) is
//!   strictly fail-closed: requires either a constant-time match against
//!   `SCENERY_OPERATOR_TOKEN` or an authenticated `superadmin` + `operator_mode`
//!   principal.

use std::collections::{HashMap, VecDeque};
use std::io::Write;
use std::os::unix::fs::{DirBuilderExt, OpenOptionsExt};
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use hyper::body::Incoming;
use hyper::{HeaderMap, Method, Request, StatusCode};
use serde_json::{Value, json};
use subtle::ConstantTimeEq;

use crate::host::{Call, CallOrigin, Fault, Host, Reply, Scope, empty, header, json_reply};
use crate::supervisor::Generation;

const MAX_FLIGHT_RECORDS: usize = 64;
const MAX_FLIGHT_BUFFER_BYTES: usize = 4 << 20;
const MAX_SINGLE_RECORD_BYTES: usize = 512 << 10;
const FLIGHT_RECORDER_DIR_ENV: &str = "SCENERY_FLIGHT_RECORDER_DIR";
const OPERATOR_TOKEN_ENV: &str = "SCENERY_OPERATOR_TOKEN";

#[derive(Default)]
struct FlightBuffer {
    order: VecDeque<(String, usize)>,
    by_token: HashMap<String, Value>,
    total_bytes: usize,
}

pub(crate) struct FlightRecorder {
    buffer: Mutex<FlightBuffer>,
    export_dir: Option<PathBuf>,
    operator_token: Option<String>,
}

impl FlightRecorder {
    pub(crate) fn from_env() -> Self {
        let export_dir = std::env::var_os(FLIGHT_RECORDER_DIR_ENV)
            .filter(|v| !v.is_empty())
            .map(PathBuf::from);
        let operator_token = std::env::var(OPERATOR_TOKEN_ENV)
            .ok()
            .map(|v| v.trim().to_owned())
            .filter(|v| !v.is_empty());
        Self::new(export_dir, operator_token)
    }

    pub(crate) fn new(export_dir: Option<PathBuf>, operator_token: Option<String>) -> Self {
        Self {
            buffer: Mutex::new(FlightBuffer::default()),
            export_dir,
            operator_token,
        }
    }

    #[cfg(test)]
    pub(crate) fn set_operator_token_for_test(&mut self, token: Option<String>) {
        self.operator_token = token;
    }

    /// Stores a redacted `scenery.failure.report` record in the bounded ring
    /// buffer (and optionally writes an atomic `0600` file if `export_dir` was
    /// explicitly enabled).
    pub(crate) fn record(&self, token: &str, mut report: Value) {
        if !is_valid_report_token(token) {
            return;
        }
        let mut encoded = match serde_json::to_vec(&report) {
            Ok(bytes) => bytes,
            Err(_) => return,
        };
        if encoded.len() > MAX_SINGLE_RECORD_BYTES {
            if let Some(inv) = report.get_mut("invocation").and_then(Value::as_object_mut) {
                inv.remove("capabilities");
                inv.insert("capabilities_truncated".into(), json!(true));
            }
            encoded = match serde_json::to_vec(&report) {
                Ok(bytes) if bytes.len() <= MAX_SINGLE_RECORD_BYTES => bytes,
                _ => return,
            };
        }
        let size = encoded.len();
        {
            let mut buf = self.buffer.lock().expect("flight recorder mutex");
            if buf.by_token.contains_key(token) {
                return;
            }
            while buf.order.len() >= MAX_FLIGHT_RECORDS
                || (buf.total_bytes + size > MAX_FLIGHT_BUFFER_BYTES && !buf.order.is_empty())
            {
                if let Some((old_token, old_size)) = buf.order.pop_front() {
                    buf.by_token.remove(&old_token);
                    buf.total_bytes = buf.total_bytes.saturating_sub(old_size);
                }
            }
            buf.total_bytes += size;
            buf.order.push_back((token.to_owned(), size));
            buf.by_token.insert(token.to_owned(), report);
        }

        if let Some(dir) = &self.export_dir {
            let _ = write_exported_record(dir, token, &encoded);
        }
    }

    /// Retrieves one failure report by validated token from memory (falling
    /// back to `export_dir` if configured).
    pub(crate) fn get(&self, token: &str) -> Option<Value> {
        if !is_valid_report_token(token) {
            return None;
        }
        if let Some(found) = self
            .buffer
            .lock()
            .expect("flight recorder mutex")
            .by_token
            .get(token)
            .cloned()
        {
            return Some(found);
        }
        if let Some(dir) = &self.export_dir {
            let path = dir.join(format!("{token}.json"));
            if let Ok(bytes) = std::fs::read(path)
                && let Ok(val) = serde_json::from_slice::<Value>(&bytes)
            {
                return Some(val);
            }
        }
        None
    }

    /// Lists summary metadata for recent flight-recorded failures, newest first.
    pub(crate) fn list(&self, limit: usize) -> Vec<Value> {
        let buf = self.buffer.lock().expect("flight recorder mutex");
        let mut out = Vec::new();
        for (token, _) in buf.order.iter().rev().take(limit) {
            if let Some(record) = buf.by_token.get(token) {
                let inv = record.get("invocation");
                let cap_count = inv
                    .and_then(|v| v.get("capabilities"))
                    .and_then(Value::as_array)
                    .map_or(0, Vec::len);
                out.push(json!({
                    "report_token": record["report_token"],
                    "code": record["code"],
                    "recorded_at": record["recorded_at"],
                    "cause": record["cause"],
                    "service": inv.and_then(|v| v.get("service")).and_then(Value::as_str).unwrap_or_default(),
                    "operation": inv.and_then(|v| v.get("operation")).and_then(Value::as_str).unwrap_or_default(),
                    "trace_id": inv.and_then(|v| v.get("trace_id")).and_then(Value::as_str).unwrap_or_default(),
                    "capabilities_count": cap_count,
                }));
            }
        }
        out
    }

    /// Returns true if `headers` contains `Authorization: Bearer <token>`
    /// matching the configured `SCENERY_OPERATOR_TOKEN` in constant time.
    pub(crate) fn verify_operator_token(&self, headers: &HeaderMap) -> bool {
        let Some(expected) = self.operator_token.as_deref() else {
            return false;
        };
        let Some(raw) = headers
            .get("authorization")
            .and_then(|v| v.to_str().ok())
            .map(str::trim)
        else {
            return false;
        };
        let Some(presented) = raw
            .strip_prefix("Bearer ")
            .or_else(|| raw.strip_prefix("bearer "))
            .map(str::trim)
        else {
            return false;
        };
        presented.len() == expected.len()
            && bool::from(presented.as_bytes().ct_eq(expected.as_bytes()))
    }
}

pub(crate) fn is_valid_report_token(token: &str) -> bool {
    let Some(suffix) = token.strip_prefix("rpt_") else {
        return false;
    };
    !suffix.is_empty()
        && suffix.len() <= 80
        && suffix
            .bytes()
            .all(|byte| byte.is_ascii_lowercase() || byte.is_ascii_digit())
}

fn write_exported_record(dir: &Path, token: &str, encoded: &[u8]) -> anyhow::Result<()> {
    std::fs::DirBuilder::new()
        .mode(0o700)
        .recursive(true)
        .create(dir)?;
    let final_path = dir.join(format!("{token}.json"));
    let temp_path = dir.join(format!("{token}.json.tmp"));
    let write_res = (|| -> anyhow::Result<()> {
        let mut file = std::fs::OpenOptions::new()
            .create_new(true)
            .write(true)
            .mode(0o600)
            .open(&temp_path)?;
        file.write_all(encoded)?;
        file.write_all(b"\n")?;
        file.sync_all()?;
        std::fs::rename(&temp_path, &final_path)?;
        Ok(())
    })();
    if let Err(err) = write_res {
        let _ = std::fs::remove_file(&temp_path);
        return Err(err);
    }
    prune_export_dir(dir)?;
    Ok(())
}

fn prune_export_dir(dir: &Path) -> anyhow::Result<()> {
    let mut entries = Vec::new();
    for entry in std::fs::read_dir(dir)? {
        let Ok(entry) = entry else { continue };
        let path = entry.path();
        if path.extension().and_then(|e| e.to_str()) != Some("json") {
            continue;
        }
        let Ok(meta) = std::fs::symlink_metadata(&path) else {
            continue;
        };
        if !meta.file_type().is_file() {
            continue;
        }
        let modified = meta.modified().unwrap_or(std::time::SystemTime::UNIX_EPOCH);
        entries.push((modified, path));
    }
    entries.sort_by(|a, b| b.0.cmp(&a.0).then_with(|| b.1.cmp(&a.1)));
    for (_, path) in entries.into_iter().skip(MAX_FLIGHT_RECORDS) {
        let _ = std::fs::remove_file(path);
    }
    Ok(())
}

/// Handles operator gateway endpoints:
/// - `GET /__scenery/operator/flight-records`
/// - `GET /__scenery/operator/flight-records/{report_token}`
///
/// Strictly fail-closed: requires either `SCENERY_OPERATOR_TOKEN` bearer auth
/// or an authenticated `superadmin` + `operator_mode` principal.
pub(crate) async fn serve_gateway_operator(
    host: &Arc<Host>,
    generation: &Arc<Generation>,
    request: Request<Incoming>,
    live_path: &str,
    private: bool,
) -> Reply {
    if request.method() != Method::GET {
        return empty(StatusCode::METHOD_NOT_ALLOWED);
    }
    let headers = request.headers().clone();
    let authorized_by_token = host.telemetry.flight_recorder.verify_operator_token(&headers);
    if !authorized_by_token {
        let mut call = match Call::new(
            generation.clone(),
            &headers,
            request.method().as_str(),
            live_path,
            Duration::from_secs(10),
        ) {
            Ok(c) => c,
            Err(err) => return Fault::internal(err).reply(host, None),
        };
        call.origin = CallOrigin::PublicHttp;
        if let Err(fault) = host.authenticate(&mut call, &headers, private).await {
            return fault.reply(host, None);
        }
        if !crate::audit::is_operator(&call) {
            return Fault::new(
                403,
                "permission_denied",
                "flight recorder access requires operator authorization",
            )
            .reply(host, None);
        }
    }

    let mut reply = if live_path == "/__scenery/operator/flight-records" {
        let records = host.telemetry.flight_recorder.list(MAX_FLIGHT_RECORDS);
        json_reply(StatusCode::OK, &json!({ "records": records }))
    } else if let Some(token) = live_path.strip_prefix("/__scenery/operator/flight-records/") {
        if !is_valid_report_token(token) {
            return Fault::new(400, "invalid_argument", "invalid report token").reply(host, None);
        }
        let found = host.telemetry.flight_recorder.get(token).or_else(|| {
            if host.development {
                host.telemetry.read_failure_report(token).ok().flatten()
            } else {
                None
            }
        });
        match found {
            Some(record) => json_reply(StatusCode::OK, &record),
            None => Fault::new(404, "not_found", "flight record not found").reply(host, None),
        }
    } else {
        empty(StatusCode::NOT_FOUND)
    };
    header(reply.headers_mut(), "cache-control", "no-store");
    reply
}

/// Handles worker/host capability endpoints `GET /host/v1/flight-recorder[/{token}]`
/// gated by operator authorization (`authorize_summary`).
pub(crate) async fn serve_host_capability(
    host: &Host,
    scope: &Scope,
    path: &str,
) -> Result<Reply, Fault> {
    crate::telemetry_summary::authorize_summary(scope)?;
    let mut reply = if path == "/host/v1/flight-recorder" {
        let records = host.telemetry.flight_recorder.list(MAX_FLIGHT_RECORDS);
        json_reply(StatusCode::OK, &json!({ "records": records }))
    } else if let Some(token) = path.strip_prefix("/host/v1/flight-recorder/") {
        if !is_valid_report_token(token) {
            return Err(Fault::new(400, "invalid_argument", "invalid report token"));
        }
        match host.telemetry.flight_recorder.get(token) {
            Some(record) => json_reply(StatusCode::OK, &record),
            None => return Err(Fault::new(404, "not_found", "flight record not found")),
        }
    } else {
        return Err(Fault::new(404, "not_found", "flight recorder route not found"));
    };
    header(reply.headers_mut(), "cache-control", "no-store");
    Ok(reply)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn sample_report(token: &str) -> Value {
        json!({
            "kind": "scenery.failure.report",
            "schema_revision": "sha256:fixture",
            "report_token": token,
            "code": "SCN9000",
            "recorded_at": "2026-12-09T00:00:00Z",
            "command": "runtime",
            "arguments": [],
            "working_directory": "/srv/app",
            "cause": "division by zero",
            "producer_version": "v0.1.0",
            "origin": "runtime",
            "invocation": {
                "module": "orders",
                "runtime": "go",
                "service": "orders/service/orders",
                "operation": "orders/operation/charge",
                "mode": "direct",
                "contract_revision": "sha256:abc",
                "generation": 1,
                "trace_id": "trace123",
                "capabilities": [
                    {
                        "kind": "egress.fetch",
                        "target": "https://api.stripe.com/v1/charges",
                        "method": "POST",
                        "status": 200,
                        "duration_ms": 18,
                        "vcr_key": "a".repeat(64),
                        "response_body_base64": "eyJpZCI6ImNoXzEifQ=="
                    }
                ]
            }
        })
    }

    #[test]
    fn ring_buffer_retains_newest_evicts_oldest_and_validates_tokens() {
        let rec = FlightRecorder::new(None, None);
        for i in 0..(MAX_FLIGHT_RECORDS + 5) {
            let token = format!("rpt_{i:08x}");
            rec.record(&token, sample_report(&token));
        }
        assert!(rec.get("rpt_00000000").is_none());
        assert!(rec.get("rpt_00000004").is_none());
        assert!(rec.get("rpt_00000005").is_some());
        let newest = format!("rpt_{:08x}", MAX_FLIGHT_RECORDS + 4);
        assert!(rec.get(&newest).is_some());
        assert!(rec.get("../etc/passwd").is_none());

        let listed = rec.list(5);
        assert_eq!(listed.len(), 5);
        assert_eq!(listed[0]["report_token"], newest);
        assert_eq!(listed[0]["capabilities_count"], 1);
    }

    #[test]
    fn operator_token_verification_fails_closed() {
        let disabled = FlightRecorder::new(None, None);
        let mut headers = HeaderMap::new();
        headers.insert("authorization", "Bearer anything".parse().unwrap());
        assert!(!disabled.verify_operator_token(&headers));

        let enabled = FlightRecorder::new(None, Some("op-secret-token-123".into()));
        assert!(!enabled.verify_operator_token(&headers));
        headers.insert("authorization", "Bearer op-secret-token-123".parse().unwrap());
        assert!(enabled.verify_operator_token(&headers));
    }

    #[test]
    fn optional_export_dir_writes_and_reads_records() {
        let dir = tempfile::tempdir().unwrap();
        let rec = FlightRecorder::new(Some(dir.path().to_path_buf()), None);
        rec.record("rpt_prod0001", sample_report("rpt_prod0001"));
        assert!(dir.path().join("rpt_prod0001.json").exists());

        // Fresh recorder pointing at the same export dir can read the exported record.
        let reader = FlightRecorder::new(Some(dir.path().to_path_buf()), None);
        let loaded = reader.get("rpt_prod0001").expect("loaded from export dir");
        assert_eq!(loaded["report_token"], "rpt_prod0001");
    }

    #[tokio::test]
    async fn gateway_ingress_routes_operator_flight_records_before_reserved_scenery_filter() {
        use std::collections::BTreeMap;
        use std::convert::Infallible;
        use hyper::service::service_fn;
        use hyper_util::rt::TokioIo;
        use tokio::net::TcpListener;
        use tokio::sync::watch;
        use tokio_util::sync::CancellationToken;

        let bundle: crate::plan::Bundle = serde_json::from_value(json!({
            "version": 1,
            "contract_revision": "c1",
            "types": {},
            "reports": {"schema_revision": "sha256:fixture", "producer_version": "test"},
            "programs": [],
            "host": {"Name": "prodapp", "Workers": []}
        }))
        .unwrap();
        let generation = Arc::new(Generation {
            number: 1,
            identity: crate::process::BuildIdentity {
                contract_revision: "c1".into(),
                implementation_revision: "i1".into(),
                build_input_digest: "b1".into(),
                go_target: "production".into(),
            },
            workers: BTreeMap::new(),
            retired: CancellationToken::new(),
        });
        let (_tx, rx) = watch::channel(Some(generation.clone()));
        let mut host = Host::new(
            bundle,
            json!({"values": {}}),
            crate::otlp::Export::default(),
            "ctl-token".into(),
            crate::host::Mode::Production,
            (
                CancellationToken::new(),
                crate::assistant::Gateway::new(None, None, &[]).unwrap(),
            ),
            rx,
        )
        .unwrap();
        host.telemetry
            .flight_recorder
            .set_operator_token_for_test(Some("op-live-token-999".into()));
        host.telemetry
            .flight_recorder
            .record("rpt_ingress01", sample_report("rpt_ingress01"));
        let host = Arc::new(host);

        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let srv_host = host.clone();
        let srv_gen = generation.clone();
        let server = tokio::spawn(async move {
            loop {
                let Ok((stream, _)) = listener.accept().await else {
                    break;
                };
                let h = srv_host.clone();
                let g = srv_gen.clone();
                tokio::spawn(async move {
                    let svc = service_fn(move |req| {
                        let h = h.clone();
                        let g = g.clone();
                        async move {
                            Ok::<_, Infallible>(crate::gateway::ingress(&h, g, req, false).await)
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

        // 1. Unauthenticated request is rejected (401/403), NOT masked as 404.
        let unauth = client
            .get(format!("{base}/__scenery/operator/flight-records/rpt_ingress01"))
            .send()
            .await
            .unwrap();
        assert!(
            matches!(unauth.status().as_u16(), 401 | 403),
            "expected 401 or 403 without operator token, got {}",
            unauth.status()
        );

        // 2. Valid operator bearer token retrieves the flight record through gateway::ingress.
        let ok = client
            .get(format!("{base}/__scenery/operator/flight-records/rpt_ingress01"))
            .header("authorization", "Bearer op-live-token-999")
            .send()
            .await
            .unwrap();
        assert_eq!(ok.status().as_u16(), 200);
        let body: Value = ok.json().await.unwrap();
        assert_eq!(body["report_token"], "rpt_ingress01");

        // 3. Index endpoint also works with operator bearer token.
        let index = client
            .get(format!("{base}/__scenery/operator/flight-records"))
            .header("authorization", "Bearer op-live-token-999")
            .send()
            .await
            .unwrap();
        assert_eq!(index.status().as_u16(), 200);
        let list: Value = index.json().await.unwrap();
        assert_eq!(list["records"].as_array().map(Vec::len), Some(1));

        // 4. Unrelated reserved `scenery` routes remain strictly 404.
        let reserved = client
            .get(format!("{base}/__scenery/secret"))
            .header("authorization", "Bearer op-live-token-999")
            .send()
            .await
            .unwrap();
        assert_eq!(reserved.status().as_u16(), 404);

        server.abort();
    }
}
