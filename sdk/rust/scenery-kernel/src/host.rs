use std::collections::{BTreeSet, HashMap};
use std::convert::Infallible;
use std::fmt::Display;
use std::sync::{Arc, Mutex};
use std::time::Duration;

use anyhow::Result;
use bytes::Bytes;
use http_body_util::{BodyExt, Full, combinators::UnsyncBoxBody};
use hyper::body::Incoming;
use hyper::header::{HeaderName, HeaderValue};
use hyper::{HeaderMap, Method, Request, Response, StatusCode};
use scenery_wire::{
    BindingCall, CancelCause, Delivery, Invocation, InvocationContext, MAX_METADATA, SCOPE_HEADER,
};
use serde_json::{Value, json, value::RawValue};
use subtle::ConstantTimeEq;
use time::OffsetDateTime;
use time::format_description::well_known::Rfc3339;
use tokio::sync::watch;
use tokio::time::Instant;
use tokio_util::sync::CancellationToken;

use crate::abi::{self, Outcome};
use crate::auth::{Authentication, Claims};
use crate::durable::Engine;
use crate::plan::{Binding, Bundle, Policy, Service, project_snapshot};
use crate::process::random_hex;
use crate::supervisor::{Generation, WorkerAcquire, WorkerSlot};
use crate::transport::read;
use crate::{gateway, policy, telemetry, values};

pub(crate) type Body = UnsyncBoxBody<Bytes, std::io::Error>;
pub(crate) type Reply = Response<Body>;
type Scopes = Arc<Mutex<HashMap<String, Arc<Scope>>>>;

pub(crate) fn body(value: impl Into<Bytes>) -> Body {
    Full::new(value.into())
        .map_err(|never: Infallible| match never {})
        .boxed_unsync()
}

pub(crate) fn empty(status: StatusCode) -> Reply {
    let mut reply = Response::new(body(Bytes::new()));
    *reply.status_mut() = status;
    reply
}

pub(crate) fn json_reply(status: StatusCode, value: &Value) -> Reply {
    let mut reply = empty(status);
    header(reply.headers_mut(), "content-type", "application/json");
    *reply.body_mut() = body(values::encode(value));
    reply
}

pub(crate) fn header(headers: &mut HeaderMap, name: &'static str, value: &str) {
    if let Ok(value) = HeaderValue::from_str(value) {
        headers.insert(HeaderName::from_static(name), value);
    }
}

pub(crate) fn append_header(headers: &mut HeaderMap, name: &'static str, value: &str) {
    if let Ok(value) = HeaderValue::from_str(value) {
        headers.append(HeaderName::from_static(name), value);
    }
}

pub(crate) struct Fault {
    pub status: StatusCode,
    pub code: &'static str,
    message: &'static str,
    details: Value,
    pub retry_after: Option<u64>,
    pub cause: Option<String>,
    pub replay: Option<Box<crate::replay::ReplayInvocation>>,
}

impl Fault {
    pub(crate) fn new(status: u16, code: &'static str, message: &'static str) -> Self {
        Self {
            status: StatusCode::from_u16(status).expect("valid HTTP status"),
            code,
            message,
            details: Value::Null,
            retry_after: None,
            cause: None,
            replay: None,
        }
    }

    pub(crate) fn with_details(mut self, details: Value) -> Self {
        self.details = details;
        self
    }

    pub(crate) fn rate_limited(retry_after: u64) -> Self {
        let mut fault = Self::new(429, "admission.rate_limited", "rate limit exceeded");
        fault.retry_after = Some(retry_after.max(1));
        fault
    }

    pub(crate) fn service_unavailable(retry_after: u64) -> Self {
        let mut fault = Self::new(
            503,
            "service_unavailable",
            "rate limit backend is temporarily unavailable",
        );
        fault.retry_after = Some(retry_after.max(1));
        fault
    }

    pub(crate) fn invalid() -> Self {
        Self::new(
            400,
            "transport.invalid_request",
            "request does not match the declared input",
        )
    }

    pub(crate) fn forbidden() -> Self {
        Self::new(
            403,
            "permission_denied",
            "authorization policy denied invocation",
        )
    }

    pub(crate) fn internal(error: impl Display) -> Self {
        let mut fault = Self::new(500, "system.internal", "contract implementation failure");
        fault.cause = Some(error.to_string());
        fault
    }

    pub(crate) fn unavailable(delivery: Delivery) -> Self {
        let mut fault = Self::new(503, "unavailable", "service is unavailable");
        fault.details = json!({"delivery": delivery});
        fault
    }

    pub(crate) fn deadline() -> Self {
        Self::new(504, "deadline_exceeded", "invocation deadline exceeded")
    }

    /// The outcome a binding with `delivery = "wait"` declares for an
    /// execution that did not finish within the invocation deadline.
    pub(crate) fn wait_timeout() -> Self {
        Self::new(
            504,
            "dispatch.wait_timeout",
            "timed out waiting for execution",
        )
    }

    pub(crate) fn envelope(&self) -> Value {
        let mut value = json!({"code": self.code, "message": self.message});
        if !self.details.is_null() {
            value["meta"] = self.details.clone();
        }
        value
    }

    /// The status and problem a binding answers this fault with. A binding
    /// declares a failed authentication or authorization as an admission
    /// outcome: its status mapping and the clients generated from it know
    /// that name, not the code the host uses inside.
    pub(crate) fn problem(&self, policy: Option<&Policy>) -> (StatusCode, Value) {
        let code = match (policy, self.code) {
            (Some(_), "unauthenticated") => "admission.unauthenticated",
            (Some(_), "permission_denied") => "admission.forbidden",
            (_, code) => code,
        };
        let status = policy
            .and_then(|policy| policy.transport_statuses.get(code))
            .and_then(|status| StatusCode::from_u16(*status).ok())
            .unwrap_or(self.status);
        let mut problem = self.envelope();
        problem["code"] = json!(code);
        (status, problem)
    }

    pub(crate) fn reply(self, host: &Host, policy: Option<&Policy>) -> Reply {
        let (status, problem) = self.problem(policy);
        let mut reply = json_reply(status, &problem);
        header(
            reply.headers_mut(),
            "content-type",
            "application/problem+json",
        );
        if let Some(seconds) = self.retry_after {
            header(reply.headers_mut(), "retry-after", &seconds.to_string());
        }
        if let Some(cause) = self.cause
            && let Some(token) = host
                .telemetry
                .failure_with_context(&cause, self.replay.as_deref())
        {
            header(reply.headers_mut(), "x-report-token", &token);
        }
        reply
    }
}

/// Trusted invocation origin tracked by the Host across ingress, internal
/// binding calls, schedules, MCP tools, and durable enqueue/dispatch boundaries.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub(crate) enum CallOrigin {
    /// Internal/background service invocation without an exposed public ingress.
    #[default]
    InternalService,
    /// Exposed public HTTP route (authenticated or anonymous).
    PublicHttp,
    /// MCP tool call dispatched through an assistant run.
    Mcp,
    /// Runtime scheduler workload.
    Scheduler,
}

impl CallOrigin {
    pub(crate) fn as_str(self) -> &'static str {
        match self {
            Self::InternalService => "internal_service",
            Self::PublicHttp => "public_http",
            Self::Mcp => "mcp",
            Self::Scheduler => "scheduler",
        }
    }

    pub(crate) fn parse(raw: &str) -> Option<Self> {
        match raw {
            "internal_service" => Some(Self::InternalService),
            "public_http" => Some(Self::PublicHttp),
            "mcp" => Some(Self::Mcp),
            "scheduler" => Some(Self::Scheduler),
            _ => None,
        }
    }

    /// Returns true only for non-public internal service or scheduler workloads.
    pub(crate) fn is_trusted_internal(self) -> bool {
        matches!(self, Self::InternalService | Self::Scheduler)
    }
}

#[derive(Clone)]
pub(crate) struct Call {
    pub generation: Arc<Generation>,
    pub origin: CallOrigin,
    pub principal: Option<Claims>,
    pub workload: Option<Value>,
    pub schedule_target: Option<String>,
    pub invocation_id: String,
    pub trace_id: String,
    pub span_id: String,
    pub parent_span_id: String,
    pub execution_id: Option<String>,
    pub caller: String,
    pub cron_idempotency_key: Option<String>,
    pub test_branch_db_url: Option<String>,
    pub event_depth: u32,
    pub stack: Vec<String>,
    pub cancel: CancellationToken,
    pub cancel_cause: Arc<std::sync::OnceLock<CancelCause>>,
    pub deadline: Instant,
    pub started: OffsetDateTime,
    pub method: String,
    pub path: String,
    /// The HTTP request a worker observes: the invocation metadata members
    /// `method`, `path`, `path_params` and `headers`. Calls made on behalf of
    /// the request inherit it; durable and scheduled work has none.
    pub request: Option<Arc<Value>>,
    pub raw_uri: Option<String>,
    pub raw_body: Option<String>,
    pub has_http_body: bool,
    pub transcript: Arc<Mutex<crate::replay::CapabilityTranscript>>,
}

impl Call {
    pub(crate) fn new(
        generation: Arc<Generation>,
        headers: &HeaderMap,
        method: &str,
        path: &str,
        timeout: Duration,
    ) -> Result<Self> {
        let parent = headers
            .get("traceparent")
            .and_then(|v| v.to_str().ok())
            .and_then(trace_parent);
        let (trace_id, parent_span_id) = match parent {
            Some((trace, span)) => (trace.into(), span.into()),
            None => (random_hex::<16>()?, String::new()),
        };
        Ok(Self {
            // A call ends with its caller, its deadline or the worker that
            // serves it, not with the generation it started in.
            cancel: CancellationToken::new(),
            cancel_cause: Arc::new(std::sync::OnceLock::new()),
            generation,
            origin: CallOrigin::InternalService,
            principal: None,
            workload: None,
            schedule_target: None,
            invocation_id: random_hex::<16>()?,
            trace_id,
            span_id: random_hex::<8>()?,
            parent_span_id,
            execution_id: None,
            caller: String::new(),
            cron_idempotency_key: None,
            test_branch_db_url: None,
            event_depth: 0,
            stack: Vec::new(),
            deadline: Instant::now() + timeout,
            started: OffsetDateTime::now_utc(),
            method: method.into(),
            path: path.into(),
            request: None,
            raw_uri: None,
            raw_body: None,
            has_http_body: false,
            transcript: Arc::new(Mutex::new(crate::replay::CapabilityTranscript::default())),
        })
    }

    pub(crate) fn cancel_with(&self, cause: CancelCause) {
        let _ = self.cancel_cause.set(cause);
        self.cancel.cancel();
    }

    pub(crate) fn resolved_cancel_cause(&self) -> CancelCause {
        if let Some(&cause) = self.cancel_cause.get() {
            return cause;
        }
        if Instant::now() >= self.deadline {
            CancelCause::Timeout
        } else {
            CancelCause::Cancel
        }
    }

    pub(crate) fn child_span(&self) -> Result<Self, Fault> {
        let mut child = self.clone();
        child.parent_span_id.clone_from(&self.span_id);
        child.span_id = random_hex::<8>().map_err(Fault::internal)?;
        child.cancel = self.cancel.child_token();
        Ok(child)
    }

    /// Creates a span for host work that runs immediately before a worker
    /// invocation starts (such as on-demand worker cold start). Descended calls
    /// attach it beside the `WORKER` span under the caller's parent; root calls
    /// (schedules/durable jobs) attach it as a child of the root span.
    pub(crate) fn pre_worker_span(&self) -> Result<Self, Fault> {
        if self.stack.is_empty() {
            return self.child_span();
        }
        let mut sibling = self.clone();
        sibling.span_id = random_hex::<8>().map_err(Fault::internal)?;
        sibling.cancel = self.cancel.child_token();
        Ok(sibling)
    }

    pub(crate) fn descend(&self, address: &str, policy: Option<&Policy>) -> Result<Self, Fault> {
        if self.stack.len() >= 32 || self.stack.iter().any(|ancestor| ancestor == address) {
            return Err(Fault::new(
                409,
                "failed_precondition",
                "binding invocation cycle or depth limit",
            ));
        }
        let mut child = self.clone();
        child.stack.push(address.into());
        child.parent_span_id.clone_from(&self.span_id);
        child.span_id = random_hex::<8>().map_err(Fault::internal)?;
        child.cancel = self.cancel.child_token();
        let timeout = policy.map_or(0, |policy| policy.total_invocation_timeout_nanos);
        if timeout > 0 {
            child.deadline = child
                .deadline
                .min(Instant::now() + Duration::from_nanos(timeout));
        }
        Ok(child)
    }

    pub(crate) fn principal_value(&self) -> Value {
        let uid = self.principal_id().unwrap_or_default();
        if let Some(workload) = &self.workload {
            let mut principal = workload.clone();
            principal["authenticated"] = json!(!uid.is_empty());
            principal["uid"] = json!(uid);
            principal["id"] = json!(uid);
            if principal.get("tenant_id").is_none() {
                principal["tenant_id"] = json!("");
            }
            principal["session_id"] = json!("");
            principal["actor_uid"] = json!("");
            principal["impersonating"] = json!(false);
            principal["superadmin"] = json!(false);
            principal["operator_mode"] = json!(false);
            principal["org_role"] = json!("");
            principal["auth_method"] = json!("");
            principal["api_key_id"] = json!("");
            principal["api_key_profile"] = json!("");
            principal["scopes"] = json!([]);
            return principal;
        }
        let Some(claims) = &self.principal else {
            return json!({
                "authenticated": false,
                "uid": "",
                "id": "",
                "tenant_id": "",
                "session_id": "",
                "actor_uid": "",
                "impersonating": false,
                "superadmin": false,
                "operator_mode": false,
                "org_role": "",
                "auth_method": "",
                "api_key_id": "",
                "api_key_profile": "",
                "scopes": [],
            });
        };
        let mut principal = claims.data();
        principal["authenticated"] = json!(!uid.is_empty());
        principal["uid"] = json!(uid);
        principal["id"] = json!(uid);
        principal["tenant_id"] = json!(claims.tenant);
        principal["session_id"] = json!(claims.session);
        principal["actor_uid"] = json!(claims.actor);
        principal["impersonating"] = json!(!claims.actor.is_empty());
        principal["superadmin"] = json!(claims.superadmin);
        principal["operator_mode"] = json!(claims.operator_mode);
        principal["org_role"] = json!(claims.org_role);
        principal["auth_method"] = json!(claims.auth_method);
        principal["api_key_id"] = json!(claims.api_key_id);
        principal["api_key_profile"] = json!(claims.api_key_profile);
        principal["scopes"] = json!(claims.scopes);
        principal
    }

    pub(crate) fn principal_id(&self) -> Option<&str> {
        if self.workload.is_some() {
            return Some("workload:std.workload_identity.scheduler");
        }
        self.principal
            .as_ref()
            .map(|identity| identity.user.as_str())
    }

    pub(crate) fn tenant_id(&self) -> &str {
        self.principal
            .as_ref()
            .map(|identity| identity.tenant.as_str())
            .unwrap_or_default()
    }

    pub(crate) fn effective_origin(&self) -> CallOrigin {
        if self.workload.is_some() {
            return CallOrigin::Scheduler;
        }
        if self.origin != CallOrigin::InternalService {
            return self.origin;
        }
        if self
            .request
            .as_deref()
            .and_then(|req| req["api"]["exposed"].as_bool())
            .unwrap_or(false)
        {
            return CallOrigin::PublicHttp;
        }
        CallOrigin::InternalService
    }

    pub(crate) fn wire_deadline(&self) -> String {
        let remaining = self.deadline.saturating_duration_since(Instant::now());
        stamp(OffsetDateTime::now_utc() + remaining)
    }
}

fn extract_resource_key(input: &Value, key: &str) -> Option<String> {
    let mut cursor = input;
    for part in key.split('.') {
        if part.is_empty() {
            continue;
        }
        cursor = cursor.get(part)?;
    }
    cursor
        .as_str()
        .filter(|s| !s.is_empty())
        .map(str::to_owned)
}

fn trace_parent(source: &str) -> Option<(&str, &str)> {
    let mut parts = source.split('-');
    let (version, trace, span, flags) =
        (parts.next()?, parts.next()?, parts.next()?, parts.next()?);
    let valid =
        |value: &str, length| value.len() == length && value.bytes().all(|c| c.is_ascii_hexdigit());
    (version == "00"
        && valid(trace, 32)
        && !trace.bytes().all(|c| c == b'0')
        && valid(span, 16)
        && !span.bytes().all(|c| c == b'0')
        && valid(flags, 2)
        && parts.next().is_none())
    .then_some((trace, span))
}

pub(crate) fn stamp(at: OffsetDateTime) -> String {
    at.format(&Rfc3339).expect("valid time")
}

pub(crate) struct Scope {
    pub id: String,
    pub call: Call,
    pub service: String,
    pub operation: String,
    pub endpoint: String,
    pub token: String,
    pub cancel: CancellationToken,
}

pub(crate) struct ScopeGuard {
    scopes: Scopes,
    id: String,
    pub scope: Arc<Scope>,
    staged_upload: Option<crate::storage::StagedUploadGuard>,
}

impl ScopeGuard {
    /// Ends the capability scope and awaits cleanup of any uncommitted staged
    /// upload bound to this scope (used for non-streamed responses).
    pub(crate) async fn finish(mut self) {
        self.scope.cancel.cancel();
        self.scopes.lock().expect("scope mutex").remove(&self.id);
        if let Some(staged) = self.staged_upload.take() {
            staged.cleanup().await;
        }
    }
}

impl Drop for ScopeGuard {
    fn drop(&mut self) {
        self.scope.cancel.cancel();
        self.scopes.lock().expect("scope mutex").remove(&self.id);
    }
}

#[cfg(test)]
impl ScopeGuard {
    pub(crate) fn test() -> Self {
        let generation = Arc::new(Generation {
            number: 1,
            identity: crate::process::BuildIdentity {
                contract_revision: String::new(),
                implementation_revision: String::new(),
                build_input_digest: String::new(),
                go_target: String::new(),
            },
            workers: std::collections::BTreeMap::new(),
            retired: CancellationToken::new(),
        });
        let call = Call::new(
            generation,
            &HeaderMap::new(),
            "GET",
            "/",
            Duration::from_secs(30),
        )
        .expect("test call");
        Self {
            scopes: Arc::new(Mutex::new(HashMap::new())),
            id: "test".into(),
            scope: Arc::new(Scope {
                id: "test".into(),
                call,
                service: String::new(),
                operation: String::new(),
                endpoint: String::new(),
                token: String::new(),
                cancel: CancellationToken::new(),
            }),
            staged_upload: None,
        }
    }
}

pub(crate) enum Mode {
    Production,
    Development(Arc<crate::dev::Status>),
    Test,
}

pub(crate) struct Host {
    pub bundle: Bundle,
    pub role: crate::config::Role,
    pub active_services: BTreeSet<String>,
    pub auth: Authentication,
    pub assistants: crate::assistant::Gateway,
    pub dev_mcp: crate::dev_mcp::Gateway,
    pub dev_router: Option<Arc<crate::dev_router::DevRouter>>,
    pub development: bool,
    pub configuration: Value,
    pub telemetry: telemetry::Sink,
    pub audit: crate::audit::AuditStore,
    pub started_at: std::time::Instant,
    pub worker_restarts: Arc<crate::telemetry_summary::WorkerRestartCounters>,
    pub engine: Engine,
    pub live_hub: crate::live_hub::LiveHub,
    pub authz_cache: crate::authz_cache::AuthzCache,
    pub test_branches: crate::test_branch::TestBranches,
    pub egress: crate::egress::EgressEngine,
    pub origins: gateway::Origins,
    pub sessions: crate::database::Pool,
    pub db_readiness: crate::gateway::ReadinessProbe,
    pub rate_limiter: crate::rate_limit::RateLimiter,
    pub body_budget: crate::http_codec::BodyBudget,
    pub staging_budget: crate::storage::StagingBudget,
    pub storage_quotas: crate::storage::QuotaTracker,
    pub staged_uploads: crate::storage::StagedUploads,
    pub api_key_auth_permits: Arc<tokio::sync::Semaphore>,
    pub auth_delivery_notify: Arc<tokio::sync::Notify>,
    pub dev_auth_deliveries: Arc<Mutex<Vec<crate::auth_delivery::CapturedDelivery>>>,
    generation: watch::Receiver<Option<Arc<Generation>>>,
    capability_scopes: Scopes,
    control_token: String,
    dev_status: Option<Arc<crate::dev::Status>>,
    event_target: Option<crate::supervisor::EventTarget>,
    pub stop: CancellationToken,
    auth_schema: tokio::sync::OnceCell<()>,
}

impl Host {
    pub(crate) fn new(
        bundle: Bundle,
        configuration: Value,
        export: crate::otlp::Export,
        control_token: String,
        mode: Mode,
        lifetime: (CancellationToken, crate::assistant::Gateway),
        generation: watch::Receiver<Option<Arc<Generation>>>,
    ) -> Result<Self> {
        let (stop, assistants) = lifetime;
        let (development, dev_status) = match mode {
            Mode::Production => (false, None),
            Mode::Development(status) => (true, Some(status)),
            Mode::Test => (true, None),
        };
        let scope = project_snapshot(&configuration, "host", &bundle.host_config_keys);
        let auth = Authentication::new(bundle.auth.as_ref(), &scope, development)?;
        // Telemetry carries the runtime application identity its workers
        // report under, which a supervisor may set apart from the graph name.
        let app = std::env::var("SCENERY_APP_ID")
            .ok()
            .filter(|app| !app.trim().is_empty())
            .unwrap_or_else(|| bundle.host.name.clone());
        let telemetry = telemetry::Sink::new(
            &app,
            development,
            &bundle.host.observability,
            export,
            &bundle.reports,
        )?;
        let active_services: BTreeSet<String> = bundle
            .host
            .workers
            .iter()
            .map(|service| service.address.clone())
            .collect();
        Ok(Self {
            bundle,
            role: crate::config::Role::All,
            active_services,
            configuration,
            development,
            auth,
            assistants,
            dev_mcp: crate::dev_mcp::Gateway::default(),
            dev_router: None,
            generation,
            telemetry,
            audit: crate::audit::AuditStore::new(),
            started_at: std::time::Instant::now(),
            worker_restarts: Arc::new(crate::telemetry_summary::WorkerRestartCounters::default()),
            engine: Engine::new(),
            live_hub: crate::live_hub::LiveHub::new(),
            authz_cache: crate::authz_cache::AuthzCache::new(),
            test_branches: crate::test_branch::TestBranches::new(),
            egress: crate::egress::EgressEngine::from_env_for_mode(development)?,
            sessions: crate::database::Pool::new(),
            db_readiness: crate::gateway::ReadinessProbe::new(),
            rate_limiter: crate::rate_limit::RateLimiter::default(),
            body_budget: crate::http_codec::BodyBudget::from_env(),
            staging_budget: crate::storage::StagingBudget::from_env(),
            storage_quotas: crate::storage::QuotaTracker::default(),
            staged_uploads: crate::storage::StagedUploads::default(),
            api_key_auth_permits: Arc::new(tokio::sync::Semaphore::new(4)),
            auth_delivery_notify: Arc::new(tokio::sync::Notify::new()),
            dev_auth_deliveries: Arc::new(Mutex::new(Vec::new())),
            origins: gateway::Origins::new(
                &std::env::var("SCENERY_CORS_ALLOW_ORIGINS").unwrap_or_default(),
                development,
            ),
            control_token,
            dev_status,
            event_target: None,
            stop,
            auth_schema: tokio::sync::OnceCell::new(),
            capability_scopes: Scopes::default(),
        })
    }

    pub(crate) fn with_event_target(
        mut self,
        target: Option<crate::supervisor::EventTarget>,
    ) -> Self {
        self.event_target = target;
        self
    }

    pub(crate) fn with_dev_router(mut self, router: Arc<crate::dev_router::DevRouter>) -> Self {
        self.dev_router = Some(router);
        self
    }

    pub(crate) fn with_role(
        mut self,
        role: crate::config::Role,
        active_services: BTreeSet<String>,
    ) -> Self {
        self.role = role;
        self.active_services = active_services;
        self
    }

    /// Applies per-replica PostgreSQL pool ceilings computed from
    /// `database.max_connections` and `--replicas` so the host's own session
    /// and event-tx pools never exceed the deployment connection budget.
    pub(crate) fn with_db_pool_limits(mut self, sessions_max: usize, tx_max: usize) -> Self {
        self.sessions = crate::database::Pool::with_capacity(sessions_max);
        self.engine = Engine::with_tx_capacity(tx_max);
        self
    }

    /// Returns true when the given service address is active in this replica.
    pub(crate) fn service_active(&self, address: &str) -> bool {
        self.active_services.contains(address)
    }

    pub(crate) fn with_worker_restarts(
        mut self,
        restarts: Arc<crate::telemetry_summary::WorkerRestartCounters>,
    ) -> Self {
        self.worker_restarts = restarts;
        self
    }

    #[cfg(test)]
    pub(crate) fn insert_test_scope(&self, id: String, scope: Arc<Scope>) {
        self.capability_scopes
            .lock()
            .expect("scope mutex")
            .insert(id, scope);
    }

    /// Records a sanitized runtime fault (such as a Postgres deadlock or lease
    /// error) to the local telemetry journal when running in development mode.
    pub(crate) async fn record_runtime_fault(
        &self,
        component: &str,
        target: &str,
        error_class: &str,
    ) {
        let Some(event_target) = &self.event_target else {
            return;
        };
        let generation = self.generation().map_or(0, |current| current.number);
        let at = time::OffsetDateTime::now_utc()
            .format(&time::format_description::well_known::Rfc3339)
            .unwrap_or_default();
        let event = json!({
            "at": at,
            "kind": "runtime_fault",
            "app": event_target.app,
            "generation": generation,
            "runtime_fault": {
                "component": component,
                "target": target,
                "error_class": error_class,
            }
        });
        let _ = crate::dev::journal(&event_target.path, &event).await;
    }

    pub(crate) fn classify_runtime_error(error: &anyhow::Error) -> &'static str {
        let message = format!("{error:#}").to_ascii_lowercase();
        if message.contains("deadlock") {
            "deadlock"
        } else if message.contains("timed out") || message.contains("timeout") {
            "timeout"
        } else if message.contains("connection closed") || message.contains("connection refused") {
            "connection_error"
        } else if message.contains("db error") || message.contains("postgres") {
            "db_error"
        } else {
            "runtime_error"
        }
    }

    pub(crate) fn control_token(&self) -> &str {
        &self.control_token
    }

    pub(crate) fn dev_status(&self) -> Option<&Arc<crate::dev::Status>> {
        self.dev_status.as_ref()
    }

    pub(crate) fn generation_receiver(&self) -> &watch::Receiver<Option<Arc<Generation>>> {
        &self.generation
    }

    pub(crate) fn generation(&self) -> Option<Arc<Generation>> {
        self.generation.borrow().clone()
    }

    pub(crate) fn service(&self, address: &str) -> Option<&Service> {
        self.bundle
            .host
            .workers
            .iter()
            .find(|service| service.address == address)
    }

    pub(crate) fn binding(&self, address: &str) -> Option<(&Service, &Binding)> {
        self.bundle.host.workers.iter().find_map(|service| {
            service
                .bindings
                .iter()
                .find(|binding| binding.address == address)
                .map(|binding| (service, binding))
        })
    }

    pub(crate) fn auth_error_redirect_path(&self) -> &str {
        self.bundle
            .auth
            .as_ref()
            .map(|auth| auth.error_redirect_path.trim())
            .filter(|path| {
                !path.is_empty()
                    && path.len() <= 256
                    && path.starts_with('/')
                    && !path.starts_with("//")
                    && !path.contains(['\\', '\r', '\n', '\0', '?', '#'])
                    && !path.to_ascii_lowercase().contains("scenery")
            })
            .unwrap_or("/sign-in")
    }

    pub(crate) fn api_keys_enabled(&self) -> bool {
        self.bundle
            .auth
            .as_ref()
            .is_some_and(|auth| auth.enabled && auth.api_keys.enabled)
    }

    pub(crate) fn api_key_prefixes(&self) -> Vec<&str> {
        self.bundle
            .auth
            .as_ref()
            .filter(|auth| auth.enabled && auth.api_keys.enabled)
            .map(|auth| auth.api_keys.all_key_prefixes())
            .unwrap_or_else(|| vec!["ak_"])
    }

    pub(crate) fn api_key_profile(
        &self,
        name: &str,
    ) -> Option<crate::plan::ResolvedApiKeyProfile<'_>> {
        self.bundle
            .auth
            .as_ref()
            .filter(|auth| auth.enabled && auth.api_keys.enabled)
            .and_then(|auth| auth.api_keys.resolve_profile(name))
    }

    pub(crate) fn api_key_revoke_roles(&self) -> &[String] {
        self.bundle
            .auth
            .as_ref()
            .filter(|auth| auth.enabled && auth.api_keys.enabled)
            .map(|auth| auth.api_keys.revoke_roles.as_slice())
            .unwrap_or(&[])
    }

    /// Returns `(trusts_forwarded, trusted_proxy_prefixes)` for built-in auth
    /// routes based on the bundle's HTTP gateway policies. Fails closed when
    /// no HTTP gateway trusts forwarded headers or when any gateway rejects them.
    pub(crate) fn auth_proxy_trust(&self) -> (bool, Vec<String>) {
        let mut policies = self
            .bundle
            .host
            .workers
            .iter()
            .flat_map(|service| service.bindings.iter())
            .filter(|binding| binding.http.is_some())
            .map(|binding| &binding.policy)
            .peekable();
        if policies.peek().is_none() {
            return (false, Vec::new());
        }
        let mut prefixes = Vec::new();
        for policy in policies {
            if !crate::rate_limit::gateway_trusts_forwarded_headers(policy) {
                return (false, Vec::new());
            }
            for prefix in &policy.trusted_proxy_prefixes {
                if !prefixes.contains(prefix) {
                    prefixes.push(prefix.clone());
                }
            }
        }
        (!prefixes.is_empty(), prefixes)
    }

    pub(crate) async fn authenticate_http_policy(
        &self,
        call: &mut Call,
        headers: &HeaderMap,
        authority: &str,
        policy: &Policy,
        private: bool,
    ) -> Result<(), Fault> {
        let invalid = || Fault::new(401, "unauthenticated", "invalid or missing authentication");
        if policy.authorization_strategy == "operator" {
            self.require_same_origin(headers, authority)?;
            return self.authenticate_bearer(call, headers, private).await;
        }
        match policy.auth_scheme.as_str() {
            "" | "session" => self.authenticate(call, headers, private).await,
            "api_key" => {
                if !self.api_keys_enabled() {
                    return Err(invalid());
                }
                let prefixes = self.api_key_prefixes();
                let raw_key = crate::auth::extract_api_key_with_prefixes(headers, &prefixes)
                    .ok_or_else(invalid)?;
                let claims = crate::auth_api_keys::authenticate_api_key(self, raw_key).await?;
                call.principal = Some(claims);
                Ok(())
            }
            "session_or_api_key" => {
                if self.api_keys_enabled() {
                    let prefixes = self.api_key_prefixes();
                    if let Some(raw_key) =
                        crate::auth::extract_api_key_with_prefixes(headers, &prefixes)
                    {
                        let claims =
                            crate::auth_api_keys::authenticate_api_key(self, raw_key).await?;
                        call.principal = Some(claims);
                        return Ok(());
                    }
                }
                self.authenticate(call, headers, private).await
            }
            "media_cookie" => {
                if !matches!(call.method.as_str(), "GET" | "HEAD") {
                    return Err(invalid());
                }
                self.authenticate_media_cookie(call, headers).await
            }
            "session_or_media_cookie" => {
                let has_session_credential = headers.contains_key("authorization")
                    || crate::auth::cookie(headers, "app_access").is_some();
                if has_session_credential {
                    return self.authenticate(call, headers, private).await;
                }
                if matches!(call.method.as_str(), "GET" | "HEAD") {
                    return self.authenticate_media_cookie(call, headers).await;
                }
                Err(invalid())
            }
            _ => Err(invalid()),
        }
    }

    async fn authenticate_media_cookie(
        &self,
        call: &mut Call,
        headers: &HeaderMap,
    ) -> Result<(), Fault> {
        let invalid = || Fault::new(401, "unauthenticated", "invalid or missing authentication");
        let unavailable = || Fault::new(503, "unavailable", "service is unavailable");
        let mut claims = self
            .auth
            .verify_media_cookie(headers)
            .map_err(|_| invalid())?;
        let uuid = crate::connections::valid_uuid;
        if !uuid(&claims.session)
            || !uuid(&claims.user)
            || !uuid(&claims.tenant)
            || !claims.actor.is_empty()
            || !claims.impersonation_id.is_empty()
        {
            return Err(invalid());
        }
        self.ensure_auth_schema().await.map_err(Fault::internal)?;
        let connection = self.sessions.acquire().await.map_err(|_| unavailable())?;
        let Some(org_role) = claims
            .check_root_media_session(&connection)
            .await
            .map_err(Fault::internal)?
        else {
            return Err(invalid());
        };
        claims.superadmin = false;
        claims.operator_mode = false;
        claims.org_role = org_role;
        claims.auth_method = "media_cookie".into();
        call.principal = Some(claims);
        Ok(())
    }

    /// Checks whether `origin` matches the application's trusted same-origin
    /// boundary derived from configured public app/API URLs (or the HTTP `Host`
    /// authority when unconfigured / in local development). Never trusts
    /// client-supplied `X-Forwarded-Host` or CORS allowlist origins.
    pub(crate) fn same_origin_matches(&self, authority: &str, origin: &str) -> bool {
        let origin = origin.trim();
        if origin.is_empty() {
            return false;
        }
        let configured_app = crate::browser_auth::config_url("SCENERY_PUBLIC_APP_URL")
            .ok()
            .flatten();
        let configured_api = crate::browser_auth::config_url("SCENERY_API_BASE_URL")
            .ok()
            .flatten();
        if let Some(app) = configured_app.as_ref()
            && origin.eq_ignore_ascii_case(&app.origin().ascii_serialization())
        {
            return true;
        }
        if let Some(api) = configured_api.as_ref()
            && origin.eq_ignore_ascii_case(&api.origin().ascii_serialization())
        {
            return true;
        }
        if self.development || (configured_app.is_none() && configured_api.is_none()) {
            let authority = authority.trim();
            if !authority.is_empty() {
                let schemes: &[&str] = if self.development {
                    &["http", "https"]
                } else {
                    &["https"]
                };
                for scheme in schemes {
                    if let Ok(url) = url::Url::parse(&format!("{scheme}://{authority}"))
                        && url.path() == "/"
                        && url.username().is_empty()
                        && url.password().is_none()
                        && origin.eq_ignore_ascii_case(&url.origin().ascii_serialization())
                    {
                        return true;
                    }
                }
            }
        }
        false
    }

    pub(crate) fn require_same_origin(
        &self,
        headers: &HeaderMap,
        authority: &str,
    ) -> Result<(), Fault> {
        let Some(origin) = headers
            .get("origin")
            .and_then(|value| value.to_str().ok())
            .map(str::trim)
            .filter(|value| !value.is_empty())
        else {
            return Ok(());
        };
        if self.same_origin_matches(authority, origin) {
            return Ok(());
        }
        Err(Fault::new(
            403,
            "permission_denied",
            "cross-origin request is not allowed",
        ))
    }

    /// Re-validates the principal's database session and refreshes live
    /// superadmin / operator_mode flags before dispatching an asynchronous or
    /// cached-principal invocation (such as MCP tool calls during an assistant run).
    pub(crate) async fn refresh_principal_session(&self, call: &mut Call) -> Result<(), Fault> {
        let invalid = || Fault::new(401, "unauthenticated", "invalid or missing authentication");
        let Some(claims) = call.principal.as_mut() else {
            return Ok(());
        };
        claims.superadmin = false;
        claims.operator_mode = false;
        claims.org_role.clear();
        if claims.session.is_empty() {
            return Ok(());
        }
        let uuid = crate::connections::valid_uuid;
        if !uuid(&claims.session)
            || !uuid(&claims.user)
            || !uuid(&claims.tenant)
            || !claims.actor.is_empty() && !uuid(&claims.actor)
            || !claims.impersonation_id.is_empty() && !uuid(&claims.impersonation_id)
        {
            return Err(invalid());
        }
        self.ensure_auth_schema().await.map_err(Fault::internal)?;
        let connection = self.engine.connection().await.map_err(Fault::internal)?;
        let Some(state) = claims
            .check_session(&connection)
            .await
            .map_err(Fault::internal)?
        else {
            return Err(invalid());
        };
        claims.superadmin = state.superadmin;
        claims.operator_mode = state.operator_mode;
        claims.org_role = state.org_role;
        claims.sso_tenant_id = state.sso_tenant_id;
        Ok(())
    }

    pub(crate) async fn authenticate(
        &self,
        call: &mut Call,
        headers: &HeaderMap,
        private: bool,
    ) -> Result<(), Fault> {
        self.authenticate_with(call, headers, private, true).await
    }

    pub(crate) async fn authenticate_bearer(
        &self,
        call: &mut Call,
        headers: &HeaderMap,
        private: bool,
    ) -> Result<(), Fault> {
        self.authenticate_with(call, headers, private, false).await
    }

    async fn authenticate_with(
        &self,
        call: &mut Call,
        headers: &HeaderMap,
        private: bool,
        allow_cookie: bool,
    ) -> Result<(), Fault> {
        let invalid = || Fault::new(401, "unauthenticated", "invalid or missing authentication");
        let mut claims = if allow_cookie {
            self.auth.credentials(headers, private)
        } else {
            self.auth.bearer_credentials(headers, private)
        }
        .map_err(|_| invalid())?;
        if !claims.session.is_empty() {
            let uuid = crate::connections::valid_uuid;
            if !uuid(&claims.session)
                || !uuid(&claims.user)
                || !uuid(&claims.tenant)
                || !claims.actor.is_empty() && !uuid(&claims.actor)
                || !claims.impersonation_id.is_empty() && !uuid(&claims.impersonation_id)
            {
                return Err(invalid());
            }
            self.ensure_auth_schema().await.map_err(Fault::internal)?;
            let connection = self.engine.connection().await.map_err(Fault::internal)?;
            let Some(state) = claims
                .check_session(&connection)
                .await
                .map_err(Fault::internal)?
            else {
                return Err(invalid());
            };
            claims.superadmin = state.superadmin;
            claims.operator_mode = state.operator_mode;
            claims.org_role = state.org_role;
            claims.sso_tenant_id = state.sso_tenant_id;
        }
        claims.auth_method = "session".into();
        call.principal = Some(claims);
        Ok(())
    }

    pub(crate) async fn ensure_auth_schema(&self) -> Result<()> {
        let Some(plan) = self
            .bundle
            .auth
            .as_ref()
            .filter(|plan| !plan.bootstrap_sql.is_empty())
        else {
            return Ok(());
        };
        self.auth_schema.get_or_try_init(|| async {
            let (mut database, _driver) = crate::durable::connect().await?;
            let tx = database.transaction().await?;
            tx.execute("SELECT pg_advisory_xact_lock(hashtextextended('scenery.standard.auth', 0))", &[]).await?;
            let row = tx.query_one(
                "SELECT to_regclass('scenery.scenery_auth_connections') IS NOT NULL,
                        to_regclass('scenery.scenery_auth_connection_schema') IS NOT NULL", &[],
            ).await?;
            let had_connections: bool = row.get(0);
            let ledger: bool = row.get(1);
            anyhow::ensure!(!had_connections || ledger, "connection schema requires explicit migration");
            if ledger {
                let current: bool = tx.query_one(
                    "SELECT EXISTS(SELECT 1 FROM scenery.scenery_auth_connection_schema WHERE singleton AND version=1)", &[],
                ).await?.get(0);
                anyhow::ensure!(current, "connection schema requires explicit migration");
            }
            tx.batch_execute(&plan.bootstrap_sql).await?;
            tx.commit().await?;
            Ok::<_, anyhow::Error>(())
        }).await?;
        // Ensure unified audit schema + auth-event sync trigger and backfill
        // under its own shared advisory lock after auth bootstrap has committed.
        self.audit.ensure_auth_sync_trigger().await?;
        Ok(())
    }

    pub(crate) fn authorize(call: &Call, policy: &Policy, input: &Value) -> Result<(), Fault> {
        if policy.authorization_strategy == "public" {
            return Ok(());
        }
        if policy.authorization_strategy == "operator" {
            let allowed = call.workload.is_none()
                && call
                    .principal
                    .as_ref()
                    .is_some_and(|p| p.superadmin && p.operator_mode);
            return if allowed {
                Ok(())
            } else {
                Err(Fault::forbidden())
            };
        }
        if policy.authorization_strategy == "org_owner" {
            let allowed = call.workload.is_none()
                && call
                    .principal
                    .as_ref()
                    .is_some_and(|p| p.org_role == "owner");
            return if allowed {
                Ok(())
            } else {
                Err(Fault::forbidden())
            };
        }
        let principal = call.principal_value();
        let mut context = json!({"caller_binding": policy.binding_address, "method": call.method, "path": call.path});
        if let Some(tenant) = principal
            .get("tenant_id")
            .or_else(|| principal.get("TenantID"))
            .filter(|v| v.as_str().is_none_or(|s| !s.is_empty()))
        {
            context["tenant_id"] = tenant.clone();
        }
        let variables = json!({"principal": principal, "context": context, "input": input});
        let mut allowed = Vec::new();
        for rule in &policy.authorization_rules {
            let matches =
                policy::evaluate(&rule.expression, &variables).map_err(|_| Fault::forbidden())?;
            if rule.effect == "deny" {
                if matches {
                    return Err(Fault::forbidden());
                }
            } else {
                allowed.push(matches);
            }
        }
        let authorized = !allowed.is_empty()
            && match policy.authorization_strategy.as_str() {
                "deny_unless_allowed" => allowed.into_iter().any(|value| value),
                "all_must_allow" => allowed.into_iter().all(|value| value),
                "first_applicable" => allowed[0],
                _ => false,
            };
        if authorized {
            Ok(())
        } else {
            Err(Fault::forbidden())
        }
    }

    async fn evaluate_authz_check(
        &self,
        call: &Call,
        binding_address: &str,
        check: &crate::plan::AuthzCheck,
        input: &Value,
    ) -> Result<(), Fault> {
        let resource_id =
            extract_resource_key(input, &check.resource_key).ok_or_else(Fault::forbidden)?;
        let allowed = self
            .evaluate_authz_resource_check(call, binding_address, check, &resource_id, true)
            .await?;
        if allowed {
            Ok(())
        } else {
            Err(Fault::forbidden())
        }
    }

    async fn evaluate_authz_resource_check(
        &self,
        call: &Call,
        caller_address: &str,
        check: &crate::plan::AuthzCheck,
        resource_id: &str,
        sync_db: bool,
    ) -> Result<bool, Fault> {
        let principal = call.principal.as_ref().ok_or_else(Fault::forbidden)?;
        if principal.user.is_empty() || principal.tenant.is_empty() {
            return Err(Fault::forbidden());
        }
        if resource_id.is_empty() {
            return Ok(false);
        }
        let cache_scope = if check.policy_address.is_empty() {
            caller_address
        } else {
            check.policy_address.as_str()
        };
        let mut scopes = principal.scopes.clone();
        scopes.sort();
        scopes.dedup();
        let cache_key = crate::authz_cache::AuthzCacheKey {
            binding_address: cache_scope.to_owned(),
            operation: check.operation.clone(),
            tenant_id: principal.tenant.clone(),
            principal_id: principal.user.clone(),
            session_id: principal.session.clone(),
            auth_method: principal.auth_method.clone(),
            actor_uid: principal.actor.clone(),
            impersonation_id: principal.impersonation_id.clone(),
            superadmin: principal.superadmin,
            operator_mode: principal.operator_mode,
            api_key_id: principal.api_key_id.clone(),
            api_key_profile: principal.api_key_profile.clone(),
            scopes,
            resource_id: resource_id.to_owned(),
            action: check.action.clone(),
        };
        if sync_db {
            self.sync_authz_cache_from_db().await;
        }
        if let Some(allowed) = self.authz_cache.get(&cache_key) {
            return Ok(allowed);
        }
        let check_service = self
            .service(&check.service)
            .ok_or_else(|| Fault::internal("authorization check service is not declared"))?;
        let ttl = if check.cache_ttl_nanos > 0 {
            Duration::from_nanos(check.cache_ttl_nanos)
        } else {
            Duration::from_secs(30)
        };
        for attempt in 0..2 {
            let started_gen = self.authz_cache.generation_for(
                &principal.tenant,
                &principal.user,
                &check.invalidate_on,
            );
            let check_call = call.descend(caller_address, None)?;
            let check_input = json!({
                "principal_id": principal.user,
                "tenant_id": principal.tenant,
                "resource_id": resource_id,
                "action": check.action,
            });
            let outcome = self
                .invoke(
                    &check_call,
                    check_service,
                    &check.operation,
                    None,
                    "direct",
                    &check_input,
                )
                .await
                .map_err(|_| Fault::forbidden())?;
            let allowed =
                outcome.kind == "result" && outcome.payload["allowed"].as_bool() == Some(true);
            let fresh = self.authz_cache.insert_if_fresh(
                cache_key.clone(),
                allowed,
                ttl,
                &check.invalidate_on,
                started_gen,
            );
            if !allowed {
                return Ok(false);
            }
            if fresh {
                return Ok(true);
            }
            // A relevant revocation/event for this tenant/user/policy raced with
            // this check; retry once against fresh state, and fail closed if
            // another relevant invalidation races on the second attempt.
            if attempt == 1 {
                return Ok(false);
            }
        }
        Ok(false)
    }

    fn resolve_authz_policy<'a>(
        &'a self,
        service: &Service,
        policy: &str,
    ) -> Option<(&'a str, &'a crate::plan::AuthzCheck)> {
        let trimmed = policy.trim();
        if trimmed.is_empty() {
            return None;
        }
        if let Some((addr, check)) = self.bundle.host.authz_checks.get_key_value(trimmed) {
            return Some((addr.as_str(), check));
        }
        let local_addr = format!("{}/authorization/{trimmed}", service.module);
        if let Some((addr, check)) = self.bundle.host.authz_checks.get_key_value(&local_addr) {
            return Some((addr.as_str(), check));
        }
        let app_addr = format!("app/authorization/{trimmed}");
        if let Some((addr, check)) = self.bundle.host.authz_checks.get_key_value(&app_addr) {
            return Some((addr.as_str(), check));
        }
        None
    }

    async fn serve_authz_check(
        &self,
        scope: &Scope,
        service: &Service,
        body: Incoming,
    ) -> Result<Reply, Fault> {
        #[derive(serde::Deserialize)]
        #[serde(deny_unknown_fields)]
        struct AuthzCheckRequest {
            policy: String,
            resource_id: String,
        }
        let raw = read(body, MAX_METADATA).await.map_err(|_| Fault::invalid())?;
        let req: AuthzCheckRequest = serde_json::from_slice(&raw).map_err(|_| Fault::invalid())?;
        let (policy_addr, check) = self
            .resolve_authz_policy(service, &req.policy)
            .ok_or_else(|| {
                Fault::new(400, "invalid_argument", "unknown authorization check policy")
            })?;
        let mut call = scope.call.clone();
        call.cancel = scope.cancel.child_token();
        let allowed = self
            .evaluate_authz_resource_check(&call, policy_addr, check, req.resource_id.trim(), true)
            .await?;
        let mut reply = json_reply(StatusCode::OK, &json!({ "allowed": allowed }));
        header(reply.headers_mut(), "cache-control", "no-store");
        Ok(reply)
    }

    async fn serve_authz_filter(
        &self,
        scope: &Scope,
        service: &Service,
        body: Incoming,
    ) -> Result<Reply, Fault> {
        use futures_util::StreamExt;
        const MAX_FILTER_IDS: usize = 2_000;
        const MAX_FILTER_CONCURRENCY: usize = 16;

        #[derive(serde::Deserialize)]
        #[serde(deny_unknown_fields)]
        struct AuthzFilterRequest {
            policy: String,
            resource_ids: Vec<String>,
        }
        let raw = read(body, 256 << 10).await.map_err(|_| Fault::invalid())?;
        let req: AuthzFilterRequest =
            serde_json::from_slice(&raw).map_err(|_| Fault::invalid())?;
        let (policy_addr, check) = self
            .resolve_authz_policy(service, &req.policy)
            .ok_or_else(|| {
                Fault::new(400, "invalid_argument", "unknown authorization check policy")
            })?;
        if req.resource_ids.len() > MAX_FILTER_IDS {
            return Err(Fault::new(
                400,
                "invalid_argument",
                "resource_ids exceeds maximum batch size of 2000",
            ));
        }
        let mut call = scope.call.clone();
        call.cancel = scope.cancel.child_token();
        let principal = call.principal.as_ref().ok_or_else(Fault::forbidden)?;
        if principal.user.is_empty() || principal.tenant.is_empty() {
            return Err(Fault::forbidden());
        }
        let mut seen = BTreeSet::new();
        let mut unique_ids = Vec::with_capacity(req.resource_ids.len());
        for raw_id in req.resource_ids {
            let trimmed = raw_id.trim();
            if !trimmed.is_empty() && seen.insert(trimmed.to_owned()) {
                unique_ids.push(trimmed.to_owned());
            }
        }
        if unique_ids.is_empty() {
            let mut reply = json_reply(StatusCode::OK, &json!({ "allowed_ids": [] }));
            header(reply.headers_mut(), "cache-control", "no-store");
            return Ok(reply);
        }
        self.sync_authz_cache_from_db().await;
        let results: Vec<Result<(usize, String, bool), Fault>> =
            futures_util::stream::iter(unique_ids.into_iter().enumerate())
                .map(|(idx, id)| {
                    let call = &call;
                    async move {
                        let allowed = self
                            .evaluate_authz_resource_check(call, policy_addr, check, &id, false)
                            .await?;
                        Ok((idx, id, allowed))
                    }
                })
                .buffer_unordered(MAX_FILTER_CONCURRENCY)
                .collect()
                .await;
        let mut allowed_pairs = Vec::new();
        for item in results {
            let (idx, id, allowed) = item?;
            if allowed {
                allowed_pairs.push((idx, id));
            }
        }
        allowed_pairs.sort_by_key(|(idx, _)| *idx);
        let allowed_ids: Vec<String> = allowed_pairs.into_iter().map(|(_, id)| id).collect();
        let mut reply = json_reply(StatusCode::OK, &json!({ "allowed_ids": allowed_ids }));
        header(reply.headers_mut(), "cache-control", "no-store");
        Ok(reply)
    }

    /// Synchronizes cross-replica authorization invalidations (domain events and
    /// organization membership/role changes) from PostgreSQL at most once per
    /// second while the local cache holds entries. Fails safe by clearing the
    /// cache if PostgreSQL cannot be queried.
    async fn sync_authz_cache_from_db(&self) {
        if self.authz_cache.is_empty() || crate::plan::resolve_app_database_url().is_err() {
            return;
        }
        let mut gate = self.authz_cache.sync_gate.lock().await;
        let now = std::time::Instant::now();
        if let Some((last_local, _)) = *gate
            && now.duration_since(last_local) < Duration::from_secs(1)
        {
            return;
        }
        let prev_db_us = gate.map(|(_, db_us)| db_us);
        let Ok(conn) = self.sessions.acquire().await else {
            self.authz_cache.clear();
            *gate = None;
            return;
        };
        let Ok(row) = conn
            .query_one(
                "SELECT (EXTRACT(EPOCH FROM clock_timestamp()) * 1000000)::bigint",
                &[],
            )
            .await
        else {
            self.authz_cache.clear();
            *gate = None;
            return;
        };
        let db_now_us: i64 = row.get(0);
        // Overlap by 1s to cover transactions committed out-of-order relative to clock_timestamp().
        let since_us = prev_db_us
            .unwrap_or(db_now_us.saturating_sub(300_000_000))
            .saturating_sub(1_000_000);
        if !self.bundle.host.events.is_empty() {
            match conn
                .query(
                    "SELECT DISTINCT event_name FROM scenery.domain_events
                     WHERE created_at >= to_timestamp($1::double precision / 1000000.0)",
                    &[&since_us],
                )
                .await
            {
                Ok(rows) => {
                    for row in rows {
                        let name: String = row.get(0);
                        self.authz_cache.invalidate_event_all_tenants(&name);
                    }
                }
                Err(_) => {
                    self.authz_cache.clear();
                    *gate = None;
                    return;
                }
            }
        }
        if self.bundle.auth.is_some() {
            match conn
                .query(
                    "SELECT DISTINCT tenant_id::text, user_id::text
                     FROM scenery.scenery_auth_organization_memberships
                     WHERE updated_at >= to_timestamp($1::double precision / 1000000.0)",
                    &[&since_us],
                )
                .await
            {
                Ok(rows) => {
                    for row in rows {
                        let tenant_id: String = row.get(0);
                        let user_id: String = row.get(1);
                        self.authz_cache.invalidate_member(&user_id, &tenant_id);
                    }
                }
                Err(_) => {
                    self.authz_cache.clear();
                    *gate = None;
                    return;
                }
            }
        }
        *gate = Some((now, db_now_us));
    }

    pub(crate) async fn dispatch(
        &self,
        call: &Call,
        service: &Service,
        binding: &Binding,
        input: Value,
    ) -> Result<Outcome, Fault> {
        self.dispatch_with_upload(call, service, binding, input, None, None)
            .await
    }

    pub(crate) async fn dispatch_stage(
        &self,
        call: &Call,
        service: &Service,
        binding: &Binding,
        input: Value,
        ttl_seconds: Option<u32>,
    ) -> Result<Value, Fault> {
        let operation = service
            .operations
            .get(&binding.operation)
            .ok_or_else(|| Fault::internal("operation is not declared"))?;
        let audit_enabled = operation.audit;
        if binding.delivery != "enqueue" {
            let fault = Fault::forbidden();
            if audit_enabled {
                crate::audit::record_operation_audit_bounded(
                    self,
                    call,
                    service,
                    &binding.operation,
                    &binding.address,
                    "stage",
                    &input,
                    "denied",
                    Some(fault.code),
                )
                .await;
            }
            return Err(fault);
        }
        let input = values::normalize(&self.bundle.types, &operation.input, input)
            .map_err(|_| Fault::invalid())?;
        let outcome = async {
            Self::authorize(call, &binding.policy, &input)?;
            if let Some(check) = &binding.policy.authz_check {
                self.evaluate_authz_check(call, &binding.address, check, &input)
                    .await?;
            }
            let mut child = call.descend(&binding.address, Some(&binding.policy))?;
            child.caller.clone_from(&binding.address);
            let plan = service
                .durable
                .get(&binding.execution)
                .ok_or_else(|| Fault::internal("execution is not declared"))?;
            let audit_ctx = audit_enabled.then(|| crate::durable::DurableAuditContext {
                host: self,
                service,
                binding_address: &binding.address,
                delivery: "stage",
                audit_call: call,
            });
            self.engine
                .stage(&child, plan, &input, ttl_seconds, audit_ctx.as_ref())
                .await
        }
        .await;
        if audit_enabled && let Err(fault) = &outcome {
            let (audit_outcome, detail) =
                if matches!(fault.status, StatusCode::FORBIDDEN | StatusCode::UNAUTHORIZED) {
                    ("denied", Some(fault.code))
                } else if fault.code == "deadline_exceeded" {
                    ("timeout", Some(fault.code))
                } else {
                    ("failure", Some(fault.code))
                };
            crate::audit::record_operation_audit_bounded(
                self,
                call,
                service,
                &binding.operation,
                &binding.address,
                "stage",
                &input,
                audit_outcome,
                detail,
            )
            .await;
        }
        outcome
    }

    /// Performs body-independent binding authorization (strategy, policy rules,
    /// and non-body `authz_check`) before opening a staged upload writer so
    /// unauthorized callers cannot consume Host staging disk/S3/budget.
    /// Dispatch still runs the full `authz_check` post-upload so revocations
    /// that happen during the upload are strictly enforced.
    pub(crate) async fn pre_authorize_http(
        &self,
        call: &Call,
        binding: &Binding,
        pre_input: &Value,
        allow_authz_check: bool,
    ) -> Result<(), Fault> {
        Self::authorize(call, &binding.policy, pre_input)?;
        if allow_authz_check && let Some(check) = &binding.policy.authz_check {
            self.evaluate_authz_check(call, &binding.address, check, pre_input)
                .await?;
        }
        Ok(())
    }

    pub(crate) async fn dispatch_with_upload(
        &self,
        call: &Call,
        service: &Service,
        binding: &Binding,
        input: Value,
        binary: Option<(String, Vec<Bytes>, usize)>,
        staged_upload: Option<crate::storage::StagedUploadGuard>,
    ) -> Result<Outcome, Fault> {
        self.dispatch_with_upload_and_audit_slot(
            call,
            service,
            binding,
            input,
            binary,
            staged_upload,
            None,
        )
        .await
    }

    /// Dispatches a binding invocation with optional Host-staged upload guard
    /// and deferred audit slot. Always cleans up any unconsumed staged upload
    /// guard before returning. When `deferred_audit` is `Some`, the audit
    /// record payload is written synchronously into the slot instead of
    /// awaiting the database inside the caller's request deadline, allowing
    /// `gateway::ingress` to persist it safely after `bounded(...)` finishes.
    pub(crate) async fn dispatch_with_upload_and_audit_slot(
        &self,
        call: &Call,
        service: &Service,
        binding: &Binding,
        input: Value,
        binary: Option<(String, Vec<Bytes>, usize)>,
        mut staged_upload: Option<crate::storage::StagedUploadGuard>,
        deferred_audit: Option<&Arc<Mutex<crate::audit::PendingAuditState>>>,
    ) -> Result<Outcome, Fault> {
        let result = self
            .dispatch_with_upload_inner(
                call,
                service,
                binding,
                input,
                binary,
                &mut staged_upload,
                deferred_audit,
            )
            .await;
        if let Some(guard) = staged_upload.take() {
            guard.cleanup().await;
        }
        result
    }

    async fn dispatch_with_upload_inner(
        &self,
        call: &Call,
        service: &Service,
        binding: &Binding,
        input: Value,
        binary: Option<(String, Vec<Bytes>, usize)>,
        staged_upload: &mut Option<crate::storage::StagedUploadGuard>,
        deferred_audit: Option<&Arc<Mutex<crate::audit::PendingAuditState>>>,
    ) -> Result<Outcome, Fault> {
        let operation = service
            .operations
            .get(&binding.operation)
            .ok_or_else(|| Fault::internal("operation is not declared"))?;
        let audit_enabled = operation.audit;
        let input = values::normalize(&self.bundle.types, &operation.input, input)
            .map_err(|_| Fault::invalid())?;
        if let Some(state) = deferred_audit {
            state.lock().expect("pending audit mutex").input = input.clone();
        }
        let is_durable = binding.delivery == "enqueue"
            || binding.delivery == "wait"
            || (binding.mcp && service.durable.contains_key(&binding.execution));
        let durable_delivery = if binding.delivery == "enqueue" {
            "enqueue"
        } else {
            "wait"
        };
        // Share the execution_id slot directly with PendingAuditState so an
        // HTTP `wait` canceled mid-observe still sees the enqueued job's ID.
        let accepted_execution_id = deferred_audit
            .map(|state| {
                state
                    .lock()
                    .expect("pending audit mutex")
                    .execution_id
                    .clone()
            })
            .unwrap_or_else(|| Arc::new(Mutex::new(None)));
        let outcome = async {
            Self::authorize(call, &binding.policy, &input)?;
            if let Some(check) = &binding.policy.authz_check {
                self.evaluate_authz_check(call, &binding.address, check, &input)
                    .await?;
            }
            let mut child = call.descend(&binding.address, Some(&binding.policy))?;
            child.caller.clone_from(&binding.address);
            if is_durable {
                if binary.is_some() || staged_upload.is_some() {
                    return Err(Fault::new(
                        413,
                        "transport.payload_too_large",
                        "streamed binary request bodies are not supported for durable enqueue bindings",
                    ));
                }
                let plan = service
                    .durable
                    .get(&binding.execution)
                    .ok_or_else(|| Fault::internal("execution is not declared"))?;
                let audit_ctx = audit_enabled.then(|| crate::durable::DurableAuditContext {
                    host: self,
                    service,
                    binding_address: &binding.address,
                    delivery: durable_delivery,
                    audit_call: call,
                });
                let result = self
                    .engine
                    .dispatch(
                        &child,
                        plan,
                        durable_delivery,
                        &input,
                        audit_ctx.as_ref(),
                        Some(accepted_execution_id.as_ref()),
                    )
                    .await;
                if let Some(job_id) = accepted_execution_id
                    .lock()
                    .expect("accepted execution id lock")
                    .clone()
                    && let Some(state) = deferred_audit
                {
                    let mut guard = state.lock().expect("pending audit mutex");
                    guard.call.execution_id = Some(job_id);
                    if durable_delivery == "enqueue" && result.is_ok() {
                        guard.armed = false;
                    }
                }
                return result;
            }
            self.invoke_with_upload(
                &child,
                service,
                &binding.operation,
                Some(&binding.address),
                "direct",
                &input,
                binary,
                staged_upload,
            )
            .await
        }
        .await;
        if audit_enabled {
            let pending =
                classify_dispatch_audit_outcome(&outcome, call, is_durable, durable_delivery);
            let accepted_id = accepted_execution_id
                .lock()
                .expect("accepted execution id lock")
                .clone();
            if let Some((audit_outcome, detail)) = pending {
                if let Some(state) = deferred_audit {
                    state.lock().expect("pending audit mutex").pending =
                        Some(crate::audit::PendingAudit {
                            input,
                            outcome: audit_outcome,
                            detail,
                            execution_id: accepted_id,
                        });
                } else {
                    let event = crate::audit::build_operation_audit_event(
                        call,
                        service,
                        &binding.operation,
                        &binding.address,
                        &binding.delivery,
                        &input,
                        audit_outcome,
                        detail.as_deref(),
                        accepted_id.as_deref(),
                        None,
                    );
                    crate::audit::record_operation_audit_event_bounded(
                        self,
                        &binding.operation,
                        event,
                    )
                    .await;
                }
            } else if let Some(state) = deferred_audit {
                state.lock().expect("pending audit mutex").armed = false;
            }
        }
        outcome
    }

    pub(crate) async fn invoke(
        &self,
        call: &Call,
        service: &Service,
        address: &str,
        binding: Option<&str>,
        mode: &str,
        input: &Value,
    ) -> Result<Outcome, Fault> {
        self.invoke_on_process(call, service, &service.process, address, binding, mode, input)
            .await
    }

    #[allow(clippy::too_many_arguments)]
    pub(crate) async fn invoke_on_process(
        &self,
        call: &Call,
        service: &Service,
        process_id: &str,
        address: &str,
        binding: Option<&str>,
        mode: &str,
        input: &Value,
    ) -> Result<Outcome, Fault> {
        let mut no_staged = None;
        self.invoke_with_upload_on_process(
            call,
            service,
            process_id,
            address,
            binding,
            mode,
            input,
            None,
            &mut no_staged,
        )
        .await
    }

    #[allow(clippy::too_many_arguments)]
    pub(crate) async fn invoke_with_upload(
        &self,
        call: &Call,
        service: &Service,
        address: &str,
        binding: Option<&str>,
        mode: &str,
        input: &Value,
        binary: Option<(String, Vec<Bytes>, usize)>,
        staged_upload: &mut Option<crate::storage::StagedUploadGuard>,
    ) -> Result<Outcome, Fault> {
        self.invoke_with_upload_on_process(
            call,
            service,
            &service.process,
            address,
            binding,
            mode,
            input,
            binary,
            staged_upload,
        )
        .await
    }

    #[allow(clippy::too_many_arguments)]
    async fn invoke_with_upload_on_process(
        &self,
        call: &Call,
        service: &Service,
        process_id: &str,
        address: &str,
        binding: Option<&str>,
        mode: &str,
        input: &Value,
        binary: Option<(String, Vec<Bytes>, usize)>,
        staged_upload: &mut Option<crate::storage::StagedUploadGuard>,
    ) -> Result<Outcome, Fault> {
        if call.cancel.is_cancelled() || Instant::now() >= call.deadline {
            return Err(Fault::deadline());
        }
        let root_started = Instant::now();
        let slot = call
            .generation
            .workers
            .get(process_id)
            .ok_or_else(|| Fault::unavailable(Delivery::NotSent))?;
        let worker = match slot
            .acquire()
            .map_err(|_| Fault::unavailable(Delivery::NotSent))?
        {
            WorkerAcquire::Ready(worker) => worker,
            WorkerAcquire::Starting { state, receiver } => {
                let start_wait = Instant::now();
                let waited = tokio::select! {
                    () = abi::cancelled(call.cancel.clone(), call.deadline) => {
                        Err(Fault::deadline())
                    }
                    () = call.generation.retired.cancelled() => {
                        Err(Fault::unavailable(Delivery::NotSent))
                    }
                    () = slot.retired.cancelled() => {
                        Err(Fault::unavailable(Delivery::NotSent))
                    }
                    result = WorkerSlot::wait_started(receiver) => {
                        result.map_err(|_| Fault::unavailable(Delivery::NotSent))
                    }
                };
                let code = waited.as_ref().err().map_or("", |fault| fault.code);
                if let Ok(startup_span) = call.pre_worker_span() {
                    self.telemetry.worker_start_span(
                        &startup_span,
                        service,
                        address,
                        start_wait.elapsed(),
                        code,
                        state.as_str(),
                    );
                }
                match waited {
                    Ok(worker) => worker,
                    Err(fault) => {
                        if call.stack.is_empty() {
                            self.telemetry.span(
                                call,
                                service,
                                address,
                                root_started.elapsed(),
                                fault.code,
                            );
                        }
                        return Err(fault);
                    }
                }
            }
        };
        if !matches!(worker.exited(), Ok(None)) {
            return Err(Fault::unavailable(Delivery::NotSent));
        }
        let scope_id = random_hex::<32>().map_err(Fault::internal)?;
        let staged_object = if let Some(guard) = staged_upload.as_ref() {
            self.staged_uploads
                .bind_scope(&guard.meta.staging_id, &scope_id, &service.address)?;
            Some(guard.meta.clone())
        } else {
            None
        };
        let scope = Arc::new(Scope {
            id: scope_id.clone(),
            call: call.clone(),
            service: service.address.clone(),
            operation: address.into(),
            endpoint: binding.unwrap_or(address).into(),
            token: worker.launch.token.clone(),
            cancel: call.cancel.child_token(),
        });
        self.capability_scopes
            .lock()
            .expect("scope mutex")
            .insert(scope_id.clone(), scope.clone());
        let guard = ScopeGuard {
            scopes: self.capability_scopes.clone(),
            id: scope_id.clone(),
            scope: scope.clone(),
            staged_upload: staged_upload.take(),
        };
        let metadata =
            worker_invocation_metadata(&self.telemetry, call, service, &scope.endpoint, mode);
        let scope_for_cancel = scope_id.clone();
        let invocation = Invocation {
            service: service.address.clone(),
            operation: address.into(),
            binding: binding.map(str::to_owned),
            mode: mode.into(),
            context: InvocationContext {
                invocation_id: call.invocation_id.clone(),
                scope: scope_id,
                generation: call.generation.number,
                contract_revision: worker.program.identity.contract_revision.clone(),
                principal: call.principal_id().map(str::to_owned),
                tenant_id: call
                    .principal
                    .as_ref()
                    .map(|principal| principal.tenant.clone()),
                traceparent: Some(format!("00-{}-{}-01", call.trace_id, call.span_id)),
                deadline: Some(call.wire_deadline()),
                locale: None,
                execution_id: call.execution_id.clone(),
                metadata: Some(
                    serde_json::value::to_raw_value(&metadata).map_err(Fault::internal)?,
                ),
                staged_object,
            },
            input: RawValue::from_string(values::encode(input)).map_err(Fault::internal)?,
        };
        let started = if call.stack.is_empty() {
            root_started
        } else {
            Instant::now()
        };
        let invoke_fut = worker.invoke_with_binary(invocation, binary, guard);
        tokio::pin!(invoke_fut);
        let result = tokio::select! {
            () = abi::cancelled(call.cancel.clone(), call.deadline) => {
                worker.cancel(&scope_for_cancel, call.resolved_cancel_cause()).await;
                Err(Fault::deadline())
            }
            () = worker.retired.cancelled() => {
                worker.cancel(&scope_for_cancel, CancelCause::Shutdown).await;
                Err(Fault::deadline())
            }
            result = &mut invoke_fut => result,
        };
        let code = match &result {
            Ok(outcome) if outcome.kind == "error" => outcome.name.as_str(),
            Err(fault) => fault.code,
            _ => "",
        };
        self.telemetry
            .span(call, service, address, started.elapsed(), code);
        let validated = result.and_then(|mut result| {
            if result.is_suspended() {
                if mode != "durable" {
                    return Err(Fault::internal("only durable executions may suspend"));
                }
                return Ok(result);
            }
            let operation = service
                .operations
                .get(address)
                .ok_or_else(|| Fault::internal("unknown operation"))?;
            let ty = operation
                .outcomes
                .get(&format!("{}.{}", result.kind, result.name))
                .ok_or_else(|| Fault::internal("worker returned undeclared outcome"))?;
            if result.events.is_some() {
                if result.kind != "result" || !result.payload.is_null() {
                    return Err(Fault::internal(
                        "event stream outcome must be a result with null metadata payload",
                    ));
                }
            } else {
                result.payload = values::normalize(&self.bundle.types, ty, result.payload)
                    .map_err(Fault::internal)?;
            }
            Ok(result)
        });
        crate::replay::attach(validated, call, service, address, binding, mode, input)
    }

    pub(crate) async fn capability(&self, request: Request<Incoming>) -> Reply {
        let scope = request
            .headers()
            .get(SCOPE_HEADER)
            .and_then(|header| header.to_str().ok())
            .and_then(|id| {
                self.capability_scopes
                    .lock()
                    .expect("scope mutex")
                    .get(id)
                    .cloned()
            });
        let Some(scope) = scope else {
            return empty(StatusCode::FORBIDDEN);
        };
        if scope.cancel.is_cancelled()
            || !authorized(request.headers(), &format!("Bearer {}", scope.token))
        {
            return empty(StatusCode::FORBIDDEN);
        }
        let Some(service) = self.service(&scope.service) else {
            return empty(StatusCode::FORBIDDEN);
        };
        let head = request.method() == Method::HEAD;
        let storage = request.uri().path().starts_with("/host/v1/storage/");
        let result = tokio::select! {
            () = abi::cancelled(scope.cancel.clone(), scope.call.deadline) => Err(Fault::deadline()),
            reply = self.serve_capability(request, &scope, service) => reply,
        };
        let mut reply = match result {
            Ok(reply) => reply,
            Err(fault) if storage => crate::storage::failure(self, fault),
            Err(fault) => fault.reply(self, None),
        };
        if head {
            *reply.body_mut() = body(Bytes::new());
        } else if storage && reply.status().is_success() {
            let inner = std::mem::replace(reply.body_mut(), body(Bytes::new()));
            *reply.body_mut() = crate::transport::ScopedBody::boxed(
                inner,
                scope.cancel.clone(),
                scope.call.deadline,
            );
        }
        reply
    }

    async fn serve_capability(
        &self,
        request: Request<Incoming>,
        scope: &Scope,
        service: &Service,
    ) -> Result<Reply, Fault> {
        let path = request.uri().path();
        match (request.method().clone(), path) {
            (Method::POST, "/host/v1/authz/check") => {
                self.serve_authz_check(scope, service, request.into_body())
                    .await
            }
            (Method::POST, "/host/v1/authz/filter") => {
                self.serve_authz_filter(scope, service, request.into_body())
                    .await
            }
            (Method::POST, "/host/v1/events/emit") => {
                crate::events::emit(self, scope, service, request.into_body()).await
            }
            (Method::POST, "/host/v1/events/stage") => {
                crate::events::stage(self, scope, service, request.into_body()).await
            }
            (Method::POST, "/host/v1/events/wake") => {
                crate::events::wake(self, scope, request.into_body()).await
            }
            (Method::POST, "/host/v1/durable/cancel") => {
                crate::durable::serve_cancel(self, scope, service, request.into_body()).await
            }
            (Method::POST, "/host/v1/durable/progress") => {
                crate::durable::serve_progress(self, scope, service, request.into_body()).await
            }
            (Method::POST, "/host/v1/durable/step/load") => {
                crate::durable::serve_step_load(self, scope, service, request.into_body()).await
            }
            (Method::POST, "/host/v1/durable/step/save") => {
                crate::durable::serve_step_save(self, scope, service, request.into_body()).await
            }
            (Method::POST, "/host/v1/durable/wait") => {
                crate::durable::serve_wait(self, scope, service, request.into_body()).await
            }
            (Method::POST, "/host/v1/durable/signal") => {
                crate::durable::serve_signal(self, scope, service, request.into_body()).await
            }
            (Method::POST, "/host/v1/durable/wake") => crate::durable::serve_wake(self).await,
            (Method::POST, "/host/v1/durable/stage") => {
                #[derive(serde::Deserialize)]
                #[serde(deny_unknown_fields)]
                struct DurableStageCall {
                    client: String,
                    input: Box<RawValue>,
                    #[serde(default)]
                    ttl_seconds: Option<u32>,
                }
                let raw = read(request.into_body(), MAX_METADATA)
                    .await
                    .map_err(|_| Fault::invalid())?;
                let decoded: DurableStageCall =
                    serde_json::from_slice(&raw).map_err(|_| Fault::invalid())?;
                let client = service
                    .clients
                    .get(&decoded.client)
                    .filter(|client| client.enqueue)
                    .ok_or_else(Fault::forbidden)?;
                let (owner, binding) =
                    self.binding(&client.binding).ok_or_else(Fault::forbidden)?;
                if binding.visibility == "package" && owner.module != service.module {
                    return Err(Fault::forbidden());
                }
                let input =
                    values::parse(decoded.input.get().as_bytes()).map_err(|_| Fault::invalid())?;
                let mut call = scope.call.clone();
                call.cancel = scope.cancel.child_token();
                match self
                    .dispatch_stage(&call, owner, binding, input, decoded.ttl_seconds)
                    .await
                {
                    Ok(output) => {
                        let mut reply = json_reply(StatusCode::OK, &json!({"output": output}));
                        header(reply.headers_mut(), "cache-control", "no-store");
                        Ok(reply)
                    }
                    Err(fault) => Ok(json_reply(
                        StatusCode::OK,
                        &json!({"error": {
                            "kind": "error", "message": fault.message, "code": fault.code, "meta": fault.details,
                        }}),
                    )),
                }
            }
            (Method::POST, "/host/v1/crypto/seal") => {
                crate::crypto::serve_seal(self, scope, service, request.into_body()).await
            }
            (Method::POST, "/host/v1/crypto/open") => {
                crate::crypto::serve_open(self, scope, service, request.into_body()).await
            }
            (Method::POST, "/host/v1/egress/fetch") => {
                crate::egress::serve_fetch(self, scope, service, request.into_body()).await
            }
            (Method::POST, "/host/v1/audit") => {
                crate::audit::serve_record(self, scope, service, request.into_body()).await
            }
            (Method::GET, "/host/v1/audit") => {
                crate::audit::serve_query(self, scope, request.uri().query()).await
            }
            (Method::GET, "/host/v1/telemetry/summary") => {
                crate::telemetry_summary::serve_summary(self, scope, request.uri().query()).await
            }
            (Method::GET, path)
                if path == "/host/v1/flight-recorder"
                    || path.starts_with("/host/v1/flight-recorder/") =>
            {
                crate::flight_recorder::serve_host_capability(self, scope, path).await
            }
            (Method::POST, "/host/v1/binding/invoke" | "/host/v1/durable/enqueue") => {
                let enqueue = path.ends_with("/enqueue");
                let input = read(request.into_body(), MAX_METADATA)
                    .await
                    .map_err(|_| Fault::invalid())?;
                let decoded: BindingCall<String> =
                    serde_json::from_slice(&input).map_err(|_| Fault::invalid())?;
                let client = service
                    .clients
                    .get(&decoded.client)
                    .filter(|client| client.enqueue == enqueue)
                    .ok_or_else(Fault::forbidden)?;
                let (owner, binding) =
                    self.binding(&client.binding).ok_or_else(Fault::forbidden)?;
                if binding.visibility == "package" && owner.module != service.module {
                    return Err(Fault::forbidden());
                }
                let input =
                    values::parse(decoded.input.get().as_bytes()).map_err(|_| Fault::invalid())?;
                let mut call = scope.call.clone();
                call.cancel = scope.cancel.child_token();
                let started = Instant::now();
                match self.dispatch(&call, owner, binding, input).await {
                    Ok(outcome) if !outcome.is_streamed() => {
                        scope
                            .call
                            .transcript
                            .lock()
                            .expect("capability transcript mutex")
                            .record_binding(&client.binding, enqueue, None, started.elapsed());
                        let output = if enqueue {
                            outcome.payload
                        } else {
                            outcome.json()
                        };
                        Ok(json_reply(StatusCode::OK, &json!({"output": output})))
                    }
                    Ok(_) => {
                        scope
                            .call
                            .transcript
                            .lock()
                            .expect("capability transcript mutex")
                            .record_binding(
                                &client.binding,
                                enqueue,
                                Some("streamed_internal_binding"),
                                started.elapsed(),
                            );
                        Err(Fault::internal("internal binding returned a stream"))
                    }
                    Err(fault) => {
                        scope
                            .call
                            .transcript
                            .lock()
                            .expect("capability transcript mutex")
                            .record_binding(
                                &client.binding,
                                enqueue,
                                Some(fault.code),
                                started.elapsed(),
                            );
                        Ok(json_reply(
                            StatusCode::OK,
                            &json!({"error": {
                                "kind": "error", "message": fault.message, "code": fault.code, "meta": fault.details,
                            }}),
                        ))
                    }
                }
            }
            (Method::GET, "/host/v1/config/snapshot") => {
                let keys = self
                    .bundle
                    .programs
                    .iter()
                    .find(|program| program.service == service.address || program.covers_service(&service.address))
                    .map(|program| program.config_keys.as_slice())
                    .unwrap_or_default();
                let snapshot = project_snapshot(&self.configuration, &service.address, keys);
                if snapshot.is_null() {
                    return Ok(empty(StatusCode::NOT_FOUND));
                }
                let mut response = json_reply(StatusCode::OK, &snapshot);
                header(response.headers_mut(), "cache-control", "no-store");
                Ok(response)
            }
            (Method::POST, "/host/v1/telemetry") => {
                let input = read(request.into_body(), 64 << 10)
                    .await
                    .map_err(|_| Fault::invalid())?;
                let accepted = self
                    .telemetry
                    .worker(scope, service, &input)
                    .map_err(|_| Fault::invalid())?;
                Ok(json_reply(StatusCode::OK, &json!({"accepted": accepted})))
            }
            (_, path) if path.starts_with("/host/v1/storage/") => {
                let method = request.method().as_str().to_owned();
                let storage_target = path.to_owned();
                let started = Instant::now();
                let res = crate::storage::serve(self, request, scope, service).await;
                let duration = started.elapsed();
                match &res {
                    Ok(reply) => {
                        scope
                            .call
                            .transcript
                            .lock()
                            .expect("capability transcript mutex")
                            .record_storage(
                                &method,
                                &storage_target,
                                Some(reply.status().as_u16()),
                                None,
                                duration,
                            );
                    }
                    Err(fault) => {
                        scope
                            .call
                            .transcript
                            .lock()
                            .expect("capability transcript mutex")
                            .record_storage(
                                &method,
                                &storage_target,
                                Some(fault.status.as_u16()),
                                Some(fault.code),
                                duration,
                            );
                    }
                }
                res
            }
            (Method::POST, "/host/v1/connections/token") => {
                let bad_request =
                    || Fault::new(400, "invalid_argument", "invalid connection request");
                let raw = read(request.into_body(), 8 << 10)
                    .await
                    .map_err(|_| bad_request())?;
                let input = serde_json::from_slice(&raw).map_err(|_| bad_request())?;
                let token = crate::connections::token(self, scope, input).await?;
                let mut reply = json_reply(StatusCode::OK, &json!({"token": token}));
                header(reply.headers_mut(), "cache-control", "no-store");
                Ok(reply)
            }
            _ => Ok(empty(StatusCode::NOT_FOUND)),
        }
    }
}

#[path = "control.rs"]
mod control;
#[cfg(test)]
use control::forward_invocation_authorization;

/// Maps a binding dispatch result to its declarative audit outcome label.
/// For durable `enqueue` and `wait`, job creation records `"accepted"`
/// atomically in the same PostgreSQL transaction as `INSERT INTO durable_jobs`
/// with the new job's `execution_id`, and terminal outcomes are recorded
/// atomically by the durable runner — so only pre-enqueue rejections and wait
/// timeouts are audited here.
pub(crate) fn classify_dispatch_audit_outcome(
    outcome: &Result<Outcome, Fault>,
    call: &Call,
    is_durable: bool,
    durable_delivery: &str,
) -> Option<(&'static str, Option<String>)> {
    match outcome {
        Ok(_) if is_durable => None,
        Ok(out) if out.kind == "result" => Some(("success", Some(out.name.clone()))),
        Ok(out) => Some(("error", Some(out.name.clone()))),
        Err(fault)
            if matches!(
                fault.status,
                StatusCode::FORBIDDEN | StatusCode::UNAUTHORIZED
            ) =>
        {
            Some(("denied", Some(fault.code.to_owned())))
        }
        Err(fault)
            if fault.code == "deadline_exceeded" || fault.code == "dispatch.wait_timeout" =>
        {
            let label = if call.cancel.is_cancelled()
                && call.resolved_cancel_cause() == CancelCause::Cancel
            {
                "canceled"
            } else {
                "timeout"
            };
            Some((label, Some(fault.code.to_owned())))
        }
        Err(fault)
            if is_durable
                && durable_delivery == "wait"
                && fault.code == "system.internal"
                && fault.cause.as_deref() == Some("durable execution failed") =>
        {
            None
        }
        Err(fault) => Some(("failure", Some(fault.code.to_owned()))),
    }
}

pub(crate) fn authorized(headers: &HeaderMap, expected: &str) -> bool {
    let mut supplied = headers.get_all("authorization").iter();
    supplied
        .next()
        .is_some_and(|value| bool::from(value.as_bytes().ct_eq(expected.as_bytes())))
        && supplied.next().is_none()
}

fn worker_invocation_metadata(
    telemetry: &telemetry::Sink,
    call: &Call,
    service: &Service,
    endpoint: &str,
    mode: &str,
) -> Value {
    let mut metadata = json!({
        "caller_binding": call.caller,
        "started": stamp(call.started),
        "parent_span_id": call.parent_span_id,
        "module": service.module,
        "service_name": service.name,
        "logs_enabled": telemetry.logs_enabled(call, service, endpoint),
        "request_type": if mode == "durable" { "durable-call" } else { "api-call" },
    });
    if let Some(workload) = &call.workload {
        metadata["auth_data_kind"] = json!("json");
        metadata["auth_data"] = workload.clone();
    } else if let Some(principal) = &call.principal {
        metadata["auth_data_kind"] = json!("scenery.auth.standard");
        metadata["auth_data"] = principal.data();
    }
    if let Some(request) = call.request.as_deref().and_then(Value::as_object) {
        for (member, value) in request {
            metadata[member.as_str()] = value.clone();
        }
    }
    if metadata.get("api").is_none() {
        metadata["api"] = json!({
            "exposed": false,
            "auth_required": call.principal_id().is_some(),
        });
    }
    if let Some(key) = call
        .cron_idempotency_key
        .as_deref()
        .filter(|value| !value.is_empty())
    {
        metadata["cron_idempotency_key"] = json!(key);
    }
    if let Some(branch_url) = call
        .test_branch_db_url
        .as_deref()
        .filter(|value| !value.is_empty())
    {
        metadata["test_branch_db_url"] = json!(branch_url);
    }
    metadata
}

#[cfg(test)]
#[path = "host_test.rs"]
mod tests;
