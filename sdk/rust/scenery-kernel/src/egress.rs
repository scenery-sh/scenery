//! Central SSRF-safe outbound HTTP egress capability (`/host/v1/egress/fetch`).
//!
//! Services must explicitly opt in via an `egress { ... }` block in `.scn`.
//! Every outbound hop enforces:
//! - Scheme allowlist (`https` by default; `http` only when `allow_http = true`).
//! - Optional `allowed_hosts` match (exact hostnames or `*.domain` wildcards).
//! - Exhaustive IPv4/IPv6 public-address validation (blocking RFC 1918, loopback,
//!   link-local/metadata, CGNAT, NAT64, IPv4-mapped private, documentation,
//!   multicast, and all non-global IPv6 ranges).
//! - Single-lookup DNS resolution pinned directly into the HTTP connector to
//!   eliminate DNS rebinding while preserving TLS SNI and the `Host` header.
//! - Manual bounded redirects with per-hop revalidation and cross-origin
//!   stripping of `Authorization`, `Cookie`, and `Proxy-Authorization`.
//! - Connect timeout, overall deadline, request body ceiling, and streaming
//!   response body cap before buffering into memory.

use std::collections::BTreeMap;
use std::error::Error as StdError;
use std::fmt;
use std::future::Future;
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr, SocketAddr};
use std::pin::Pin;
use std::sync::{Arc, OnceLock};
use std::time::Duration;

use base64::{Engine, engine::general_purpose::STANDARD};
use futures_util::StreamExt;
use hyper::body::Incoming;
use hyper::{Method, StatusCode};
use reqwest::header::{HeaderMap, HeaderName, HeaderValue};
use serde::{Deserialize, Serialize};
use serde_json::json;
use tokio::sync::Semaphore;
use tokio::time::Instant;
use tokio_util::sync::CancellationToken;
use url::Url;

use crate::host::{Fault, Host, Reply, Scope, header, json_reply};
use crate::plan::{EgressPolicy, Service};
use crate::transport;

pub(crate) const DEFAULT_TIMEOUT: Duration = Duration::from_secs(15);
pub(crate) const MAX_TIMEOUT: Duration = Duration::from_secs(60);
pub(crate) const DEFAULT_CONNECT_TIMEOUT: Duration = Duration::from_secs(5);
pub(crate) const DEFAULT_MAX_REDIRECTS: u8 = 5;
pub(crate) const MAX_REDIRECTS_CEILING: u8 = 10;
pub(crate) const DEFAULT_MAX_RESPONSE_BYTES: u64 = 4 << 20;
pub(crate) const MAX_RESPONSE_BYTES_CEILING: u64 = 16 << 20;
pub(crate) const MAX_REQUEST_BODY_BYTES: usize = 4 << 20;
const MAX_CAPABILITY_ENVELOPE_BYTES: usize = 8 << 20;
const MAX_URL_BYTES: usize = 8192;
const MAX_REQUEST_HEADERS: usize = 128;
const MAX_REQUEST_HEADER_BYTES: usize = 64 << 10;
const MAX_RESPONSE_HEADERS: usize = 256;
const MAX_RESPONSE_HEADER_BYTES: usize = 64 << 10;
const MAX_CONCURRENT_REQUESTS: usize = 64;

/// Pluggable DNS lookup seam used by `SafeDnsResolver`. Production uses
/// `tokio::net::lookup_host`; unit tests inject deterministic resolvers to
/// verify DNS-rebinding immunity and multi-record validation without network I/O.
pub(crate) trait DnsLookup: Send + Sync {
    fn lookup<'a>(
        &'a self,
        host: &'a str,
    ) -> Pin<Box<dyn Future<Output = std::io::Result<Vec<IpAddr>>> + Send + 'a>>;
}

struct SystemDnsLookup;

impl DnsLookup for SystemDnsLookup {
    fn lookup<'a>(
        &'a self,
        host: &'a str,
    ) -> Pin<Box<dyn Future<Output = std::io::Result<Vec<IpAddr>>> + Send + 'a>> {
        Box::pin(async move {
            let addrs = tokio::net::lookup_host((host, 0)).await?;
            Ok(addrs.map(|addr| addr.ip()).collect())
        })
    }
}

#[derive(Debug)]
struct EgressBlockedError;

impl fmt::Display for EgressBlockedError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("egress target IP address is not public")
    }
}

impl StdError for EgressBlockedError {}

#[derive(Debug)]
struct NoDnsRecordsError;

impl fmt::Display for NoDnsRecordsError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("DNS lookup returned no addresses")
    }
}

impl StdError for NoDnsRecordsError {}

struct SafeDnsResolver {
    lookup: Arc<dyn DnsLookup>,
    #[cfg(test)]
    allow_test_ips: Vec<IpAddr>,
}

impl reqwest::dns::Resolve for SafeDnsResolver {
    fn resolve(&self, name: reqwest::dns::Name) -> reqwest::dns::Resolving {
        let host = name.as_str().to_owned();
        let lookup = self.lookup.clone();
        #[cfg(test)]
        let allow_test_ips = self.allow_test_ips.clone();
        Box::pin(async move {
            let ips = lookup
                .lookup(&host)
                .await
                .map_err(|err| Box::new(err) as Box<dyn StdError + Send + Sync>)?;
            if ips.is_empty() {
                return Err(Box::new(NoDnsRecordsError) as Box<dyn StdError + Send + Sync>);
            }
            let mut validated = Vec::with_capacity(ips.len());
            for ip in ips {
                let normalized = normalize_ip(ip);
                #[cfg(test)]
                let allowed = allow_test_ips.contains(&normalized) || is_public_ip(normalized);
                #[cfg(not(test))]
                let allowed = is_public_ip(normalized);
                if !allowed {
                    return Err(Box::new(EgressBlockedError) as Box<dyn StdError + Send + Sync>);
                }
                validated.push(SocketAddr::new(normalized, 0));
            }
            Ok(Box::new(validated.into_iter()) as reqwest::dns::Addrs)
        })
    }
}

/// Host-owned outbound HTTP egress engine. Holds a lazily initialized
/// `reqwest::Client` configured with `SafeDnsResolver`, no ambient proxies, no
/// automatic redirects, and no cross-request idle connection pooling.
pub(crate) struct EgressEngine {
    client: OnceLock<reqwest::Client>,
    lookup: Arc<dyn DnsLookup>,
    connect_timeout: Duration,
    permits: Arc<Semaphore>,
    #[cfg(test)]
    allow_test_ips: Vec<IpAddr>,
}

impl Default for EgressEngine {
    fn default() -> Self {
        Self::new()
    }
}

impl EgressEngine {
    pub(crate) fn new() -> Self {
        Self {
            client: OnceLock::new(),
            lookup: Arc::new(SystemDnsLookup),
            connect_timeout: DEFAULT_CONNECT_TIMEOUT,
            permits: Arc::new(Semaphore::new(MAX_CONCURRENT_REQUESTS)),
            #[cfg(test)]
            allow_test_ips: Vec::new(),
        }
    }

    #[cfg(test)]
    pub(crate) fn with_test_config(
        lookup: Arc<dyn DnsLookup>,
        connect_timeout: Duration,
        allow_test_ips: Vec<IpAddr>,
    ) -> Self {
        Self {
            client: OnceLock::new(),
            lookup,
            connect_timeout,
            permits: Arc::new(Semaphore::new(MAX_CONCURRENT_REQUESTS)),
            allow_test_ips,
        }
    }

    fn client(&self) -> Result<&reqwest::Client, Fault> {
        if let Some(client) = self.client.get() {
            return Ok(client);
        }
        let resolver = Arc::new(SafeDnsResolver {
            lookup: self.lookup.clone(),
            #[cfg(test)]
            allow_test_ips: self.allow_test_ips.clone(),
        });
        let built = reqwest::Client::builder()
            .redirect(reqwest::redirect::Policy::none())
            .no_proxy()
            .pool_max_idle_per_host(0)
            .connect_timeout(self.connect_timeout)
            .dns_resolver(resolver)
            .build()
            .map_err(Fault::internal)?;
        Ok(self.client.get_or_init(|| built))
    }

    fn is_ip_allowed(&self, ip: IpAddr) -> bool {
        let normalized = normalize_ip(ip);
        #[cfg(test)]
        if self.allow_test_ips.contains(&normalized) {
            return true;
        }
        is_public_ip(normalized)
    }

    /// Executes an outbound HTTP request under `policy`, bounded by `deadline`
    /// and `cancel`. Returns `(response, final_host)` on success or
    /// `Box<(fault, last_host)>` on error so callers can emit sanitized telemetry.
    pub(crate) async fn execute(
        &self,
        policy: &EgressPolicy,
        req: FetchRequest,
        call_deadline: Instant,
        cancel: CancellationToken,
    ) -> Result<(FetchResponse, String), Box<(Fault, String)>> {
        let method = parse_method(&req.method).map_err(|f| Box::new((f, String::new())))?;
        let mut body =
            decode_request_body(req.body.as_deref()).map_err(|f| Box::new((f, String::new())))?;
        let mut headers =
            build_request_headers(&req.headers).map_err(|f| Box::new((f, String::new())))?;

        let effective_timeout = resolve_timeout(policy, req.timeout_ms)
            .map_err(|f| Box::new((f, String::new())))?;
        let effective_max_redirects = resolve_max_redirects(policy, req.max_redirects)
            .map_err(|f| Box::new((f, String::new())))?;
        let effective_max_response_bytes =
            resolve_max_response_bytes(policy, req.max_response_bytes)
                .map_err(|f| Box::new((f, String::new())))?;

        let deadline = call_deadline.min(Instant::now() + effective_timeout);
        if cancel.is_cancelled() || Instant::now() >= deadline {
            return Err(Box::new((timeout_fault(), String::new())));
        }

        let mut current_url = parse_and_validate_url(&req.url, policy, self)?;
        let mut last_host = normalized_url_host(&current_url);

        let _permit = tokio::select! {
            () = cancel.cancelled() => return Err(Box::new((timeout_fault(), last_host))),
            acquired = tokio::time::timeout_at(deadline, self.permits.acquire()) => {
                match acquired {
                    Ok(Ok(permit)) => permit,
                    Ok(Err(err)) => return Err(Box::new((Fault::internal(err), last_host))),
                    Err(_) => return Err(Box::new((timeout_fault(), last_host))),
                }
            }
        };

        let client = self
            .client()
            .map_err(|f| Box::new((f, last_host.clone())))?;
        let mut current_method = method;
        let mut hops: u8 = 0;

        loop {
            last_host = normalized_url_host(&current_url);
            let mut builder = client
                .request(current_method.clone(), current_url.clone())
                .headers(headers.clone());
            if !body.is_empty() {
                builder = builder.body(body.clone());
            }
            let built = builder.build().map_err(|_| {
                Box::new((
                    Fault::new(400, "invalid_argument", "invalid egress HTTP request"),
                    last_host.clone(),
                ))
            })?;

            let response = tokio::select! {
                () = cancel.cancelled() => return Err(Box::new((timeout_fault(), last_host))),
                result = tokio::time::timeout_at(deadline, client.execute(built)) => {
                    match result {
                        Ok(Ok(resp)) => resp,
                        Ok(Err(err)) => return Err(Box::new((classify_reqwest_error(&err), last_host))),
                        Err(_) => return Err(Box::new((timeout_fault(), last_host))),
                    }
                }
            };

            let status = response.status();
            if is_redirect_status(status)
                && let Some(location) = response.headers().get(reqwest::header::LOCATION)
            {
                if effective_max_redirects == 0 {
                    // Redirects explicitly disabled: return the 3xx response verbatim.
                    let resp = read_bounded_response(
                        response,
                        &current_url,
                        effective_max_response_bytes,
                        deadline,
                        &cancel,
                    )
                    .await
                    .map_err(|f| Box::new((f, last_host.clone())))?;
                    return Ok((resp, last_host));
                }
                if hops >= effective_max_redirects {
                    return Err(Box::new((
                        fault_with_reason(
                            422,
                            "failed_precondition",
                            "egress request exceeded maximum redirects",
                            "too_many_redirects",
                        ),
                        last_host,
                    )));
                }
                let location_str = location.to_str().map_err(|_| {
                    Box::new((
                        Fault::new(
                            502,
                            "unavailable",
                            "egress upstream returned invalid redirect location",
                        ),
                        last_host.clone(),
                    ))
                })?;
                let next_url = current_url.join(location_str).map_err(|_| {
                    Box::new((
                        Fault::new(
                            502,
                            "unavailable",
                            "egress upstream returned invalid redirect location",
                        ),
                        last_host.clone(),
                    ))
                })?;
                let validated_next = parse_and_validate_url(next_url.as_str(), policy, self)?;

                // Strip credentials whenever a redirect crosses scheme, host, or port.
                if current_url.origin() != validated_next.origin() {
                    headers.remove(reqwest::header::AUTHORIZATION);
                    headers.remove(reqwest::header::COOKIE);
                    headers.remove(reqwest::header::PROXY_AUTHORIZATION);
                }

                // Follow RFC 9110 redirect method/body semantics.
                let switch_to_get = status == reqwest::StatusCode::SEE_OTHER
                    || (matches!(
                        status,
                        reqwest::StatusCode::MOVED_PERMANENTLY | reqwest::StatusCode::FOUND
                    ) && current_method == reqwest::Method::POST);
                if switch_to_get && current_method != reqwest::Method::HEAD {
                    current_method = reqwest::Method::GET;
                    body.clear();
                    headers.remove(reqwest::header::CONTENT_TYPE);
                    headers.remove(reqwest::header::CONTENT_ENCODING);
                    headers.remove(reqwest::header::CONTENT_LANGUAGE);
                    headers.remove(reqwest::header::CONTENT_LOCATION);
                    headers.remove(reqwest::header::CONTENT_LENGTH);
                }

                // Drop the redirect response body without buffering it.
                drop(response);
                current_url = validated_next;
                hops += 1;
                continue;
            }

            let resp = read_bounded_response(
                response,
                &current_url,
                effective_max_response_bytes,
                deadline,
                &cancel,
            )
            .await
            .map_err(|f| Box::new((f, last_host.clone())))?;
            return Ok((resp, last_host));
        }
    }
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub(crate) struct FetchRequest {
    #[serde(default)]
    pub method: String,
    pub url: String,
    #[serde(default)]
    pub headers: BTreeMap<String, Vec<String>>,
    #[serde(default)]
    pub body: Option<String>,
    #[serde(default)]
    pub timeout_ms: Option<u64>,
    #[serde(default)]
    pub max_redirects: Option<u8>,
    #[serde(default)]
    pub max_response_bytes: Option<u64>,
}

#[derive(Debug, Serialize, Deserialize)]
pub(crate) struct FetchResponse {
    pub status: u16,
    pub headers: BTreeMap<String, Vec<String>>,
    pub body: String,
    pub final_url: String,
}

/// Handles `POST /host/v1/egress/fetch` for worker invocations.
pub(crate) async fn serve_fetch(
    host: &Host,
    scope: &Scope,
    service: &Service,
    body: Incoming,
) -> Result<Reply, Fault> {
    let Some(policy) = service.egress.as_ref() else {
        return Err(fault_with_reason(
            403,
            "permission_denied",
            "service does not declare egress capability",
            "capability_not_granted",
        ));
    };
    let raw = transport::read(body, MAX_CAPABILITY_ENVELOPE_BYTES)
        .await
        .map_err(|_| Fault::new(400, "invalid_argument", "invalid egress fetch request"))?;
    let req: FetchRequest = serde_json::from_slice(&raw)
        .map_err(|_| Fault::new(400, "invalid_argument", "invalid egress fetch request"))?;
    let method_label = if req.method.trim().is_empty() {
        "GET".to_owned()
    } else {
        req.method.trim().to_ascii_uppercase()
    };

    let started = Instant::now();
    let result = host
        .egress
        .execute(policy, req, scope.call.deadline, scope.cancel.clone())
        .await;
    let duration = started.elapsed();

    match result {
        Ok((resp, target_host)) => {
            if let Ok(span) = scope.call.child_span() {
                host.telemetry.egress_span(
                    &span,
                    service,
                    &scope.endpoint,
                    &target_host,
                    &method_label,
                    Some(resp.status),
                    duration,
                    "",
                );
            }
            let payload = serde_json::to_value(&resp).map_err(Fault::internal)?;
            let mut reply = json_reply(StatusCode::OK, &payload);
            header(reply.headers_mut(), "cache-control", "no-store");
            Ok(reply)
        }
        Err(boxed) => {
            let (fault, target_host) = *boxed;
            if let Ok(span) = scope.call.child_span() {
                host.telemetry.egress_span(
                    &span,
                    service,
                    &scope.endpoint,
                    &target_host,
                    &method_label,
                    None,
                    duration,
                    fault.code,
                );
            }
            Err(fault)
        }
    }
}

/// Validates a service's declarative `EgressPolicy` during bundle verification.
pub(crate) fn verify_policy(service: &str, policy: &EgressPolicy) -> anyhow::Result<()> {
    for pattern in &policy.allowed_hosts {
        anyhow::ensure!(
            valid_host_pattern(pattern),
            "service {service} declares invalid egress allowed_hosts entry {pattern:?}"
        );
    }
    anyhow::ensure!(
        policy.max_response_bytes <= MAX_RESPONSE_BYTES_CEILING,
        "service {service} egress max_response_bytes exceeds 16 MiB ceiling"
    );
    if let Some(redirects) = policy.max_redirects {
        anyhow::ensure!(
            redirects <= MAX_REDIRECTS_CEILING,
            "service {service} egress max_redirects exceeds {MAX_REDIRECTS_CEILING}"
        );
    }
    anyhow::ensure!(
        policy.timeout_nanos <= MAX_TIMEOUT.as_nanos() as u64,
        "service {service} egress timeout exceeds 60s ceiling"
    );
    Ok(())
}

/// Returns `true` if `ip` is globally routable on the public internet and safe
/// for outbound HTTP egress. Blocks every private, loopback, link-local,
/// metadata, CGNAT, NAT64, documentation, benchmarking, multicast, reserved,
/// and non-global IPv4/IPv6 range.
pub(crate) fn is_public_ip(ip: IpAddr) -> bool {
    match ip {
        IpAddr::V4(v4) => is_public_ipv4(v4),
        IpAddr::V6(v6) => is_public_ipv6(v6),
    }
}

pub(crate) fn is_public_ipv4(ip: Ipv4Addr) -> bool {
    const BLOCKED_V4: &[([u8; 4], u32)] = &[
        ([0, 0, 0, 0], 8),       // Unspecified / "this network" (RFC 1122)
        ([10, 0, 0, 0], 8),      // RFC 1918 private
        ([100, 64, 0, 0], 10),   // CGNAT / Shared Address Space (RFC 6598)
        ([127, 0, 0, 0], 8),     // Loopback (RFC 1122)
        ([169, 254, 0, 0], 16),  // Link-local / cloud metadata (RFC 3927)
        ([172, 16, 0, 0], 12),   // RFC 1918 private
        ([192, 0, 0, 0], 24),    // IETF protocol assignments (RFC 6890)
        ([192, 0, 2, 0], 24),    // TEST-NET-1 (RFC 5737)
        ([192, 88, 99, 0], 24),  // 6to4 Relay Anycast (deprecated, RFC 7526)
        ([192, 168, 0, 0], 16),  // RFC 1918 private
        ([198, 18, 0, 0], 15),   // Benchmarking (RFC 2544)
        ([198, 51, 100, 0], 24), // TEST-NET-2 (RFC 5737)
        ([203, 0, 113, 0], 24),  // TEST-NET-3 (RFC 5737)
        ([224, 0, 0, 0], 4),     // Multicast (RFC 5771)
        ([240, 0, 0, 0], 4),     // Reserved + limited broadcast 255.255.255.255
    ];
    !BLOCKED_V4
        .iter()
        .any(|&(net, prefix)| ipv4_in_cidr(ip, net, prefix))
}

pub(crate) fn is_public_ipv6(ip: Ipv6Addr) -> bool {
    // Unwrap IPv4-mapped addresses (::ffff:0:0/96) and validate the inner IPv4.
    if let Some(v4) = ip.to_ipv4_mapped() {
        return is_public_ipv4(v4);
    }
    // Explicitly block NAT64 prefixes (RFC 6052 well-known, RFC 8215 local-use).
    if ipv6_in_cidr(ip, [0x0064, 0xff9b, 0, 0, 0, 0, 0, 0], 96)
        || ipv6_in_cidr(ip, [0x0064, 0xff9b, 0x0001, 0, 0, 0, 0, 0], 48)
    {
        return false;
    }
    // Only allow IANA Global Unicast (2000::/3). This rejects ::/128, ::1/128,
    // ::/96, 100::/64 (discard), fc00::/7 (ULA), fe80::/10 (link-local),
    // fec0::/10 (site-local), ff00::/8 (multicast), and all other non-global ranges.
    if !ipv6_in_cidr(ip, [0x2000, 0, 0, 0, 0, 0, 0, 0], 3) {
        return false;
    }
    // Block special-purpose / non-public prefixes carved out of 2000::/3.
    const BLOCKED_V6_IN_GLOBAL: &[([u16; 8], u32)] = &[
        ([0x2001, 0x0000, 0, 0, 0, 0, 0, 0], 32), // Teredo tunneling (RFC 4380)
        ([0x2001, 0x0002, 0, 0, 0, 0, 0, 0], 48), // Benchmarking (RFC 5180)
        ([0x2001, 0x0010, 0, 0, 0, 0, 0, 0], 28), // ORCHID (RFC 4843)
        ([0x2001, 0x0020, 0, 0, 0, 0, 0, 0], 28), // ORCHIDv2 (RFC 7343)
        ([0x2001, 0x0db8, 0, 0, 0, 0, 0, 0], 32), // Documentation (RFC 3849)
        ([0x2002, 0x0000, 0, 0, 0, 0, 0, 0], 16), // 6to4 tunneling (RFC 3056)
        ([0x3fff, 0x0000, 0, 0, 0, 0, 0, 0], 20), // Documentation (RFC 9637)
    ];
    !BLOCKED_V6_IN_GLOBAL
        .iter()
        .any(|&(net, prefix)| ipv6_in_cidr(ip, net, prefix))
}

fn normalize_ip(ip: IpAddr) -> IpAddr {
    match ip {
        IpAddr::V6(v6) => v6
            .to_ipv4_mapped()
            .map(IpAddr::V4)
            .unwrap_or(IpAddr::V6(v6)),
        IpAddr::V4(v4) => IpAddr::V4(v4),
    }
}

fn ipv4_in_cidr(ip: Ipv4Addr, network: [u8; 4], prefix: u32) -> bool {
    let mask = if prefix == 0 {
        0
    } else {
        u32::MAX << (32 - prefix)
    };
    (u32::from(ip) & mask) == (u32::from(Ipv4Addr::from(network)) & mask)
}

fn ipv6_in_cidr(ip: Ipv6Addr, network: [u16; 8], prefix: u32) -> bool {
    let mask = if prefix == 0 {
        0
    } else {
        u128::MAX << (128 - prefix)
    };
    (u128::from(ip) & mask) == (u128::from(Ipv6Addr::from(network)) & mask)
}

fn parse_and_validate_url(
    raw: &str,
    policy: &EgressPolicy,
    engine: &EgressEngine,
) -> Result<Url, Box<(Fault, String)>> {
    let trimmed = raw.trim();
    if trimmed.is_empty() || trimmed.len() > MAX_URL_BYTES || trimmed.chars().any(char::is_control) {
        return Err(Box::new((
            Fault::new(400, "invalid_argument", "egress URL is invalid"),
            String::new(),
        )));
    }
    let mut url = Url::parse(trimmed).map_err(|_| {
        Box::new((
            Fault::new(400, "invalid_argument", "egress URL is invalid"),
            String::new(),
        ))
    })?;
    url.set_fragment(None);
    let host_label = normalized_url_host(&url);

    if !url.username().is_empty() || url.password().is_some() {
        return Err(Box::new((
            Fault::new(
                400,
                "invalid_argument",
                "egress URL must not contain embedded credentials",
            ),
            host_label,
        )));
    }

    match url.scheme() {
        "https" => {}
        "http" if policy.allow_http => {}
        _ => {
            return Err(Box::new((
                fault_with_reason(
                    403,
                    "permission_denied",
                    "egress scheme is not allowed",
                    "scheme_not_allowed",
                ),
                host_label,
            )));
        }
    }

    match url.port_or_known_default() {
        Some(port) if port > 0 => {}
        _ => {
            return Err(Box::new((
                Fault::new(400, "invalid_argument", "egress URL port is invalid"),
                host_label,
            )));
        }
    }

    match url.host() {
        Some(url::Host::Ipv4(ip)) => {
            if !engine.is_ip_allowed(IpAddr::V4(ip)) {
                return Err(Box::new((ssrf_blocked_fault(), host_label)));
            }
            if !host_matches_allowlist(&ip.to_string(), true, &policy.allowed_hosts) {
                return Err(Box::new((host_not_allowed_fault(), host_label)));
            }
        }
        Some(url::Host::Ipv6(ip)) => {
            if !engine.is_ip_allowed(IpAddr::V6(ip)) {
                return Err(Box::new((ssrf_blocked_fault(), host_label)));
            }
            if !host_matches_allowlist(&ip.to_string(), true, &policy.allowed_hosts) {
                return Err(Box::new((host_not_allowed_fault(), host_label)));
            }
        }
        Some(url::Host::Domain(domain)) => {
            let normalized = domain.trim_end_matches('.').to_ascii_lowercase();
            if normalized.is_empty() {
                return Err(Box::new((
                    Fault::new(400, "invalid_argument", "egress URL host is missing"),
                    String::new(),
                )));
            }
            if normalized == "localhost" || normalized.ends_with(".localhost") {
                return Err(Box::new((ssrf_blocked_fault(), normalized)));
            }
            if !host_matches_allowlist(&normalized, false, &policy.allowed_hosts) {
                return Err(Box::new((host_not_allowed_fault(), normalized)));
            }
        }
        None => {
            return Err(Box::new((
                Fault::new(400, "invalid_argument", "egress URL host is missing"),
                String::new(),
            )));
        }
    }

    Ok(url)
}

fn normalized_url_host(url: &Url) -> String {
    match url.host() {
        Some(url::Host::Domain(domain)) => domain.trim_end_matches('.').to_ascii_lowercase(),
        Some(url::Host::Ipv4(ip)) => ip.to_string(),
        Some(url::Host::Ipv6(ip)) => ip.to_string(),
        None => String::new(),
    }
}

fn host_matches_allowlist(host: &str, is_ip: bool, allowlist: &[String]) -> bool {
    if allowlist.is_empty() {
        return true;
    }
    let normalized_host = host.trim_end_matches('.').to_ascii_lowercase();
    allowlist.iter().any(|entry| {
        let pattern = entry.trim().trim_end_matches('.').to_ascii_lowercase();
        if let Some(suffix) = pattern.strip_prefix("*.") {
            if is_ip {
                return false;
            }
            normalized_host.len() > suffix.len() + 1
                && normalized_host.ends_with(suffix)
                && normalized_host.as_bytes()[normalized_host.len() - suffix.len() - 1] == b'.'
        } else {
            normalized_host == pattern
        }
    })
}

fn valid_host_pattern(raw: &str) -> bool {
    let pattern = raw.trim();
    if pattern.is_empty() || pattern.len() > 253 {
        return false;
    }
    if pattern
        .bytes()
        .any(|b| matches!(b, b':' | b'/' | b'?' | b'#' | b'@' | b' ' | b'\t' | b'\r' | b'\n'))
    {
        return false;
    }
    let host = pattern.trim_end_matches('.');
    let host = if let Some(suffix) = host.strip_prefix("*.") {
        if !suffix.contains('.') {
            return false;
        }
        suffix
    } else {
        host
    };
    if host.is_empty() || host.contains('*') {
        return false;
    }
    host.split('.').all(|label| {
        !label.is_empty()
            && label.len() <= 63
            && !label.starts_with('-')
            && !label.ends_with('-')
            && label
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || b == b'-')
    })
}

fn parse_method(raw: &str) -> Result<reqwest::Method, Fault> {
    let trimmed = raw.trim();
    let method = if trimmed.is_empty() {
        Method::GET
    } else {
        trimmed
            .to_ascii_uppercase()
            .parse::<Method>()
            .map_err(|_| Fault::new(400, "invalid_argument", "unsupported egress HTTP method"))?
    };
    match method {
        Method::GET => Ok(reqwest::Method::GET),
        Method::HEAD => Ok(reqwest::Method::HEAD),
        Method::POST => Ok(reqwest::Method::POST),
        Method::PUT => Ok(reqwest::Method::PUT),
        Method::PATCH => Ok(reqwest::Method::PATCH),
        Method::DELETE => Ok(reqwest::Method::DELETE),
        Method::OPTIONS => Ok(reqwest::Method::OPTIONS),
        _ => Err(Fault::new(
            400,
            "invalid_argument",
            "unsupported egress HTTP method",
        )),
    }
}

fn decode_request_body(encoded: Option<&str>) -> Result<Vec<u8>, Fault> {
    let Some(encoded) = encoded.map(str::trim).filter(|v| !v.is_empty()) else {
        return Ok(Vec::new());
    };
    // Reject obviously oversized base64 before decoding into RAM.
    if encoded.len() > (MAX_REQUEST_BODY_BYTES / 3 + 2) * 4 {
        return Err(Fault::new(
            400,
            "invalid_argument",
            "egress request body exceeds maximum size of 4 MiB",
        ));
    }
    let decoded = STANDARD
        .decode(encoded)
        .map_err(|_| Fault::new(400, "invalid_argument", "invalid base64 egress request body"))?;
    if decoded.len() > MAX_REQUEST_BODY_BYTES {
        return Err(Fault::new(
            400,
            "invalid_argument",
            "egress request body exceeds maximum size of 4 MiB",
        ));
    }
    Ok(decoded)
}

fn build_request_headers(raw: &BTreeMap<String, Vec<String>>) -> Result<HeaderMap, Fault> {
    let mut headers = HeaderMap::new();
    let mut count: usize = 0;
    let mut total_bytes: usize = 0;
    for (name, values) in raw {
        let lower = name.trim().to_ascii_lowercase();
        if matches!(
            lower.as_str(),
            "host"
                | "connection"
                | "keep-alive"
                | "proxy-authenticate"
                | "proxy-connection"
                | "te"
                | "trailer"
                | "transfer-encoding"
                | "upgrade"
                | "content-length"
        ) {
            continue;
        }
        let header_name = HeaderName::from_bytes(lower.as_bytes()).map_err(|_| {
            Fault::new(400, "invalid_argument", "invalid egress request header name")
        })?;
        for value in values {
            count += 1;
            total_bytes = total_bytes.saturating_add(lower.len() + value.len());
            if count > MAX_REQUEST_HEADERS || total_bytes > MAX_REQUEST_HEADER_BYTES {
                return Err(Fault::new(
                    400,
                    "invalid_argument",
                    "egress request headers exceed limit",
                ));
            }
            let header_value = HeaderValue::from_str(value).map_err(|_| {
                Fault::new(
                    400,
                    "invalid_argument",
                    "invalid egress request header value",
                )
            })?;
            headers.append(header_name.clone(), header_value);
        }
    }
    Ok(headers)
}

fn resolve_timeout(policy: &EgressPolicy, requested_ms: Option<u64>) -> Result<Duration, Fault> {
    let policy_timeout = if policy.timeout_nanos > 0 {
        Duration::from_nanos(policy.timeout_nanos).min(MAX_TIMEOUT)
    } else {
        DEFAULT_TIMEOUT
    };
    let Some(ms) = requested_ms else {
        return Ok(policy_timeout);
    };
    if ms == 0 {
        return Err(Fault::new(
            400,
            "invalid_argument",
            "egress timeout_ms must be positive",
        ));
    }
    Ok(Duration::from_millis(ms).min(policy_timeout))
}

fn resolve_max_redirects(policy: &EgressPolicy, requested: Option<u8>) -> Result<u8, Fault> {
    let policy_limit = policy
        .max_redirects
        .unwrap_or(DEFAULT_MAX_REDIRECTS)
        .min(MAX_REDIRECTS_CEILING);
    Ok(requested.map_or(policy_limit, |n| n.min(policy_limit)))
}

fn resolve_max_response_bytes(policy: &EgressPolicy, requested: Option<u64>) -> Result<u64, Fault> {
    let policy_limit = if policy.max_response_bytes > 0 {
        policy.max_response_bytes.min(MAX_RESPONSE_BYTES_CEILING)
    } else {
        DEFAULT_MAX_RESPONSE_BYTES
    };
    let Some(bytes) = requested else {
        return Ok(policy_limit);
    };
    if bytes == 0 {
        return Err(Fault::new(
            400,
            "invalid_argument",
            "egress max_response_bytes must be positive",
        ));
    }
    Ok(bytes.min(policy_limit))
}

fn is_redirect_status(status: reqwest::StatusCode) -> bool {
    matches!(
        status,
        reqwest::StatusCode::MOVED_PERMANENTLY
            | reqwest::StatusCode::FOUND
            | reqwest::StatusCode::SEE_OTHER
            | reqwest::StatusCode::TEMPORARY_REDIRECT
            | reqwest::StatusCode::PERMANENT_REDIRECT
    )
}

async fn read_bounded_response(
    response: reqwest::Response,
    final_url: &Url,
    max_response_bytes: u64,
    deadline: Instant,
    cancel: &CancellationToken,
) -> Result<FetchResponse, Fault> {
    if let Some(content_length) = response.content_length()
        && content_length > max_response_bytes
    {
        return Err(response_too_large_fault());
    }

    let status = response.status().as_u16();
    let headers = collect_response_headers(response.headers())?;

    let mut body = Vec::new();
    let mut stream = response.bytes_stream();
    loop {
        let next = tokio::select! {
            () = cancel.cancelled() => return Err(timeout_fault()),
            chunk = tokio::time::timeout_at(deadline, stream.next()) => {
                match chunk {
                    Ok(item) => item,
                    Err(_) => return Err(timeout_fault()),
                }
            }
        };
        let Some(chunk_result) = next else {
            break;
        };
        let chunk = chunk_result
            .map_err(|_| Fault::new(502, "unavailable", "egress response stream failed"))?;
        if (body.len() as u64).saturating_add(chunk.len() as u64) > max_response_bytes {
            return Err(response_too_large_fault());
        }
        body.extend_from_slice(&chunk);
    }

    Ok(FetchResponse {
        status,
        headers,
        body: STANDARD.encode(&body),
        final_url: final_url.as_str().to_owned(),
    })
}

fn collect_response_headers(raw: &HeaderMap) -> Result<BTreeMap<String, Vec<String>>, Fault> {
    let mut out: BTreeMap<String, Vec<String>> = BTreeMap::new();
    let mut count: usize = 0;
    let mut total_bytes: usize = 0;
    for (name, value) in raw {
        let key = name.as_str();
        if matches!(
            key,
            "connection" | "keep-alive" | "transfer-encoding" | "upgrade"
        ) {
            continue;
        }
        let Ok(text) = value.to_str() else {
            continue;
        };
        count += 1;
        total_bytes = total_bytes.saturating_add(key.len() + text.len());
        if count > MAX_RESPONSE_HEADERS || total_bytes > MAX_RESPONSE_HEADER_BYTES {
            return Err(Fault::new(
                502,
                "unavailable",
                "egress upstream response headers exceed limit",
            ));
        }
        out.entry(key.to_owned()).or_default().push(text.to_owned());
    }
    Ok(out)
}

fn classify_reqwest_error(err: &reqwest::Error) -> Fault {
    if contains_blocked_error(err) {
        return ssrf_blocked_fault();
    }
    if err.is_timeout() {
        return timeout_fault();
    }
    Fault::new(502, "unavailable", "egress upstream request failed")
}

fn contains_blocked_error(err: &(dyn StdError + 'static)) -> bool {
    let mut current: Option<&(dyn StdError + 'static)> = Some(err);
    while let Some(source) = current {
        if source.is::<EgressBlockedError>() {
            return true;
        }
        current = source.source();
    }
    false
}

fn fault_with_reason(
    status: u16,
    code: &'static str,
    message: &'static str,
    reason: &'static str,
) -> Fault {
    Fault::new(status, code, message).with_details(json!({ "reason": reason }))
}

fn ssrf_blocked_fault() -> Fault {
    fault_with_reason(
        403,
        "permission_denied",
        "egress target address is blocked",
        "ssrf_blocked",
    )
}

fn host_not_allowed_fault() -> Fault {
    fault_with_reason(
        403,
        "permission_denied",
        "egress host is not allowed",
        "host_not_allowed",
    )
}

fn response_too_large_fault() -> Fault {
    fault_with_reason(
        413,
        "failed_precondition",
        "egress response exceeds maximum allowed size",
        "response_too_large",
    )
}

fn timeout_fault() -> Fault {
    Fault::new(504, "deadline_exceeded", "egress request timed out")
}

#[cfg(test)]
mod tests {
    use super::*;
    use bytes::Bytes;
    use http_body_util::Full;
    use hyper::service::service_fn;
    use hyper_util::rt::TokioIo;
    use std::collections::VecDeque;
    use std::sync::Mutex;
    use std::sync::atomic::{AtomicUsize, Ordering};
    use tokio::net::TcpListener;

    #[test]
    fn ipv4_cidr_classifier_blocks_all_non_public_ranges() {
        let blocked = [
            // 0.0.0.0/8 unspecified
            "0.0.0.0",
            "0.255.255.255",
            // 10.0.0.0/8 RFC 1918
            "10.0.0.1",
            "10.255.255.254",
            // 100.64.0.0/10 CGNAT
            "100.64.0.0",
            "100.64.0.1",
            "100.127.255.255",
            // 127.0.0.0/8 loopback
            "127.0.0.1",
            "127.255.255.254",
            // 169.254.0.0/16 link-local / cloud metadata
            "169.254.0.1",
            "169.254.169.254",
            "169.254.255.254",
            // 172.16.0.0/12 RFC 1918
            "172.16.0.1",
            "172.31.255.254",
            // 192.0.0.0/24 IETF protocol assignments
            "192.0.0.1",
            "192.0.0.255",
            // 192.0.2.0/24 TEST-NET-1
            "192.0.2.1",
            // 192.88.99.0/24 6to4 relay
            "192.88.99.1",
            // 192.168.0.0/16 RFC 1918
            "192.168.0.1",
            "192.168.255.254",
            // 198.18.0.0/15 benchmarking
            "198.18.0.1",
            "198.19.255.254",
            // 198.51.100.0/24 TEST-NET-2
            "198.51.100.1",
            // 203.0.113.0/24 TEST-NET-3
            "203.0.113.1",
            // 224.0.0.0/4 multicast
            "224.0.0.1",
            "239.255.255.255",
            // 240.0.0.0/4 reserved & broadcast
            "240.0.0.1",
            "255.255.255.255",
        ];
        for addr in blocked {
            let ip: IpAddr = addr.parse().unwrap();
            assert!(!is_public_ip(ip), "expected {addr} to be blocked");
        }

        let allowed = [
            "1.1.1.1",
            "8.8.8.8",
            "9.255.255.255",
            "11.0.0.1",
            "93.184.216.34",
            "100.63.255.255",
            "100.128.0.0",
            "172.15.255.255",
            "172.32.0.1",
            "192.0.1.1",
            "192.0.3.1",
            "192.167.255.255",
            "192.169.0.1",
            "198.17.255.255",
            "198.20.0.1",
            "223.255.255.255",
        ];
        for addr in allowed {
            let ip: IpAddr = addr.parse().unwrap();
            assert!(is_public_ip(ip), "expected {addr} to be public");
        }
    }

    #[test]
    fn ipv6_cidr_classifier_blocks_non_public_and_unwraps_v4_mapped() {
        let blocked = [
            // Unspecified and loopback
            "::",
            "::1",
            // IPv4-mapped non-public
            "::ffff:127.0.0.1",
            "::ffff:10.0.0.1",
            "::ffff:169.254.169.254",
            "::ffff:100.64.0.1",
            "::ffff:192.168.1.1",
            "::ffff:0.0.0.0",
            // Deprecated IPv4-compatible
            "::93.184.216.34",
            // NAT64 well-known and local-use
            "64:ff9b::169.254.169.254",
            "64:ff9b::93.184.216.34",
            "64:ff9b:1::10.0.0.1",
            "64:ff9b:1::93.184.216.34",
            // Discard
            "100::1",
            // Teredo
            "2001::1",
            // Benchmarking
            "2001:2::1",
            // ORCHID & ORCHIDv2
            "2001:10::1",
            "2001:1f:ffff::1",
            "2001:20::1",
            // Documentation
            "2001:db8::1",
            "2001:db8:ffff::1",
            "3fff::1",
            "3fff:0fff::1",
            // 6to4 tunneling (can embed private IPv4)
            "2002:7f00:0001::1",
            "2002:a9fe:a9fe::1",
            // ULA
            "fc00::1",
            "fd12:3456:789a::1",
            // Link-local
            "fe80::1",
            // Site-local (deprecated)
            "fec0::1",
            // Multicast
            "ff02::1",
            // Outside 2000::/3
            "4000::1",
        ];
        for addr in blocked {
            let ip: IpAddr = addr.parse().unwrap();
            assert!(!is_public_ip(ip), "expected {addr} to be blocked");
        }

        let allowed = [
            "2606:4700:4700::1111",
            "2001:4860:4860::8888",
            "2a00:1450:4001:81a::200e",
            "3fff:1000::1",
            // IPv4-mapped public IPv4 unwraps and validates as public
            "::ffff:93.184.216.34",
            "::ffff:1.1.1.1",
        ];
        for addr in allowed {
            let ip: IpAddr = addr.parse().unwrap();
            assert!(is_public_ip(ip), "expected {addr} to be public");
        }
    }

    #[test]
    fn url_validation_rejects_obfuscated_ips_schemes_and_disallowed_hosts() {
        let engine = EgressEngine::new();
        let https_only = EgressPolicy::default();
        let allow_http = EgressPolicy {
            allow_http: true,
            ..Default::default()
        };

        // Scheme enforcement
        assert_eq!(
            parse_and_validate_url("http://example.com/", &https_only, &engine)
                .unwrap_err()
                .0
                .status,
            403
        );
        assert_eq!(
            parse_and_validate_url("file:///etc/passwd", &allow_http, &engine)
                .unwrap_err()
                .0
                .status,
            403
        );
        assert_eq!(
            parse_and_validate_url("gopher://127.0.0.1:70/", &allow_http, &engine)
                .unwrap_err()
                .0
                .status,
            403
        );

        // Embedded credentials rejected
        assert_eq!(
            parse_and_validate_url("https://user:pass@example.com/", &https_only, &engine)
                .unwrap_err()
                .0
                .status,
            400
        );

        // Obfuscated literal IPs normalized by WHATWG URL parser and blocked
        for bad in [
            "http://127.0.0.1/",
            "http://127.1/",
            "http://0177.0.0.1/",
            "http://2130706433/",
            "http://0x7f000001/",
            "http://169.254.169.254/latest/meta-data/",
            "http://[::1]/",
            "http://[::ffff:127.0.0.1]/",
            "http://[::ffff:7f00:1]/",
            "http://[64:ff9b::169.254.169.254]/",
            "http://localhost/",
            "http://sub.localhost/",
            "http://localhost./",
        ] {
            let err = parse_and_validate_url(bad, &allow_http, &engine).unwrap_err().0;
            assert_eq!(err.status, 403, "expected 403 for {bad}");
            assert_eq!(err.envelope()["meta"]["reason"], "ssrf_blocked", "for {bad}");
        }

        // allowed_hosts matching (exact + leading wildcard)
        let scoped = EgressPolicy {
            allowed_hosts: vec!["api.stripe.com".into(), "*.hooks.example.com".into()],
            ..Default::default()
        };
        assert!(parse_and_validate_url("https://api.stripe.com/v1", &scoped, &engine).is_ok());
        assert!(parse_and_validate_url("https://API.STRIPE.COM./v1", &scoped, &engine).is_ok());
        assert!(parse_and_validate_url("https://eu.hooks.example.com/in", &scoped, &engine).is_ok());
        assert!(parse_and_validate_url("https://a.b.hooks.example.com/in", &scoped, &engine).is_ok());
        // Wildcard must NOT match bare apex or sibling suffix
        assert_eq!(
            parse_and_validate_url("https://hooks.example.com/in", &scoped, &engine)
                .unwrap_err()
                .0
                .envelope()["meta"]["reason"],
            "host_not_allowed"
        );
        assert_eq!(
            parse_and_validate_url("https://evil-hooks.example.com/in", &scoped, &engine)
                .unwrap_err()
                .0
                .envelope()["meta"]["reason"],
            "host_not_allowed"
        );
        assert_eq!(
            parse_and_validate_url("https://evil.com/", &scoped, &engine)
                .unwrap_err()
                .0
                .envelope()["meta"]["reason"],
            "host_not_allowed"
        );
    }

    struct SequenceDnsLookup {
        calls: AtomicUsize,
        responses: Mutex<VecDeque<Vec<IpAddr>>>,
    }

    impl SequenceDnsLookup {
        fn new(responses: Vec<Vec<IpAddr>>) -> Arc<Self> {
            Arc::new(Self {
                calls: AtomicUsize::new(0),
                responses: Mutex::new(responses.into()),
            })
        }

        fn call_count(&self) -> usize {
            self.calls.load(Ordering::SeqCst)
        }
    }

    impl DnsLookup for SequenceDnsLookup {
        fn lookup<'a>(
            &'a self,
            _host: &'a str,
        ) -> Pin<Box<dyn Future<Output = std::io::Result<Vec<IpAddr>>> + Send + 'a>> {
            self.calls.fetch_add(1, Ordering::SeqCst);
            let ips = self
                .responses
                .lock()
                .unwrap()
                .pop_front()
                .unwrap_or_default();
            Box::pin(async move { Ok(ips) })
        }
    }

    async fn spawn_http_server<F, Fut>(handler: F) -> (SocketAddr, tokio::task::JoinHandle<()>)
    where
        F: Fn(hyper::Request<hyper::body::Incoming>) -> Fut + Send + Sync + 'static,
        Fut: Future<Output = hyper::Response<Full<Bytes>>> + Send + 'static,
    {
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let handler = Arc::new(handler);
        let task = tokio::spawn(async move {
            while let Ok((stream, _)) = listener.accept().await {
                let handler = handler.clone();
                tokio::spawn(async move {
                    let _ = hyper::server::conn::http1::Builder::new()
                        .serve_connection(
                            TokioIo::new(stream),
                            service_fn(move |req| {
                                let handler = handler.clone();
                                async move { Ok::<_, Infallible>(handler(req).await) }
                            }),
                        )
                        .await;
                });
            }
        });
        (addr, task)
    }

    use std::convert::Infallible;

    #[tokio::test]
    async fn dns_rebinding_pinned_connect_resolves_once_and_preserves_host_header() {
        let seen_host = Arc::new(Mutex::new(String::new()));
        let seen_host_srv = seen_host.clone();
        let (addr, server) = spawn_http_server(move |req| {
            let seen_host_req = seen_host_srv.clone();
            async move {
                let host = req
                    .headers()
                    .get("host")
                    .and_then(|v| v.to_str().ok())
                    .unwrap_or_default()
                    .to_owned();
                *seen_host_req.lock().unwrap() = host;
                hyper::Response::builder()
                    .status(200)
                    .header("content-type", "text/plain")
                    .body(Full::new(Bytes::from_static(b"pinned-ok")))
                    .unwrap()
            }
        })
        .await;

        // First DNS lookup returns our simulated public test server IP; a second
        // lookup would return cloud metadata 169.254.169.254 (DNS rebinding).
        // Because the connector resolves ONCE and connects directly to the
        // validated SocketAddr, the request succeeds with exactly 1 DNS lookup
        // and preserves Host: rebind.example:<port>.
        let lookup = SequenceDnsLookup::new(vec![
            vec![addr.ip()],
            vec!["169.254.169.254".parse().unwrap()],
        ]);
        let engine =
            EgressEngine::with_test_config(lookup.clone(), DEFAULT_CONNECT_TIMEOUT, vec![addr.ip()]);
        let policy = EgressPolicy {
            allow_http: true,
            ..Default::default()
        };
        let mut headers = BTreeMap::new();
        // Spoofed Host header from caller must be ignored.
        headers.insert("Host".into(), vec!["spoofed.internal".into()]);

        let (resp, final_host) = engine
            .execute(
                &policy,
                FetchRequest {
                    method: "GET".into(),
                    url: format!("http://rebind.example:{}/hello", addr.port()),
                    headers,
                    body: None,
                    timeout_ms: Some(5000),
                    max_redirects: None,
                    max_response_bytes: None,
                },
                Instant::now() + Duration::from_secs(10),
                CancellationToken::new(),
            )
            .await
            .ok()
            .expect("pinned connect must succeed");

        server.abort();
        assert_eq!(lookup.call_count(), 1, "DNS must be resolved exactly once");
        assert_eq!(resp.status, 200);
        assert_eq!(STANDARD.decode(&resp.body).unwrap(), b"pinned-ok");
        assert_eq!(final_host, "rebind.example");
        assert_eq!(
            *seen_host.lock().unwrap(),
            format!("rebind.example:{}", addr.port())
        );
    }

    #[tokio::test]
    async fn mixed_public_and_private_dns_response_is_rejected_before_connect() {
        let hits = Arc::new(AtomicUsize::new(0));
        let hits_srv = hits.clone();
        let (addr, server) = spawn_http_server(move |_req| {
            hits_srv.fetch_add(1, Ordering::SeqCst);
            async { hyper::Response::new(Full::new(Bytes::from_static(b"should-not-connect"))) }
        })
        .await;

        let lookup = SequenceDnsLookup::new(vec![vec![
            addr.ip(),
            "10.0.0.42".parse().unwrap(),
        ]]);
        let engine =
            EgressEngine::with_test_config(lookup.clone(), DEFAULT_CONNECT_TIMEOUT, vec![addr.ip()]);
        let policy = EgressPolicy {
            allow_http: true,
            ..Default::default()
        };

        let (fault, _) = *engine
            .execute(
                &policy,
                FetchRequest {
                    method: "GET".into(),
                    url: format!("http://mixed.example:{}/", addr.port()),
                    headers: BTreeMap::new(),
                    body: None,
                    timeout_ms: Some(5000),
                    max_redirects: None,
                    max_response_bytes: None,
                },
                Instant::now() + Duration::from_secs(10),
                CancellationToken::new(),
            )
            .await
            .expect_err("mixed DNS response must be blocked");

        server.abort();
        assert_eq!(fault.status, 403);
        assert_eq!(fault.envelope()["meta"]["reason"], "ssrf_blocked");
        assert_eq!(hits.load(Ordering::SeqCst), 0, "must never connect");
    }

    #[tokio::test]
    async fn redirect_to_private_ip_is_blocked() {
        let (addr, server) = spawn_http_server(|_req| async {
            hyper::Response::builder()
                .status(302)
                .header("location", "http://169.254.169.254/latest/meta-data/")
                .body(Full::new(Bytes::new()))
                .unwrap()
        })
        .await;

        let lookup = SequenceDnsLookup::new(vec![vec![addr.ip()]]);
        let engine =
            EgressEngine::with_test_config(lookup, DEFAULT_CONNECT_TIMEOUT, vec![addr.ip()]);
        let policy = EgressPolicy {
            allow_http: true,
            ..Default::default()
        };

        let (fault, _) = *engine
            .execute(
                &policy,
                FetchRequest {
                    method: "GET".into(),
                    url: format!("http://start.example:{}/redir", addr.port()),
                    headers: BTreeMap::new(),
                    body: None,
                    timeout_ms: Some(5000),
                    max_redirects: Some(5),
                    max_response_bytes: None,
                },
                Instant::now() + Duration::from_secs(10),
                CancellationToken::new(),
            )
            .await
            .expect_err("redirect to metadata IP must be blocked");

        server.abort();
        assert_eq!(fault.status, 403);
        assert_eq!(fault.envelope()["meta"]["reason"], "ssrf_blocked");
    }

    #[tokio::test]
    async fn cross_origin_redirect_strips_sensitive_headers_and_zero_redirects_returns_3xx() {
        let received_headers = Arc::new(Mutex::new(Vec::<(String, Option<String>, Option<String>, Option<String>)>::new()));
        let received_srv = received_headers.clone();

        let (target_addr, target_server) = spawn_http_server(move |req| {
            let received = received_srv.clone();
            async move {
                let auth = req.headers().get("authorization").and_then(|v| v.to_str().ok()).map(str::to_owned);
                let cookie = req.headers().get("cookie").and_then(|v| v.to_str().ok()).map(str::to_owned);
                let proxy_auth = req.headers().get("proxy-authorization").and_then(|v| v.to_str().ok()).map(str::to_owned);
                let custom = req.headers().get("x-trace").and_then(|v| v.to_str().ok()).unwrap_or_default().to_owned();
                received.lock().unwrap().push((custom, auth, cookie, proxy_auth));
                hyper::Response::builder()
                    .status(200)
                    .body(Full::new(Bytes::from_static(b"landed")))
                    .unwrap()
            }
        })
        .await;

        let target_port = target_addr.port();
        let (origin_addr, origin_server) = spawn_http_server(move |_req| async move {
            hyper::Response::builder()
                .status(302)
                .header("location", format!("http://other.example:{target_port}/final"))
                .body(Full::new(Bytes::new()))
                .unwrap()
        })
        .await;

        let lookup = SequenceDnsLookup::new(vec![
            vec![origin_addr.ip()],
            vec![target_addr.ip()],
            vec![origin_addr.ip()],
        ]);
        let engine = EgressEngine::with_test_config(
            lookup,
            DEFAULT_CONNECT_TIMEOUT,
            vec![origin_addr.ip()],
        );
        let policy = EgressPolicy {
            allow_http: true,
            ..Default::default()
        };

        let mut headers = BTreeMap::new();
        headers.insert("Authorization".into(), vec!["Bearer supersecret".into()]);
        headers.insert("Cookie".into(), vec!["sid=secret".into()]);
        headers.insert("Proxy-Authorization".into(), vec!["Basic secret".into()]);
        headers.insert("X-Trace".into(), vec!["keep-me".into()]);

        let (resp, final_host) = engine
            .execute(
                &policy,
                FetchRequest {
                    method: "GET".into(),
                    url: format!("http://origin.example:{}/start", origin_addr.port()),
                    headers: headers.clone(),
                    body: None,
                    timeout_ms: Some(5000),
                    max_redirects: Some(5),
                    max_response_bytes: None,
                },
                Instant::now() + Duration::from_secs(10),
                CancellationToken::new(),
            )
            .await
            .ok()
            .expect("cross-origin redirect must succeed");
        assert_eq!(resp.status, 200);
        assert_eq!(final_host, "other.example");
        assert_eq!(STANDARD.decode(&resp.body).unwrap(), b"landed");
        {
            let captured = received_headers.lock().unwrap();
            assert_eq!(captured.len(), 1);
            assert_eq!(captured[0].0, "keep-me");
            assert_eq!(captured[0].1, None, "Authorization must be stripped");
            assert_eq!(captured[0].2, None, "Cookie must be stripped");
            assert_eq!(captured[0].3, None, "Proxy-Authorization must be stripped");
        }

        // With max_redirects = 0, return 302 directly without following.
        let (no_follow, _) = engine
            .execute(
                &policy,
                FetchRequest {
                    method: "GET".into(),
                    url: format!("http://origin.example:{}/start", origin_addr.port()),
                    headers,
                    body: None,
                    timeout_ms: Some(5000),
                    max_redirects: Some(0),
                    max_response_bytes: None,
                },
                Instant::now() + Duration::from_secs(10),
                CancellationToken::new(),
            )
            .await
            .ok()
            .expect("max_redirects=0 should return 302");
        assert_eq!(no_follow.status, 302);

        origin_server.abort();
        target_server.abort();
    }

    #[tokio::test]
    async fn streaming_response_cap_and_request_timeout_are_enforced() {
        let (size_addr, size_server) = spawn_http_server(|_req| async {
            let big = vec![b'x'; 2048];
            hyper::Response::builder()
                .status(200)
                .body(Full::new(Bytes::from(big)))
                .unwrap()
        })
        .await;

        let (slow_addr, slow_server) = spawn_http_server(|_req| async {
            tokio::time::sleep(Duration::from_secs(2)).await;
            hyper::Response::new(Full::new(Bytes::from_static(b"too-late")))
        })
        .await;

        let lookup = SequenceDnsLookup::new(vec![vec![size_addr.ip()], vec![slow_addr.ip()]]);
        let engine = EgressEngine::with_test_config(
            lookup,
            DEFAULT_CONNECT_TIMEOUT,
            vec![size_addr.ip()],
        );
        let policy = EgressPolicy {
            allow_http: true,
            max_response_bytes: 1024,
            ..Default::default()
        };

        let (size_fault, _) = *engine
            .execute(
                &policy,
                FetchRequest {
                    method: "GET".into(),
                    url: format!("http://big.example:{}/", size_addr.port()),
                    headers: BTreeMap::new(),
                    body: None,
                    timeout_ms: Some(5000),
                    max_redirects: None,
                    max_response_bytes: None,
                },
                Instant::now() + Duration::from_secs(10),
                CancellationToken::new(),
            )
            .await
            .expect_err("oversized response must fail");
        assert_eq!(size_fault.status, 413);
        assert_eq!(size_fault.envelope()["meta"]["reason"], "response_too_large");

        let (timeout_fault, _) = *engine
            .execute(
                &policy,
                FetchRequest {
                    method: "GET".into(),
                    url: format!("http://slow.example:{}/", slow_addr.port()),
                    headers: BTreeMap::new(),
                    body: None,
                    timeout_ms: Some(150),
                    max_redirects: None,
                    max_response_bytes: None,
                },
                Instant::now() + Duration::from_secs(10),
                CancellationToken::new(),
            )
            .await
            .expect_err("slow server must time out");
        assert_eq!(timeout_fault.status, 504);
        assert_eq!(timeout_fault.code, "deadline_exceeded");

        size_server.abort();
        slow_server.abort();
    }

    #[tokio::test]
    async fn chunked_streaming_oversize_response_and_redirect_limit_abort_safely() {
        use tokio::io::AsyncWriteExt;

        // Raw chunked HTTP/1.1 server without Content-Length so we verify
        // streaming abort before buffering oversized bodies.
        let chunked_listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let chunked_addr = chunked_listener.local_addr().unwrap();
        let chunked_server = tokio::spawn(async move {
            if let Ok((mut socket, _)) = chunked_listener.accept().await {
                let mut req_buf = [0u8; 512];
                let _ = tokio::io::AsyncReadExt::read(&mut socket, &mut req_buf).await;
                let _ = socket
                    .write_all(b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n")
                    .await;
                let chunk = format!("{:x}\r\n{}\r\n", 512, "a".repeat(512));
                for _ in 0..8 {
                    if socket.write_all(chunk.as_bytes()).await.is_err() {
                        break;
                    }
                }
                let _ = socket.write_all(b"0\r\n\r\n").await;
            }
        });

        let (loop_addr, loop_server) = spawn_http_server(|_req| async {
            hyper::Response::builder()
                .status(302)
                .header("location", "/next")
                .body(Full::new(Bytes::new()))
                .unwrap()
        })
        .await;

        let lookup = SequenceDnsLookup::new(vec![
            vec![chunked_addr.ip()],
            vec![loop_addr.ip()],
            vec![loop_addr.ip()],
            vec![loop_addr.ip()],
        ]);
        let engine = EgressEngine::with_test_config(
            lookup,
            DEFAULT_CONNECT_TIMEOUT,
            vec![chunked_addr.ip()],
        );
        let policy = EgressPolicy {
            allow_http: true,
            max_response_bytes: 1024,
            max_redirects: Some(2),
            ..Default::default()
        };

        let (chunk_fault, _) = *engine
            .execute(
                &policy,
                FetchRequest {
                    method: "GET".into(),
                    url: format!("http://stream.example:{}/", chunked_addr.port()),
                    headers: BTreeMap::new(),
                    body: None,
                    timeout_ms: Some(5000),
                    max_redirects: None,
                    max_response_bytes: None,
                },
                Instant::now() + Duration::from_secs(10),
                CancellationToken::new(),
            )
            .await
            .expect_err("chunked stream over cap must abort");
        assert_eq!(chunk_fault.status, 413);
        assert_eq!(chunk_fault.envelope()["meta"]["reason"], "response_too_large");

        let (redir_fault, _) = *engine
            .execute(
                &policy,
                FetchRequest {
                    method: "GET".into(),
                    url: format!("http://loop.example:{}/start", loop_addr.port()),
                    headers: BTreeMap::new(),
                    body: None,
                    timeout_ms: Some(5000),
                    max_redirects: None,
                    max_response_bytes: None,
                },
                Instant::now() + Duration::from_secs(10),
                CancellationToken::new(),
            )
            .await
            .expect_err("redirect loop must abort after max_redirects");
        assert_eq!(redir_fault.status, 422);
        assert_eq!(redir_fault.envelope()["meta"]["reason"], "too_many_redirects");

        chunked_server.abort();
        loop_server.abort();
    }

    #[tokio::test]
    async fn host_capability_enforces_service_grant_and_emits_sanitized_egress_span() {
        use hyper::client::conn::http1;

        let (upstream_addr, upstream_server) = spawn_http_server(|_req| async {
            hyper::Response::builder()
                .status(201)
                .header("content-type", "application/json")
                .body(Full::new(Bytes::from_static(b"{\"secret_body\":\"never-log\"}")))
                .unwrap()
        })
        .await;

        let service_without_egress: Service = serde_json::from_value(json!({
            "Address": "plain/service/plain",
            "Module": "plain",
            "Name": "plain",
            "Process": "plain",
            "Runtime": "go",
            "Operations": {},
            "Clients": {},
            "Bindings": [],
            "Durable": {},
            "Schedules": [],
            "Stores": {}
        }))
        .unwrap();
        let service_with_egress: Service = serde_json::from_value(json!({
            "Address": "hooks/service/hooks",
            "Module": "hooks",
            "Name": "hooks",
            "Process": "hooks",
            "Runtime": "go",
            "Operations": {},
            "Clients": {},
            "Bindings": [],
            "Durable": {},
            "Schedules": [],
            "Stores": {},
            "Egress": {
                "AllowedHosts": ["api.partner.example"],
                "AllowHTTP": true,
                "MaxResponseBytes": 4096,
                "MaxRedirects": 3,
                "TimeoutNanos": 5_000_000_000u64
            }
        }))
        .unwrap();
        let bundle = crate::plan::Bundle {
            version: 1,
            contract_revision: "rev-1".into(),
            host: crate::plan::HostPlan {
                name: "demo".into(),
                observability: Default::default(),
                security_headers: Default::default(),
                database_max_connections: 0,
                workers: vec![service_without_egress, service_with_egress],
                events: vec![],
                mcp_servers: Default::default(),
                assistants: vec![],
            },
            types: Default::default(),
            programs: vec![],
            frontend: None,
            assets: vec![],
            auth: None,
            host_config_keys: vec![],
            reports: crate::plan::ReportIdentity {
                schema_revision: "sha256:test".into(),
                producer_version: "v1.0.0".into(),
            },
        };
        let (_tx, rx) = tokio::sync::watch::channel(None);
        let stop = CancellationToken::new();
        let mut host = Host::new(
            bundle,
            json!({}),
            crate::otlp::Export::default(),
            "ctrl".into(),
            crate::host::Mode::Test,
            (stop, crate::assistant::Gateway::new(None, None, &[]).unwrap()),
            rx,
        )
        .unwrap();
        let lookup = SequenceDnsLookup::new(vec![vec![upstream_addr.ip()]]);
        host.egress = EgressEngine::with_test_config(
            lookup,
            DEFAULT_CONNECT_TIMEOUT,
            vec![upstream_addr.ip()],
        );
        let host = Arc::new(host);

        // Start a local HTTP/1.1 test harness calling serve_fetch with an Incoming body.
        let cap_listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let cap_addr = cap_listener.local_addr().unwrap();
        let cap_host = host.clone();
        let cap_server = tokio::spawn(async move {
            while let Ok((stream, _)) = cap_listener.accept().await {
                let h = cap_host.clone();
                tokio::spawn(async move {
                    let _ = hyper::server::conn::http1::Builder::new()
                        .serve_connection(
                            TokioIo::new(stream),
                            service_fn(move |req: hyper::Request<hyper::body::Incoming>| {
                                let h = h.clone();
                                async move {
                                    let svc_idx: usize = req
                                        .headers()
                                        .get("x-test-service")
                                        .and_then(|v| v.to_str().ok())
                                        .and_then(|v| v.parse().ok())
                                        .unwrap_or(0);
                                    let guard = crate::host::ScopeGuard::test();
                                    let svc = &h.bundle.host.workers[svc_idx];
                                    let reply = match serve_fetch(&h, &guard.scope, svc, req.into_body()).await {
                                        Ok(r) => r,
                                        Err(f) => f.reply(&h, None),
                                    };
                                    Ok::<_, Infallible>(reply)
                                }
                            }),
                        )
                        .await;
                });
            }
        });

        let post_cap = |svc_idx: usize, payload: serde_json::Value| async move {
            let stream = tokio::net::TcpStream::connect(cap_addr).await.unwrap();
            let (mut sender, conn) = http1::handshake(TokioIo::new(stream)).await.unwrap();
            tokio::spawn(conn);
            let req = hyper::Request::builder()
                .method("POST")
                .uri("/host/v1/egress/fetch")
                .header("x-test-service", svc_idx.to_string())
                .body(Full::new(Bytes::from(serde_json::to_vec(&payload).unwrap())))
                .unwrap();
            let resp = sender.send_request(req).await.unwrap();
            let status = resp.status();
            let bytes = http_body_util::BodyExt::collect(resp.into_body())
                .await
                .unwrap()
                .to_bytes();
            (status, serde_json::from_slice::<serde_json::Value>(&bytes).unwrap())
        };

        // 1. Service without egress block is denied with 403 permission_denied.
        let (denied_status, denied_body) = post_cap(
            0,
            json!({"method": "GET", "url": "https://api.partner.example/"}),
        )
        .await;
        assert_eq!(denied_status, StatusCode::FORBIDDEN);
        assert_eq!(denied_body["code"], "permission_denied");
        assert_eq!(denied_body["meta"]["reason"], "capability_not_granted");

        // 2. Service with egress block succeeds and emits sanitized EGRESS span.
        let (ok_status, ok_body) = post_cap(
            1,
            json!({
                "method": "POST",
                "url": format!("http://api.partner.example:{}/hook?token=secret_query", upstream_addr.port()),
                "headers": {"Authorization": ["Bearer top_secret_token"]},
                "body": STANDARD.encode(b"secret_request_body")
            }),
        )
        .await;
        assert_eq!(ok_status, StatusCode::OK);
        assert_eq!(ok_body["status"], 201);

        let snap = host.telemetry.snapshot(None);
        let spans = snap["spans"].as_array().unwrap();
        let egress_span = spans
            .iter()
            .find(|s| s["type"] == "EGRESS")
            .expect("expected EGRESS telemetry span");
        assert_eq!(egress_span["service_name"], "hooks");
        assert_eq!(egress_span["endpoint_name"], "egress.fetch");
        assert_eq!(egress_span["is_error"], false);
        let serialized = egress_span.to_string();
        assert!(serialized.contains("\"host\":\"api.partner.example\""));
        assert!(serialized.contains("\"method\":\"POST\""));
        assert!(serialized.contains("\"status\":201"));
        assert!(!serialized.contains("top_secret_token"), "must not leak secret header");
        assert!(!serialized.contains("secret_query"), "must not leak URL query");
        assert!(!serialized.contains("secret_request_body"), "must not leak request body");
        assert!(!serialized.contains("never-log"), "must not leak response body");

        cap_server.abort();
        upstream_server.abort();
    }
}
