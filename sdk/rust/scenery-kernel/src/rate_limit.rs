use std::cmp::Reverse;
use std::collections::{BinaryHeap, HashMap};
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use hyper::HeaderMap;

use crate::auth::Claims;
use crate::plan::{Policy, RateLimit};

const MAX_BUCKETS_PER_ROUTE: usize = 4_096;
const DB_RATE_LIMIT_TIMEOUT: Duration = Duration::from_secs(2);
const DB_CLEANUP_INTERVAL: Duration = Duration::from_secs(60);
const DB_CLEANUP_BATCH_LIMIT: i64 = 1_000;

struct Bucket {
    tokens: f64,
    last_refill: Instant,
    full_at: Instant,
    generation: u64,
}

struct RouteTable {
    buckets: HashMap<String, Bucket>,
    expiry: BinaryHeap<Reverse<(Instant, u64, String)>>,
    next_generation: u64,
}

impl RouteTable {
    fn new() -> Self {
        Self {
            buckets: HashMap::new(),
            expiry: BinaryHeap::new(),
            next_generation: 0,
        }
    }

    fn evict_full_entries(&mut self, now: Instant, limit: usize) {
        while self.buckets.len() >= limit {
            let Some(Reverse((full_at, _, _))) = self.expiry.peek() else {
                break;
            };
            if *full_at > now {
                break;
            }
            let Some(Reverse((_, generation, key))) = self.expiry.pop() else {
                break;
            };
            if self
                .buckets
                .get(&key)
                .is_some_and(|bucket| bucket.generation == generation && bucket.full_at <= now)
            {
                self.buckets.remove(&key);
            }
        }
    }

    fn compact_expiry_heap(&mut self) {
        if self.expiry.len() > self.buckets.len().saturating_mul(4).max(64) {
            self.expiry.retain(|Reverse((_, generation, key))| {
                self.buckets
                    .get(key)
                    .is_some_and(|bucket| bucket.generation == *generation)
            });
        }
    }
}

#[derive(Debug, PartialEq, Eq)]
pub(crate) enum LimitOutcome {
    Allowed,
    Limited(u64),
    ClientIpUnavailable,
}

/// Per-route bounded token-bucket rate limiter.
/// Each binding address owns an isolated bucket table and min-heap expiry index
/// so high-cardinality traffic on one route can never lock or starve any other
/// route, and only fully refilled buckets (`now >= full_at`) are ever evicted.
/// When PostgreSQL is configured, `check_shared` and `check_mcp_shared` use an
/// atomic PostgreSQL token-bucket upsert so limits are enforced across replicas.
pub(crate) struct RateLimiter {
    routes: Mutex<HashMap<String, Arc<Mutex<RouteTable>>>>,
    max_buckets_per_route: usize,
    last_db_cleanup: Mutex<Option<Instant>>,
}

impl Default for RateLimiter {
    fn default() -> Self {
        Self::new(MAX_BUCKETS_PER_ROUTE)
    }
}

impl RateLimiter {
    pub(crate) fn new(max_buckets_per_route: usize) -> Self {
        Self {
            routes: Mutex::new(HashMap::new()),
            max_buckets_per_route: max_buckets_per_route.max(1),
            last_db_cleanup: Mutex::new(None),
        }
    }

    /// Consumes one token for an HTTP request, sharing state across replicas in
    /// PostgreSQL when configured and falling back to in-memory buckets otherwise.
    pub(crate) async fn check_shared(
        &self,
        host: &crate::host::Host,
        policy: &Policy,
        config: &RateLimit,
        principal: Option<&Claims>,
        peer_ip: Option<IpAddr>,
        headers: &HeaderMap,
    ) -> LimitOutcome {
        let client_ip = if config.key == "global" {
            None
        } else {
            resolve_client_ip(peer_ip, headers, policy, host.development)
        };
        let table_key = config.table_key(&policy.binding_address);
        self.check_shared_inner(host, &table_key, config, principal, client_ip)
            .await
    }

    /// Consumes one token for an MCP tool invocation, sharing state across
    /// replicas (and shared HTTP/MCP named buckets) in PostgreSQL when configured.
    pub(crate) async fn check_mcp_shared(
        &self,
        host: &crate::host::Host,
        policy: &Policy,
        config: &RateLimit,
        principal: Option<&Claims>,
    ) -> LimitOutcome {
        let table_key = config.table_key(&policy.binding_address);
        self.check_shared_inner(host, &table_key, config, principal, None)
            .await
    }

    async fn check_shared_inner(
        &self,
        host: &crate::host::Host,
        route_key: &str,
        config: &RateLimit,
        principal: Option<&Claims>,
        client_ip: Option<IpAddr>,
    ) -> LimitOutcome {
        if config.effective_limit() == 0 {
            return LimitOutcome::Allowed;
        }
        let Some(subject) = subject_key(&config.key, principal, client_ip) else {
            return LimitOutcome::ClientIpUnavailable;
        };
        if !crate::plan::database_configured() {
            return self.check_at(route_key, config, principal, client_ip, Instant::now());
        }
        match self
            .check_postgres(host, route_key, &subject, config)
            .await
        {
            Ok(outcome) => outcome,
            Err(error) => {
                eprintln!("shared rate limit fallback to local memory: {error:#}");
                self.check_at(route_key, config, principal, client_ip, Instant::now())
            }
        }
    }

    async fn check_postgres(
        &self,
        host: &crate::host::Host,
        route_key: &str,
        subject: &str,
        config: &RateLimit,
    ) -> anyhow::Result<LimitOutcome> {
        tokio::time::timeout(DB_RATE_LIMIT_TIMEOUT, host.engine.ensure_schema())
            .await
            .map_err(|_| anyhow::anyhow!("rate limit schema ensure timed out"))??;
        let client = tokio::time::timeout(DB_RATE_LIMIT_TIMEOUT, host.engine.connection())
            .await
            .map_err(|_| anyhow::anyhow!("rate limit db connect timed out"))??;
        let outcome = match tokio::time::timeout(
            DB_RATE_LIMIT_TIMEOUT,
            check_postgres_client(&client, route_key, subject, config),
        )
        .await
        {
            Ok(Ok(outcome)) => outcome,
            Ok(Err(error)) => {
                host.engine.reset_connection(&client);
                return Err(error);
            }
            Err(_) => {
                host.engine.reset_connection(&client);
                anyhow::bail!("rate limit db query timed out");
            }
        };
        if self.should_trigger_cleanup() {
            let cleanup_client = client.clone();
            tokio::spawn(async move {
                let _ = tokio::time::timeout(
                    DB_RATE_LIMIT_TIMEOUT,
                    cleanup_expired_buckets(&cleanup_client, DB_CLEANUP_BATCH_LIMIT),
                )
                .await;
            });
        }
        Ok(outcome)
    }

    fn should_trigger_cleanup(&self) -> bool {
        let mut last = self
            .last_db_cleanup
            .lock()
            .expect("rate limiter cleanup mutex");
        let now = Instant::now();
        if last.is_none_or(|prev| now.duration_since(prev) >= DB_CLEANUP_INTERVAL) {
            *last = Some(now);
            true
        } else {
            false
        }
    }

    /// Consumes one token for `(table_key, subject)`.
    pub(crate) fn check(
        &self,
        policy: &Policy,
        config: &RateLimit,
        principal: Option<&Claims>,
        peer_ip: Option<IpAddr>,
        headers: &HeaderMap,
        development: bool,
    ) -> LimitOutcome {
        let client_ip = if config.key == "global" {
            None
        } else {
            resolve_client_ip(peer_ip, headers, policy, development)
        };
        let table_key = config.table_key(&policy.binding_address);
        self.check_at(&table_key, config, principal, client_ip, Instant::now())
    }

    /// Consumes one token for an MCP tool invocation. When the binding shares
    /// a named `bucket` with HTTP routes, both surfaces draw from the same
    /// token bucket.
    pub(crate) fn check_mcp(
        &self,
        policy: &Policy,
        config: &RateLimit,
        principal: Option<&Claims>,
    ) -> LimitOutcome {
        let table_key = config.table_key(&policy.binding_address);
        self.check_at(&table_key, config, principal, None, Instant::now())
    }

    pub(crate) fn check_at(
        &self,
        route_key: &str,
        config: &RateLimit,
        principal: Option<&Claims>,
        client_ip: Option<IpAddr>,
        now: Instant,
    ) -> LimitOutcome {
        let limit = config.effective_limit();
        if limit == 0 {
            return LimitOutcome::Allowed;
        }
        let Some(subject) = subject_key(&config.key, principal, client_ip) else {
            return LimitOutcome::ClientIpUnavailable;
        };
        let table_arc = {
            let mut routes = self.routes.lock().expect("rate limiter routes mutex");
            routes
                .entry(route_key.to_owned())
                .or_insert_with(|| Arc::new(Mutex::new(RouteTable::new())))
                .clone()
        };
        let rate_per_sec = f64::from(limit) / f64::from(config.effective_window_seconds());
        let capacity = f64::from(config.burst.max(1));

        let mut table = table_arc.lock().expect("rate limiter route mutex");
        if !table.buckets.contains_key(&subject) {
            table.evict_full_entries(now, self.max_buckets_per_route);
            if table.buckets.len() >= self.max_buckets_per_route {
                return LimitOutcome::Limited(1);
            }
        }

        table.next_generation = table.next_generation.wrapping_add(1);
        let generation = table.next_generation;
        let bucket = table.buckets.entry(subject.clone()).or_insert(Bucket {
            tokens: capacity,
            last_refill: now,
            full_at: now,
            generation,
        });
        let elapsed = now
            .saturating_duration_since(bucket.last_refill)
            .as_secs_f64();
        bucket.tokens = (bucket.tokens + elapsed * rate_per_sec).min(capacity);
        bucket.last_refill = now;

        let outcome = if bucket.tokens >= 1.0 {
            bucket.tokens -= 1.0;
            LimitOutcome::Allowed
        } else {
            let needed = 1.0 - bucket.tokens;
            let retry_after = (needed / rate_per_sec).ceil().max(1.0) as u64;
            LimitOutcome::Limited(retry_after.max(1))
        };
        let missing = (capacity - bucket.tokens).max(0.0);
        let full_at = now + Duration::from_secs_f64(missing / rate_per_sec);
        bucket.full_at = full_at;
        bucket.generation = generation;
        table.expiry.push(Reverse((full_at, generation, subject)));
        table.compact_expiry_heap();
        outcome
    }
}

/// Atomically checks and consumes one token in PostgreSQL using a single-statement
/// token-bucket upsert serialized per `(route_key, subject_key)`.
pub(crate) async fn check_postgres_client(
    client: &tokio_postgres::Client,
    route_key: &str,
    subject: &str,
    config: &RateLimit,
) -> anyhow::Result<LimitOutcome> {
    let limit = config.effective_limit();
    if limit == 0 {
        return Ok(LimitOutcome::Allowed);
    }
    let rate_per_sec = f64::from(limit) / f64::from(config.effective_window_seconds());
    let capacity = f64::from(config.burst.max(1));
    let row = client
        .query_one(
            "INSERT INTO scenery.rate_limit_buckets (
                route_key, subject_key, tokens, last_refill, full_at, last_allowed, retry_after_secs
             ) VALUES (
                $1,
                $2,
                GREATEST(0.0::double precision, $3 - 1.0::double precision),
                now(),
                now() + ((LEAST($3, 1.0::double precision) / $4) * interval '1 second'),
                true,
                0
             )
             ON CONFLICT (route_key, subject_key) DO UPDATE SET
                tokens = CASE
                    WHEN LEAST($3, scenery.rate_limit_buckets.tokens + GREATEST(0.0::double precision, EXTRACT(EPOCH FROM (now() - scenery.rate_limit_buckets.last_refill))) * $4) >= 1.0::double precision
                    THEN LEAST($3, scenery.rate_limit_buckets.tokens + GREATEST(0.0::double precision, EXTRACT(EPOCH FROM (now() - scenery.rate_limit_buckets.last_refill))) * $4) - 1.0::double precision
                    ELSE LEAST($3, scenery.rate_limit_buckets.tokens + GREATEST(0.0::double precision, EXTRACT(EPOCH FROM (now() - scenery.rate_limit_buckets.last_refill))) * $4)
                END,
                last_allowed = (
                    LEAST($3, scenery.rate_limit_buckets.tokens + GREATEST(0.0::double precision, EXTRACT(EPOCH FROM (now() - scenery.rate_limit_buckets.last_refill))) * $4) >= 1.0::double precision
                ),
                retry_after_secs = CASE
                    WHEN LEAST($3, scenery.rate_limit_buckets.tokens + GREATEST(0.0::double precision, EXTRACT(EPOCH FROM (now() - scenery.rate_limit_buckets.last_refill))) * $4) >= 1.0::double precision
                    THEN 0::bigint
                    ELSE GREATEST(
                        1::bigint,
                        CEIL(
                            (1.0::double precision - LEAST($3, scenery.rate_limit_buckets.tokens + GREATEST(0.0::double precision, EXTRACT(EPOCH FROM (now() - scenery.rate_limit_buckets.last_refill))) * $4))
                            / $4
                        )::bigint
                    )
                END,
                last_refill = now(),
                full_at = now() + (
                    GREATEST(
                        0.0::double precision,
                        $3 - CASE
                            WHEN LEAST($3, scenery.rate_limit_buckets.tokens + GREATEST(0.0::double precision, EXTRACT(EPOCH FROM (now() - scenery.rate_limit_buckets.last_refill))) * $4) >= 1.0::double precision
                            THEN LEAST($3, scenery.rate_limit_buckets.tokens + GREATEST(0.0::double precision, EXTRACT(EPOCH FROM (now() - scenery.rate_limit_buckets.last_refill))) * $4) - 1.0::double precision
                            ELSE LEAST($3, scenery.rate_limit_buckets.tokens + GREATEST(0.0::double precision, EXTRACT(EPOCH FROM (now() - scenery.rate_limit_buckets.last_refill))) * $4)
                        END
                    ) / $4
                ) * interval '1 second'
             RETURNING last_allowed, retry_after_secs",
            &[&route_key, &subject, &capacity, &rate_per_sec],
        )
        .await?;
    let allowed: bool = row.get(0);
    let retry_after: i64 = row.get(1);
    if allowed {
        Ok(LimitOutcome::Allowed)
    } else {
        Ok(LimitOutcome::Limited(u64::try_from(retry_after.max(1)).unwrap_or(1)))
    }
}

/// Deletes a bounded batch of fully refilled (`full_at <= now()`) rate-limit
/// buckets so the shared table stays compact without long table locks.
pub(crate) async fn cleanup_expired_buckets(
    client: &tokio_postgres::Client,
    batch_limit: i64,
) -> anyhow::Result<u64> {
    let deleted = client
        .execute(
            "DELETE FROM scenery.rate_limit_buckets
             WHERE ctid IN (
                SELECT ctid FROM scenery.rate_limit_buckets
                WHERE full_at <= now()
                LIMIT $1
             )",
            &[&batch_limit.max(1)],
        )
        .await?;
    Ok(deleted)
}

fn subject_key(
    mode: &str,
    principal: Option<&Claims>,
    client_ip: Option<IpAddr>,
) -> Option<String> {
    let ip_key = || client_ip.map(|ip| format!("ip:{ip}"));
    match mode {
        "user" => principal
            .filter(|claims| !claims.user.is_empty())
            .map(|claims| format!("u:{}", claims.user))
            .or_else(ip_key),
        "tenant" => principal
            .filter(|claims| !claims.tenant.is_empty())
            .map(|claims| format!("t:{}", claims.tenant))
            .or_else(ip_key),
        "api_key" => principal
            .and_then(|claims| {
                if !claims.api_key_id.is_empty() {
                    Some(format!("k:{}", claims.api_key_id))
                } else if !claims.user.is_empty() {
                    Some(format!("u:{}", claims.user))
                } else {
                    None
                }
            })
            .or_else(ip_key),
        "global" => Some("global".to_owned()),
        "ip" => ip_key(),
        _ => ip_key(),
    }
}

pub(crate) fn gateway_trusts_forwarded_headers(policy: &Policy) -> bool {
    let mode = policy.forwarded.trim();
    !mode.is_empty()
        && mode != "reject"
        && mode != "std.forwarded_headers.reject"
        && !policy.trusted_proxy_prefixes.is_empty()
}

/// Resolves the authoritative client IP for rate limiting.
/// - Direct TCP peer outside `trusted_proxy_prefixes` (or with forwarded
///   headers rejected) always uses the TCP peer IP.
/// - Trusted proxy (or production Unix socket with trusted forwarded headers)
///   uses strictly the sanitized `X-Forwarded-For` chain right-to-left,
///   returning `None` if malformed, empty, or lacking an untrusted client IP.
/// - Managed development Unix sockets (`scenery up`) read `X-Scenery-Client-IP`
///   injected by the local router (falling back to loopback for direct local
///   socket calls).
pub(crate) fn resolve_client_ip(
    peer_ip: Option<IpAddr>,
    headers: &HeaderMap,
    policy: &Policy,
    development: bool,
) -> Option<IpAddr> {
    let trusts_forwarded = gateway_trusts_forwarded_headers(policy);
    match peer_ip {
        Some(peer) => {
            if trusts_forwarded && is_trusted_proxy(peer, &policy.trusted_proxy_prefixes) {
                parse_x_forwarded_for(headers, &policy.trusted_proxy_prefixes)
            } else {
                Some(peer)
            }
        }
        None => {
            if trusts_forwarded {
                return parse_x_forwarded_for(headers, &policy.trusted_proxy_prefixes);
            }
            if development {
                return headers
                    .get("x-scenery-client-ip")
                    .and_then(|value| value.to_str().ok())
                    .and_then(parse_ip_token)
                    .or(Some(IpAddr::V4(Ipv4Addr::LOCALHOST)));
            }
            None
        }
    }
}

fn parse_x_forwarded_for(headers: &HeaderMap, trusted: &[String]) -> Option<IpAddr> {
    let mut chain = Vec::new();
    for header in headers.get_all("x-forwarded-for") {
        let text = header.to_str().ok()?;
        for part in text.split(',') {
            let ip = parse_ip_token(part)?;
            chain.push(ip);
        }
    }
    if chain.is_empty() {
        return None;
    }
    for &ip in chain.iter().rev() {
        if !is_trusted_proxy(ip, trusted) {
            return Some(ip);
        }
    }
    None
}

fn parse_ip_token(raw: &str) -> Option<IpAddr> {
    let trimmed = raw.trim().trim_matches('"');
    if trimmed.is_empty() {
        return None;
    }
    if let Some(bracketed) = trimmed.strip_prefix('[') {
        let host = bracketed.split(']').next()?;
        return host.parse::<IpAddr>().ok();
    }
    if let Ok(ip) = trimmed.parse::<IpAddr>() {
        return Some(ip);
    }
    if let Some((host, _port)) = trimmed.rsplit_once(':')
        && let Ok(v4) = host.parse::<Ipv4Addr>()
    {
        return Some(IpAddr::V4(v4));
    }
    None
}

fn is_trusted_proxy(ip: IpAddr, prefixes: &[String]) -> bool {
    prefixes.iter().any(|entry| ip_matches_prefix(ip, entry))
}

fn ip_matches_prefix(ip: IpAddr, prefix: &str) -> bool {
    let trimmed = prefix.trim();
    if let Some((addr_str, mask_str)) = trimmed.split_once('/') {
        let Ok(net) = addr_str.parse::<IpAddr>() else {
            return false;
        };
        let Ok(bits) = mask_str.parse::<u32>() else {
            return false;
        };
        match (ip, net) {
            (IpAddr::V4(a), IpAddr::V4(b)) if bits <= 32 => {
                let mask = if bits == 0 {
                    0u32
                } else {
                    !0u32 << (32 - bits)
                };
                (u32::from(a) & mask) == (u32::from(b) & mask)
            }
            (IpAddr::V6(a), IpAddr::V6(b)) if bits <= 128 => {
                let mask = if bits == 0 {
                    0u128
                } else {
                    !0u128 << (128 - bits)
                };
                (u128::from(a) & mask) == (u128::from(b) & mask)
            }
            (IpAddr::V4(a), IpAddr::V6(b)) => ip_matches_v4_in_v6(a, b, bits),
            (IpAddr::V6(a), IpAddr::V4(_)) => a
                .to_ipv4_mapped()
                .is_some_and(|v4| ip_matches_prefix(IpAddr::V4(v4), trimmed)),
            _ => false,
        }
    } else if let Ok(exact) = trimmed.parse::<IpAddr>() {
        match (ip, exact) {
            (a, b) if a == b => true,
            (IpAddr::V6(a), IpAddr::V4(b)) => a.to_ipv4_mapped() == Some(b),
            (IpAddr::V4(a), IpAddr::V6(b)) => b.to_ipv4_mapped() == Some(a),
            _ => false,
        }
    } else {
        false
    }
}

fn ip_matches_v4_in_v6(v4: Ipv4Addr, net: Ipv6Addr, bits: u32) -> bool {
    if bits > 128 {
        return false;
    }
    let mapped = v4.to_ipv6_mapped();
    let mask = if bits == 0 {
        0u128
    } else {
        !0u128 << (128 - bits)
    };
    (u128::from(mapped) & mask) == (u128::from(net) & mask)
}

#[cfg(test)]
mod tests {
    use super::*;
    use hyper::header::HeaderValue;
    use serde_json::json;

    fn cfg(per_minute: u32, burst: u32, key: &str) -> RateLimit {
        RateLimit {
            bucket: String::new(),
            per_minute,
            limit: per_minute,
            window_seconds: 60,
            burst,
            key: key.into(),
        }
    }

    fn policy(forwarded: &str, prefixes: &[&str]) -> Policy {
        serde_json::from_value(json!({
            "BindingAddress": "api",
            "AuthorizationStrategy": "public",
            "AuthorizationRules": [],
            "TotalInvocationTimeoutNanos": 0,
            "MaxRequestHeaderBytes": 0,
            "CORS": "none",
            "AllowedOrigins": [],
            "Forwarded": forwarded,
            "TrustedProxyPrefixes": prefixes,
            "TransportStatuses": {},
        }))
        .unwrap()
    }

    #[test]
    fn enforces_burst_and_refill_with_retry_after() {
        let limiter = RateLimiter::new(16);
        let rule = cfg(60, 2, "user");
        let user = Claims {
            user: "user-1".into(),
            tenant: "tenant-1".into(),
            ..Claims::default()
        };
        let t0 = Instant::now();
        assert_eq!(
            limiter.check_at("route.a", &rule, Some(&user), None, t0),
            LimitOutcome::Allowed
        );
        assert_eq!(
            limiter.check_at("route.a", &rule, Some(&user), None, t0),
            LimitOutcome::Allowed
        );
        assert_eq!(
            limiter.check_at("route.a", &rule, Some(&user), None, t0),
            LimitOutcome::Limited(1)
        );
        assert_eq!(
            limiter.check_at(
                "route.a",
                &rule,
                Some(&user),
                None,
                t0 + Duration::from_secs(1)
            ),
            LimitOutcome::Allowed
        );
    }

    #[test]
    fn per_route_tables_isolate_saturation_and_never_evict_active_buckets() {
        let limiter = RateLimiter::new(2);
        let rule = cfg(60, 1, "ip");
        let t0 = Instant::now();
        let ip1 = IpAddr::V4(Ipv4Addr::new(198, 51, 100, 1));
        let ip2 = IpAddr::V4(Ipv4Addr::new(198, 51, 100, 2));
        let ip3 = IpAddr::V4(Ipv4Addr::new(198, 51, 100, 3));

        // Saturate route.a completely.
        assert_eq!(
            limiter.check_at("route.a", &rule, None, Some(ip1), t0),
            LimitOutcome::Allowed
        );
        assert_eq!(
            limiter.check_at("route.a", &rule, None, Some(ip2), t0),
            LimitOutcome::Allowed
        );
        assert_eq!(
            limiter.check_at("route.a", &rule, None, Some(ip3), t0),
            LimitOutcome::Limited(1)
        );
        // route.a active wait windows stay intact.
        assert_eq!(
            limiter.check_at("route.a", &rule, None, Some(ip1), t0),
            LimitOutcome::Limited(1)
        );
        // Independent route.b is completely unaffected by route.a saturation.
        assert_eq!(
            limiter.check_at("route.b", &rule, None, Some(ip3), t0),
            LimitOutcome::Allowed
        );
        // After refill, route.a safely evicts expired full buckets in O(log n).
        let t1 = t0 + Duration::from_secs(2);
        assert_eq!(
            limiter.check_at("route.a", &rule, None, Some(ip3), t1),
            LimitOutcome::Allowed
        );
    }

    #[test]
    fn resolves_client_ip_strictly_from_single_trusted_header() {
        let proxy = IpAddr::V4(Ipv4Addr::new(10, 0, 0, 1));
        let direct = IpAddr::V4(Ipv4Addr::new(198, 51, 100, 9));
        let mut headers = HeaderMap::new();
        headers.insert(
            "x-forwarded-for",
            HeaderValue::from_static("1.2.3.4, 203.0.113.5, 10.0.0.2"),
        );

        let reject_pol = policy("reject", &[]);
        assert_eq!(
            resolve_client_ip(Some(direct), &headers, &reject_pol, false),
            Some(direct)
        );
        assert_eq!(resolve_client_ip(None, &headers, &reject_pol, false), None);

        let accept_pol = policy("accept", &["10.0.0.0/8"]);
        assert_eq!(
            resolve_client_ip(Some(proxy), &headers, &accept_pol, false),
            Some(IpAddr::V4(Ipv4Addr::new(203, 0, 113, 5)))
        );
        assert_eq!(
            resolve_client_ip(Some(direct), &headers, &accept_pol, false),
            Some(direct)
        );
        // All-trusted XFF chain or missing XFF from trusted proxy fails closed (None).
        let mut only_proxies = HeaderMap::new();
        only_proxies.insert("x-forwarded-for", HeaderValue::from_static("10.0.0.2, 10.0.0.3"));
        assert_eq!(
            resolve_client_ip(Some(proxy), &only_proxies, &accept_pol, false),
            None
        );
        assert_eq!(
            resolve_client_ip(Some(proxy), &HeaderMap::new(), &accept_pol, false),
            None
        );

        // Managed development Unix socket reads X-Scenery-Client-IP.
        let mut dev_headers = HeaderMap::new();
        dev_headers.insert("x-scenery-client-ip", HeaderValue::from_static("192.0.2.44"));
        assert_eq!(
            resolve_client_ip(None, &dev_headers, &reject_pol, true),
            Some(IpAddr::V4(Ipv4Addr::new(192, 0, 2, 44)))
        );
        // Production NEVER trusts X-Scenery-Client-IP.
        assert_eq!(
            resolve_client_ip(None, &dev_headers, &reject_pol, false),
            None
        );
    }

    #[test]
    fn shared_bucket_couples_http_and_mcp_with_hourly_and_global_keys() {
        let limiter = RateLimiter::new(16);
        let shared = RateLimit {
            bucket: "ai_quota".into(),
            per_minute: 0,
            limit: 3600,
            window_seconds: 3600,
            burst: 2,
            key: "tenant".into(),
        };
        let mut http_policy = policy("reject", &[]);
        http_policy.binding_address = "svc/binding/extract_http".into();
        let mut mcp_policy = policy("reject", &[]);
        mcp_policy.binding_address = "svc/binding/extract_mcp".into();

        let claims = Claims {
            user: "u1".into(),
            tenant: "t1".into(),
            ..Claims::default()
        };
        let headers = HeaderMap::new();
        assert_eq!(
            limiter.check(
                &http_policy,
                &shared,
                Some(&claims),
                Some(IpAddr::V4(Ipv4Addr::LOCALHOST)),
                &headers,
                false
            ),
            LimitOutcome::Allowed
        );
        assert_eq!(
            limiter.check_mcp(&mcp_policy, &shared, Some(&claims)),
            LimitOutcome::Allowed
        );
        // Third call across either surface hits the shared bucket limit.
        assert_eq!(
            limiter.check_mcp(&mcp_policy, &shared, Some(&claims)),
            LimitOutcome::Limited(1)
        );

        // Global key works without principal or client IP and shares across users.
        let global_rule = RateLimit {
            bucket: "webhook_ingest".into(),
            per_minute: 0,
            limit: 60,
            window_seconds: 3600,
            burst: 1,
            key: "global".into(),
        };
        assert_eq!(
            limiter.check(&http_policy, &global_rule, None, None, &headers, false),
            LimitOutcome::Allowed
        );
        assert!(matches!(
            limiter.check(&http_policy, &global_rule, Some(&claims), None, &headers, false),
            LimitOutcome::Limited(wait) if wait >= 59
        ));
    }

    #[test]
    fn db_cleanup_trigger_is_throttled() {
        let limiter = RateLimiter::new(16);
        assert!(limiter.should_trigger_cleanup());
        assert!(!limiter.should_trigger_cleanup());
    }

    #[tokio::test]
    #[ignore = "requires a local PostgreSQL database in DATABASE_URL"]
    async fn postgres_shared_rate_limit_enforces_burst_and_cleans_expired_buckets()
    -> anyhow::Result<()> {
        let (mut client, _driver) = crate::durable::connect().await?;
        crate::durable::install_schema(&mut client).await?;
        let route = format!("test-route-{}", crate::process::random_hex::<8>()?);
        let rule = cfg(60, 2, "user");
        assert_eq!(
            check_postgres_client(&client, &route, "u:replica-test", &rule).await?,
            LimitOutcome::Allowed
        );
        assert_eq!(
            check_postgres_client(&client, &route, "u:replica-test", &rule).await?,
            LimitOutcome::Allowed
        );
        assert!(matches!(
            check_postgres_client(&client, &route, "u:replica-test", &rule).await?,
            LimitOutcome::Limited(wait) if wait >= 1
        ));
        client
            .execute(
                "UPDATE scenery.rate_limit_buckets SET full_at = now() - interval '10 seconds'
                 WHERE route_key = $1",
                &[&route],
            )
            .await?;
        let deleted = cleanup_expired_buckets(&client, 100).await?;
        assert!(deleted >= 1);
        Ok(())
    }
}
