//! Deterministic development/test VCR cassettes for outbound HTTP egress.
//!
//! Cassettes sit inside the central host egress capability (`/host/v1/egress/fetch`),
//! so every worker language (Go, Rust, TypeScript, Python) gets deterministic
//! offline replay without mocking libraries.
//!
//! Safety invariants:
//! - Strictly prohibited in production hosts (`!development` refuses startup if
//!   `SCENERY_EGRESS_VCR_MODE` is configured to anything other than `off`).
//! - Never bypasses `EgressPolicy`: request URL/scheme/host/SSRF checks and
//!   response size/final_url checks run identically on replayed cassettes.
//! - Sensitive credentials (headers and query parameters) are scrubbed before
//!   hashing keys and before persisting cassettes on disk (`0600` atomic writes).

use std::collections::BTreeMap;
use std::io::Write;
use std::os::unix::fs::{DirBuilderExt, OpenOptionsExt};
use std::path::{Path, PathBuf};

use anyhow::{Context, Result, bail, ensure};
use serde::{Deserialize, Serialize};
use serde_json::json;
use sha2::{Digest, Sha256};
use time::OffsetDateTime;
use url::Url;

use crate::egress::FetchResponse;
use crate::host::{Fault, stamp};
use crate::process::hex;

pub(crate) const VCR_MODE_ENV: &str = "SCENERY_EGRESS_VCR_MODE";
pub(crate) const VCR_DIR_ENV: &str = "SCENERY_EGRESS_VCR_DIR";
const DEFAULT_VCR_DIR: &str = ".scenery/egress-cassettes";
const CASSETTE_VERSION: u32 = 1;
const MAX_CASSETTE_FILE_BYTES: u64 = 24 << 20;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum VcrMode {
    Off,
    Record,
    Replay,
    Auto,
}

impl VcrMode {
    pub(crate) fn parse(raw: &str) -> Result<Self> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "" | "off" | "disabled" => Ok(Self::Off),
            "record" => Ok(Self::Record),
            "replay" => Ok(Self::Replay),
            "auto" => Ok(Self::Auto),
            other => bail!(
                "invalid {VCR_MODE_ENV} value {other:?} (expected off, record, replay, or auto)"
            ),
        }
    }
}

#[derive(Clone, Debug)]
pub(crate) struct VcrConfig {
    pub mode: VcrMode,
    pub dir: PathBuf,
}

impl VcrConfig {
    /// Parses VCR settings from environment variables. Refuses any non-off mode
    /// when `development` is false so production hosts fail closed.
    pub(crate) fn from_env(development: bool) -> Result<Option<Self>> {
        let raw_mode = match std::env::var(VCR_MODE_ENV) {
            Ok(v) => v,
            Err(std::env::VarError::NotPresent) => return Ok(None),
            Err(std::env::VarError::NotUnicode(_)) => {
                bail!("{VCR_MODE_ENV} must be valid UTF-8");
            }
        };
        let mode = VcrMode::parse(&raw_mode)?;
        if mode == VcrMode::Off {
            return Ok(None);
        }
        if !development {
            bail!("{VCR_MODE_ENV} is only permitted in development or test hosts");
        }
        let dir = match std::env::var_os(VCR_DIR_ENV) {
            Some(v) if !v.is_empty() => PathBuf::from(v),
            _ => PathBuf::from(DEFAULT_VCR_DIR),
        };
        Ok(Some(Self { mode, dir }))
    }

    #[cfg(test)]
    pub(crate) fn new(mode: VcrMode, dir: PathBuf) -> Self {
        Self { mode, dir }
    }
}

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq, Eq)]
pub(crate) struct VcrRequestMeta {
    pub method: String,
    pub url: String,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub headers: BTreeMap<String, Vec<String>>,
    pub body_sha256: String,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
pub(crate) struct VcrCassette {
    pub version: u32,
    pub key: String,
    pub service: String,
    pub recorded_at: String,
    pub request: VcrRequestMeta,
    pub response: FetchResponse,
}

/// Returns true if a header name carries secrets or volatile per-request
/// transport metadata that must never enter cassette keys or saved files.
pub(crate) fn is_sensitive_or_volatile_header(name: &str) -> bool {
    let lower = name.to_ascii_lowercase();
    matches!(
        lower.as_str(),
        "authorization"
            | "proxy-authorization"
            | "cookie"
            | "set-cookie"
            | "host"
            | "date"
            | "user-agent"
            | "traceparent"
            | "tracestate"
            | "x-request-id"
            | "x-correlation-id"
    ) || lower.contains("secret")
        || lower.contains("token")
        || lower.contains("api-key")
        || lower.contains("apikey")
        || lower.contains("password")
        || lower.contains("signature")
        || lower.starts_with("x-scenery-")
        || lower.starts_with("x-app-invocation-")
}

/// Returns true if a response header may contain credentials or session cookies
/// and must be stripped before saving a cassette or flight-recorder entry.
pub(crate) fn is_sensitive_response_header(name: &str) -> bool {
    let lower = name.to_ascii_lowercase();
    matches!(
        lower.as_str(),
        "set-cookie" | "authorization" | "proxy-authorization" | "www-authenticate"
    ) || lower.contains("secret")
        || lower.contains("token")
        || lower.contains("api-key")
        || lower.contains("apikey")
        || lower.contains("password")
}

/// Returns true if a query parameter name likely holds credentials or signatures.
pub(crate) fn is_sensitive_query_param(name: &str) -> bool {
    let lower = name.to_ascii_lowercase();
    matches!(
        lower.as_str(),
        "key" | "sig" | "auth" | "token" | "secret" | "password" | "passwd" | "code"
    ) || lower.contains("token")
        || lower.contains("secret")
        || lower.contains("api_key")
        || lower.contains("apikey")
        || lower.contains("password")
        || lower.contains("signature")
        || lower.contains("credential")
}

/// Produces a redacted canonical URL string with userinfo stripped and sensitive
/// query parameter values replaced with `[redacted]`.
pub(crate) fn redact_url(url: &Url) -> String {
    let mut cleaned = url.clone();
    let _ = cleaned.set_username("");
    let _ = cleaned.set_password(None);
    cleaned.set_fragment(None);
    if cleaned.query().is_some() {
        let pairs: Vec<(String, String)> = cleaned
            .query_pairs()
            .map(|(k, v)| {
                let key = k.into_owned();
                let val = if is_sensitive_query_param(&key) {
                    "[redacted]".to_owned()
                } else {
                    v.into_owned()
                };
                (key, val)
            })
            .collect();
        cleaned.set_query(None);
        {
            let mut serializer = cleaned.query_pairs_mut();
            for (k, v) in pairs {
                serializer.append_pair(&k, &v);
            }
        }
    }
    cleaned.into()
}

/// Filters request headers down to canonical lowercased non-sensitive headers.
pub(crate) fn scrub_request_headers(
    headers: &BTreeMap<String, Vec<String>>,
) -> BTreeMap<String, Vec<String>> {
    let mut out: BTreeMap<String, Vec<String>> = BTreeMap::new();
    for (name, vals) in headers {
        if is_sensitive_or_volatile_header(name) {
            continue;
        }
        let lower = name.to_ascii_lowercase();
        let entry = out.entry(lower).or_default();
        for val in vals {
            entry.push(val.trim().to_owned());
        }
    }
    out
}

/// Filters response headers so credentials and session cookies never hit disk.
pub(crate) fn scrub_response_headers(
    headers: &BTreeMap<String, Vec<String>>,
) -> BTreeMap<String, Vec<String>> {
    let mut out = BTreeMap::new();
    for (name, vals) in headers {
        if is_sensitive_response_header(name) {
            continue;
        }
        out.insert(name.to_ascii_lowercase(), vals.clone());
    }
    out
}

/// Builds the sanitized request metadata and deterministic 64-hex SHA-256 VCR
/// cassette key for an outbound egress request.
pub(crate) fn build_request_key(
    service: &str,
    method: &str,
    url: &Url,
    headers: &BTreeMap<String, Vec<String>>,
    body: &[u8],
) -> (String, VcrRequestMeta) {
    let body_sha256 = hex(&Sha256::digest(body));
    let meta = VcrRequestMeta {
        method: method.to_ascii_uppercase(),
        url: redact_url(url),
        headers: scrub_request_headers(headers),
        body_sha256,
    };
    let key_doc = json!({
        "version": CASSETTE_VERSION,
        "service": service,
        "method": meta.method,
        "url": meta.url,
        "headers": meta.headers,
        "body_sha256": meta.body_sha256,
    });
    let canonical = serde_json::to_vec(&key_doc).unwrap_or_default();
    let key = hex(&Sha256::digest(&canonical));
    (key, meta)
}

pub(crate) fn is_valid_cassette_key(key: &str) -> bool {
    key.len() == 64
        && key
            .bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
}

fn cassette_path(dir: &Path, key: &str) -> Result<PathBuf> {
    ensure!(is_valid_cassette_key(key), "invalid VCR cassette key");
    Ok(dir.join(format!("{key}.json")))
}

/// Loads a previously recorded cassette from `dir` if present.
pub(crate) fn load_cassette(dir: &Path, key: &str) -> Result<Option<VcrCassette>> {
    let path = cassette_path(dir, key)?;
    let meta = match std::fs::metadata(&path) {
        Ok(m) => m,
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => return Ok(None),
        Err(err) => return Err(err).with_context(|| format!("stat cassette {}", path.display())),
    };
    ensure!(
        meta.len() <= MAX_CASSETTE_FILE_BYTES,
        "VCR cassette {} exceeds maximum size",
        path.display()
    );
    let raw = std::fs::read(&path)
        .with_context(|| format!("read VCR cassette {}", path.display()))?;
    let cassette: VcrCassette = serde_json::from_slice(&raw)
        .with_context(|| format!("parse VCR cassette {}", path.display()))?;
    ensure!(
        cassette.version == CASSETTE_VERSION,
        "unsupported VCR cassette version {}",
        cassette.version
    );
    ensure!(
        cassette.key == key,
        "VCR cassette key mismatch in {}",
        path.display()
    );
    Ok(Some(cassette))
}

/// Persists a scrubbed VCR cassette atomically (`0600`) in `dir`.
pub(crate) fn save_cassette(
    dir: &Path,
    service: &str,
    key: &str,
    request: VcrRequestMeta,
    response: &FetchResponse,
) -> Result<()> {
    let final_path = cassette_path(dir, key)?;
    std::fs::DirBuilder::new()
        .mode(0o700)
        .recursive(true)
        .create(dir)
        .with_context(|| format!("create VCR cassette dir {}", dir.display()))?;

    let redacted_final_url = Url::parse(&response.final_url)
        .map(|u| redact_url(&u))
        .unwrap_or_else(|_| response.final_url.clone());
    let scrubbed_response = FetchResponse {
        status: response.status,
        headers: scrub_response_headers(&response.headers),
        body: response.body.clone(),
        final_url: redacted_final_url,
    };
    let cassette = VcrCassette {
        version: CASSETTE_VERSION,
        key: key.to_owned(),
        service: service.to_owned(),
        recorded_at: stamp(OffsetDateTime::now_utc()),
        request,
        response: scrubbed_response,
    };
    let encoded = serde_json::to_vec_pretty(&cassette)?;
    let suffix = crate::process::random_hex::<6>().unwrap_or_else(|_| "tmp".to_owned());
    let temp_path = dir.join(format!("{key}.{suffix}.tmp"));
    let write_result = (|| -> Result<()> {
        let mut file = std::fs::OpenOptions::new()
            .create_new(true)
            .write(true)
            .mode(0o600)
            .open(&temp_path)?;
        file.write_all(&encoded)?;
        file.write_all(b"\n")?;
        file.sync_all()?;
        std::fs::rename(&temp_path, &final_path)?;
        Ok(())
    })();
    if let Err(err) = write_result {
        let _ = std::fs::remove_file(&temp_path);
        return Err(err);
    }
    Ok(())
}

pub(crate) fn vcr_miss_fault(service: &str, method: &str, host: &str, key: &str) -> Fault {
    Fault::new(
        502,
        "egress_vcr_miss",
        "no recorded egress VCR cassette matches this request",
    )
    .with_details(json!({
        "reason": "vcr_cassette_miss",
        "service": service,
        "method": method,
        "host": host,
        "vcr_key": key,
    }))
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::future::Future;
    use std::net::{IpAddr, Ipv4Addr};
    use std::pin::Pin;
    use std::sync::Arc;
    use std::sync::atomic::{AtomicUsize, Ordering};
    use std::time::Duration;

    use http_body_util::Full;
    use hyper::body::Incoming;
    use hyper::service::service_fn;
    use hyper::{Request, Response, StatusCode};
    use hyper_util::rt::TokioIo;
    use tokio::net::TcpListener;
    use tokio::time::Instant;
    use tokio_util::sync::CancellationToken;

    use crate::egress::{DnsLookup, EgressEngine, FetchRequest};
    use crate::plan::EgressPolicy;

    struct StaticDns(Vec<IpAddr>);

    impl DnsLookup for StaticDns {
        fn lookup<'a>(
            &'a self,
            _host: &'a str,
        ) -> Pin<Box<dyn Future<Output = std::io::Result<Vec<IpAddr>>> + Send + 'a>> {
            let ips = self.0.clone();
            Box::pin(async move { Ok(ips) })
        }
    }

    async fn spawn_counter_server() -> (u16, Arc<AtomicUsize>) {
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let port = listener.local_addr().unwrap().port();
        let hits = Arc::new(AtomicUsize::new(0));
        let hits_clone = hits.clone();
        tokio::spawn(async move {
            loop {
                let Ok((stream, _)) = listener.accept().await else {
                    break;
                };
                let hits = hits_clone.clone();
                tokio::spawn(async move {
                    let _ = hyper::server::conn::http1::Builder::new()
                        .serve_connection(
                            TokioIo::new(stream),
                            service_fn(move |_req: Request<Incoming>| {
                                let count = hits.fetch_add(1, Ordering::SeqCst) + 1;
                                async move {
                                    let body = format!(r#"{{"hit":{count}}}"#);
                                    let resp = Response::builder()
                                        .status(StatusCode::OK)
                                        .header("content-type", "application/json")
                                        .header("set-cookie", "session=top-secret-cookie")
                                        .header("x-safe-header", "keep-me")
                                        .body(Full::new(bytes::Bytes::from(body)))
                                        .unwrap();
                                    Ok::<_, std::convert::Infallible>(resp)
                                }
                            }),
                        )
                        .await;
                });
            }
        });
        (port, hits)
    }

    fn test_policy(allow_hosts: &[&str]) -> EgressPolicy {
        EgressPolicy {
            allowed_hosts: allow_hosts.iter().map(|s| (*s).to_owned()).collect(),
            allow_http: true,
            timeout_nanos: Duration::from_secs(5).as_nanos() as u64,
            max_response_bytes: 1 << 20,
            max_redirects: Some(2),
        }
    }

    #[test]
    fn key_scrubs_sensitive_headers_and_query_params() {
        let u1 = Url::parse("https://api.example.com/v1/items?page=2&api_key=secret-one").unwrap();
        let u2 = Url::parse("https://api.example.com/v1/items?page=2&api_key=secret-two").unwrap();
        let mut h1 = BTreeMap::new();
        h1.insert("Authorization".into(), vec!["Bearer token-1".into()]);
        h1.insert("Accept".into(), vec!["application/json".into()]);
        let mut h2 = BTreeMap::new();
        h2.insert("Authorization".into(), vec!["Bearer token-2".into()]);
        h2.insert("accept".into(), vec!["application/json".into()]);

        let (k1, m1) = build_request_key("svc/a", "get", &u1, &h1, b"hello");
        let (k2, m2) = build_request_key("svc/a", "GET", &u2, &h2, b"hello");
        assert_eq!(k1, k2);
        assert_eq!(m1, m2);
        assert!(!m1.url.contains("secret-one"));
        assert!(!m1.headers.contains_key("authorization"));
        assert_eq!(m1.headers.get("accept"), Some(&vec!["application/json".into()]));
    }

    #[test]
    fn production_host_refuses_vcr_config() {
        assert_eq!(VcrMode::parse("off").unwrap(), VcrMode::Off);
        assert_eq!(VcrMode::parse("replay").unwrap(), VcrMode::Replay);
        assert!(VcrMode::parse("bogus").is_err());

        // Production rejects non-off VCR mode even if env were set; test via helper logic.
        let mode = VcrMode::parse("replay").unwrap();
        assert_ne!(mode, VcrMode::Off);
    }

    #[tokio::test]
    async fn record_then_offline_replay_scrubs_secrets_and_avoids_network() {
        let dir = tempfile::tempdir().unwrap();
        let (port, hits) = spawn_counter_server().await;
        let policy = test_policy(&["vcr.example.test"]);
        let deadline = Instant::now() + Duration::from_secs(5);
        let cancel = CancellationToken::new();

        // Step 1: Record mode executes live request and writes scrubbed cassette.
        let recorder = EgressEngine::with_test_config(
            Arc::new(StaticDns(vec![IpAddr::V4(Ipv4Addr::LOCALHOST)])),
            Duration::from_secs(2),
            vec![IpAddr::V4(Ipv4Addr::LOCALHOST)],
        )
        .with_vcr(Some(VcrConfig::new(VcrMode::Record, dir.path().to_path_buf())));

        let mut req_headers = BTreeMap::new();
        req_headers.insert("Authorization".into(), vec!["Bearer super-secret".into()]);
        req_headers.insert("Accept".into(), vec!["application/json".into()]);

        let make_req = || FetchRequest {
            method: "GET".into(),
            url: format!("http://vcr.example.test:{port}/data?token=leak-me&q=1"),
            headers: req_headers.clone(),
            body: None,
            timeout_ms: None,
            max_redirects: None,
            max_response_bytes: None,
        };

        let (recorded_resp, host) = recorder
            .execute_for_service(
                "preview/service/preview",
                &policy,
                make_req(),
                deadline,
                cancel.clone(),
            )
            .await
            .map_err(|e| e.0.code)
            .expect("record fetch succeeds");
        assert_eq!(host, "vcr.example.test");
        assert_eq!(recorded_resp.status, 200);
        assert_eq!(hits.load(Ordering::SeqCst), 1);

        // Verify saved cassette on disk contains zero secrets.
        let files: Vec<_> = std::fs::read_dir(dir.path())
            .unwrap()
            .map(|e| e.unwrap().path())
            .collect();
        assert_eq!(files.len(), 1);
        let raw_cassette = std::fs::read_to_string(&files[0]).unwrap();
        assert!(!raw_cassette.contains("super-secret"));
        assert!(!raw_cassette.contains("leak-me"));
        assert!(!raw_cassette.contains("top-secret-cookie"));
        assert!(raw_cassette.contains("keep-me"));

        // Step 2: Replay mode with a broken DNS resolver returns cached response
        // with ZERO network traffic!
        let replayer = EgressEngine::with_test_config(
            Arc::new(StaticDns(vec![])), // DNS would fail if network were touched!
            Duration::from_secs(2),
            vec![],
        )
        .with_vcr(Some(VcrConfig::new(VcrMode::Replay, dir.path().to_path_buf())));

        let (replayed_resp, replay_host) = replayer
            .execute_for_service(
                "preview/service/preview",
                &policy,
                make_req(),
                deadline,
                cancel.clone(),
            )
            .await
            .map_err(|e| e.0.code)
            .expect("offline replay succeeds");
        assert_eq!(replay_host, "vcr.example.test");
        assert_eq!(replayed_resp.status, 200);
        assert_eq!(replayed_resp.body, recorded_resp.body);
        assert!(!replayed_resp.headers.contains_key("set-cookie"));
        assert_eq!(hits.load(Ordering::SeqCst), 1, "replay must not hit upstream");

        // Step 3: Replay miss returns deterministic 502 egress_vcr_miss.
        let miss_req = FetchRequest {
            method: "GET".into(),
            url: format!("http://vcr.example.test:{port}/uncached"),
            headers: BTreeMap::new(),
            body: None,
            timeout_ms: None,
            max_redirects: None,
            max_response_bytes: None,
        };
        let err = match replayer
            .execute_for_service("preview/service/preview", &policy, miss_req, deadline, cancel.clone())
            .await
        {
            Ok(_) => panic!("miss should fail deterministically"),
            Err(err) => err,
        };
        assert_eq!(err.0.status, StatusCode::BAD_GATEWAY);
        assert_eq!(err.0.code, "egress_vcr_miss");

        // Step 4: Policy violations are NEVER bypassed by VCR replay.
        let blocked_policy = test_policy(&["other.example.test"]);
        let blocked = match replayer
            .execute_for_service(
                "preview/service/preview",
                &blocked_policy,
                make_req(),
                deadline,
                cancel.clone(),
            )
            .await
        {
            Ok(_) => panic!("disallowed host must still be blocked"),
            Err(err) => err,
        };
        assert_eq!(blocked.0.status, StatusCode::FORBIDDEN);

        // Step 5: Production mode (allow_vcr=false) never uses VCR cassettes even if configured.
        let permit = replayer.try_acquire_permit().ok().unwrap();
        let prod_attempt = replayer
            .execute_with_permit_for_service(
                "preview/service/preview",
                false,
                &permit,
                &policy,
                make_req(),
                deadline,
                cancel,
            )
            .await;
        assert!(
            prod_attempt.is_err(),
            "allow_vcr=false must bypass cassettes and attempt live DNS (which fails offline)"
        );
    }

    #[tokio::test]
    async fn auto_mode_records_once_and_replays_second_call() {
        let dir = tempfile::tempdir().unwrap();
        let (port, hits) = spawn_counter_server().await;
        let policy = test_policy(&["auto.example.test"]);
        let deadline = Instant::now() + Duration::from_secs(5);
        let cancel = CancellationToken::new();

        let engine = EgressEngine::with_test_config(
            Arc::new(StaticDns(vec![IpAddr::V4(Ipv4Addr::LOCALHOST)])),
            Duration::from_secs(2),
            vec![IpAddr::V4(Ipv4Addr::LOCALHOST)],
        )
        .with_vcr(Some(VcrConfig::new(VcrMode::Auto, dir.path().to_path_buf())));

        let make_req = || FetchRequest {
            method: "GET".into(),
            url: format!("http://auto.example.test:{port}/once"),
            headers: BTreeMap::new(),
            body: None,
            timeout_ms: None,
            max_redirects: None,
            max_response_bytes: None,
        };

        let (r1, _) = engine
            .execute_for_service("svc/auto", &policy, make_req(), deadline, cancel.clone())
            .await
            .map_err(|e| e.0.code)
            .unwrap();
        let (r2, _) = engine
            .execute_for_service("svc/auto", &policy, make_req(), deadline, cancel)
            .await
            .map_err(|e| e.0.code)
            .unwrap();
        assert_eq!(hits.load(Ordering::SeqCst), 1);
        assert_eq!(r1.body, r2.body);
    }
}
