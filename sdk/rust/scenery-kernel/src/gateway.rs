use std::collections::BTreeMap;
use std::sync::Arc;
use std::time::Duration;

use bytes::Bytes;
use hyper::body::Incoming;
use hyper::header::HeaderValue;
use hyper::{HeaderMap, Method, Request, StatusCode};
use percent_encoding::percent_decode_str;
use serde_json::{Map, Value, json};
use tokio::time::Instant;
use tokio_util::sync::CancellationToken;

use crate::abi::Outcome;
use crate::host::{Call, Fault, Host, Reply, body, empty, header, json_reply};
use crate::http_codec::{
    StagingOptions, decode_piece, decode_request_metadata, decode_request_with_staging,
    encode_response,
};
use crate::plan::{Binding, Policy, Route, Service};
use crate::supervisor::Generation;
use crate::transport::read;
use crate::values;

fn enforce_tenant_param(call: &Call, selected: &Match<'_>) -> Result<(), Fault> {
    let raw_param = selected
        .path
        .get(selected.route.tenant_param.as_str())
        .copied();
    enforce_tenant_param_value(call.principal.as_ref(), raw_param)
}

fn enforce_tenant_param_value(
    principal: Option<&crate::auth::Claims>,
    raw_param: Option<&str>,
) -> Result<(), Fault> {
    let principal = principal.ok_or_else(Fault::forbidden)?;
    if principal.tenant.is_empty() {
        return Err(Fault::forbidden());
    }
    let raw = raw_param.ok_or_else(Fault::forbidden)?;
    let decoded = decode_piece(raw).map_err(|_| Fault::forbidden())?;
    if decoded != principal.tenant {
        return Err(Fault::forbidden());
    }
    Ok(())
}

struct Match<'a> {
    service: &'a Service,
    binding: &'a Binding,
    route: &'a Route,
    path: BTreeMap<&'a str, &'a str>,
    rank: Vec<u8>,
}

fn route<'a>(host: &'a Host, path: &'a str, method: &str) -> Option<Match<'a>> {
    host.bundle
        .host
        .workers
        .iter()
        .filter(|service| host.service_active(&service.address))
        .flat_map(|service| {
            service.bindings.iter().filter_map(move |binding| {
                let plan = binding.http.as_ref()?;
                if plan.method != method || plan.access == "private" {
                    return None;
                }
                let (path, rank) = match_path(plan, path)?;
                Some(Match {
                    service,
                    binding,
                    route: plan,
                    path,
                    rank,
                })
            })
        })
        .max_by(|a, b| a.rank.cmp(&b.rank))
}

fn match_path<'a>(plan: &'a Route, path: &'a str) -> Option<(BTreeMap<&'a str, &'a str>, Vec<u8>)> {
    let mut fields = BTreeMap::new();
    let mut rank = Vec::new();
    let mut remainder = path.strip_prefix('/')?;
    for part in plan.path.strip_prefix('/')?.split('/') {
        if let Some(tail) = part.strip_prefix('*') {
            let descriptor = plan.path_tail.as_ref()?;
            let count = if remainder.is_empty() {
                0
            } else {
                remainder.split('/').count()
            };
            if count < descriptor.minimum_segments {
                return None;
            }
            // The request codec decides what an empty tail constructs.
            fields.insert(tail, remainder);
            rank.push(1);
            return Some((fields, rank));
        }
        let (segment, next) = remainder.split_once('/').unwrap_or((remainder, ""));
        if let Some(key) = part.strip_prefix(':') {
            if segment.is_empty() {
                return None;
            }
            fields.insert(key, segment);
            rank.push(3);
        } else {
            if segment != part && decode_piece(segment).ok().as_deref() != Some(part) {
                return None;
            }
            rank.push(4);
        }
        remainder = next;
    }
    let depth = |value: &str| value.bytes().filter(|byte| *byte == b'/').count();
    if !remainder.is_empty() || depth(path) != depth(&plan.path) {
        return None;
    }
    rank.push(2);
    Some((fields, rank))
}

fn probe_reply(status: StatusCode, method: &Method, payload: &Value) -> Reply {
    let mut reply = json_reply(status, payload);
    header(reply.headers_mut(), "cache-control", "no-store");
    if method == Method::HEAD {
        *reply.body_mut() = body(Bytes::new());
    }
    reply
}

const DB_PROBE_TTL: Duration = Duration::from_secs(1);
const DB_PROBE_TIMEOUT: Duration = Duration::from_secs(2);

struct ProbeState {
    connection: Option<(tokio_postgres::Client, tokio::task::JoinHandle<()>)>,
    last_checked: Option<Instant>,
    last_ok: bool,
}

/// Singleflight, short-TTL PostgreSQL readiness probe using its own dedicated
/// connection so concurrent `/readyz` requests coalesce onto at most one
/// in-flight check and never tear down the shared application `Engine` client.
pub(crate) struct ReadinessProbe {
    state: tokio::sync::Mutex<ProbeState>,
    ttl: Duration,
}

impl ReadinessProbe {
    pub(crate) fn new() -> Self {
        Self::with_ttl(DB_PROBE_TTL)
    }

    pub(crate) fn with_ttl(ttl: Duration) -> Self {
        Self {
            state: tokio::sync::Mutex::new(ProbeState {
                connection: None,
                last_checked: None,
                last_ok: false,
            }),
            ttl,
        }
    }

    pub(crate) async fn check(&self) -> bool {
        let mut state = self.state.lock().await;
        if let Some(last) = state.last_checked
            && last.elapsed() < self.ttl
        {
            return state.last_ok;
        }
        let ok = self.probe_locked(&mut state).await;
        state.last_checked = Some(Instant::now());
        state.last_ok = ok;
        ok
    }

    async fn probe_locked(&self, state: &mut ProbeState) -> bool {
        let existing = state.connection.take();
        let (client, driver) = match existing {
            Some((client, driver)) if !client.is_closed() => (client, driver),
            Some((_, driver)) => {
                driver.abort();
                match tokio::time::timeout(DB_PROBE_TIMEOUT, crate::durable::connect()).await {
                    Ok(Ok(conn)) => conn,
                    _ => return false,
                }
            }
            None => match tokio::time::timeout(DB_PROBE_TIMEOUT, crate::durable::connect()).await {
                Ok(Ok(conn)) => conn,
                _ => return false,
            },
        };
        match tokio::time::timeout(DB_PROBE_TIMEOUT, client.simple_query("SELECT 1")).await {
            Ok(Ok(_)) => {
                state.connection = Some((client, driver));
                true
            }
            _ => {
                driver.abort();
                false
            }
        }
    }

    #[cfg(test)]
    async fn check_with<F, Fut>(&self, probe: F) -> bool
    where
        F: FnOnce() -> Fut,
        Fut: std::future::Future<Output = bool>,
    {
        let mut state = self.state.lock().await;
        if let Some(last) = state.last_checked
            && last.elapsed() < self.ttl
        {
            return state.last_ok;
        }
        let ok = probe().await;
        state.last_checked = Some(Instant::now());
        state.last_ok = ok;
        ok
    }
}

/// Serves standard liveness (`/healthz`) and readiness (`/readyz`) probes across
/// all roles, bypassing application authentication and frontend routing.
pub(crate) async fn health_probe(host: &Host, method: &Method, path: &str) -> Option<Reply> {
    health_probe_with_db_configured(host, method, path, crate::plan::host_database_configured())
        .await
}

async fn health_probe_with_db_configured(
    host: &Host,
    method: &Method,
    path: &str,
    db_configured: anyhow::Result<bool>,
) -> Option<Reply> {
    if path != "/healthz" && path != "/readyz" {
        return None;
    }
    if !matches!(*method, Method::GET | Method::HEAD) {
        let mut reply = empty(StatusCode::METHOD_NOT_ALLOWED);
        header(reply.headers_mut(), "allow", "GET, HEAD");
        header(reply.headers_mut(), "cache-control", "no-store");
        return Some(reply);
    }
    let role = host.role.as_str();
    if path == "/healthz" {
        return Some(probe_reply(
            StatusCode::OK,
            method,
            &json!({"status": "ok", "role": role}),
        ));
    }
    if host.stop.is_cancelled() {
        return Some(probe_reply(
            StatusCode::SERVICE_UNAVAILABLE,
            method,
            &json!({"status": "draining", "role": role}),
        ));
    }
    let Some(generation) = host.generation() else {
        return Some(probe_reply(
            StatusCode::SERVICE_UNAVAILABLE,
            method,
            &json!({"status": "not_ready", "role": role, "reason": "supervisor_not_ready"}),
        ));
    };
    let all_running_healthy = generation.workers.values().all(|slot| {
        slot.running()
            .is_none_or(|worker| matches!(worker.exited(), Ok(None)))
    });
    if !all_running_healthy {
        return Some(probe_reply(
            StatusCode::SERVICE_UNAVAILABLE,
            method,
            &json!({"status": "not_ready", "role": role, "reason": "worker_unhealthy"}),
        ));
    }
    match db_configured {
        Ok(false) => {}
        Err(_) => {
            return Some(probe_reply(
                StatusCode::SERVICE_UNAVAILABLE,
                method,
                &json!({"status": "not_ready", "role": role, "reason": "database_unavailable"}),
            ));
        }
        Ok(true) => {
            if !host.db_readiness.check().await {
                return Some(probe_reply(
                    StatusCode::SERVICE_UNAVAILABLE,
                    method,
                    &json!({"status": "not_ready", "role": role, "reason": "database_unavailable"}),
                ));
            }
        }
    }
    Some(probe_reply(
        StatusCode::OK,
        method,
        &json!({"status": "ok", "role": role}),
    ))
}

pub(crate) async fn public(host: &Arc<Host>, request: Request<Incoming>) -> Reply {
    if let Some(reply) = health_probe(host, request.method(), request.uri().path()).await {
        return reply;
    }
    if !host.role.serves_ingress() {
        return empty(StatusCode::NOT_FOUND);
    }
    let Some(generation) = host.generation() else {
        return empty(StatusCode::SERVICE_UNAVAILABLE);
    };
    ingress(host, generation, request, false).await
}

pub(crate) async fn ingress(
    host: &Arc<Host>,
    generation: Arc<Generation>,
    request: Request<Incoming>,
    private: bool,
) -> Reply {
    let path = request.uri().path().to_owned();
    if let Some(reply) = health_probe(host, request.method(), &path).await {
        return reply;
    }
    let raw_uri = request
        .uri()
        .path_and_query()
        .map(|pq| pq.as_str().to_owned());
    let operator_flight_path = if !private && host.bundle.frontend.is_some() {
        path.strip_prefix("/api")
            .filter(|tail| tail.starts_with('/'))
            .unwrap_or(path.as_str())
    } else {
        path.as_str()
    };
    if operator_flight_path == "/__scenery/operator/flight-records"
        || operator_flight_path
            .strip_prefix("/__scenery/operator/flight-records/")
            .is_some_and(|tail| !tail.is_empty() && !tail.contains('/'))
    {
        let mut response = crate::flight_recorder::serve_gateway_operator(
            host,
            &generation,
            request,
            operator_flight_path,
            private,
        )
        .await;
        apply_security_headers(response.headers_mut(), &host.bundle.host.security_headers);
        return attest(response, &generation, None);
    }
    if path.to_ascii_lowercase().contains("scenery")
        || path.starts_with("/host/v1/")
        || path.starts_with("/worker/v1/")
    {
        return empty(StatusCode::NOT_FOUND);
    }
    let method = request.method().clone();
    let mounted_path = if !private && host.bundle.frontend.is_some() {
        path.strip_prefix("/api")
            .filter(|tail| tail.starts_with('/'))
    } else {
        None
    };
    // Development sign-in is public only while the host develops an app and
    // the active environment enables dev_bootstrap; an identity with explicit
    // claims stays on the private control path.
    if (private || (host.development && host.auth.dev_bootstrap_enabled()))
        && method == Method::POST
        && path == "/users/dev-bootstrap"
    {
        let mut response = crate::browser_auth::dev_bootstrap(host, request, private).await;
        header(response.headers_mut(), "cache-control", "no-store");
        return attest(response, &generation, None);
    }
    if (path == "/_app/public-config" || mounted_path == Some("/_app/public-config"))
        && matches!(method, Method::GET | Method::HEAD)
    {
        let mut public = Map::new();
        if let Some(keys) = host.configuration["public"].as_array() {
            for key in keys.iter().filter_map(Value::as_str) {
                if let Some(value) = host.configuration["values"]
                    .get(key)
                    .filter(|value| !value.is_null())
                {
                    public.insert(key.into(), value.clone());
                }
            }
        }
        let mut reply = json_reply(
            StatusCode::OK,
            &json!({
                "kind": "app.public-config", "revision": host.configuration["revision"].as_str().unwrap_or_default(), "values": public,
            }),
        );
        header(reply.headers_mut(), "cache-control", "no-store");
        if method == Method::HEAD {
            *reply.body_mut() = body(Bytes::new());
        }
        return attest(reply, &generation, None);
    }
    if path == "/users/dev-bootstrap" {
        return attest(empty(StatusCode::NOT_FOUND), &generation, None);
    }
    let live_path = mounted_path.unwrap_or(path.as_str());
    if live_path == "/__scenery/test/branches" && method == Method::POST {
        let response = match crate::test_branch::serve_create(host).await {
            Ok(resp) => resp,
            Err(fault) => fault.reply(host, None),
        };
        return attest(response, &generation, None);
    }
    if let Some(branch_id) = live_path.strip_prefix("/__scenery/test/branches/")
        && method == Method::DELETE
    {
        let response = match crate::test_branch::serve_delete(host, branch_id).await {
            Ok(resp) => resp,
            Err(fault) => fault.reply(host, None),
        };
        return attest(response, &generation, None);
    }
    if method == Method::GET
        && (live_path == "/_live/events" || live_path.starts_with("/_live/jobs/"))
    {
        let query_str = request.uri().query().map(str::to_owned);
        let headers = request.headers().clone();
        let mut live_call = match Call::new(
            generation.clone(),
            &headers,
            method.as_str(),
            &path,
            Duration::from_secs(3600),
        ) {
            Ok(call) => call,
            Err(error) => return Fault::internal(error).reply(host, None),
        };
        live_call.origin = crate::host::CallOrigin::PublicHttp;
        if let Err(fault) = host.authenticate(&mut live_call, &headers, private).await {
            return attest(fault.reply(host, None), &generation, None);
        }
        let reply = if let Some(execution_id) = live_path.strip_prefix("/_live/jobs/") {
            crate::live_hub::serve_job_sse(host, &live_call, execution_id).await
        } else {
            crate::live_hub::serve_events_sse(host, &live_call, query_str.as_deref())
        };
        let mut response = match reply {
            Ok(resp) => resp,
            Err(fault) => fault.reply(host, None),
        };
        apply_security_headers(response.headers_mut(), &host.bundle.host.security_headers);
        return attest(response, &generation, None);
    }
    let cors_origin = request.headers().get("origin").cloned();
    let request_authority = request
        .uri()
        .authority()
        .map(|authority| authority.as_str().to_owned())
        .unwrap_or_else(|| crate::browser_auth::header_value(request.headers(), "host").to_owned());
    // A preflight asks about the method it announces, not about OPTIONS.
    let requested = request
        .headers()
        .get("access-control-request-method")
        .filter(|_| method == Method::OPTIONS)
        .and_then(|value| Method::from_bytes(value.as_bytes()).ok());
    let preflight = requested.is_some();
    let asked = requested.as_ref().unwrap_or(&method);
    let auth_route = crate::browser_auth::route(host, asked, &path)
        .map(|route| (route, ""))
        .or_else(|| {
            crate::browser_auth::route(host, asked, mounted_path?).map(|route| (route, "/api"))
        });
    if let Some((route, mount)) = auth_route {
        if route.same_origin_only() {
            let mut response = if preflight {
                same_origin_preflight(
                    host,
                    &request_authority,
                    cors_origin.as_ref(),
                    asked.as_str(),
                )
            } else {
                let started = Instant::now();
                let resp = crate::browser_auth::serve(host, route, request, mount).await;
                host.telemetry.record_http_metric(
                    "auth",
                    started.elapsed(),
                    resp.status().as_u16(),
                    None,
                    None,
                );
                resp
            };
            add_same_origin_cors(
                response.headers_mut(),
                host,
                &request_authority,
                cors_origin.as_ref(),
            );
            apply_security_headers(response.headers_mut(), &host.bundle.host.security_headers);
            return attest(response, &generation, None);
        }
        let mut response = if preflight {
            cors_preflight(
                &host.origins,
                None,
                cors_origin.as_ref(),
                asked.as_str(),
                request.headers(),
            )
        } else {
            let started = Instant::now();
            let resp = crate::browser_auth::serve(host, route, request, mount).await;
            host.telemetry.record_http_metric(
                "auth",
                started.elapsed(),
                resp.status().as_u16(),
                None,
                None,
            );
            resp
        };
        add_cors(
            response.headers_mut(),
            &host.origins,
            None,
            cors_origin.as_ref(),
        );
        apply_security_headers(response.headers_mut(), &host.bundle.host.security_headers);
        return attest(response, &generation, None);
    }
    let select_route =
        |method: &str| route(host, &path, method).or_else(|| route(host, mounted_path?, method));
    let match_method = if preflight {
        asked.as_str()
    } else if method == Method::HEAD && select_route("HEAD").is_none() {
        "GET"
    } else {
        method.as_str()
    };
    let assistant_route = |path| {
        host.bundle
            .host
            .assistants
            .iter()
            .find_map(|plan| plan.route(asked, path).map(|route| (plan, route)))
    };
    if let Some((plan, route, mount)) = assistant_route(&path)
        .map(|(plan, route)| (plan, route, ""))
        .or_else(|| assistant_route(mounted_path?).map(|(plan, route)| (plan, route, "/api")))
    {
        if preflight {
            let reply = if plan.policy.authorization_strategy == "operator" {
                same_origin_preflight(host, &request_authority, cors_origin.as_ref(), match_method)
            } else {
                cors_preflight(
                    &host.origins,
                    Some(&plan.policy),
                    cors_origin.as_ref(),
                    match_method,
                    request.headers(),
                )
            };
            return attest(reply, &generation, None);
        }
        if let Some(deadlines) = request
            .extensions()
            .get::<Arc<crate::http_timeout::DeadlineControl>>()
        {
            deadlines.apply_policy(&plan.policy);
        }
        let mut response =
            crate::assistant::Gateway::serve(host, plan, route, request, mount, generation.clone())
                .await;
        if plan.policy.authorization_strategy == "operator" {
            add_same_origin_cors(
                response.headers_mut(),
                host,
                &request_authority,
                cors_origin.as_ref(),
            );
            header(response.headers_mut(), "cache-control", "no-store");
        } else {
            add_cors(
                response.headers_mut(),
                &host.origins,
                Some(&plan.policy),
                cors_origin.as_ref(),
            );
        }
        if !plan.policy.security_headers.is_empty() {
            apply_security_headers(response.headers_mut(), &plan.policy.security_headers);
        } else {
            apply_security_headers(response.headers_mut(), &host.bundle.host.security_headers);
        }
        return attest(response, &generation, None);
    }
    let Some(selected) = select_route(match_method) else {
        let mut response =
            crate::frontend::serve(host.bundle.frontend.as_ref(), host.development, request).await;
        apply_frontend_security_headers(&mut response, &host.bundle.host.security_headers);
        return attest(response, &generation, None);
    };
    let policy = &selected.binding.policy;
    let deadlines = request
        .extensions()
        .get::<Arc<crate::http_timeout::DeadlineControl>>()
        .cloned();
    if let Some(deadlines) = &deadlines {
        deadlines.apply_policy(policy);
    }
    if preflight {
        let reply = if policy.authorization_strategy == "operator" {
            same_origin_preflight(host, &request_authority, cors_origin.as_ref(), match_method)
        } else {
            cors_preflight(
                &host.origins,
                Some(policy),
                cors_origin.as_ref(),
                match_method,
                request.headers(),
            )
        };
        return attest(reply, &generation, None);
    }
    if selected.route.request.body.is_none() {
        crate::http_timeout::request_body_finished(request.extensions());
    }
    let mut call = match Call::new(
        generation.clone(),
        request.headers(),
        method.as_str(),
        &path,
        timeout(policy),
    ) {
        Ok(call) => call,
        Err(error) => return Fault::internal(error).reply(host, Some(policy)),
    };
    call.origin = crate::host::CallOrigin::PublicHttp;
    if host.development
        && let Some(branch_id) = crate::test_branch::extract_branch_id(request.headers())
    {
        let Some(branch_url) = host.test_branches.resolve_url(&branch_id) else {
            return attest(
                Fault::new(404, "not_found", "test branch not found").reply(host, Some(policy)),
                &generation,
                None,
            );
        };
        call.test_branch_db_url = Some(branch_url);
    }
    call.raw_uri = raw_uri;
    call.request = Some(Arc::new(worker_request(
        method.as_str(),
        &path,
        selected.route,
        &selected.path,
        request.headers(),
    )));
    let audit_enabled = selected
        .service
        .operations
        .get(&selected.binding.operation)
        .is_some_and(|op| op.audit);
    let audit_guard = audit_enabled.then(|| {
        crate::audit::PendingAuditGuard::new(
            host.clone(),
            selected.service.address.clone(),
            selected.binding.operation.clone(),
            selected.binding.address.clone(),
            selected.binding.delivery.clone(),
            call.clone(),
            deadlines,
        )
    });
    let started = Instant::now();
    host.telemetry
        .started(&call, selected.service, &selected.binding.address);
    let result = bounded(
        call.cancel.clone(),
        call.deadline,
        &selected.binding.delivery,
        serve_route(
            host,
            request,
            &selected,
            &mut call,
            private,
            audit_guard.as_ref().map(|g| g.state()),
        ),
    )
    .await;
    if let Some(guard) = audit_guard {
        finalize_http_audit(
            host,
            selected.service,
            selected.binding,
            &call,
            guard,
            result.as_ref().err(),
        )
        .await;
    }
    let (mut response, worker, error) = match result {
        Ok((response, worker, error)) => (response, worker, error),
        Err(fault) => {
            let code = fault.code.into();
            (fault.reply(host, Some(policy)), None, code)
        }
    };
    if method == Method::HEAD {
        *response.body_mut() = body(Bytes::new());
    }
    if policy.authorization_strategy == "operator" {
        add_same_origin_cors(
            response.headers_mut(),
            host,
            &request_authority,
            cors_origin.as_ref(),
        );
        header(response.headers_mut(), "cache-control", "no-store");
    } else {
        add_cors(
            response.headers_mut(),
            &host.origins,
            Some(policy),
            cors_origin.as_ref(),
        );
        if (selected.route.access == "auth"
            && matches!(
                policy.auth_scheme.as_str(),
                "api_key" | "session_or_api_key" | "media_cookie" | "session_or_media_cookie"
            ))
            || call
                .principal
                .as_ref()
                .is_some_and(|p| matches!(p.auth_method.as_str(), "api_key" | "media_cookie"))
        {
            header(response.headers_mut(), "cache-control", "no-store");
        }
    }
    header(response.headers_mut(), "x-trace-id", &call.trace_id);
    if !policy.security_headers.is_empty() {
        apply_security_headers(response.headers_mut(), &policy.security_headers);
    } else if !host.bundle.host.security_headers.is_empty() {
        apply_security_headers(response.headers_mut(), &host.bundle.host.security_headers);
    }
    host.telemetry.http_span(
        &call,
        selected.service,
        &selected.binding.address,
        started.elapsed(),
        response.status().as_u16(),
        &error,
    );
    attest(response, &generation, worker)
}

fn apply_security_headers(headers: &mut HeaderMap, security_headers: &BTreeMap<String, String>) {
    apply_security_headers_filtered(headers, security_headers, false);
}

fn apply_security_headers_excluding_csp(
    headers: &mut HeaderMap,
    security_headers: &BTreeMap<String, String>,
) {
    apply_security_headers_filtered(headers, security_headers, true);
}

fn apply_security_headers_filtered(
    headers: &mut HeaderMap,
    security_headers: &BTreeMap<String, String>,
    skip_csp: bool,
) {
    for (name, value) in security_headers {
        if skip_csp
            && (name.eq_ignore_ascii_case("content-security-policy")
                || name.eq_ignore_ascii_case("content-security-policy-report-only"))
        {
            continue;
        }
        if let Ok(header_name) = hyper::header::HeaderName::from_bytes(name.as_bytes())
            && !headers.contains_key(&header_name)
            && let Ok(header_value) = HeaderValue::from_str(value)
        {
            headers.insert(header_name, header_value);
        }
    }
}

fn apply_frontend_security_headers(
    response: &mut Reply,
    security_headers: &BTreeMap<String, String>,
) {
    let frontend_owns_csp = response
        .extensions()
        .get::<crate::csp::HostAuthoredCsp>()
        .is_some();
    if frontend_owns_csp {
        apply_security_headers_excluding_csp(response.headers_mut(), security_headers);
    } else {
        apply_security_headers(response.headers_mut(), security_headers);
    }
}

/// Describes the admitted request to workers, as the invocation metadata
/// carries it: the decoded path, the raw path parameters in route order and
/// the request headers. The credentials the host consumed stay here.
fn worker_request(
    method: &str,
    path: &str,
    route: &Route,
    fields: &BTreeMap<&str, &str>,
    headers: &HeaderMap,
) -> Value {
    let path_params: Vec<Value> = route
        .path
        .split('/')
        .filter_map(|part| part.strip_prefix(':').or_else(|| part.strip_prefix('*')))
        .filter_map(|name| Some(json!({"name": name, "value": fields.get(name)?})))
        .collect();
    let mut forwarded = Map::new();
    for name in headers.keys() {
        if matches!(
            name.as_str(),
            "authorization" | "proxy-authorization" | "cookie" | "host" | "x-api-key"
        ) || name.as_str().starts_with("x-scenery-")
        {
            continue;
        }
        let values: Vec<_> = headers
            .get_all(name)
            .iter()
            .map(|value| String::from_utf8_lossy(value.as_bytes()).into_owned())
            .collect();
        forwarded.insert(name.as_str().into(), json!(values));
    }
    json!({
        "method": method,
        "path": percent_decode_str(path).decode_utf8_lossy(),
        "path_params": path_params,
        "headers": forwarded,
        "api": {
            "exposed": true,
            "auth_required": route.access == "auth",
        },
    })
}

pub(crate) async fn finalize_http_audit(
    host: &Host,
    service: &Service,
    binding: &Binding,
    call: &Call,
    guard: crate::audit::PendingAuditGuard,
    fault: Option<&Fault>,
) {
    let to_record = {
        let mut state = guard.state().lock().expect("pending audit mutex");
        state.call.principal = call.principal.clone();
        if !state.armed {
            None
        } else if let Some(pending) = state.pending.clone() {
            Some((state.event_id.clone(), pending))
        } else if let Some(fault) = fault {
            let audit_outcome = if matches!(
                fault.status,
                StatusCode::UNAUTHORIZED | StatusCode::FORBIDDEN
            ) {
                Some("denied")
            } else if fault.code == "deadline_exceeded"
                || fault.code == "dispatch.wait_timeout"
            {
                Some(
                    if call.cancel.is_cancelled()
                        && call.resolved_cancel_cause() == scenery_wire::CancelCause::Cancel
                    {
                        "canceled"
                    } else {
                        "timeout"
                    },
                )
            } else {
                None
            };
            audit_outcome.map(|outcome| {
                let pending = crate::audit::PendingAudit {
                    input: state.input.clone(),
                    outcome,
                    detail: Some(fault.code.to_owned()),
                    execution_id: state.resolved_execution_id(),
                };
                state.pending = Some(pending.clone());
                (state.event_id.clone(), pending)
            })
        } else {
            None
        }
    };
    if let Some((event_id, pending)) = to_record {
        let mut event = crate::audit::build_operation_audit_event(
            call,
            service,
            &binding.operation,
            &binding.address,
            &binding.delivery,
            &pending.input,
            pending.outcome,
            pending.detail.as_deref(),
            pending.execution_id.as_deref(),
            None,
        );
        event.id = event_id;
        crate::audit::record_operation_audit_event_bounded(host, &binding.operation, event).await;
    }
    guard.disarm();
}

/// Serves an admitted route until its invocation is cancelled or expires. A
/// binding that waits for a durable execution declares the expiry as
/// `dispatch.wait_timeout`. The wait observes this same deadline, so the
/// outcome must not depend on which of the two notices it first.
pub(crate) async fn bounded<T>(
    cancel: CancellationToken,
    deadline: Instant,
    delivery: &str,
    route: impl Future<Output = Result<T, Fault>>,
) -> Result<T, Fault> {
    tokio::select! {
        () = crate::abi::cancelled(cancel, deadline) => Err(if delivery == "wait" {
            Fault::wait_timeout()
        } else {
            Fault::deadline()
        }),
        result = route => result,
    }
}

async fn serve_route(
    host: &Arc<Host>,
    request: Request<Incoming>,
    selected: &Match<'_>,
    call: &mut Call,
    private: bool,
    deferred_audit: Option<&Arc<std::sync::Mutex<crate::audit::PendingAuditState>>>,
) -> Result<(Reply, Option<(u32, String)>, String), Fault> {
    let policy = &selected.binding.policy;
    let peer_ip = request.extensions().get::<std::net::IpAddr>().copied();
    let headers = request.headers();
    if policy.max_request_header_bytes > 0
        && headers
            .iter()
            .map(|(name, value)| name.as_str().len() + value.as_bytes().len() + 4)
            .sum::<usize>()
            > policy.max_request_header_bytes
    {
        return Err(Fault::new(
            431,
            "transport.request_header_too_large",
            "request headers exceed the declared limit",
        ));
    }
    // IP-keyed rate limits run BEFORE authentication so unauthenticated floods
    // (including invalid API keys) are rejected before hitting PostgreSQL.
    if let Some(limit) = &policy.rate_limit
        && limit.key == "ip"
    {
        apply_rate_limit(host, policy, limit, None, peer_ip, headers).await?;
    }
    if selected.route.access == "auth" {
        let authority = request
            .uri()
            .authority()
            .map(|value| value.as_str().to_owned())
            .unwrap_or_else(|| {
                headers
                    .get("host")
                    .and_then(|value| value.to_str().ok())
                    .unwrap_or_default()
                    .trim()
                    .to_owned()
            });
        host.authenticate_http_policy(call, headers, &authority, policy, private)
            .await?;
        if let Some(state) = deferred_audit {
            state.lock().expect("pending audit mutex").call.principal = call.principal.clone();
        }
    }
    if !selected.route.tenant_param.is_empty() {
        enforce_tenant_param(call, selected)?;
    }
    if let Some(limit) = &policy.rate_limit
        && limit.key != "ip"
    {
        apply_rate_limit(host, policy, limit, call.principal.as_ref(), peer_ip, headers).await?;
    }
    let reply_headers = headers.clone();
    let body_target = selected
        .route
        .request
        .body
        .as_ref()
        .map(|b| b.target.trim())
        .unwrap_or_default();
    let rule_inspects_body = selected
        .binding
        .policy
        .authorization_rules
        .iter()
        .any(|rule| {
            if body_target.is_empty() {
                rule.expression.contains("input")
            } else {
                rule.expression.contains(&format!("input.{body_target}"))
            }
        });
    let check_inspects_body = selected
        .binding
        .policy
        .authz_check
        .as_ref()
        .is_some_and(|check| {
            let key = check.resource_key.trim();
            body_target.is_empty()
                || key == body_target
                || key.starts_with(&format!("{body_target}."))
        });
    let authz_inspects_body = rule_inspects_body || check_inspects_body;
    // Direct HTTP routes always carry a compiled execution reference (for
    // timeout/metadata) that is absent from `service.durable`. Match `host.rs`
    // dispatch classification instead of requiring `binding.execution.is_empty()`.
    let is_durable_binding = matches!(
        selected.binding.delivery.as_str(),
        "enqueue" | "wait" | "durable"
    ) || selected
        .service
        .durable
        .contains_key(&selected.binding.execution);
    let allow_streamed_bytes = (selected.service.runtime.is_empty()
        || selected.service.runtime == "go"
        || selected.service.runtime == "rust")
        && !is_durable_binding
        && !authz_inspects_body;
    let body_staged = selected
        .route
        .request
        .body
        .as_ref()
        .is_some_and(|b| b.staged && b.codec == "bytes");
    let staging_opts = (allow_streamed_bytes && body_staged).then(|| StagingOptions {
        uploads: &host.staged_uploads,
        budget: &host.staging_budget,
        service: selected.service,
        tenant_id: call
            .principal
            .as_ref()
            .map(|p| p.tenant.clone())
            .filter(|t| !t.is_empty()),
    });
    // Perform body-independent binding authorization BEFORE opening a staged
    // upload writer or consuming Host staging budget. Dispatch still runs the
    // full post-upload authz check so mid-upload permission revocations block
    // worker execution.
    if staging_opts.is_some() {
        let pre_mapped =
            decode_request_metadata(&request, &selected.path, &selected.route.request, call)?;
        host.pre_authorize_http(
            call,
            selected.binding,
            &Value::Object(pre_mapped),
            !check_inspects_body,
        )
        .await?;
    }
    let decoded = decode_request_with_staging(
        request,
        &selected.path,
        &selected.route.request,
        call,
        &host.body_budget,
        allow_streamed_bytes,
        staging_opts,
    )
    .await?;
    let dispatch_result = host
        .dispatch_with_upload_and_audit_slot(
            call,
            selected.service,
            selected.binding,
            decoded.input,
            decoded.binary_stream,
            decoded.staged_upload,
            deferred_audit,
        )
        .await;
    drop(decoded._budget);
    let outcome = dispatch_result?;
    let key = if outcome.name == "dispatch.enqueued" {
        outcome.name.clone()
    } else {
        format!("{}.{}", outcome.kind, outcome.name)
    };
    let response = selected
        .route
        .responses
        .get(&key)
        .ok_or_else(|| Fault::internal("worker outcome has no HTTP response mapping"))?;
    let worker = outcome.worker.clone();
    let code = if outcome.kind == "error" {
        outcome.name.clone()
    } else {
        String::new()
    };
    let reply = if response.events {
        let Some(events) = outcome.events else {
            return Err(Fault::internal(
                "worker's response mode differs from mapping",
            ));
        };
        if outcome.stream.is_some() || outcome.object.is_some() {
            return Err(Fault::internal(
                "worker's response mode differs from mapping",
            ));
        }
        let event_type = selected
            .service
            .operations
            .get(&selected.binding.operation)
            .and_then(|op| op.outcomes.get(&key))
            .cloned()
            .ok_or_else(|| Fault::internal("event stream outcome has no declared type"))?;
        crate::http_sse::encode_sse_response(host, response, event_type, events, &reply_headers)?
    } else if let Some(ref obj_ref) = outcome.object {
        if !response.stream {
            return Err(Fault::internal(
                "worker's response mode differs from mapping",
            ));
        }
        crate::storage::serve_direct_object(
            selected.service,
            call,
            obj_ref,
            &outcome.payload,
            response,
            &reply_headers,
        )
        .await?
    } else {
        encode_response(response, outcome, &reply_headers)?
    };
    Ok((reply, worker, code))
}

async fn apply_rate_limit(
    host: &Host,
    policy: &Policy,
    limit: &crate::plan::RateLimit,
    principal: Option<&crate::auth::Claims>,
    peer_ip: Option<std::net::IpAddr>,
    headers: &HeaderMap,
) -> Result<(), Fault> {
    match host
        .rate_limiter
        .check_shared(host, policy, limit, principal, peer_ip, headers)
        .await
    {
        crate::rate_limit::LimitOutcome::Allowed => Ok(()),
        crate::rate_limit::LimitOutcome::Limited(retry_after) => {
            Err(Fault::rate_limited(retry_after))
        }
        crate::rate_limit::LimitOutcome::ClientIpUnavailable => Err(Fault::internal(
            "client IP could not be resolved for IP rate limiting",
        )),
        crate::rate_limit::LimitOutcome::Unavailable => Err(Fault::service_unavailable(1)),
    }
}

pub(crate) async fn dev_binding(
    host: &Host,
    generation: Arc<Generation>,
    request: Request<Incoming>,
    address: &str,
    allow_all_bindings: bool,
) -> Reply {
    if host
        .binding(address)
        .filter(|(_, binding)| allow_all_bindings || (binding.http.is_none() && !binding.mcp))
        .is_none()
    {
        return empty(StatusCode::NOT_FOUND);
    }
    let (parts, body) = request.into_parts();
    let input = match read(body, scenery_wire::MAX_METADATA)
        .await
        .ok()
        .and_then(|bytes| values::parse(&bytes).ok())
    {
        Some(value) => value,
        None => return Fault::invalid().reply(host, None),
    };
    dev_binding_value(
        host,
        generation,
        &parts.headers,
        parts.uri.path(),
        address,
        input,
        allow_all_bindings,
    )
    .await
}

pub(crate) async fn dev_binding_value(
    host: &Host,
    generation: Arc<Generation>,
    headers: &HeaderMap,
    path: &str,
    address: &str,
    input: Value,
    allow_all_bindings: bool,
) -> Reply {
    let Some((service, binding)) = host
        .binding(address)
        .filter(|(_, binding)| allow_all_bindings || (binding.http.is_none() && !binding.mcp))
    else {
        return empty(StatusCode::NOT_FOUND);
    };
    let policy = &binding.policy;
    let mut call = match Call::new(generation.clone(), headers, "POST", path, timeout(policy)) {
        Ok(call) => call,
        Err(err) => return Fault::internal(err).reply(host, Some(policy)),
    };
    if binding.http.is_some() {
        call.origin = crate::host::CallOrigin::PublicHttp;
    }
    if host.development
        && let Some(branch_id) = crate::test_branch::extract_branch_id(headers)
        && let Some(branch_url) = host.test_branches.resolve_url(&branch_id)
    {
        call.test_branch_db_url = Some(branch_url);
    }
    let started = Instant::now();
    host.telemetry.started(&call, service, &binding.address);
    let result = call_binding_value(host, &mut call, service, binding, headers, input).await;
    let (mut reply, worker, error) = match result {
        Ok(outcome) if !outcome.is_streamed() => {
            let value = if binding.delivery == "enqueue" {
                outcome.payload.clone()
            } else {
                outcome.json()
            };
            let code = if outcome.kind == "error" {
                outcome.name
            } else {
                String::new()
            };
            (json_reply(StatusCode::OK, &value), outcome.worker, code)
        }
        Ok(_) => (
            Fault::internal("internal binding streamed a response").reply(host, Some(policy)),
            None,
            "system.internal".into(),
        ),
        Err(fault) => {
            let code = fault.code.into();
            (fault.reply(host, Some(policy)), None, code)
        }
    };
    host.telemetry
        .span(&call, service, &binding.address, started.elapsed(), &error);
    header(reply.headers_mut(), "x-trace-id", &call.trace_id);
    attest(reply, &generation, worker)
}

async fn call_binding_value(
    host: &Host,
    call: &mut Call,
    service: &Service,
    binding: &Binding,
    headers: &HeaderMap,
    input: Value,
) -> Result<Outcome, Fault> {
    if headers.contains_key("authorization")
        && let Err(fault) = host.authenticate(call, headers, true).await
    {
        if service
            .operations
            .get(&binding.operation)
            .is_some_and(|op| op.audit)
            && matches!(
                fault.status,
                StatusCode::UNAUTHORIZED | StatusCode::FORBIDDEN
            )
        {
            crate::audit::record_operation_audit_bounded(
                host,
                call,
                service,
                &binding.operation,
                &binding.address,
                &binding.delivery,
                &Value::Null,
                "denied",
                Some(fault.code),
            )
            .await;
        }
        return Err(fault);
    }
    host.dispatch(call, service, binding, input).await
}

fn attest(mut response: Reply, generation: &Generation, worker: Option<(u32, String)>) -> Reply {
    let host_csp = response
        .extensions_mut()
        .remove::<crate::csp::HostAuthoredCsp>();
    let headers = response.headers_mut();
    for (key, value) in [
        ("x-app-generation", generation.number.to_string()),
        ("x-app-host-pid", std::process::id().to_string()),
        (
            "x-app-contract-revision",
            generation.identity.contract_revision.clone(),
        ),
        (
            "x-app-implementation-revision",
            generation.identity.implementation_revision.clone(),
        ),
        ("x-app-target", generation.identity.go_target.clone()),
        (
            "x-app-build-digest",
            generation.identity.build_input_digest.clone(),
        ),
    ] {
        header(headers, key, &value);
    }
    if let Some((pid, revision)) = worker {
        header(headers, "x-app-worker-pid", &pid.to_string());
        header(headers, "x-app-worker-revision", &revision);
    }
    for name in [
        "connection",
        "vary",
        "trailer",
        "access-control-allow-headers",
        "access-control-expose-headers",
    ] {
        scrub_header_list(headers, name);
    }
    let keys: Vec<_> = headers.keys().cloned().collect();
    for key in keys {
        if contains_scenery_bytes(key.as_str().as_bytes()) {
            headers.remove(&key);
            continue;
        }
        let has_scenery = headers
            .get_all(&key)
            .iter()
            .any(|value| contains_scenery_bytes(value.as_bytes()));
        if has_scenery {
            let kept: Vec<_> = headers
                .get_all(&key)
                .iter()
                .filter(|value| !contains_scenery_bytes(value.as_bytes()))
                .cloned()
                .collect();
            headers.remove(&key);
            for value in kept {
                headers.append(key.clone(), value);
            }
        }
    }
    if let Some(csp) = host_csp {
        header(response.headers_mut(), csp.name, &csp.value);
    }
    response
}

fn contains_scenery_bytes(bytes: &[u8]) -> bool {
    bytes
        .windows(b"scenery".len())
        .any(|window| window.eq_ignore_ascii_case(b"scenery"))
}

fn scrub_header_list(headers: &mut HeaderMap, name: &'static str) {
    let values: Vec<_> = headers.get_all(name).iter().cloned().collect();
    if values.is_empty() {
        return;
    }
    headers.remove(name);
    for value in values {
        let Ok(text) = std::str::from_utf8(value.as_bytes()) else {
            if !contains_scenery_bytes(value.as_bytes()) {
                headers.append(name, value);
            }
            continue;
        };
        let kept: Vec<_> = text
            .split(',')
            .map(str::trim)
            .filter(|item| !item.is_empty() && !contains_scenery_bytes(item.as_bytes()))
            .collect();
        if !kept.is_empty()
            && let Ok(filtered) = HeaderValue::from_str(&kept.join(", "))
        {
            headers.append(name, filtered);
        }
    }
}

pub(crate) fn timeout(policy: &Policy) -> Duration {
    if policy.total_invocation_timeout_nanos > 0 {
        Duration::from_nanos(policy.total_invocation_timeout_nanos)
    } else {
        Duration::from_secs(30)
    }
}

/// Browser origins the application as a whole trusts. Development trusts
/// every origin; a deployment lists them in `SCENERY_CORS_ALLOW_ORIGINS`.
pub(crate) struct Origins {
    listed: Vec<String>,
    any: bool,
}

impl Origins {
    pub(crate) fn new(list: &str, development: bool) -> Self {
        Self {
            listed: list
                .split(',')
                .map(str::trim)
                .filter(|item| !item.is_empty())
                .map(str::to_owned)
                .collect(),
            any: development,
        }
    }

    fn allows(&self, origin: &str, wildcard: bool) -> bool {
        self.any
            || self
                .listed
                .iter()
                .any(|item| wildcard && item == "*" || item.eq_ignore_ascii_case(origin))
    }
}

/// Decides whether a response may be shared with `origin`. A route without
/// a policy is one of the framework's own `/auth/*` routes: it follows the
/// application list, and never its wildcard, because it sets credentials.
fn allowed_origin(
    origins: &Origins,
    policy: Option<&Policy>,
    origin: Option<&HeaderValue>,
) -> bool {
    let Some(origin) = origin
        .and_then(|value| value.to_str().ok())
        .map(str::trim)
        .filter(|origin| !origin.is_empty())
    else {
        return false;
    };
    match policy.map(|policy| policy.cors.as_str()) {
        None => origins.allows(origin, false),
        Some("" | "none") => false,
        Some("application") => origins.allows(origin, true),
        Some(_) => policy.is_some_and(|policy| {
            policy
                .allowed_origins
                .iter()
                .any(|value| value == "*" || value.eq_ignore_ascii_case(origin))
        }),
    }
}

fn same_origin_allowed(host: &Host, authority: &str, origin: Option<&HeaderValue>) -> bool {
    origin
        .and_then(|value| value.to_str().ok())
        .map(str::trim)
        .filter(|value| !value.is_empty())
        .is_some_and(|origin| host.same_origin_matches(authority, origin))
}

/// Preflight handler for privileged operator/impersonation routes: only accepts
/// the application's trusted same-origin boundary (never CORS allowlist
/// subdomains) and never reflects arbitrary requested headers.
fn same_origin_preflight(
    host: &Host,
    authority: &str,
    origin: Option<&HeaderValue>,
    method: &str,
) -> Reply {
    let allowed = same_origin_allowed(host, authority, origin);
    let status = if allowed {
        StatusCode::NO_CONTENT
    } else {
        StatusCode::FORBIDDEN
    };
    let mut reply = empty(status);
    add_same_origin_cors(reply.headers_mut(), host, authority, origin);
    if allowed {
        header(reply.headers_mut(), "access-control-allow-methods", method);
        header(
            reply.headers_mut(),
            "access-control-allow-headers",
            "authorization, content-type",
        );
    }
    reply
}

fn add_same_origin_cors(
    headers: &mut HeaderMap,
    host: &Host,
    authority: &str,
    origin: Option<&HeaderValue>,
) {
    headers.remove("access-control-allow-origin");
    headers.remove("access-control-allow-credentials");
    if !headers
        .get_all("vary")
        .iter()
        .any(|value| value.as_bytes().eq_ignore_ascii_case(b"origin"))
    {
        headers.append("vary", HeaderValue::from_static("Origin"));
    }
    if let Some(origin) = origin.filter(|value| same_origin_allowed(host, authority, Some(value))) {
        headers.insert("access-control-allow-origin", origin.clone());
        headers.insert(
            "access-control-allow-credentials",
            HeaderValue::from_static("true"),
        );
        header(
            headers,
            "access-control-expose-headers",
            "X-Trace-Id, Retry-After",
        );
    }
}

fn cors_preflight(
    origins: &Origins,
    policy: Option<&Policy>,
    origin: Option<&HeaderValue>,
    method: &str,
    headers: &HeaderMap,
) -> Reply {
    let status = if allowed_origin(origins, policy, origin) {
        StatusCode::NO_CONTENT
    } else {
        StatusCode::FORBIDDEN
    };
    let mut reply = empty(status);
    add_cors(reply.headers_mut(), origins, policy, origin);
    if status == StatusCode::NO_CONTENT {
        header(reply.headers_mut(), "access-control-allow-methods", method);
        if let Some(headers) = headers.get("access-control-request-headers") {
            reply
                .headers_mut()
                .insert("access-control-allow-headers", headers.clone());
        }
    }
    reply
}

fn add_cors(
    headers: &mut HeaderMap,
    origins: &Origins,
    policy: Option<&Policy>,
    origin: Option<&HeaderValue>,
) {
    headers.remove("access-control-allow-origin");
    headers.remove("access-control-allow-credentials");
    let configured = match policy {
        None => origins.any || !origins.listed.is_empty(),
        Some(policy) => !matches!(policy.cors.as_str(), "" | "none"),
    };
    if !configured {
        return;
    }
    // A shared cache must key every response of a CORS route by origin,
    // including the ones that carry no grant.
    if !headers
        .get_all("vary")
        .iter()
        .any(|value| value.as_bytes().eq_ignore_ascii_case(b"origin"))
    {
        headers.append("vary", HeaderValue::from_static("Origin"));
    }
    if let Some(origin) = origin.filter(|value| allowed_origin(origins, policy, Some(value))) {
        headers.insert("access-control-allow-origin", origin.clone());
        headers.insert(
            "access-control-allow-credentials",
            HeaderValue::from_static("true"),
        );
        header(
            headers,
            "access-control-expose-headers",
            "X-Trace-Id, Retry-After",
        );
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn policy(cors: &str, allowed: &[&str]) -> Policy {
        serde_json::from_value(json!({
            "BindingAddress":"api", "AuthorizationStrategy":"public", "AuthorizationRules":[],
            "TotalInvocationTimeoutNanos":0, "MaxRequestHeaderBytes":0, "CORS":cors,
            "AllowedOrigins":allowed, "TransportStatuses":{},
        }))
        .unwrap()
    }

    #[test]
    fn cors_credentials_follow_the_allowed_origin_for_preflight_and_actual_responses() {
        let origins = Origins::new("", false);
        let policy = policy("explicit", &["https://app.example"]);
        let mut request = HeaderMap::new();
        request.insert(
            "access-control-request-headers",
            HeaderValue::from_static("Authorization"),
        );
        for (raw, allowed) in [
            ("https://app.example", true),
            ("https://APP.example", true),
            ("https://elsewhere.example", false),
        ] {
            let origin = HeaderValue::from_static(raw);
            let preflight =
                cors_preflight(&origins, Some(&policy), Some(&origin), "POST", &request);
            assert_eq!(
                preflight.status(),
                if allowed {
                    StatusCode::NO_CONTENT
                } else {
                    StatusCode::FORBIDDEN
                }
            );
            assert_eq!(
                preflight
                    .headers()
                    .get("access-control-allow-methods")
                    .is_some(),
                allowed
            );
            let mut actual = HeaderMap::new();
            actual.insert(
                "access-control-allow-credentials",
                HeaderValue::from_static("false"),
            );
            actual.insert("access-control-allow-origin", HeaderValue::from_static("*"));
            add_cors(&mut actual, &origins, Some(&policy), Some(&origin));
            for headers in [preflight.headers(), &actual] {
                assert_eq!(
                    headers.get("access-control-allow-origin"),
                    allowed.then_some(&origin)
                );
                assert_eq!(
                    headers.get("access-control-allow-credentials"),
                    allowed.then_some(&HeaderValue::from_static("true"))
                );
                // Denied responses vary by origin too, so a shared cache
                // never serves one to an allowed origin.
                assert_eq!(headers.get("vary").unwrap(), "Origin");
            }
        }
    }

    #[test]
    fn application_origins_cover_auth_routes_and_application_policies() {
        let origin = HeaderValue::from_static("https://app.example");
        let other = HeaderValue::from_static("https://other.example");
        let listed = Origins::new(" https://app.example , ", false);
        let wildcard = Origins::new("*", false);
        let none = Origins::new("", false);
        let development = Origins::new("", true);
        let application = policy("application", &[]);
        let disabled = policy("none", &["https://app.example"]);

        // `/auth/*` has no policy: it follows the application list.
        assert!(allowed_origin(&listed, None, Some(&origin)));
        assert!(!allowed_origin(&listed, None, Some(&other)));
        assert!(!allowed_origin(&none, None, Some(&origin)));
        assert!(allowed_origin(&development, None, Some(&other)));
        // Its responses carry credentials, so the wildcard never applies.
        assert!(!allowed_origin(&wildcard, None, Some(&origin)));

        assert!(allowed_origin(&listed, Some(&application), Some(&origin)));
        assert!(!allowed_origin(&listed, Some(&application), Some(&other)));
        assert!(allowed_origin(&wildcard, Some(&application), Some(&other)));
        assert!(!allowed_origin(&listed, Some(&disabled), Some(&origin)));
        assert!(!allowed_origin(&listed, Some(&application), None));

        let preflight = cors_preflight(&listed, None, Some(&origin), "POST", &HeaderMap::new());
        assert_eq!(preflight.status(), StatusCode::NO_CONTENT);
        assert_eq!(preflight.headers()["access-control-allow-origin"], origin);
        assert_eq!(preflight.headers()["access-control-allow-methods"], "POST");
        let denied = cors_preflight(&listed, None, Some(&other), "POST", &HeaderMap::new());
        assert_eq!(denied.status(), StatusCode::FORBIDDEN);

        // Without any application origin the auth routes stay CORS-free.
        let mut headers = HeaderMap::new();
        add_cors(&mut headers, &none, None, Some(&origin));
        assert!(headers.is_empty());
        add_cors(&mut headers, &none, Some(&disabled), Some(&origin));
        assert!(headers.is_empty());
    }

    #[test]
    fn workers_observe_the_admitted_request_without_its_credentials() {
        let route: Route = serde_json::from_value(json!({
            "Path":"/orders/:order/lines/:line", "Method":"PUT", "Access":"auth", "PathTail":null,
            "Request":{"Mappings":[],"ContextMappings":[],"Body":null}, "Responses":{},
        }))
        .unwrap();
        let path = "/orders/42/lines/a%20b";
        let (fields, _) = match_path(&route, path).unwrap();
        let mut headers = HeaderMap::new();
        headers.insert("x-correlation-id", HeaderValue::from_static("corr-1"));
        headers.append("accept-language", HeaderValue::from_static("cs"));
        headers.append("accept-language", HeaderValue::from_static("en"));
        for consumed in [
            "authorization",
            "proxy-authorization",
            "cookie",
            "host",
            "x-scenery-internal",
        ] {
            headers.insert(consumed, HeaderValue::from_static("secret"));
        }
        // Go workers read this shape in `runtime/worker_go.go`.
        assert_eq!(
            worker_request("PUT", path, &route, &fields, &headers),
            json!({
                "method": "PUT", "path": "/orders/42/lines/a b",
                "path_params": [{"name":"order","value":"42"}, {"name":"line","value":"a%20b"}],
                "headers": {"accept-language":["cs","en"], "x-correlation-id":["corr-1"]},
                "api": {"exposed": true, "auth_required": true},
            })
        );
    }

    #[test]
    fn attest_scrubs_header_lists_and_individual_values() {
        let generation = Generation {
            number: 1,
            identity: crate::process::BuildIdentity {
                contract_revision: "c".into(),
                implementation_revision: "i".into(),
                build_input_digest: "d".into(),
                go_target: "worker".into(),
            },
            workers: Default::default(),
            retired: CancellationToken::new(),
        };
        let mut reply = empty(StatusCode::OK);
        let headers = reply.headers_mut();
        headers.append(
            "vary",
            HeaderValue::from_static("Origin, X-Scenery-Internal"),
        );
        headers.append("set-cookie", HeaderValue::from_static("app_session=ok"));
        headers.append("set-cookie", HeaderValue::from_static("scenery_leak=bad"));
        headers.append("x-scenery-secret", HeaderValue::from_static("hidden"));
        let cleaned = attest(reply, &generation, None);
        assert_eq!(cleaned.headers()["vary"], "Origin");
        assert!(!cleaned.headers().contains_key("x-scenery-secret"));
        assert_eq!(
            cleaned
                .headers()
                .get_all("set-cookie")
                .iter()
                .collect::<Vec<_>>(),
            ["app_session=ok"]
        );
    }

    #[tokio::test]
    async fn a_waiting_binding_answers_an_expired_deadline_with_its_declared_outcome() {
        let mut policy = policy("none", &[]);
        policy
            .transport_statuses
            .insert("dispatch.wait_timeout".into(), 524);
        for (delivery, status, code) in [
            ("wait", 524, "dispatch.wait_timeout"),
            ("direct", 504, "deadline_exceeded"),
        ] {
            // The durable wait ends at this same deadline: the route is
            // still pending when the invocation expires.
            let route = std::future::pending::<Result<(), Fault>>();
            let deadline = Instant::now() + Duration::from_millis(5);
            let Err(fault) = bounded(CancellationToken::new(), deadline, delivery, route).await
            else {
                unreachable!("a pending route cannot answer");
            };
            let (answered, problem) = fault.problem(Some(&policy));
            assert_eq!(
                (answered.as_u16(), &problem["code"]),
                (status, &json!(code))
            );
        }
    }

    #[test]
    fn path_tails_capture_the_empty_and_the_nested_remainder() {
        let route: Route = serde_json::from_value(json!({
            "Path":"/files/*rest", "Method":"GET", "Access":"public",
            "PathTail":{"MinimumSegments":0},
            "Request":{"Mappings":[],"ContextMappings":[],"Body":null}, "Responses":{},
        }))
        .unwrap();
        let capture = |path| match_path(&route, path).map(|(fields, _)| fields["rest"]);
        assert_eq!(capture("/files/a/b"), Some("a/b"));
        assert_eq!(capture("/files/"), Some(""));
        assert_eq!(capture("/other/a"), None);
    }

    #[test]
    fn preserves_host_authored_frontend_csp_containing_scenery_and_retains_gateway_csp_for_non_html()
     {
        let generation = Generation {
            number: 1,
            identity: crate::process::BuildIdentity {
                contract_revision: "c".into(),
                implementation_revision: "i".into(),
                build_input_digest: "d".into(),
                go_target: "worker".into(),
            },
            workers: Default::default(),
            retired: CancellationToken::new(),
        };
        let gateway_headers = BTreeMap::from([
            (
                "content-security-policy".to_owned(),
                "default-src 'none'; frame-ancestors 'none'".to_owned(),
            ),
            ("x-content-type-options".to_owned(), "nosniff".to_owned()),
            ("x-frame-options".to_owned(), "DENY".to_owned()),
        ]);

        // Host-authored frontend HTML CSP (including one referencing api.scenery.sh)
        // must survive `attest()` and must not inherit the API's enforcing CSP.
        let policy = crate::csp::FrontendCspPolicy {
            directives: BTreeMap::from([
                ("default-src".into(), vec!["'self'".into()]),
                (
                    "connect-src".into(),
                    vec!["'self'".into(), "https://api.scenery.sh".into()],
                ),
                ("report-uri".into(), vec!["/csp-scenery".into()]),
            ]),
            report_only: true,
            nonce: true,
        };
        let mut html_reply = empty(StatusCode::OK);
        header(html_reply.headers_mut(), "content-type", "text/html");
        header(html_reply.headers_mut(), "x-scenery-leak", "should-strip");
        crate::csp::attach_host_authored_csp_reply(&mut html_reply, &policy, Some("abc"));
        apply_frontend_security_headers(&mut html_reply, &gateway_headers);
        let html_reply = attest(html_reply, &generation, None);
        assert!(
            html_reply
                .headers()
                .get("content-security-policy")
                .is_none()
        );
        assert!(html_reply.headers().get("x-scenery-leak").is_none());
        let ro = html_reply.headers()["content-security-policy-report-only"]
            .to_str()
            .unwrap();
        assert!(ro.contains("https://api.scenery.sh"), "{ro}");
        assert!(ro.contains("/csp-scenery"), "{ro}");
        assert!(ro.contains("'nonce-abc'"), "{ro}");
        assert_eq!(html_reply.headers()["x-content-type-options"], "nosniff");
        assert_eq!(html_reply.headers()["x-frame-options"], "DENY");

        // Unmarked upstream CSP containing "scenery" is still scrubbed by `attest()`.
        let mut upstream_leak = empty(StatusCode::OK);
        header(
            upstream_leak.headers_mut(),
            "content-security-policy",
            "default-src https://leak.scenery.internal",
        );
        let upstream_leak = attest(upstream_leak, &generation, None);
        assert!(
            upstream_leak
                .headers()
                .get("content-security-policy")
                .is_none()
        );

        // Non-HTML frontend assets (SVG, JS workers) have no HostAuthoredCsp extension,
        // so they retain the gateway's default security headers including CSP.
        for (media, body_label) in [
            ("image/svg+xml", "svg"),
            ("application/javascript", "js"),
            ("application/json", "json"),
        ] {
            let mut reply = empty(StatusCode::OK);
            header(reply.headers_mut(), "content-type", media);
            apply_frontend_security_headers(&mut reply, &gateway_headers);
            let reply = attest(reply, &generation, None);
            assert_eq!(
                reply.headers()["content-security-policy"],
                "default-src 'none'; frame-ancestors 'none'",
                "expected gateway default CSP for {body_label}"
            );
            assert_eq!(reply.headers()["x-content-type-options"], "nosniff");
        }
    }

    #[tokio::test]
    async fn gateway_frontend_pipeline_applies_frontend_csp_to_html_and_default_csp_to_svg_and_js()
    -> anyhow::Result<()> {
        use hyper::service::service_fn;
        use hyper_util::rt::TokioIo;
        use std::convert::Infallible;
        use tokio::net::TcpListener;

        let dir = tempfile::tempdir()?;
        let root = dir.path().canonicalize()?;
        std::fs::write(
            root.join("index.html"),
            "<!doctype html><html><body><script>ok()</script></body></html>",
        )?;
        std::fs::write(root.join("icon.svg"), "<svg></svg>")?;
        std::fs::write(root.join("worker.js"), "self.onmessage = () => {};")?;

        let frontend = Arc::new(crate::plan::Frontend {
            root,
            reserved: vec!["/api".into()],
            upstream: None,
            csp: Some(crate::csp::FrontendCsp {
                prod: crate::csp::FrontendCspPolicy {
                    directives: BTreeMap::from([
                        ("default-src".into(), vec!["'self'".into()]),
                        (
                            "connect-src".into(),
                            vec!["'self'".into(), "https://api.scenery.sh".into()],
                        ),
                    ]),
                    report_only: false,
                    nonce: true,
                },
                dev: None,
            }),
        });
        let gateway_headers = Arc::new(BTreeMap::from([
            (
                "content-security-policy".to_owned(),
                "default-src 'none'; frame-ancestors 'none'".to_owned(),
            ),
            ("x-content-type-options".to_owned(), "nosniff".to_owned()),
        ]));
        let generation = Arc::new(Generation {
            number: 1,
            identity: crate::process::BuildIdentity {
                contract_revision: "c".into(),
                implementation_revision: "i".into(),
                build_input_digest: "d".into(),
                go_target: "worker".into(),
            },
            workers: Default::default(),
            retired: CancellationToken::new(),
        });

        let listener = TcpListener::bind("127.0.0.1:0").await?;
        let addr = listener.local_addr()?;
        let server = tokio::spawn(async move {
            while let Ok((socket, _)) = listener.accept().await {
                let frontend = frontend.clone();
                let gateway_headers = gateway_headers.clone();
                let generation = generation.clone();
                tokio::spawn(async move {
                    let service = service_fn(move |request: Request<Incoming>| {
                        let frontend = frontend.clone();
                        let gateway_headers = gateway_headers.clone();
                        let generation = generation.clone();
                        async move {
                            let mut reply =
                                crate::frontend::serve(Some(&frontend), false, request).await;
                            apply_frontend_security_headers(&mut reply, &gateway_headers);
                            Ok::<_, Infallible>(attest(reply, &generation, None))
                        }
                    });
                    let _ = hyper::server::conn::http1::Builder::new()
                        .serve_connection(TokioIo::new(socket), service)
                        .await;
                });
            }
        });

        let http = reqwest::Client::new();

        let html = http.get(format!("http://{addr}/")).send().await?;
        assert_eq!(html.status(), StatusCode::OK);
        let html_csp = html.headers()["content-security-policy"].to_str()?;
        assert!(html_csp.contains("https://api.scenery.sh"), "{html_csp}");
        assert!(html_csp.contains("'nonce-"), "{html_csp}");
        assert_eq!(html.headers()["x-content-type-options"], "nosniff");

        for asset in ["/icon.svg", "/worker.js"] {
            let resp = http.get(format!("http://{addr}{asset}")).send().await?;
            assert_eq!(resp.status(), StatusCode::OK);
            assert_eq!(
                resp.headers()["content-security-policy"],
                "default-src 'none'; frame-ancestors 'none'",
                "expected gateway default CSP for {asset}"
            );
            assert_eq!(resp.headers()["x-content-type-options"], "nosniff");
        }

        server.abort();
        Ok(())
    }

    #[tokio::test]
    async fn health_and_ready_probes_handle_roles_generation_and_drain() {
        use http_body_util::BodyExt;

        let bundle: crate::plan::Bundle = serde_json::from_value(json!({
            "version": 1,
            "contract_revision": "c1",
            "programs": [],
            "types": {},
            "reports": {"schema_revision": "sha256:fixture", "producer_version": "test"},
            "host": {"Name": "probe-app", "Workers": []},
        }))
        .unwrap();
        let (tx, rx) = tokio::sync::watch::channel(None);
        let stop = CancellationToken::new();
        let host = Host::new(
            bundle,
            Value::Null,
            Default::default(),
            "control".into(),
            crate::host::Mode::Test,
            (
                stop.clone(),
                crate::assistant::Gateway::new(None, None, &[]).unwrap(),
            ),
            rx,
        )
        .unwrap()
        .with_role(crate::config::Role::Worker, Default::default());

        // /healthz returns 200 OK even before the supervisor publishes a generation.
        let health = health_probe(&host, &Method::GET, "/healthz").await.unwrap();
        assert_eq!(health.status(), StatusCode::OK);
        let health_body: Value =
            serde_json::from_slice(&health.into_body().collect().await.unwrap().to_bytes())
                .unwrap();
        assert_eq!(health_body, json!({"status": "ok", "role": "worker"}));

        // HEAD returns 200 OK with empty body; POST returns 405.
        let head = health_probe(&host, &Method::HEAD, "/healthz")
            .await
            .unwrap();
        assert_eq!(head.status(), StatusCode::OK);
        assert!(head.into_body().collect().await.unwrap().to_bytes().is_empty());
        let bad_method = health_probe(&host, &Method::POST, "/readyz")
            .await
            .unwrap();
        assert_eq!(bad_method.status(), StatusCode::METHOD_NOT_ALLOWED);

        // /readyz returns 503 before a generation is active.
        let not_ready = health_probe(&host, &Method::GET, "/readyz").await.unwrap();
        assert_eq!(not_ready.status(), StatusCode::SERVICE_UNAVAILABLE);
        let not_ready_body: Value =
            serde_json::from_slice(&not_ready.into_body().collect().await.unwrap().to_bytes())
                .unwrap();
        assert_eq!(not_ready_body["reason"], "supervisor_not_ready");

        // Publishing an active generation makes /readyz return 200 OK (when no DB is configured).
        let generation = Arc::new(Generation {
            number: 1,
            identity: crate::process::BuildIdentity {
                contract_revision: "c1".into(),
                implementation_revision: "i1".into(),
                build_input_digest: "d1".into(),
                go_target: "worker".into(),
            },
            workers: Default::default(),
            retired: CancellationToken::new(),
        });
        tx.send_replace(Some(generation));
        if matches!(crate::plan::host_database_configured(), Ok(false)) {
            let ready = health_probe(&host, &Method::GET, "/readyz").await.unwrap();
            assert_eq!(ready.status(), StatusCode::OK);
            let ready_body: Value =
                serde_json::from_slice(&ready.into_body().collect().await.unwrap().to_bytes())
                    .unwrap();
            assert_eq!(ready_body, json!({"status": "ok", "role": "worker"}));
        }

        // Service-only SCENERY_DATABASE_JSON (no host DB URL) keeps /readyz at 200 OK,
        // while malformed SCENERY_DATABASE_JSON fails readiness with 503.
        let service_only_json = json!({
            "schemas": [
                {"service": "orders", "schema": "orders", "url": "postgres://u:p@127.0.0.1:5432/orders?sslmode=disable"}
            ]
        })
        .to_string();
        let service_only_configured = crate::plan::host_database_configured_from(|key| {
            (key == "SCENERY_DATABASE_JSON").then(|| service_only_json.clone())
        });
        assert!(!service_only_configured.as_ref().unwrap());
        let service_only_ready = health_probe_with_db_configured(
            &host,
            &Method::GET,
            "/readyz",
            service_only_configured,
        )
        .await
        .unwrap();
        assert_eq!(service_only_ready.status(), StatusCode::OK);

        let malformed_configured = crate::plan::host_database_configured_from(|key| {
            (key == "SCENERY_DATABASE_JSON").then(|| "{bad-json".to_owned())
        });
        assert!(malformed_configured.is_err());
        let malformed_ready =
            health_probe_with_db_configured(&host, &Method::GET, "/readyz", malformed_configured)
                .await
                .unwrap();
        assert_eq!(malformed_ready.status(), StatusCode::SERVICE_UNAVAILABLE);

        // Cancelling stop (graceful shutdown drain) flips /readyz to 503 while /healthz stays 200.
        stop.cancel();
        let draining = health_probe(&host, &Method::GET, "/readyz").await.unwrap();
        assert_eq!(draining.status(), StatusCode::SERVICE_UNAVAILABLE);
        let draining_body: Value =
            serde_json::from_slice(&draining.into_body().collect().await.unwrap().to_bytes())
                .unwrap();
        assert_eq!(draining_body, json!({"status": "draining", "role": "worker"}));
        let still_alive = health_probe(&host, &Method::GET, "/healthz").await.unwrap();
        assert_eq!(still_alive.status(), StatusCode::OK);

        // Non-probe paths return None from health_probe.
        assert!(health_probe(&host, &Method::GET, "/api/orders").await.is_none());
    }

    #[test]
    fn route_excludes_services_filtered_out_by_role_or_services_flag() {
        let bundle: crate::plan::Bundle = serde_json::from_value(json!({
            "version": 1,
            "contract_revision": "c1",
            "programs": [],
            "types": {},
            "reports": {"schema_revision": "sha256:fixture", "producer_version": "test"},
            "host": {
                "Name": "app",
                "Workers": [{
                    "Address": "app/service/orders",
                    "Module": "orders",
                    "Name": "orders",
                    "Process": "orders",
                    "Runtime": "go",
                    "Operations": {},
                    "Clients": {},
                    "Bindings": [{
                        "Address": "orders/http/list",
                        "Operation": "orders/op/list",
                        "Visibility": "public",
                        "Delivery": "call",
                        "Execution": "",
                        "Policy": {
                            "BindingAddress": "orders/http/list",
                            "AuthorizationStrategy": "public",
                            "AuthorizationRules": [],
                            "TotalInvocationTimeoutNanos": 0,
                            "MaxRequestHeaderBytes": 0,
                            "CORS": "none",
                            "AllowedOrigins": [],
                            "TransportStatuses": {}
                        },
                        "HTTP": {
                            "Path": "/orders",
                            "Method": "GET",
                            "Access": "public",
                            "Request": {"Mappings": [], "ContextMappings": []},
                            "Responses": {}
                        }
                    }],
                    "Durable": {},
                    "Schedules": [],
                    "Stores": {}
                }]
            }
        }))
        .unwrap();
        let (_tx, rx) = tokio::sync::watch::channel(None);
        let host = Host::new(
            bundle,
            Value::Null,
            Default::default(),
            "control".into(),
            crate::host::Mode::Test,
            (
                CancellationToken::new(),
                crate::assistant::Gateway::new(None, None, &[]).unwrap(),
            ),
            rx,
        )
        .unwrap();
        assert!(route(&host, "/orders", "GET").is_some());
        let filtered = host.with_role(crate::config::Role::Ingress, Default::default());
        assert!(route(&filtered, "/orders", "GET").is_none());
    }

    #[tokio::test]
    async fn readiness_probe_coalesces_concurrent_checks_and_caches_within_ttl() {
        use std::sync::atomic::{AtomicUsize, Ordering};

        let probe = Arc::new(ReadinessProbe::with_ttl(Duration::from_millis(80)));
        let calls = Arc::new(AtomicUsize::new(0));
        let mut tasks = Vec::new();
        for _ in 0..20 {
            let probe = probe.clone();
            let calls = calls.clone();
            tasks.push(tokio::spawn(async move {
                probe
                    .check_with(|| async move {
                        calls.fetch_add(1, Ordering::SeqCst);
                        tokio::time::sleep(Duration::from_millis(20)).await;
                        true
                    })
                    .await
            }));
        }
        for task in tasks {
            assert!(task.await.unwrap());
        }
        assert_eq!(
            calls.load(Ordering::SeqCst),
            1,
            "concurrent /readyz probes must coalesce onto a single in-flight check"
        );

        // After TTL expires, a new check executes once.
        tokio::time::sleep(Duration::from_millis(100)).await;
        let ok = probe
            .check_with(|| async {
                calls.fetch_add(1, Ordering::SeqCst);
                false
            })
            .await;
        assert!(!ok);
        assert_eq!(calls.load(Ordering::SeqCst), 2);
    }

    #[test]
    fn enforce_tenant_param_matches_decoded_path_segment_against_principal_tenant() {
        let claims = crate::auth::Claims {
            user: "u-1".into(),
            tenant: "tenant-alpha".into(),
            ..Default::default()
        };
        assert!(enforce_tenant_param_value(Some(&claims), Some("tenant-alpha")).is_ok());
        assert!(enforce_tenant_param_value(Some(&claims), Some("tenant%2Dalpha")).is_ok());

        let mismatch = enforce_tenant_param_value(Some(&claims), Some("tenant-beta"))
            .err()
            .expect("cross-tenant path must be forbidden");
        assert_eq!(mismatch.status, StatusCode::FORBIDDEN);

        let missing_param = enforce_tenant_param_value(Some(&claims), None)
            .err()
            .expect("missing param must fail closed");
        assert_eq!(missing_param.status, StatusCode::FORBIDDEN);

        let unauthenticated = enforce_tenant_param_value(None, Some("tenant-alpha"))
            .err()
            .expect("missing principal must fail closed");
        assert_eq!(unauthenticated.status, StatusCode::FORBIDDEN);
    }
}
