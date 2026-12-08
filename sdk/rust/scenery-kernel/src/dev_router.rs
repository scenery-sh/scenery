//! Unified development loopback router served directly by `scenery-kernel`.
//!
//! Replaces the Go `local_path_router.go` + `internal/agent/router.go` proxy hops:
//! validates `Host`/`Origin`, serves `/runtime/{health,routes}`, proxies `/runtime`
//! (HTTP + WebSocket) and `/runtime/storage` to the control backend, dispatches
//! `/api/*` directly in-process to `gateway::public`, and proxies root and named
//! frontends with CSP nonce injection, prefix rewriting, SPA fallback, and HMR.

use std::borrow::Cow;
use std::collections::BTreeMap;
use std::io;
use std::net::IpAddr;
use std::sync::{Arc, LazyLock, RwLock};
use std::time::{Duration, Instant};

use anyhow::Result;
use bytes::Bytes;
use http_body_util::{BodyExt, Full};
use hyper::body::Incoming;
use hyper::header::{HeaderName, HeaderValue};
use hyper::{HeaderMap, Method, Request, Response, StatusCode, Uri, Version};
use hyper_util::client::legacy::{Client, connect::HttpConnector};
use hyper_util::rt::{TokioExecutor, TokioIo, TokioTimer};
use regex::{Captures, Regex};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use tokio::io::copy_bidirectional;
use tokio::net::TcpListener;
use tokio::task::JoinSet;
use tokio_util::sync::CancellationToken;

use crate::csp::{FrontendCsp, FrontendCspPolicy};
use crate::host::{Host, Reply, body, empty, header, json_reply};
use crate::process::DRAIN_TIMEOUT;
use crate::{gateway, http_timeout, transport};

const LOCAL_HEALTH_SCHEMA: &str =
    "sha256:af2ff38e2a1d33b3657300d2a12b8d249a94cb13be536dec4680b030a5275569";
const LOCAL_ROUTES_SCHEMA: &str =
    "sha256:cd25c08078a7d79950f1bd1dbf06670499e2c4882ee28a0d0ae04cbfb96402c9";

const PROXY_IDLE_TIMEOUT: Duration = Duration::from_secs(2);
const DIAL_RETRY_BUDGET: Duration = Duration::from_secs(3);
const DIAL_RETRY_INTERVAL: Duration = Duration::from_millis(200);
const TEXT_REWRITE_LIMIT: usize = crate::frontend_dev::TEXT_LIMIT;

static PROXY_CLIENT: LazyLock<Client<HttpConnector, crate::host::Body>> = LazyLock::new(|| {
    Client::builder(TokioExecutor::new())
        .pool_idle_timeout(PROXY_IDLE_TIMEOUT)
        .pool_timer(TokioTimer::new())
        .build_http()
});

static HTML_ROOT_REF_RE: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r#"\b(src|href)="(/[^"]*)""#).expect("html root ref regex"));
static HTML_DEV_ROOT_REF_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r#""(/(?:@fs/|@id/|@react-refresh|@vite/|node_modules/|src/)[^"]*)""#)
        .expect("html dev root ref regex")
});
static JS_ROOT_IMPORT_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r#"((?:from|import)\s*(?:\(\s*)?["'])(/(?:@fs/|@id/|@react-refresh|@vite/|node_modules/|src/)[^"']*)(["'])"#,
    )
    .expect("js root import regex")
});
static JS_ROOT_ASSET_REF_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r#"(["'])(/[^"'\\]*\.(?:avif|gif|ico|jpe?g|png|svg|webp))(["'])"#)
        .expect("js root asset ref regex")
});

#[derive(Clone, Debug, Default, Deserialize)]
pub(crate) struct Config {
    pub fd: i32,
    pub lease_port: u16,
    pub base_url: String,
    pub session_id: String,
    pub app: String,
    pub app_root: String,
    #[serde(default)]
    pub worktree: String,
    #[serde(default)]
    pub redirect_url: String,
    #[serde(default)]
    pub allowed_hosts: Vec<String>,
    #[serde(default)]
    pub dashboard_addr: String,
    #[serde(default)]
    pub spec_revision: String,
    #[serde(default)]
    pub producer: Value,
    #[serde(default)]
    pub frontend_csp: Option<FrontendCsp>,
    #[serde(default)]
    pub routes: Vec<RouteEntry>,
    #[serde(default)]
    pub status_schema: String,
    #[serde(default)]
    pub victoria_traces_url: String,
    #[serde(default)]
    pub victoria_urls: BTreeMap<String, String>,
    #[serde(default)]
    pub victoria_enabled: bool,
    #[serde(default)]
    pub cli: String,
    #[serde(default)]
    pub cli_environment: Vec<String>,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
pub(crate) struct RouteEntry {
    pub name: String,
    pub kind: String,
    pub path: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub strip_prefix: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub url: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub backend: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub upstream: String,
}

#[derive(Clone, Debug, Default, Deserialize)]
pub(crate) struct Update {
    #[serde(default)]
    pub routes: Option<Vec<RouteEntry>>,
    #[serde(default)]
    pub dashboard_addr: Option<String>,
    #[serde(default)]
    pub frontend_csp: Option<FrontendCsp>,
    #[serde(default)]
    pub clear_frontend_csp: bool,
}

#[derive(Clone)]
pub(crate) struct RuntimeSnapshot {
    pub lease_port: u16,
    pub session_id: String,
    pub app: String,
    pub app_root: String,
    pub allowed_hosts: Vec<String>,
    pub routes: Vec<RouteEntry>,
    pub status_schema: String,
    pub victoria_traces_url: String,
    pub victoria_urls: BTreeMap<String, String>,
    pub victoria_enabled: bool,
    pub cli: String,
    pub cli_environment: Vec<String>,
}

impl RuntimeSnapshot {
    pub(crate) fn default_app_id(&self) -> String {
        if !self.session_id.is_empty() {
            self.session_id.clone()
        } else {
            self.app.clone()
        }
    }
}

#[derive(Clone)]
struct State {
    lease_port: u16,
    base_url: String,
    session_id: String,
    app: String,
    app_root: String,
    worktree: String,
    redirect_url: String,
    allowed_hosts: Vec<String>,
    dashboard_addr: String,
    spec_revision: String,
    producer: Value,
    frontend_csp: Option<FrontendCsp>,
    routes: Vec<RouteEntry>,
    status_schema: String,
    victoria_traces_url: String,
    victoria_urls: BTreeMap<String, String>,
    victoria_enabled: bool,
    cli: String,
    cli_environment: Vec<String>,
    dial_retry_budget: Duration,
    dial_retry_interval: Duration,
}

pub(crate) struct DevRouter {
    state: RwLock<State>,
    admission: Arc<crate::dev_runtime::RuntimeAdmission>,
}

impl DevRouter {
    pub(crate) fn new(config: Config) -> Result<Self> {
        if let Some(csp) = &config.frontend_csp {
            csp.verify()?;
        }
        let allowed_hosts = normalize_allowed_hosts(&config.allowed_hosts)?;
        Ok(Self {
            state: RwLock::new(State {
                lease_port: config.lease_port,
                base_url: config.base_url.trim().trim_end_matches('/').to_owned(),
                session_id: config.session_id,
                app: config.app,
                app_root: config.app_root,
                worktree: config.worktree,
                redirect_url: config.redirect_url.trim().trim_end_matches('/').to_owned(),
                allowed_hosts,
                dashboard_addr: config.dashboard_addr.trim().to_owned(),
                spec_revision: config.spec_revision,
                producer: config.producer,
                frontend_csp: config.frontend_csp,
                routes: config.routes,
                status_schema: config.status_schema,
                victoria_traces_url: config.victoria_traces_url,
                victoria_urls: config.victoria_urls,
                victoria_enabled: config.victoria_enabled,
                cli: config.cli,
                cli_environment: config.cli_environment,
                dial_retry_budget: DIAL_RETRY_BUDGET,
                dial_retry_interval: DIAL_RETRY_INTERVAL,
            }),
            admission: Arc::new(crate::dev_runtime::RuntimeAdmission::new(
                crate::dev_runtime::RuntimeLimits::default(),
            )),
        })
    }

    pub(crate) fn admission(&self) -> Arc<crate::dev_runtime::RuntimeAdmission> {
        self.admission.clone()
    }

    pub(crate) fn runtime_snapshot(&self) -> RuntimeSnapshot {
        let state = self.state.read().expect("dev router state");
        RuntimeSnapshot {
            lease_port: state.lease_port,
            session_id: state.session_id.clone(),
            app: state.app.clone(),
            app_root: state.app_root.clone(),
            allowed_hosts: state.allowed_hosts.clone(),
            routes: state.routes.clone(),
            status_schema: state.status_schema.clone(),
            victoria_traces_url: state.victoria_traces_url.clone(),
            victoria_urls: state.victoria_urls.clone(),
            victoria_enabled: state.victoria_enabled,
            cli: state.cli.clone(),
            cli_environment: state.cli_environment.clone(),
        }
    }

    pub(crate) fn update(&self, patch: Update) -> Result<()> {
        if let Some(csp) = &patch.frontend_csp {
            csp.verify()?;
        }
        let mut state = self.state.write().expect("dev router state");
        if let Some(routes) = patch.routes {
            state.routes = routes;
        }
        if let Some(dashboard_addr) = patch.dashboard_addr {
            state.dashboard_addr = dashboard_addr.trim().to_owned();
        }
        if patch.clear_frontend_csp {
            state.frontend_csp = None;
        } else if let Some(csp) = patch.frontend_csp {
            state.frontend_csp = Some(csp);
        }
        Ok(())
    }

    #[cfg(test)]
    fn set_dial_retry(&self, budget: Duration, interval: Duration) {
        let mut state = self.state.write().expect("dev router state");
        state.dial_retry_budget = budget;
        state.dial_retry_interval = interval;
    }

    fn snapshot(&self) -> State {
        self.state.read().expect("dev router state").clone()
    }
}

pub(crate) async fn serve(
    listener: TcpListener,
    host: Arc<Host>,
    stop: CancellationToken,
) -> Result<()> {
    let timeouts = host.bundle.host.http_timeouts();
    let mut connections = JoinSet::new();
    loop {
        tokio::select! {
            () = stop.cancelled() => break,
            result = listener.accept() => {
                let (socket, peer) = match result {
                    Ok(pair) => pair,
                    Err(error) => {
                        transport::accept_failed(error).await?;
                        continue;
                    }
                };
                let host = host.clone();
                let stop = stop.clone();
                let peer_ip = peer.ip();
                connections.spawn(async move {
                    let (stream, deadlines) = http_timeout::DeadlineStream::new(socket, timeouts);
                    let service = hyper::service::service_fn(move |mut request: Request<Incoming>| {
                        let host = host.clone();
                        let deadlines = deadlines.clone();
                        deadlines.begin_request(timeouts.read, timeouts.write);
                        let had_body = !hyper::body::Body::is_end_stream(request.body());
                        if !had_body {
                            deadlines.request_body_finished();
                        }
                        request.extensions_mut().insert(deadlines.clone());
                        request.extensions_mut().insert(peer_ip);
                        async move {
                            let response = tokio::select! {
                                response = handle(&host, request) => response,
                                () = deadlines.wait_write_expired() => {
                                    return Err(io::Error::new(
                                        io::ErrorKind::TimedOut,
                                        "http write timeout",
                                    ));
                                }
                            };
                            deadlines.finish_unread_request(had_body).await;
                            deadlines.begin_response(
                                response.status(),
                                response.headers(),
                                timeouts.idle,
                            );
                            Ok::<_, io::Error>(
                                response
                                    .map(|b| http_timeout::ResponseBodyGuard::new(b, deadlines)),
                            )
                        }
                    });
                    let builder = http_timeout::public_http1_builder();
                    let connection = builder
                        .serve_connection(TokioIo::new(stream), service)
                        .with_upgrades();
                    tokio::pin!(connection);
                    tokio::select! {
                        _ = &mut connection => {}
                        () = stop.cancelled() => {
                            connection.as_mut().graceful_shutdown();
                            let _ = tokio::time::timeout(DRAIN_TIMEOUT, connection).await;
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

pub(crate) async fn handle(host: &Arc<Host>, request: Request<Incoming>) -> Reply {
    let Some(router) = &host.dev_router else {
        return empty(StatusCode::NOT_FOUND);
    };
    let state = router.snapshot();
    let request_host = extract_request_host(&request);
    if !is_allowed_loopback_host(&request_host, state.lease_port, &state.allowed_hosts) {
        return text_reply(
            StatusCode::FORBIDDEN,
            "scenery: host header is not allowed on loopback router\n",
        );
    }
    let raw_path = request.uri().path().to_owned();
    let cleaned = clean_local_path(&raw_path);
    if !state.redirect_url.is_empty() && !is_local_only_path(&cleaned) {
        let pq = request
            .uri()
            .path_and_query()
            .map_or("/", |value| value.as_str());
        let location = format!("{}{}", state.redirect_url, pq);
        let mut reply = empty(StatusCode::TEMPORARY_REDIRECT);
        header(reply.headers_mut(), "location", &location);
        return reply;
    }

    match cleaned.as_str() {
        "/runtime/health" => return handle_runtime_health(&state, request.method()),
        "/runtime/routes" => return handle_runtime_routes(&state, request.method()),
        "/runtime" | "/__scenery" => {
            if state.dashboard_addr.is_empty() {
                return crate::dev_runtime::handle_ws(host, request).await;
            }
            return handle_dashboard_proxy(&state, request, "/__scenery", true).await;
        }
        "/runtime/storage" | "/__scenery/storage" => {
            if state.dashboard_addr.is_empty() {
                return crate::dev_runtime::handle_storage_transfer(host, request).await;
            }
            return handle_dashboard_proxy(&state, request, "/__scenery/storage", false).await;
        }
        "/runtime/config" | "/__scenery/config" => return empty(StatusCode::NOT_FOUND),
        _ => {}
    }

    let Some(route) = match_route(&state.routes, &cleaned) else {
        let mut available = state
            .routes
            .iter()
            .filter(|record| !record.path.is_empty())
            .collect::<Vec<_>>();
        available.sort_by(|a, b| a.name.cmp(&b.name));
        let list = available
            .into_iter()
            .map(|record| format!("{} {}", record.name, record.path))
            .collect::<Vec<_>>()
            .join("\n");
        return text_reply(
            StatusCode::NOT_FOUND,
            &format!("unknown Scenery route {cleaned}\n\nAvailable routes:\n{list}"),
        );
    };

    if route.name == "root" && route.kind != "frontend" {
        return handle_root_index(&state, request.method());
    }

    if route.kind == "api" || route.backend == "api" {
        return handle_api_in_process(host, &state, route, request).await;
    }

    if route.kind == "frontend" {
        return handle_frontend_proxy(&state, route, &cleaned, request).await;
    }

    empty(StatusCode::NOT_FOUND)
}

fn handle_runtime_health(state: &State, method: &Method) -> Reply {
    let mut payload = json!({
        "kind": "scenery.local.health",
        "schema_revision": LOCAL_HEALTH_SCHEMA,
        "spec_revision": state.spec_revision,
        "status": "ok",
        "session_id": state.session_id,
        "base_url": state.base_url,
    });
    if !state.producer.is_null() {
        payload["producer"] = state.producer.clone();
    }
    let mut reply = json_reply(StatusCode::OK, &payload);
    if method == Method::HEAD {
        *reply.body_mut() = body(Bytes::new());
    }
    reply
}

fn handle_runtime_routes(state: &State, method: &Method) -> Reply {
    let mut routes_map = BTreeMap::new();
    for route in &state.routes {
        routes_map.insert(
            route.name.clone(),
            json!({
                "name": route.name,
                "kind": route.kind,
                "url": route.url,
                "path": route.path,
                "strip_prefix": route.strip_prefix,
                "backend": route.backend,
            }),
        );
    }
    let mut payload = json!({
        "kind": "scenery.local.routes",
        "schema_revision": LOCAL_ROUTES_SCHEMA,
        "spec_revision": state.spec_revision,
        "app": state.app,
        "worktree": state.worktree,
        "session_id": state.session_id,
        "base_url": state.base_url,
        "routes": routes_map,
    });
    if !state.producer.is_null() {
        payload["producer"] = state.producer.clone();
    }
    let mut reply = json_reply(StatusCode::OK, &payload);
    if method == Method::HEAD {
        *reply.body_mut() = body(Bytes::new());
    }
    reply
}

fn handle_root_index(state: &State, method: &Method) -> Reply {
    if method != Method::GET && method != Method::HEAD {
        let mut reply = text_reply(StatusCode::METHOD_NOT_ALLOWED, "method not allowed\n");
        header(reply.headers_mut(), "allow", "GET, HEAD");
        return reply;
    }
    let mut routes = state
        .routes
        .iter()
        .filter(|route| route.name != "root" && !route.path.is_empty())
        .collect::<Vec<_>>();
    routes.sort_by(|a, b| a.name.cmp(&b.name));
    let mut html = String::new();
    html.push_str("<!doctype html>\n<title>Scenery: ");
    html.push_str(&escape_html(&state.app));
    if !state.worktree.is_empty() {
        html.push(' ');
        html.push_str(&escape_html(&state.worktree));
    }
    html.push_str("</title>\n<h1>");
    html.push_str(&escape_html(&state.app));
    html.push_str("</h1>\n");
    if !state.worktree.is_empty() {
        html.push_str("<p>Worktree: ");
        html.push_str(&escape_html(&state.worktree));
        html.push_str("</p>\n");
    }
    html.push_str("<p>App root: ");
    html.push_str(&escape_html(&state.app_root));
    html.push_str("</p>\n<h2>Services</h2>\n<ul>\n");
    for route in routes {
        html.push_str("<li><a href=\"");
        html.push_str(&escape_html(&route.path));
        html.push_str("\">");
        html.push_str(&escape_html(&route.name));
        html.push_str("</a></li>\n");
    }
    html.push_str("</ul>\n");
    let mut reply = empty(StatusCode::OK);
    header(
        reply.headers_mut(),
        "content-type",
        "text/html; charset=utf-8",
    );
    if method != Method::HEAD {
        *reply.body_mut() = body(html);
    }
    reply
}

async fn handle_api_in_process(
    host: &Arc<Host>,
    state: &State,
    route: &RouteEntry,
    mut request: Request<Incoming>,
) -> Reply {
    let original_host = extract_request_host(&request);
    let peer = request.extensions().get::<IpAddr>().copied();
    let strip = route.strip_prefix.trim();
    if !strip.is_empty() {
        let current_path = request.uri().path();
        let stripped = current_path
            .strip_prefix(strip)
            .filter(|tail| tail.is_empty() || tail.starts_with('/'))
            .unwrap_or(current_path);
        let new_path = if stripped.is_empty() { "/" } else { stripped };
        let pq = match request.uri().query() {
            Some(query) => format!("{new_path}?{query}"),
            None => new_path.to_owned(),
        };
        if let Ok(uri) = pq.parse::<Uri>() {
            *request.uri_mut() = uri;
        }
    }
    let prefix = route.path.trim_end_matches('/');
    let prefix = if prefix == "/" { "" } else { prefix };
    let headers = request.headers_mut();
    headers.remove("x-scenery-client-ip");
    if let Some(ip) = peer {
        header(headers, "x-scenery-client-ip", &ip.to_string());
    }
    if !original_host.is_empty() {
        header(headers, "x-forwarded-host", &original_host);
    }
    header(headers, "x-forwarded-proto", "http");
    if state.lease_port > 0 {
        header(headers, "x-forwarded-port", &state.lease_port.to_string());
    }
    if !prefix.is_empty() {
        header(headers, "x-forwarded-prefix", prefix);
        header(headers, "x-scenery-route-prefix", prefix);
    }
    if !state.base_url.is_empty() {
        header(headers, "x-scenery-base-url", &state.base_url);
    }
    if !route.url.is_empty() {
        header(headers, "x-scenery-public-url", &route.url);
    }
    gateway::public(host, request).await
}

async fn handle_dashboard_proxy(
    state: &State,
    mut request: Request<Incoming>,
    target_path: &str,
    allow_upgrade: bool,
) -> Reply {
    if state.dashboard_addr.is_empty() {
        return text_reply(
            StatusCode::BAD_GATEWAY,
            "scenery: dashboard backend is unavailable\n",
        );
    }
    let is_upgrade = allow_upgrade && is_upgrade_request(&request);
    if is_upgrade {
        let req_host = extract_request_host(&request);
        let origin = request
            .headers()
            .get("origin")
            .and_then(|v| v.to_str().ok());
        if !is_allowed_ws_origin(&req_host, origin, state.lease_port, &state.allowed_hosts) {
            return text_reply(
                StatusCode::FORBIDDEN,
                "scenery: origin is not allowed on loopback router\n",
            );
        }
    }
    let query = request.uri().query().map(str::to_owned);
    let Some(uri) = build_upstream_uri(&state.dashboard_addr, target_path, query.as_deref()) else {
        return text_reply(
            StatusCode::BAD_GATEWAY,
            &format!(
                "scenery: dashboard backend {} is unavailable\n",
                state.dashboard_addr
            ),
        );
    };

    let original_host = extract_request_host(&request);
    let peer = request.extensions().get::<IpAddr>().copied();
    let label = format!("dashboard backend {}", state.dashboard_addr);

    if is_upgrade {
        let upgrade = hyper::upgrade::on(&mut request);
        let headers = request.headers_mut();
        apply_forwarded_headers(
            headers,
            &original_host,
            peer,
            state.lease_port,
            &state.base_url,
            "",
            "",
        );
        *request.uri_mut() = uri;
        *request.version_mut() = Version::HTTP_11;
        let outgoing = request.map(|b| b.map_err(io::Error::other).boxed_unsync());
        match PROXY_CLIENT.request(outgoing).await {
            Ok(mut response) => {
                if response.status() == StatusCode::SWITCHING_PROTOCOLS {
                    let target = hyper::upgrade::on(&mut response);
                    tokio::spawn(async move {
                        if let (Ok(client), Ok(target)) = tokio::join!(upgrade, target) {
                            let _ = copy_bidirectional(
                                &mut TokioIo::new(client),
                                &mut TokioIo::new(target),
                            )
                            .await;
                        }
                    });
                } else {
                    strip_hop_headers(response.headers_mut());
                }
                let (parts, incoming) = response.into_parts();
                Reply::from_parts(parts, incoming.map_err(io::Error::other).boxed_unsync())
            }
            Err(_) => text_reply(
                StatusCode::BAD_GATEWAY,
                &format!("scenery: {label} is unavailable\n"),
            ),
        }
    } else {
        proxy_http_with_retry(
            request,
            &state.dashboard_addr,
            target_path,
            query.as_deref(),
            &original_host,
            peer,
            state.lease_port,
            &state.base_url,
            "",
            "",
            state.dial_retry_budget,
            state.dial_retry_interval,
            &label,
            StatusCode::BAD_GATEWAY,
        )
        .await
    }
}

async fn handle_frontend_proxy(
    state: &State,
    route: &RouteEntry,
    cleaned_path: &str,
    mut request: Request<Incoming>,
) -> Reply {
    if is_protected_frontend_route_path(cleaned_path, route) {
        return empty(StatusCode::NOT_FOUND);
    }
    let upstream = route.upstream.trim();
    if upstream.is_empty() {
        return text_reply(
            StatusCode::BAD_GATEWAY,
            &format!("scenery: backend {} is unavailable\n", route.backend),
        );
    }

    let is_head = request.method() == Method::HEAD;
    let is_get_or_head = request.method() == Method::GET || is_head;
    let spa_fallback = should_use_spa_fallback(&request, cleaned_path);
    let prefix = route.path.trim_end_matches('/');
    let prefix = if prefix == "/" { "" } else { prefix };
    let csp = state.frontend_csp.as_ref().map(|c| c.policy(true));
    let needs_body_rewrite = csp.is_some_and(|p| p.nonce) || !prefix.is_empty();
    let original_host = extract_request_host(&request);
    let peer = request.extensions().get::<IpAddr>().copied();
    let query = request.uri().query().map(str::to_owned);
    let raw_path = request.uri().path().to_owned();
    let is_upgrade = is_upgrade_request(&request);
    let label = format!("backend {} ({upstream})", route.backend);

    let Some(uri) = build_upstream_uri(upstream, &raw_path, query.as_deref()) else {
        return empty(StatusCode::NOT_FOUND);
    };

    if is_upgrade {
        let upgrade = hyper::upgrade::on(&mut request);
        let headers = request.headers_mut();
        apply_forwarded_headers(
            headers,
            &original_host,
            peer,
            state.lease_port,
            &state.base_url,
            prefix,
            &route.url,
        );
        *request.uri_mut() = uri;
        *request.version_mut() = Version::HTTP_11;
        let outgoing = request.map(|b| b.map_err(io::Error::other).boxed_unsync());
        return match PROXY_CLIENT.request(outgoing).await {
            Ok(mut response) => {
                if response.status() == StatusCode::SWITCHING_PROTOCOLS {
                    let target = hyper::upgrade::on(&mut response);
                    tokio::spawn(async move {
                        if let (Ok(client), Ok(target)) = tokio::join!(upgrade, target) {
                            let _ = copy_bidirectional(
                                &mut TokioIo::new(client),
                                &mut TokioIo::new(target),
                            )
                            .await;
                        }
                    });
                } else {
                    strip_hop_headers(response.headers_mut());
                }
                let (parts, incoming) = response.into_parts();
                Reply::from_parts(parts, incoming.map_err(io::Error::other).boxed_unsync())
            }
            Err(_) => {
                let mut reply = text_reply(
                    StatusCode::BAD_GATEWAY,
                    &format!("scenery: {label} is unavailable\n"),
                );
                header(reply.headers_mut(), "retry-after", "1");
                reply
            }
        };
    }

    // Prepare outgoing headers (strip hop-by-hop and conditional/encoding headers when rewriting).
    strip_hop_headers(request.headers_mut());
    if needs_body_rewrite {
        request.headers_mut().remove("accept-encoding");
    }
    if csp.is_some_and(|p| p.nonce) {
        request.headers_mut().remove("if-none-match");
        request.headers_mut().remove("if-modified-since");
        request.headers_mut().remove("range");
    }
    apply_forwarded_headers(
        request.headers_mut(),
        &original_host,
        peer,
        state.lease_port,
        &state.base_url,
        prefix,
        &route.url,
    );

    let fallback_headers = if spa_fallback {
        Some(request.headers().clone())
    } else {
        None
    };
    let fallback_method = request.method().clone();
    let bodyless = is_bodyless(&request);

    let response = if bodyless {
        send_bodyless_with_retry(
            request.method().clone(),
            uri,
            request.headers().clone(),
            state.dial_retry_budget,
            state.dial_retry_interval,
        )
        .await
    } else {
        *request.uri_mut() = uri;
        *request.version_mut() = Version::HTTP_11;
        let outgoing = request.map(|b| b.map_err(io::Error::other).boxed_unsync());
        PROXY_CLIENT.request(outgoing).await
    };

    let mut response = match response {
        Ok(resp) => resp,
        Err(_) => {
            let mut reply = text_reply(
                StatusCode::BAD_GATEWAY,
                &format!("scenery: {label} is unavailable\n"),
            );
            header(reply.headers_mut(), "retry-after", "1");
            return reply;
        }
    };

    if spa_fallback && is_get_or_head && response.status() == StatusCode::NOT_FOUND {
        let fallback_path = if prefix.is_empty() {
            "/".to_owned()
        } else {
            format!("{prefix}/")
        };
        if let (Some(headers), Some(fallback_uri)) = (
            fallback_headers,
            build_upstream_uri(upstream, &fallback_path, None),
        ) {
            match send_bodyless_with_retry(
                fallback_method,
                fallback_uri,
                headers,
                state.dial_retry_budget,
                state.dial_retry_interval,
            )
            .await
            {
                Ok(fallback_resp) => response = fallback_resp,
                Err(_) => {
                    let mut reply = text_reply(
                        StatusCode::SERVICE_UNAVAILABLE,
                        "backend restarting, retry shortly\n",
                    );
                    header(reply.headers_mut(), "retry-after", "1");
                    return reply;
                }
            }
        }
    }

    strip_hop_headers(response.headers_mut());
    match finalize_frontend_response(response, csp, prefix, is_head).await {
        Ok(reply) => reply,
        Err(_) => text_reply(
            StatusCode::BAD_GATEWAY,
            "scenery: frontend response failed\n",
        ),
    }
}

#[allow(clippy::too_many_arguments)]
async fn proxy_http_with_retry(
    mut request: Request<Incoming>,
    upstream: &str,
    target_path: &str,
    query: Option<&str>,
    original_host: &str,
    peer: Option<IpAddr>,
    lease_port: u16,
    base_url: &str,
    prefix: &str,
    public_url: &str,
    budget: Duration,
    interval: Duration,
    label: &str,
    fail_status: StatusCode,
) -> Reply {
    let Some(uri) = build_upstream_uri(upstream, target_path, query) else {
        return text_reply(fail_status, &format!("scenery: {label} is unavailable\n"));
    };
    strip_hop_headers(request.headers_mut());
    apply_forwarded_headers(
        request.headers_mut(),
        original_host,
        peer,
        lease_port,
        base_url,
        prefix,
        public_url,
    );
    let response = if is_bodyless(&request) {
        send_bodyless_with_retry(
            request.method().clone(),
            uri,
            request.headers().clone(),
            budget,
            interval,
        )
        .await
    } else {
        *request.uri_mut() = uri;
        *request.version_mut() = Version::HTTP_11;
        let outgoing = request.map(|b| b.map_err(io::Error::other).boxed_unsync());
        PROXY_CLIENT.request(outgoing).await
    };
    match response {
        Ok(mut resp) => {
            strip_hop_headers(resp.headers_mut());
            let (parts, incoming) = resp.into_parts();
            Reply::from_parts(parts, incoming.map_err(io::Error::other).boxed_unsync())
        }
        Err(_) => {
            let mut reply = text_reply(fail_status, &format!("scenery: {label} is unavailable\n"));
            header(reply.headers_mut(), "retry-after", "1");
            reply
        }
    }
}

async fn send_bodyless_with_retry(
    method: Method,
    uri: Uri,
    headers: HeaderMap,
    budget: Duration,
    interval: Duration,
) -> std::result::Result<Response<Incoming>, hyper_util::client::legacy::Error> {
    let deadline = Instant::now() + budget;
    loop {
        let mut req = Request::builder()
            .method(method.clone())
            .uri(uri.clone())
            .version(Version::HTTP_11)
            .body(empty_body())
            .expect("valid request");
        *req.headers_mut() = headers.clone();
        match PROXY_CLIENT.request(req).await {
            Ok(resp) => return Ok(resp),
            Err(err) => {
                let retryable = err.is_connect() || is_safe_method(&method);
                if !retryable || Instant::now() >= deadline {
                    return Err(err);
                }
                tokio::time::sleep(interval).await;
            }
        }
    }
}

async fn finalize_frontend_response(
    upstream: Response<Incoming>,
    csp: Option<&FrontendCspPolicy>,
    prefix: &str,
    is_head: bool,
) -> Result<Reply> {
    let media = upstream
        .headers()
        .get("content-type")
        .and_then(|v| v.to_str().ok())
        .map(|v| {
            v.split(';')
                .next()
                .unwrap_or("")
                .trim()
                .to_ascii_lowercase()
        });
    let is_xhtml = media.as_deref() == Some("application/xhtml+xml");
    let is_html = is_xhtml || media.as_deref() == Some("text/html");
    let is_js = media
        .as_deref()
        .is_some_and(|m| m.contains("javascript") || m.contains("ecmascript"));
    let html_csp = is_html.then_some(csp).flatten();
    let status = upstream.status();
    let bodyless_status = status.is_informational()
        || status == StatusCode::NO_CONTENT
        || status == StatusCode::NOT_MODIFIED;
    let is_error = !bodyless_status
        && (!status.is_success() || media.as_deref() == Some("application/problem+json"));

    let (mut parts, payload) = upstream.into_parts();
    if html_csp.is_some() {
        parts.headers.remove("content-security-policy");
        parts.headers.remove("content-security-policy-report-only");
    }

    if is_head || bodyless_status {
        if let Some(policy) = html_csp {
            if policy.nonce {
                parts.headers.remove("etag");
                parts.headers.remove("last-modified");
                parts.headers.remove("content-length");
                parts.headers.remove("content-encoding");
                header(&mut parts.headers, "cache-control", "no-store");
                let nonce = crate::csp::generate_nonce()?;
                crate::csp::attach_host_authored_csp(
                    &mut parts.headers,
                    &mut parts.extensions,
                    policy,
                    Some(&nonce),
                );
            } else {
                crate::csp::attach_host_authored_csp(
                    &mut parts.headers,
                    &mut parts.extensions,
                    policy,
                    None,
                );
            }
        }
        return Ok(Reply::from_parts(parts, body(Bytes::new())));
    }

    let inject_nonced_html =
        status.is_success() && !is_error && html_csp.is_some_and(|policy| policy.nonce);
    let rewrite_html_prefix = is_html && !prefix.is_empty();
    let rewrite_js_prefix = is_js && !prefix.is_empty();

    if !inject_nonced_html && !rewrite_html_prefix && !rewrite_js_prefix {
        if let Some(policy) = html_csp {
            if is_error && policy.nonce {
                attach_error_html_csp(&mut parts, policy)?;
            } else {
                crate::csp::attach_host_authored_csp(
                    &mut parts.headers,
                    &mut parts.extensions,
                    policy,
                    None,
                );
            }
        }
        return Ok(Reply::from_parts(
            parts,
            payload.map_err(io::Error::other).boxed_unsync(),
        ));
    }

    let encoding_headers: Vec<_> = parts.headers.get_all("content-encoding").iter().collect();
    let content_encoding = match encoding_headers.as_slice() {
        [] => None,
        [single] => single.to_str().ok().map(|v| v.trim().to_ascii_lowercase()),
        _ => Some("multiple".to_owned()),
    };
    let has_content_encoding = !encoding_headers.is_empty()
        && content_encoding.as_deref() != Some("")
        && content_encoding.as_deref() != Some("identity");
    if has_content_encoding && content_encoding.as_deref() != Some("gzip") {
        anyhow::bail!("unsupported content-encoding on rewritten frontend response");
    }

    let raw_bytes = transport::read(payload, TEXT_REWRITE_LIMIT).await?;
    let bytes = if content_encoding.as_deref() == Some("gzip") {
        use std::io::Read;
        let decoder = flate2::read::GzDecoder::new(raw_bytes.as_ref());
        let mut decoded = Vec::new();
        decoder
            .take((TEXT_REWRITE_LIMIT + 1) as u64)
            .read_to_end(&mut decoded)?;
        if decoded.len() > TEXT_REWRITE_LIMIT {
            anyhow::bail!("decompressed frontend response exceeds limit");
        }
        parts.headers.remove("content-encoding");
        parts.headers.remove("content-length");
        Bytes::from(decoded)
    } else {
        raw_bytes
    };

    let mut output = bytes;
    if rewrite_html_prefix
        && let Ok(text) = std::str::from_utf8(&output)
        && let Cow::Owned(rewritten) = rewrite_html_root_refs(text, prefix)
    {
        output = Bytes::from(rewritten);
        header(
            &mut parts.headers,
            "content-length",
            &output.len().to_string(),
        );
    } else if rewrite_js_prefix {
        header(&mut parts.headers, "cache-control", "no-store");
        if let Ok(text) = std::str::from_utf8(&output)
            && let Cow::Owned(rewritten) = rewrite_js_root_refs(text, prefix)
        {
            output = Bytes::from(rewritten);
            header(
                &mut parts.headers,
                "content-length",
                &output.len().to_string(),
            );
        }
    }

    if let Some(policy) = html_csp {
        if inject_nonced_html {
            let Ok(text) = std::str::from_utf8(&output) else {
                anyhow::bail!("non-UTF-8 HTML response when CSP nonce injection is enabled");
            };
            let nonce = crate::csp::generate_nonce()?;
            output = Bytes::from(crate::csp::inject_html_nonce(
                text,
                &nonce,
                policy.needs_style_nonce(),
                is_xhtml,
            ));
            parts.headers.remove("etag");
            parts.headers.remove("last-modified");
            header(&mut parts.headers, "cache-control", "no-store");
            header(
                &mut parts.headers,
                "content-length",
                &output.len().to_string(),
            );
            crate::csp::attach_host_authored_csp(
                &mut parts.headers,
                &mut parts.extensions,
                policy,
                Some(&nonce),
            );
        } else if is_error && policy.nonce {
            attach_error_html_csp(&mut parts, policy)?;
        } else {
            crate::csp::attach_host_authored_csp(
                &mut parts.headers,
                &mut parts.extensions,
                policy,
                None,
            );
        }
    }

    Ok(Reply::from_parts(parts, body(output)))
}

fn attach_error_html_csp(
    parts: &mut hyper::http::response::Parts,
    policy: &FrontendCspPolicy,
) -> Result<()> {
    parts.headers.remove("etag");
    parts.headers.remove("last-modified");
    header(&mut parts.headers, "cache-control", "no-store");
    let nonce = crate::csp::generate_nonce()?;
    crate::csp::attach_host_authored_csp(
        &mut parts.headers,
        &mut parts.extensions,
        policy,
        Some(&nonce),
    );
    Ok(())
}

fn is_valid_wildcard_host(pattern: &str) -> bool {
    if let Some(domain) = pattern.strip_prefix("*.") {
        return !domain.is_empty()
            && !domain.starts_with('.')
            && !domain.ends_with('.')
            && !domain.contains('*');
    }
    false
}

fn normalize_allowed_hosts(hosts: &[String]) -> Result<Vec<String>> {
    let mut out = Vec::new();
    for raw in hosts {
        let trimmed = raw.trim().to_ascii_lowercase();
        if trimmed.is_empty() {
            continue;
        }
        let host = split_host_port(&trimmed)
            .map(|(h, _)| h)
            .unwrap_or(trimmed.trim_matches(['[', ']']));
        if host.is_empty() {
            continue;
        }
        if host.contains('*') && !is_valid_wildcard_host(host) {
            anyhow::bail!("invalid allowed host wildcard {:?}: expected *.domain", raw);
        }
        if !out.iter().any(|existing| existing == host) {
            out.push(host.to_owned());
        }
    }
    Ok(out)
}

pub(crate) fn is_allowed_loopback_host(
    raw_host: &str,
    lease_port: u16,
    extra_allowed: &[String],
) -> bool {
    let raw_host = raw_host.trim();
    if raw_host.is_empty() {
        return false;
    }
    let (host, port_str) = match split_host_port(raw_host) {
        Some((h, p)) => (h, Some(p)),
        None => (raw_host.trim_matches(['[', ']']), None),
    };
    let host = host.trim().to_ascii_lowercase();
    if host.is_empty() {
        return false;
    }
    let is_loopback = matches!(host.as_str(), "localhost" | "127.0.0.1" | "::1");
    if is_loopback {
        if let Some(port) = port_str
            && !port.is_empty()
            && lease_port > 0
            && port != lease_port.to_string()
        {
            return false;
        }
        return true;
    }
    for allowed in extra_allowed {
        if allowed.contains('*') {
            if is_valid_wildcard_host(allowed) {
                let suffix = &allowed[1..]; // ".domain"
                if host.len() > suffix.len() && host.ends_with(suffix) {
                    return true;
                }
            }
            continue;
        }
        if host == *allowed {
            return true;
        }
    }
    false
}

pub(crate) fn is_allowed_ws_origin(
    request_host: &str,
    origin: Option<&str>,
    lease_port: u16,
    extra_allowed: &[String],
) -> bool {
    if !is_allowed_loopback_host(request_host, lease_port, extra_allowed) {
        return false;
    }
    let Some(origin) = origin.map(str::trim).filter(|s| !s.is_empty()) else {
        return true;
    };
    let Ok(parsed) = url::Url::parse(origin) else {
        return false;
    };
    if !matches!(parsed.scheme(), "http" | "https") {
        return false;
    }
    let Some(host) = parsed.host_str() else {
        return false;
    };
    let origin_host_port = match parsed.port() {
        Some(port) => format!("{host}:{port}"),
        None => host.to_owned(),
    };
    if !is_allowed_loopback_host(&origin_host_port, lease_port, extra_allowed) {
        return false;
    }
    origin_host_port.eq_ignore_ascii_case(request_host.trim())
}

fn split_host_port(raw: &str) -> Option<(&str, &str)> {
    if let Some(rest) = raw.strip_prefix('[') {
        let end = rest.find(']')?;
        let host = &rest[..end];
        let after = &rest[end + 1..];
        if let Some(port) = after.strip_prefix(':') {
            return Some((host, port));
        }
        return None;
    }
    let (host, port) = raw.rsplit_once(':')?;
    if host.contains(':') {
        return None;
    }
    Some((host, port))
}

fn extract_request_host<B>(request: &Request<B>) -> String {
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
        .map(|auth| auth.as_str().to_owned())
        .unwrap_or_default()
}

fn is_local_only_path(cleaned: &str) -> bool {
    for prefix in ["/runtime", "/__scenery"] {
        if cleaned == prefix || cleaned.starts_with(&format!("{prefix}/")) {
            return true;
        }
    }
    false
}

fn is_protected_frontend_path(value: &str) -> bool {
    let value = clean_local_path(value);
    for prefix in ["/runtime", "/__scenery", "/api"] {
        if value == prefix || value.starts_with(&format!("{prefix}/")) {
            return true;
        }
    }
    false
}

fn is_protected_frontend_route_path(cleaned_path: &str, route: &RouteEntry) -> bool {
    let prefix = route.path.trim_end_matches('/');
    let relative = if prefix.is_empty() || prefix == "/" {
        cleaned_path
    } else {
        cleaned_path.strip_prefix(prefix).unwrap_or(cleaned_path)
    };
    if is_protected_frontend_path(relative) {
        return true;
    }
    if route.path == "/" && !route.backend.is_empty() {
        let legacy_prefix = format!("/{}", route.backend.trim().to_ascii_lowercase());
        if let Some(stripped) = relative.strip_prefix(&legacy_prefix)
            && (stripped.is_empty() || stripped.starts_with('/'))
        {
            return is_protected_frontend_path(stripped);
        }
    }
    false
}

fn match_route<'a>(routes: &'a [RouteEntry], cleaned_path: &str) -> Option<&'a RouteEntry> {
    let mut best: Option<(&'a RouteEntry, isize)> = None;
    for route in routes {
        if route.name == "root" {
            if route.kind == "frontend" {
                if best.is_none() {
                    best = Some((route, 0));
                }
            } else if cleaned_path == "/" && best.is_none_or(|(_, len)| len < 1) {
                best = Some((route, 1));
            }
            continue;
        }
        let prefix = clean_local_path(&route.path);
        let trimmed = prefix.trim_end_matches('/');
        let matches = if trimmed.is_empty() {
            cleaned_path == "/"
        } else {
            cleaned_path == trimmed || cleaned_path.starts_with(&format!("{trimmed}/"))
        };
        if !matches {
            continue;
        }
        let score = trimmed.len() as isize;
        if best.is_none_or(|(_, len)| score > len) {
            best = Some((route, score));
        }
    }
    best.map(|(route, _)| route)
}

pub(crate) fn clean_local_path(raw: &str) -> String {
    if raw.is_empty() {
        return "/".to_owned();
    }
    let mut stack: Vec<&str> = Vec::new();
    for segment in raw.split('/') {
        match segment {
            "" | "." => {}
            ".." => {
                stack.pop();
            }
            other => stack.push(other),
        }
    }
    if stack.is_empty() {
        "/".to_owned()
    } else {
        format!("/{}", stack.join("/"))
    }
}

fn should_use_spa_fallback<B>(request: &Request<B>, cleaned_path: &str) -> bool {
    if request.method() != Method::GET && request.method() != Method::HEAD {
        return false;
    }
    if is_concrete_asset_path(cleaned_path) {
        return false;
    }
    request
        .headers()
        .get("accept")
        .and_then(|v| v.to_str().ok())
        .is_some_and(|v| v.to_ascii_lowercase().contains("text/html"))
}

fn is_concrete_asset_path(cleaned_path: &str) -> bool {
    if cleaned_path == "/" {
        return false;
    }
    for prefix in ["/assets/", "/static/", "/public/"] {
        if cleaned_path.starts_with(prefix) {
            return true;
        }
    }
    cleaned_path
        .rsplit('/')
        .next()
        .is_some_and(|base| base.contains('.'))
}

fn is_upgrade_request<B>(request: &Request<B>) -> bool {
    let has_ws_upgrade = request
        .headers()
        .get("upgrade")
        .and_then(|v| v.to_str().ok())
        .is_some_and(|v| v.eq_ignore_ascii_case("websocket"));
    if has_ws_upgrade {
        return true;
    }
    request
        .headers()
        .get_all("connection")
        .iter()
        .filter_map(|v| v.to_str().ok())
        .any(|v| v.to_ascii_lowercase().contains("upgrade"))
}

fn is_bodyless(request: &Request<Incoming>) -> bool {
    let has_te = request.headers().contains_key("transfer-encoding");
    if has_te {
        return false;
    }
    match request
        .headers()
        .get("content-length")
        .and_then(|v| v.to_str().ok())
        .and_then(|v| v.trim().parse::<u64>().ok())
    {
        Some(0) | None => hyper::body::Body::is_end_stream(request.body()),
        Some(_) => false,
    }
}

fn is_safe_method(method: &Method) -> bool {
    matches!(
        *method,
        Method::GET | Method::HEAD | Method::OPTIONS | Method::TRACE
    )
}

fn build_upstream_uri(upstream: &str, path: &str, query: Option<&str>) -> Option<Uri> {
    let path = if path.is_empty() { "/" } else { path };
    let pq = match query {
        Some(q) => format!("{path}?{q}"),
        None => path.to_owned(),
    };
    Uri::builder()
        .scheme("http")
        .authority(upstream)
        .path_and_query(pq)
        .build()
        .ok()
}

fn apply_forwarded_headers(
    headers: &mut HeaderMap,
    original_host: &str,
    peer: Option<IpAddr>,
    lease_port: u16,
    base_url: &str,
    prefix: &str,
    public_url: &str,
) {
    if !original_host.is_empty()
        && let Ok(val) = HeaderValue::from_str(original_host)
    {
        headers.insert(HeaderName::from_static("host"), val.clone());
        headers.insert(HeaderName::from_static("x-forwarded-host"), val);
    }
    headers.remove("x-scenery-client-ip");
    if let Some(ip) = peer {
        let ip_str = ip.to_string();
        header(headers, "x-scenery-client-ip", &ip_str);
        header(headers, "x-forwarded-for", &ip_str);
    }
    header(headers, "x-forwarded-proto", "http");
    if lease_port > 0 {
        header(headers, "x-forwarded-port", &lease_port.to_string());
    }
    if !prefix.is_empty() {
        header(headers, "x-forwarded-prefix", prefix);
        header(headers, "x-scenery-route-prefix", prefix);
    }
    if !base_url.is_empty() {
        header(headers, "x-scenery-base-url", base_url);
    }
    if !public_url.is_empty() {
        header(headers, "x-scenery-public-url", public_url);
    }
}

fn strip_hop_headers(headers: &mut HeaderMap) {
    let extra: Vec<HeaderName> = headers
        .get_all("connection")
        .iter()
        .filter_map(|v| v.to_str().ok())
        .flat_map(|v| v.split(','))
        .filter_map(|name| HeaderName::from_bytes(name.trim().as_bytes()).ok())
        .collect();
    for name in [
        "connection",
        "keep-alive",
        "proxy-authenticate",
        "proxy-authorization",
        "proxy-connection",
        "te",
        "trailer",
        "transfer-encoding",
        "upgrade",
    ] {
        headers.remove(name);
    }
    for name in extra {
        headers.remove(&name);
    }
}

pub(crate) fn rewrite_html_root_refs<'a>(input: &'a str, prefix: &str) -> Cow<'a, str> {
    let prefix = clean_local_path(prefix);
    let prefix = prefix.trim_end_matches('/');
    if prefix.is_empty() {
        return Cow::Borrowed(input);
    }
    let step1 = HTML_ROOT_REF_RE.replace_all(input, |caps: &Captures<'_>| {
        let attr = &caps[1];
        let ref_path = &caps[2];
        if has_prefix_or_scheme_relative(ref_path, prefix) {
            caps[0].to_owned()
        } else {
            format!("{attr}=\"{prefix}{ref_path}\"")
        }
    });
    match step1 {
        Cow::Borrowed(text) => rewrite_dev_root_refs(text, prefix, &HTML_DEV_ROOT_REF_RE, 1),
        Cow::Owned(text) => match rewrite_dev_root_refs(&text, prefix, &HTML_DEV_ROOT_REF_RE, 1) {
            Cow::Borrowed(_) => Cow::Owned(text),
            Cow::Owned(final_text) => Cow::Owned(final_text),
        },
    }
}

pub(crate) fn rewrite_js_root_refs<'a>(input: &'a str, prefix: &str) -> Cow<'a, str> {
    let prefix = clean_local_path(prefix);
    let prefix = prefix.trim_end_matches('/');
    if prefix.is_empty() {
        return Cow::Borrowed(input);
    }
    let step1 = rewrite_dev_root_refs(input, prefix, &JS_ROOT_IMPORT_RE, 2);
    match step1 {
        Cow::Borrowed(text) => rewrite_dev_root_refs(text, prefix, &JS_ROOT_ASSET_REF_RE, 2),
        Cow::Owned(text) => match rewrite_dev_root_refs(&text, prefix, &JS_ROOT_ASSET_REF_RE, 2) {
            Cow::Borrowed(_) => Cow::Owned(text),
            Cow::Owned(final_text) => Cow::Owned(final_text),
        },
    }
}

fn rewrite_dev_root_refs<'a>(
    input: &'a str,
    prefix: &str,
    re: &Regex,
    path_group: usize,
) -> Cow<'a, str> {
    re.replace_all(input, |caps: &Captures<'_>| {
        let whole = &caps[0];
        let Some(matched) = caps.get(path_group) else {
            return whole.to_owned();
        };
        let ref_path = matched.as_str();
        if has_prefix_or_scheme_relative(ref_path, prefix) {
            return whole.to_owned();
        }
        let whole_start = caps.get(0).expect("group 0").start();
        let rel_start = matched.start() - whole_start;
        let rel_end = matched.end() - whole_start;
        let mut out = String::with_capacity(whole.len() + prefix.len());
        out.push_str(&whole[..rel_start]);
        out.push_str(prefix);
        out.push_str(ref_path);
        out.push_str(&whole[rel_end..]);
        out
    })
}

fn has_prefix_or_scheme_relative(ref_path: &str, prefix: &str) -> bool {
    ref_path == prefix || ref_path.starts_with(&format!("{prefix}/")) || ref_path.starts_with("//")
}

fn escape_html(raw: &str) -> String {
    let mut out = String::with_capacity(raw.len());
    for ch in raw.chars() {
        match ch {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            '"' => out.push_str("&#34;"),
            '\'' => out.push_str("&#39;"),
            other => out.push(other),
        }
    }
    out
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

fn empty_body() -> crate::host::Body {
    Full::new(Bytes::new())
        .map_err(|never: std::convert::Infallible| match never {})
        .boxed_unsync()
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::net::SocketAddr;

    async fn spawn_test_backend<F, Fut>(handler: F) -> (SocketAddr, CancellationToken)
    where
        F: Fn(Request<Incoming>) -> Fut + Send + Sync + 'static,
        Fut: std::future::Future<Output = Reply> + Send + 'static,
    {
        let listener = TcpListener::bind("127.0.0.1:0").await.expect("bind");
        let addr = listener.local_addr().expect("addr");
        let stop = CancellationToken::new();
        let stop_task = stop.clone();
        let handler = Arc::new(handler);
        tokio::spawn(async move {
            loop {
                tokio::select! {
                    () = stop_task.cancelled() => break,
                    accepted = listener.accept() => {
                        let Ok((stream, _)) = accepted else { break };
                        let handler = handler.clone();
                        tokio::spawn(async move {
                            let service = hyper::service::service_fn(move |req| {
                                let handler = handler.clone();
                                async move { Ok::<_, std::convert::Infallible>(handler(req).await) }
                            });
                            let _ = hyper::server::conn::http1::Builder::new()
                                .serve_connection(TokioIo::new(stream), service)
                                .with_upgrades()
                                .await;
                        });
                    }
                }
            }
        });
        (addr, stop)
    }

    async fn spawn_router_server(host: Arc<Host>) -> (SocketAddr, CancellationToken) {
        let listener = TcpListener::bind("127.0.0.1:0").await.expect("bind router");
        let addr = listener.local_addr().expect("router addr");
        let stop = CancellationToken::new();
        let stop_task = stop.clone();
        tokio::spawn(async move {
            let _ = serve(listener, host, stop_task).await;
        });
        (addr, stop)
    }

    fn test_host_with_router(mut config: Config) -> Arc<Host> {
        let bundle: crate::plan::Bundle = serde_json::from_value(json!({
            "version": 1,
            "contract_revision": "rev-test",
            "programs": [],
            "reports": { "schema_revision": "sha256:fixture", "producer_version": "test" },
            "host": { "Name": "demo", "Workers": [] },
            "types": {},
            "host_config_keys": []
        }))
        .expect("bundle");
        let (tx, rx) = tokio::sync::watch::channel(Some(Arc::new(crate::supervisor::Generation {
            number: 1,
            identity: crate::process::BuildIdentity {
                contract_revision: "rev-test".into(),
                implementation_revision: "impl-test".into(),
                build_input_digest: "digest-test".into(),
                go_target: String::new(),
            },
            workers: BTreeMap::new(),
            retired: CancellationToken::new(),
        })));
        let _ = tx;
        config.fd = -1;
        let router = Arc::new(DevRouter::new(config).expect("dev router"));
        router.set_dial_retry(Duration::from_millis(80), Duration::from_millis(20));
        let host = Host::new(
            bundle,
            json!({}),
            crate::otlp::Export::local(Default::default()).expect("export"),
            "Bearer test-token".into(),
            crate::host::Mode::Test,
            (
                CancellationToken::new(),
                crate::assistant::Gateway::new(None, None, &[]).expect("gateway"),
            ),
            rx,
        )
        .expect("host")
        .with_dev_router(router);
        Arc::new(host)
    }

    #[test]
    fn loopback_host_and_origin_validation_blocks_dns_rebinding() {
        let extra = normalize_allowed_hosts(&["dev.my-tailnet.ts.net".into(), "*.ts.net".into()])
            .expect("allowed hosts");
        assert!(is_allowed_loopback_host("localhost:4920", 4920, &[]));
        assert!(is_allowed_loopback_host("127.0.0.1:4920", 4920, &[]));
        assert!(is_allowed_loopback_host("[::1]:4920", 4920, &[]));
        assert!(!is_allowed_loopback_host("localhost:9999", 4920, &[]));
        assert!(!is_allowed_loopback_host("evil.example:4920", 4920, &[]));
        assert!(!is_allowed_loopback_host("", 4920, &[]));
        assert!(is_allowed_loopback_host(
            "dev.my-tailnet.ts.net:4920",
            4920,
            &extra
        ));
        assert!(is_allowed_loopback_host("box.tail123.ts.net", 4920, &extra));
        assert!(!is_allowed_loopback_host("ts.net", 4920, &extra));

        // Origin checks: matching loopback allowed, attacker origin rejected even when matching Host.
        assert!(is_allowed_ws_origin(
            "localhost:4920",
            Some("http://localhost:4920"),
            4920,
            &[]
        ));
        assert!(is_allowed_ws_origin("localhost:4920", None, 4920, &[]));
        assert!(!is_allowed_ws_origin(
            "evil.example:4920",
            Some("http://evil.example:4920"),
            4920,
            &[]
        ));
        assert!(!is_allowed_ws_origin(
            "localhost:4920",
            Some("http://127.0.0.1:4920"),
            4920,
            &[]
        ));
    }

    #[test]
    fn prefix_rewriting_handles_html_and_js_assets() {
        let html = r#"<script type="module" src="/@vite/client"></script><link href="/blog/app.css"><script>import "/src/main.ts"</script>"#;
        let got_html = rewrite_html_root_refs(html, "/blog");
        assert!(got_html.contains(r#"src="/blog/@vite/client""#));
        assert!(got_html.contains(r#"href="/blog/app.css""#));
        assert!(got_html.contains(r#""/blog/src/main.ts""#));

        let js =
            r#"import "/@vite/client"; const img = "/logo.png"; const kept = "/blog/keep.svg";"#;
        let got_js = rewrite_js_root_refs(js, "/blog");
        assert!(got_js.contains(r#"import "/blog/@vite/client""#));
        assert!(got_js.contains(r#""/blog/logo.png""#));
        assert!(got_js.contains(r#""/blog/keep.svg""#));
    }

    #[tokio::test]
    async fn host_validation_redirect_and_runtime_endpoints() {
        let (dash_addr, dash_stop) = spawn_test_backend(|req| async move {
            let path = req
                .uri()
                .path_and_query()
                .map(|v| v.as_str().to_owned())
                .unwrap_or_default();
            text_reply(StatusCode::OK, &format!("dash:{path}"))
        })
        .await;

        let host = test_host_with_router(Config {
            fd: -1,
            lease_port: 0,
            base_url: "http://localhost:4920".into(),
            session_id: "sess-1".into(),
            app: "demo".into(),
            app_root: "/tmp/demo".into(),
            worktree: "main".into(),
            redirect_url: "https://local.clean.tech".into(),
            allowed_hosts: vec![],
            dashboard_addr: dash_addr.to_string(),
            spec_revision: "2026-01-01".into(),
            producer: json!({"name": "scenery"}),
            frontend_csp: None,
            routes: vec![
                RouteEntry {
                    name: "root".into(),
                    kind: "scenery-index".into(),
                    path: "/".into(),
                    strip_prefix: String::new(),
                    url: "http://localhost:4920/".into(),
                    backend: String::new(),
                    upstream: String::new(),
                },
                RouteEntry {
                    name: "api".into(),
                    kind: "api".into(),
                    path: "/api/".into(),
                    strip_prefix: "/api".into(),
                    url: "http://localhost:4920/api/".into(),
                    backend: "api".into(),
                    upstream: String::new(),
                },
            ],
            ..Config::default()
        });
        let (addr, router_stop) = spawn_router_server(host).await;
        let client = reqwest::Client::builder()
            .redirect(reqwest::redirect::Policy::none())
            .build()
            .expect("client");

        // DNS rebinding Host rejected with 403.
        let evil = client
            .get(format!("http://{addr}/runtime/health"))
            .header("host", "evil.example:4920")
            .send()
            .await
            .expect("evil request");
        assert_eq!(evil.status(), StatusCode::FORBIDDEN);

        // Local-only /runtime/health bypasses redirect.
        let health = client
            .get(format!("http://{addr}/runtime/health"))
            .send()
            .await
            .expect("health");
        assert_eq!(health.status(), StatusCode::OK);
        let body: Value = health.json().await.expect("health json");
        assert_eq!(body["kind"], "scenery.local.health");
        assert_eq!(body["session_id"], "sess-1");

        // /runtime/storage bypasses redirect and rewrites path to /__scenery/storage.
        let storage = client
            .get(format!("http://{addr}/runtime/storage?key=a.txt"))
            .send()
            .await
            .expect("storage");
        assert_eq!(storage.status(), StatusCode::OK);
        assert_eq!(
            storage.text().await.expect("text"),
            "dash:/__scenery/storage?key=a.txt"
        );

        // Ordinary route redirects to redirect_url.
        let redir = client
            .get(format!("http://{addr}/api/ping?x=1"))
            .send()
            .await
            .expect("redir");
        assert_eq!(redir.status(), StatusCode::TEMPORARY_REDIRECT);
        assert_eq!(
            redir
                .headers()
                .get("location")
                .and_then(|v| v.to_str().ok()),
            Some("https://local.clean.tech/api/ping?x=1")
        );

        router_stop.cancel();
        dash_stop.cancel();
    }

    #[tokio::test]
    async fn dashboard_update_and_terse_502_on_dead_backend() {
        let (dash_a, stop_a) = spawn_test_backend(|req| async move {
            let pq = req
                .uri()
                .path_and_query()
                .map(|v| v.as_str().to_owned())
                .unwrap_or_default();
            text_reply(StatusCode::OK, &format!("dash-a:{pq}"))
        })
        .await;
        let (dash_b, stop_b) = spawn_test_backend(|req| async move {
            let pq = req
                .uri()
                .path_and_query()
                .map(|v| v.as_str().to_owned())
                .unwrap_or_default();
            text_reply(StatusCode::OK, &format!("dash-b:{pq}"))
        })
        .await;

        let host = test_host_with_router(Config {
            fd: -1,
            lease_port: 0,
            base_url: "http://localhost:4920".into(),
            session_id: "sess-1".into(),
            app: "demo".into(),
            app_root: "/tmp/demo".into(),
            worktree: "main".into(),
            redirect_url: String::new(),
            allowed_hosts: vec![],
            dashboard_addr: dash_a.to_string(),
            spec_revision: "2026-01-01".into(),
            producer: json!({}),
            frontend_csp: None,
            routes: vec![],
            ..Config::default()
        });
        let (addr, router_stop) = spawn_router_server(host.clone()).await;
        let client = reqwest::Client::new();

        let resp_a = client
            .get(format!("http://{addr}/runtime/storage?key=a.txt"))
            .send()
            .await
            .expect("req a");
        assert_eq!(resp_a.status(), StatusCode::OK);
        assert_eq!(
            resp_a.text().await.expect("body a"),
            "dash-a:/__scenery/storage?key=a.txt"
        );

        // Live dashboard address update switches immediately to dash-b.
        host.dev_router
            .as_ref()
            .expect("dev router")
            .update(Update {
                dashboard_addr: Some(dash_b.to_string()),
                ..Default::default()
            })
            .expect("update");
        let resp_b = client
            .get(format!("http://{addr}/runtime/storage?key=a.txt"))
            .send()
            .await
            .expect("req b");
        assert_eq!(resp_b.status(), StatusCode::OK);
        assert_eq!(
            resp_b.text().await.expect("body b"),
            "dash-b:/__scenery/storage?key=a.txt"
        );

        // Stop dash-b and verify terse scenery 502.
        stop_b.cancel();
        let dead_addr = {
            let l = std::net::TcpListener::bind("127.0.0.1:0").expect("ephemeral");
            l.local_addr().expect("dead addr")
        };
        host.dev_router
            .as_ref()
            .expect("dev router")
            .update(Update {
                dashboard_addr: Some(dead_addr.to_string()),
                ..Default::default()
            })
            .expect("update dead");
        let resp_dead = client
            .get(format!("http://{addr}/runtime/storage?key=a.txt"))
            .send()
            .await
            .expect("req dead");
        assert_eq!(resp_dead.status(), StatusCode::BAD_GATEWAY);
        let body_dead = resp_dead.text().await.expect("dead body");
        assert!(body_dead.contains("scenery: dashboard backend"));

        router_stop.cancel();
        stop_a.cancel();
    }

    #[tokio::test]
    async fn named_frontend_applies_dev_csp_nonce_prefix_rewrite_and_error_html_safety() {
        let (vite_addr, vite_stop) = spawn_test_backend(|req| async move {
            assert!(req.headers().get("if-none-match").is_none());
            assert!(req.headers().get("if-modified-since").is_none());
            assert!(req.headers().get("range").is_none());
            assert!(req.headers().get("accept-encoding").is_none());
            match req.uri().path() {
                "/admin/" => {
                    let mut reply = empty(StatusCode::OK);
                    header(reply.headers_mut(), "content-type", "text/html; charset=utf-8");
                    header(
                        reply.headers_mut(),
                        "content-security-policy",
                        "default-src 'unsafe-inline'",
                    );
                    header(reply.headers_mut(), "etag", "\"admin-etag\"");
                    header(
                        reply.headers_mut(),
                        "last-modified",
                        "Mon, 01 Jan 2024 00:00:00 GMT",
                    );
                    *reply.body_mut() = body(
                        r#"<!doctype html><html><head><script type="module" src="/@vite/client"></script><script nonce="stale">boot()</script></head><body>admin</body></html>"#,
                    );
                    reply
                }
                "/admin/error" => {
                    let mut reply = empty(StatusCode::INTERNAL_SERVER_ERROR);
                    header(reply.headers_mut(), "content-type", "text/html; charset=utf-8");
                    *reply.body_mut() =
                        body(r#"<!doctype html><html><body><script>alert(1)</script></body></html>"#);
                    reply
                }
                "/admin/src/main.tsx" => {
                    let mut reply = empty(StatusCode::OK);
                    header(reply.headers_mut(), "content-type", "application/javascript");
                    *reply.body_mut() = body(r#"import "/@vite/client";"#);
                    reply
                }
                _ => empty(StatusCode::NOT_FOUND),
            }
        })
        .await;

        let csp: FrontendCsp = serde_json::from_value(json!({
            "prod": {
                "directives": {
                    "default-src": ["'self'"],
                    "script-src": ["'self'"]
                },
                "nonce": true
            },
            "dev": {
                "directives": {
                    "default-src": ["'self'"],
                    "script-src": ["'self'", "'unsafe-eval'"],
                    "connect-src": ["'self'", "ws:", "wss:"]
                },
                "nonce": true
            }
        }))
        .expect("csp");

        let host = test_host_with_router(Config {
            fd: -1,
            lease_port: 0,
            base_url: "http://localhost:4920".into(),
            session_id: "wt-named-frontend".into(),
            app: "demo".into(),
            app_root: "/tmp/demo".into(),
            worktree: "main".into(),
            redirect_url: String::new(),
            allowed_hosts: vec![],
            dashboard_addr: String::new(),
            spec_revision: "2026-01-01".into(),
            producer: json!({}),
            frontend_csp: Some(csp),
            routes: vec![
                RouteEntry {
                    name: "root".into(),
                    kind: "scenery-index".into(),
                    path: "/".into(),
                    strip_prefix: String::new(),
                    url: "http://localhost:4920/".into(),
                    backend: String::new(),
                    upstream: String::new(),
                },
                RouteEntry {
                    name: "api".into(),
                    kind: "api".into(),
                    path: "/api/".into(),
                    strip_prefix: "/api".into(),
                    url: "http://localhost:4920/api/".into(),
                    backend: "api".into(),
                    upstream: String::new(),
                },
                RouteEntry {
                    name: "admin".into(),
                    kind: "frontend".into(),
                    path: "/admin/".into(),
                    strip_prefix: "/admin".into(),
                    url: "http://localhost:4920/admin/".into(),
                    backend: "admin".into(),
                    upstream: vite_addr.to_string(),
                },
            ],
            ..Config::default()
        });
        let (addr, router_stop) = spawn_router_server(host).await;
        let client = reqwest::Client::new();

        let extract_nonce = |csp_header: &str| -> String {
            csp_header
                .split([' ', ';'])
                .find_map(|tok| tok.strip_prefix("'nonce-")?.strip_suffix('\''))
                .expect("nonce in CSP")
                .to_owned()
        };

        let resp1 = client
            .get(format!("http://{addr}/admin/"))
            .header("if-none-match", "\"admin-etag\"")
            .header("if-modified-since", "Mon, 01 Jan 2024 00:00:00 GMT")
            .header("range", "bytes=0-10")
            .header("accept-encoding", "br, gzip")
            .send()
            .await
            .expect("req1");
        assert_eq!(resp1.status(), StatusCode::OK);
        assert_eq!(
            resp1
                .headers()
                .get("cache-control")
                .and_then(|v| v.to_str().ok()),
            Some("no-store")
        );
        assert!(resp1.headers().get("etag").is_none());
        assert!(resp1.headers().get("last-modified").is_none());
        let csp1 = resp1
            .headers()
            .get("content-security-policy")
            .and_then(|v| v.to_str().ok())
            .expect("csp1")
            .to_owned();
        assert!(csp1.contains("connect-src 'self' ws: wss:"));
        assert!(csp1.contains("'unsafe-eval'"));
        assert!(!csp1.contains("'unsafe-inline'"));
        let nonce1 = extract_nonce(&csp1);
        let body1 = resp1.text().await.expect("body1");
        assert!(body1.contains(&format!(
            r#"<script nonce="{nonce1}" type="module" src="/admin/@vite/client"></script>"#
        )));
        assert!(body1.contains(&format!(r#"<script nonce="{nonce1}">boot()</script>"#)));
        assert!(!body1.contains("stale"));

        // Fresh nonce on second request.
        let resp2 = client
            .get(format!("http://{addr}/admin/"))
            .send()
            .await
            .expect("req2");
        let csp2 = resp2
            .headers()
            .get("content-security-policy")
            .and_then(|v| v.to_str().ok())
            .expect("csp2")
            .to_owned();
        assert_ne!(nonce1, extract_nonce(&csp2));

        // Error HTML receives strict CSP with unused nonce without injecting into body.
        let err_resp = client
            .get(format!("http://{addr}/admin/error"))
            .send()
            .await
            .expect("err_resp");
        assert_eq!(err_resp.status(), StatusCode::INTERNAL_SERVER_ERROR);
        let err_csp = err_resp
            .headers()
            .get("content-security-policy")
            .and_then(|v| v.to_str().ok())
            .expect("err_csp")
            .to_owned();
        let err_nonce = extract_nonce(&err_csp);
        let err_body = err_resp.text().await.expect("err_body");
        assert!(!err_body.contains(&err_nonce));
        assert!(err_body.contains("<script>alert(1)</script>"));

        // JS module imports rewritten with /admin prefix.
        let js_resp = client
            .get(format!("http://{addr}/admin/src/main.tsx"))
            .send()
            .await
            .expect("js_resp");
        assert_eq!(js_resp.status(), StatusCode::OK);
        assert_eq!(
            js_resp
                .headers()
                .get("cache-control")
                .and_then(|v| v.to_str().ok()),
            Some("no-store")
        );
        assert_eq!(
            js_resp.text().await.expect("js_body"),
            r#"import "/admin/@vite/client";"#
        );

        // Protected prefixes under frontend return 404.
        let protected = client
            .get(format!("http://{addr}/admin/__scenery/secret"))
            .send()
            .await
            .expect("protected");
        assert_eq!(protected.status(), StatusCode::NOT_FOUND);

        // In-process /api/healthz reaches gateway::public directly.
        let api_health = client
            .get(format!("http://{addr}/api/healthz"))
            .send()
            .await
            .expect("api healthz");
        assert_eq!(api_health.status(), StatusCode::OK);

        router_stop.cancel();
        vite_stop.cancel();
    }

    #[tokio::test]
    async fn runtime_websocket_upgrade_preserves_host_and_tunnels_frames() {
        use tokio::io::{AsyncReadExt, AsyncWriteExt};

        let (dash_addr, dash_stop) = spawn_test_backend(|mut req| async move {
            assert_eq!(req.uri().path(), "/__scenery");
            let host_header = req
                .headers()
                .get("host")
                .and_then(|v| v.to_str().ok())
                .unwrap_or("")
                .to_owned();
            let upgrade = hyper::upgrade::on(&mut req);
            tokio::spawn(async move {
                if let Ok(upgraded) = upgrade.await {
                    let mut io = TokioIo::new(upgraded);
                    let mut buf = [0u8; 64];
                    if let Ok(n) = io.read(&mut buf).await {
                        let _ = io.write_all(&buf[..n]).await;
                    }
                }
            });
            let mut reply = empty(StatusCode::SWITCHING_PROTOCOLS);
            header(reply.headers_mut(), "connection", "Upgrade");
            header(reply.headers_mut(), "upgrade", "websocket");
            header(reply.headers_mut(), "x-seen-host", &host_header);
            reply
        })
        .await;

        let host = test_host_with_router(Config {
            fd: -1,
            lease_port: 0,
            base_url: "http://localhost:4920".into(),
            session_id: "sess-ws".into(),
            app: "demo".into(),
            app_root: "/tmp/demo".into(),
            worktree: "main".into(),
            redirect_url: String::new(),
            allowed_hosts: vec![],
            dashboard_addr: dash_addr.to_string(),
            spec_revision: "2026-01-01".into(),
            producer: json!({}),
            frontend_csp: None,
            routes: vec![],
            ..Config::default()
        });
        let (addr, router_stop) = spawn_router_server(host).await;

        let mut stream = tokio::net::TcpStream::connect(addr).await.expect("connect");
        let req_bytes = format!(
            "GET /runtime HTTP/1.1\r\nHost: localhost:{}\r\nOrigin: http://localhost:{}\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n",
            addr.port(),
            addr.port(),
        );
        stream
            .write_all(req_bytes.as_bytes())
            .await
            .expect("write req");
        let mut resp = vec![0u8; 512];
        let n = stream.read(&mut resp).await.expect("read upgrade");
        let resp_str = String::from_utf8_lossy(&resp[..n]);
        assert!(
            resp_str.contains("101 Switching Protocols"),
            "got: {resp_str}"
        );
        assert!(
            resp_str.contains(&format!("x-seen-host: localhost:{}", addr.port())),
            "host header not preserved: {resp_str}"
        );

        stream
            .write_all(b"ping-over-tunnel")
            .await
            .expect("write tunnel");
        let mut echoed = [0u8; 16];
        stream.read_exact(&mut echoed).await.expect("read tunnel");
        assert_eq!(&echoed, b"ping-over-tunnel");

        router_stop.cancel();
        dash_stop.cancel();
    }

    #[tokio::test]
    async fn root_frontend_spa_fallback_and_live_upstream_swap() {
        let (vite_a, stop_a) = spawn_test_backend(|req| async move {
            match req.uri().path() {
                "/" => {
                    let mut reply = empty(StatusCode::OK);
                    header(
                        reply.headers_mut(),
                        "content-type",
                        "text/html; charset=utf-8",
                    );
                    *reply.body_mut() = body("<html>vite-a-index</html>");
                    reply
                }
                _ => empty(StatusCode::NOT_FOUND),
            }
        })
        .await;
        let (vite_b, stop_b) = spawn_test_backend(|req| async move {
            match req.uri().path() {
                "/" => {
                    let mut reply = empty(StatusCode::OK);
                    header(
                        reply.headers_mut(),
                        "content-type",
                        "text/html; charset=utf-8",
                    );
                    *reply.body_mut() = body("<html>vite-b-index</html>");
                    reply
                }
                _ => empty(StatusCode::NOT_FOUND),
            }
        })
        .await;

        let host = test_host_with_router(Config {
            fd: -1,
            lease_port: 0,
            base_url: "http://localhost:4920".into(),
            session_id: "sess-spa".into(),
            app: "demo".into(),
            app_root: "/tmp/demo".into(),
            worktree: "main".into(),
            redirect_url: String::new(),
            allowed_hosts: vec![],
            dashboard_addr: String::new(),
            spec_revision: "2026-01-01".into(),
            producer: json!({}),
            frontend_csp: None,
            routes: vec![RouteEntry {
                name: "root".into(),
                kind: "frontend".into(),
                path: "/".into(),
                strip_prefix: String::new(),
                url: "http://localhost:4920/".into(),
                backend: "web".into(),
                upstream: vite_a.to_string(),
            }],
            ..Config::default()
        });
        let (addr, router_stop) = spawn_router_server(host.clone()).await;
        let client = reqwest::Client::new();

        // SPA route accepting text/html falls back to "/".
        let spa = client
            .get(format!("http://{addr}/projects/123"))
            .header("accept", "text/html")
            .send()
            .await
            .expect("spa");
        assert_eq!(spa.status(), StatusCode::OK);
        assert_eq!(
            spa.text().await.expect("spa body"),
            "<html>vite-a-index</html>"
        );

        // Missing concrete asset does NOT fall back to index.html.
        let asset = client
            .get(format!("http://{addr}/assets/missing.js"))
            .header("accept", "text/html")
            .send()
            .await
            .expect("asset");
        assert_eq!(asset.status(), StatusCode::NOT_FOUND);

        // Live upstream swap switches to vite-b without restarting kernel.
        host.dev_router
            .as_ref()
            .expect("router")
            .update(Update {
                routes: Some(vec![RouteEntry {
                    name: "root".into(),
                    kind: "frontend".into(),
                    path: "/".into(),
                    strip_prefix: String::new(),
                    url: "http://localhost:4920/".into(),
                    backend: "web".into(),
                    upstream: vite_b.to_string(),
                }]),
                ..Default::default()
            })
            .expect("swap");
        let after = client
            .get(format!("http://{addr}/"))
            .header("accept", "text/html")
            .send()
            .await
            .expect("after swap");
        assert_eq!(after.status(), StatusCode::OK);
        assert_eq!(
            after.text().await.expect("after body"),
            "<html>vite-b-index</html>"
        );

        router_stop.cancel();
        stop_a.cancel();
        stop_b.cancel();
    }

    #[test]
    fn invalid_wildcard_hosts_are_rejected_and_never_match() {
        for bad in [
            "*",
            "*.",
            "*..example.com",
            "*example.com",
            "a.*.example.com",
        ] {
            assert!(
                !is_allowed_loopback_host("evil.example", 4920, &[bad.to_owned()]),
                "wildcard {bad:?} must never match arbitrary host"
            );
            let mut cfg = Config::default();
            cfg.allowed_hosts = vec![bad.to_owned()];
            assert!(
                DevRouter::new(cfg).is_err(),
                "DevRouter::new must reject invalid wildcard {bad:?}"
            );
        }
        assert!(is_allowed_loopback_host(
            "app.dev.example",
            4920,
            &["*.dev.example".to_owned()]
        ));
        assert!(!is_allowed_loopback_host(
            "dev.example",
            4920,
            &["*.dev.example".to_owned()]
        ));
    }
}
