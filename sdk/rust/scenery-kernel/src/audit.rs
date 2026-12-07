//! Unified tenant-scoped audit log (`/host/v1/audit`) for both framework auth
//! events and application business events.
//!
//! Uses PostgreSQL (`scenery.audit_events`) when a database URL is configured,
//! and falls back to a bounded in-memory store in development/test mode when
//! no database is configured. Production fails closed if no database is
//! available.

use std::collections::VecDeque;
use std::sync::Mutex;

use anyhow::{Context, Result};
use base64::{Engine as _, engine::general_purpose::URL_SAFE_NO_PAD};
use hyper::{StatusCode, body::Incoming};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use time::OffsetDateTime;
use time::format_description::well_known::Rfc3339;
use tokio::sync::OnceCell;
use tokio_postgres::GenericClient;
use tokio_postgres::types::ToSql;

use crate::auth::Claims;
use crate::host::{Call, Fault, Host, Reply, Scope, header, json_reply, stamp};
use crate::plan::Service;
use crate::process::random_hex;
use crate::{transport, values};

const MAX_REQUEST_BYTES: usize = 64 << 10;
const MAX_METADATA_BYTES: usize = 32 << 10;
const MAX_FIELD_LEN: usize = 128;
const MAX_OUTCOME_LEN: usize = 64;
const MAX_IP_LEN: usize = 128;
const MAX_USER_AGENT_LEN: usize = 512;
const DEFAULT_LIMIT: usize = 50;
const MAX_LIMIT: usize = 200;
const MAX_OFFSET: usize = 100_000;
const MAX_MEMORY_EVENTS: usize = 10_000;

pub(crate) const AUDIT_SCHEMA_SQL: &str = r#"
CREATE SCHEMA IF NOT EXISTS scenery;

CREATE TABLE IF NOT EXISTS scenery.audit_events (
  id TEXT PRIMARY KEY,
  seq BIGSERIAL UNIQUE,
  tenant_id TEXT NOT NULL DEFAULT '',
  actor_id TEXT NOT NULL DEFAULT '',
  actor_type TEXT NOT NULL DEFAULT 'user',
  impersonator_id TEXT NOT NULL DEFAULT '',
  session_id TEXT NOT NULL DEFAULT '',
  category TEXT NOT NULL CHECK (category IN ('auth', 'app')),
  action TEXT NOT NULL,
  resource_type TEXT NOT NULL DEFAULT '',
  resource_id TEXT NOT NULL DEFAULT '',
  outcome TEXT NOT NULL DEFAULT 'success',
  service TEXT NOT NULL DEFAULT '',
  operation TEXT NOT NULL DEFAULT '',
  request_id TEXT NOT NULL DEFAULT '',
  trace_id TEXT NOT NULL DEFAULT '',
  client_ip TEXT NOT NULL DEFAULT '',
  user_agent TEXT NOT NULL DEFAULT '',
  metadata JSONB NOT NULL DEFAULT '{}'::jsonb,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS audit_events_tenant_created_idx
  ON scenery.audit_events (tenant_id, created_at DESC, seq DESC);

CREATE INDEX IF NOT EXISTS audit_events_tenant_category_idx
  ON scenery.audit_events (tenant_id, category, created_at DESC, seq DESC);

CREATE INDEX IF NOT EXISTS audit_events_tenant_action_idx
  ON scenery.audit_events (tenant_id, action, created_at DESC, seq DESC);

CREATE INDEX IF NOT EXISTS audit_events_tenant_actor_idx
  ON scenery.audit_events (tenant_id, actor_id, created_at DESC, seq DESC);

CREATE INDEX IF NOT EXISTS audit_events_tenant_resource_idx
  ON scenery.audit_events (tenant_id, resource_type, resource_id, created_at DESC, seq DESC);
"#;

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq)]
pub(crate) struct AuditEvent {
    pub id: String,
    pub tenant_id: String,
    pub actor_id: String,
    pub actor_type: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub impersonator_id: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub session_id: String,
    pub category: String,
    pub action: String,
    #[serde(default)]
    pub resource_type: String,
    #[serde(default)]
    pub resource_id: String,
    pub outcome: String,
    #[serde(default)]
    pub service: String,
    #[serde(default)]
    pub operation: String,
    #[serde(default)]
    pub request_id: String,
    #[serde(default)]
    pub trace_id: String,
    #[serde(default)]
    pub client_ip: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub user_agent: String,
    pub metadata: Value,
    pub created_at: String,
}

#[derive(Clone, Debug)]
struct StoredEvent {
    seq: i64,
    created_at_us: i64,
    event: AuditEvent,
}

#[derive(Default)]
struct MemoryAudit {
    next_seq: i64,
    events: VecDeque<StoredEvent>,
}

pub(crate) struct AuditStore {
    schema_ready: OnceCell<()>,
    memory: Mutex<MemoryAudit>,
}

impl AuditStore {
    pub(crate) fn new() -> Self {
        Self {
            schema_ready: OnceCell::new(),
            memory: Mutex::new(MemoryAudit::default()),
        }
    }

    pub(crate) async fn ensure_schema(&self) -> Result<()> {
        if crate::plan::resolve_app_database_url().is_err() {
            return Ok(());
        }
        self.schema_ready
            .get_or_try_init(|| async {
                let (mut client, _driver) = crate::durable::connect().await?;
                let tx = client
                    .transaction()
                    .await
                    .context("initialize audit schema")?;
                tx.execute(
                    "SELECT pg_advisory_xact_lock(hashtextextended('scenery.audit.store', 0))",
                    &[],
                )
                .await
                .context("lock audit schema")?;
                tx.batch_execute(AUDIT_SCHEMA_SQL)
                    .await
                    .context("create audit_events table")?;
                tx.commit().await.context("commit audit schema")?;
                Ok::<_, anyhow::Error>(())
            })
            .await?;
        Ok(())
    }

    pub(crate) fn mark_schema_ready(&self) {
        let _ = self.schema_ready.set(());
    }

    /// Inserts an audit event into PostgreSQL when configured, or into the
    /// bounded in-memory fallback when running in development/test mode without
    /// a database.
    pub(crate) async fn record(
        &self,
        host: &Host,
        mut event: AuditEvent,
    ) -> Result<AuditEvent, Fault> {
        if event.id.is_empty() {
            event.id = format!("aud_{}", random_hex::<16>().map_err(Fault::internal)?);
        }
        let now = OffsetDateTime::now_utc();
        if event.created_at.is_empty() {
            event.created_at = stamp(now);
        }
        if !event.metadata.is_object() {
            event.metadata = json!({});
        }

        if crate::plan::resolve_app_database_url().is_ok() {
            self.ensure_schema().await.map_err(Fault::internal)?;
            let conn = host
                .sessions
                .acquire()
                .await
                .map_err(|_| Fault::new(503, "unavailable", "audit database is unavailable"))?;
            let row = insert_row(&*conn, &event).await.map_err(Fault::internal)?;
            event.created_at = row.1;
            return Ok(event);
        }

        if !host.development {
            return Err(Fault::new(
                503,
                "unavailable",
                "audit database is unavailable",
            ));
        }

        let created_at_us = parse_timestamp_us(&event.created_at).unwrap_or_else(|| {
            (now.unix_timestamp_nanos() / 1_000) as i64
        });
        let mut mem = self.memory.lock().expect("audit memory mutex");
        mem.next_seq += 1;
        let seq = mem.next_seq;
        mem.events.push_back(StoredEvent {
            seq,
            created_at_us,
            event: event.clone(),
        });
        while mem.events.len() > MAX_MEMORY_EVENTS {
            mem.events.pop_front();
        }
        Ok(event)
    }

    pub(crate) async fn query(
        &self,
        host: &Host,
        filter: &AuditQuery,
    ) -> Result<AuditPage, Fault> {
        if crate::plan::resolve_app_database_url().is_ok() {
            self.ensure_schema().await.map_err(Fault::internal)?;
            let conn = host
                .sessions
                .acquire()
                .await
                .map_err(|_| Fault::new(503, "unavailable", "audit database is unavailable"))?;
            return query_postgres(&*conn, filter)
                .await
                .map_err(Fault::internal);
        }

        if !host.development {
            return Err(Fault::new(
                503,
                "unavailable",
                "audit database is unavailable",
            ));
        }

        let mem = self.memory.lock().expect("audit memory mutex");
        Ok(query_memory(&mem, filter))
    }
}

/// Inserts a unified auth audit row inside an existing PostgreSQL transaction
/// or connection (called by `browser_auth::audit`).
pub(crate) async fn insert_auth_event(
    db: &impl GenericClient,
    event_name: &str,
    claims: &Claims,
    ip_hash: &str,
    user_agent: &str,
    metadata: &Value,
) -> Result<()> {
    let id = format!("aud_{}", random_hex::<16>()?);
    let actor_type = if claims.superadmin && claims.operator_mode {
        "operator"
    } else if claims.auth_method == "api_key" {
        "api_key"
    } else {
        "user"
    };
    let actor_id = if !claims.user.is_empty() {
        claims.user.as_str()
    } else {
        claims.actor.as_str()
    };
    let outcome = if event_name.ends_with("_failed") || event_name.ends_with("_denied") {
        "failure"
    } else {
        "success"
    };
    let resource_id = if !claims.user.is_empty() {
        claims.user.as_str()
    } else {
        claims.session.as_str()
    };
    let meta = if metadata.is_object() {
        metadata.clone()
    } else {
        json!({})
    };
    let event = AuditEvent {
        id,
        tenant_id: claims.tenant.clone(),
        actor_id: actor_id.to_owned(),
        actor_type: actor_type.to_owned(),
        impersonator_id: claims.actor.clone(),
        session_id: claims.session.clone(),
        category: "auth".to_owned(),
        action: event_name.to_owned(),
        resource_type: "auth".to_owned(),
        resource_id: resource_id.to_owned(),
        outcome: outcome.to_owned(),
        service: "scenery/auth".to_owned(),
        operation: event_name.to_owned(),
        request_id: String::new(),
        trace_id: String::new(),
        client_ip: ip_hash.to_owned(),
        user_agent: truncate_utf8(user_agent, MAX_USER_AGENT_LEN).to_owned(),
        metadata: meta,
        created_at: String::new(),
    };
    let _ = insert_row(db, &event).await?;
    Ok(())
}

async fn insert_row(db: &impl GenericClient, event: &AuditEvent) -> Result<(i64, String)> {
    let row = db
        .query_one(
            "INSERT INTO scenery.audit_events (
                id, tenant_id, actor_id, actor_type, impersonator_id, session_id,
                category, action, resource_type, resource_id, outcome,
                service, operation, request_id, trace_id, client_ip, user_agent, metadata
             ) VALUES (
                $1, $2, $3, $4, $5, $6,
                $7, $8, $9, $10, $11,
                $12, $13, $14, $15, $16, $17, $18
             )
             RETURNING seq, to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS.US\"Z\"')",
            &[
                &event.id,
                &event.tenant_id,
                &event.actor_id,
                &event.actor_type,
                &event.impersonator_id,
                &event.session_id,
                &event.category,
                &event.action,
                &event.resource_type,
                &event.resource_id,
                &event.outcome,
                &event.service,
                &event.operation,
                &event.request_id,
                &event.trace_id,
                &event.client_ip,
                &event.user_agent,
                &event.metadata,
            ],
        )
        .await
        .context("insert audit event")?;
    Ok((row.get(0), row.get(1)))
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct RecordRequest {
    #[serde(default)]
    tenant_id: String,
    #[serde(default)]
    actor_id: String,
    #[serde(default)]
    actor_type: String,
    #[serde(default)]
    category: String,
    action: String,
    #[serde(default)]
    resource_type: String,
    #[serde(default)]
    resource_id: String,
    #[serde(default)]
    outcome: String,
    #[serde(default)]
    metadata: Value,
    #[serde(default)]
    client_ip: String,
}

#[derive(Debug, Default)]
pub(crate) struct AuditQuery {
    pub tenant_id: Option<String>,
    pub category: Option<String>,
    pub action: Option<String>,
    pub actor_id: Option<String>,
    pub resource_type: Option<String>,
    pub resource_id: Option<String>,
    pub outcome: Option<String>,
    pub since_us: Option<i64>,
    pub until_us: Option<i64>,
    pub limit: usize,
    pub cursor: Option<(i64, i64)>,
    pub offset: usize,
}

#[derive(Debug, Serialize)]
pub(crate) struct AuditPage {
    pub events: Vec<AuditEvent>,
    pub has_more: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub next_cursor: Option<String>,
}

/// Handles `POST /host/v1/audit` from an active worker capability scope.
pub(crate) async fn serve_record(
    host: &Host,
    scope: &Scope,
    service: &Service,
    body: Incoming,
) -> Result<Reply, Fault> {
    let raw = transport::read(body, MAX_REQUEST_BYTES)
        .await
        .map_err(|_| Fault::new(400, "invalid_argument", "invalid audit event request"))?;
    let req: RecordRequest = serde_json::from_slice(&raw)
        .map_err(|_| Fault::new(400, "invalid_argument", "invalid audit event request"))?;

    let action = validate_required_token(&req.action, "action", MAX_FIELD_LEN)?;
    let category = match req.category.trim() {
        "" | "app" => "app",
        "auth" => "auth",
        _ => {
            return Err(Fault::new(
                400,
                "invalid_argument",
                "audit category must be 'app' or 'auth'",
            ));
        }
    };
    let outcome = match req.outcome.trim() {
        "" => "success",
        other => validate_token(other, "outcome", MAX_OUTCOME_LEN)?,
    };
    let resource_type = validate_optional_token(&req.resource_type, "resource_type", MAX_FIELD_LEN)?;
    let resource_id = validate_optional_token(&req.resource_id, "resource_id", MAX_FIELD_LEN)?;
    let requested_tenant = validate_optional_token(&req.tenant_id, "tenant_id", MAX_FIELD_LEN)?;
    let requested_actor = validate_optional_token(&req.actor_id, "actor_id", MAX_FIELD_LEN)?;
    let client_ip = if req.client_ip.trim().is_empty() {
        extract_call_client_ip(&scope.call)
    } else {
        validate_optional_token(&req.client_ip, "client_ip", MAX_IP_LEN)?.to_owned()
    };

    let operator = is_operator(&scope.call);
    let tenant_id = resolve_write_tenant(&scope.call, requested_tenant, operator)?;
    let actor_id = resolve_write_actor(&scope.call, service, requested_actor, operator)?;
    let actor_type = resolve_actor_type(&scope.call, &req.actor_type)?;

    let metadata = match req.metadata {
        Value::Null => json!({}),
        Value::Object(map) => {
            let obj = Value::Object(map);
            if obj.to_string().len() > MAX_METADATA_BYTES {
                return Err(Fault::new(
                    400,
                    "invalid_argument",
                    "audit metadata exceeds maximum size of 32 KiB",
                ));
            }
            obj
        }
        _ => {
            return Err(Fault::new(
                400,
                "invalid_argument",
                "audit metadata must be a JSON object",
            ));
        }
    };

    let impersonator_id = scope
        .call
        .principal
        .as_ref()
        .map(|p| p.actor.clone())
        .unwrap_or_default();
    let session_id = scope
        .call
        .principal
        .as_ref()
        .map(|p| p.session.clone())
        .unwrap_or_default();

    let event = AuditEvent {
        id: String::new(),
        tenant_id,
        actor_id,
        actor_type: actor_type.to_owned(),
        impersonator_id,
        session_id,
        category: category.to_owned(),
        action: action.to_owned(),
        resource_type: resource_type.to_owned(),
        resource_id: resource_id.to_owned(),
        outcome: outcome.to_owned(),
        service: service.address.clone(),
        operation: scope.operation.clone(),
        request_id: scope.call.invocation_id.clone(),
        trace_id: scope.call.trace_id.clone(),
        client_ip,
        user_agent: extract_call_user_agent(&scope.call),
        metadata,
        created_at: String::new(),
    };

    let saved = host.audit.record(host, event).await?;
    let payload = serde_json::to_value(&saved).map_err(Fault::internal)?;
    let mut reply = json_reply(StatusCode::OK, &payload);
    header(reply.headers_mut(), "cache-control", "no-store");
    Ok(reply)
}

/// Handles `GET /host/v1/audit` from an active worker capability scope.
pub(crate) async fn serve_query(
    host: &Host,
    scope: &Scope,
    raw_query: Option<&str>,
) -> Result<Reply, Fault> {
    let params = values::query_pairs(raw_query);
    let get = |key: &str| -> Option<&str> {
        params
            .get(key)
            .and_then(|vals| vals.first())
            .map(String::as_str)
            .map(str::trim)
            .filter(|v| !v.is_empty())
    };

    let operator = is_operator(&scope.call);
    let requested_tenant = match get("tenant_id") {
        Some(t) => Some(validate_token(t, "tenant_id", MAX_FIELD_LEN)?),
        None => None,
    };
    let tenant_id = resolve_query_tenant(&scope.call, requested_tenant, operator)?;

    let category = match get("category") {
        Some("app") => Some("app".to_owned()),
        Some("auth") => Some("auth".to_owned()),
        Some(_) => {
            return Err(Fault::new(
                400,
                "invalid_argument",
                "audit category must be 'app' or 'auth'",
            ));
        }
        None => None,
    };
    let action = get("action")
        .map(|v| validate_token(v, "action", MAX_FIELD_LEN).map(str::to_owned))
        .transpose()?;
    let actor_id = get("actor_id")
        .map(|v| validate_token(v, "actor_id", MAX_FIELD_LEN).map(str::to_owned))
        .transpose()?;
    let resource_type = get("resource_type")
        .map(|v| validate_token(v, "resource_type", MAX_FIELD_LEN).map(str::to_owned))
        .transpose()?;
    let resource_id = get("resource_id")
        .map(|v| validate_token(v, "resource_id", MAX_FIELD_LEN).map(str::to_owned))
        .transpose()?;
    let outcome = get("outcome")
        .map(|v| validate_token(v, "outcome", MAX_OUTCOME_LEN).map(str::to_owned))
        .transpose()?;

    let since_us = match get("since") {
        Some(raw) => Some(parse_timestamp_us(raw).ok_or_else(|| {
            Fault::new(400, "invalid_argument", "since must be an RFC3339 timestamp")
        })?),
        None => None,
    };
    let until_us = match get("until") {
        Some(raw) => Some(parse_timestamp_us(raw).ok_or_else(|| {
            Fault::new(400, "invalid_argument", "until must be an RFC3339 timestamp")
        })?),
        None => None,
    };

    let limit = match get("limit") {
        Some(raw) => {
            let parsed = raw.parse::<usize>().map_err(|_| {
                Fault::new(400, "invalid_argument", "limit must be a positive integer")
            })?;
            if parsed == 0 || parsed > MAX_LIMIT {
                return Err(Fault::new(
                    400,
                    "invalid_argument",
                    "limit must be between 1 and 200",
                ));
            }
            parsed
        }
        None => DEFAULT_LIMIT,
    };

    let cursor = match get("cursor") {
        Some(raw) => Some(decode_cursor(raw).ok_or_else(|| {
            Fault::new(400, "invalid_argument", "cursor is invalid")
        })?),
        None => None,
    };
    let offset = match get("offset") {
        Some(raw) => {
            let parsed = raw.parse::<usize>().map_err(|_| {
                Fault::new(400, "invalid_argument", "offset must be a non-negative integer")
            })?;
            if parsed > MAX_OFFSET {
                return Err(Fault::new(
                    400,
                    "invalid_argument",
                    "offset exceeds maximum supported range",
                ));
            }
            parsed
        }
        None => 0,
    };
    if cursor.is_some() && offset > 0 {
        return Err(Fault::new(
            400,
            "invalid_argument",
            "cursor and offset cannot be combined",
        ));
    }

    let filter = AuditQuery {
        tenant_id,
        category,
        action,
        actor_id,
        resource_type,
        resource_id,
        outcome,
        since_us,
        until_us,
        limit,
        cursor,
        offset,
    };
    let page = host.audit.query(host, &filter).await?;
    let payload = serde_json::to_value(&page).map_err(Fault::internal)?;
    let mut reply = json_reply(StatusCode::OK, &payload);
    header(reply.headers_mut(), "cache-control", "no-store");
    Ok(reply)
}

/// Records an automatic audit event for an operation declared with `audit = true`.
#[allow(clippy::too_many_arguments)]
pub(crate) async fn record_operation_audit(
    host: &Host,
    call: &Call,
    service: &Service,
    operation_address: &str,
    binding_address: &str,
    delivery: &str,
    input: &Value,
    outcome: &str,
    outcome_detail: Option<&str>,
) {
    let short_op = operation_address
        .rsplit('/')
        .next()
        .unwrap_or(operation_address);
    let action = format!("{}.{}", service.name, short_op);
    let tenant_id = call_tenant_id(call).unwrap_or_default().to_owned();
    let actor_id = call
        .principal_id()
        .filter(|id| !id.is_empty())
        .unwrap_or(service.address.as_str())
        .to_owned();
    let actor_type = default_actor_type(call).to_owned();
    let impersonator_id = call
        .principal
        .as_ref()
        .map(|p| p.actor.clone())
        .unwrap_or_default();
    let session_id = call
        .principal
        .as_ref()
        .map(|p| p.session.clone())
        .unwrap_or_default();
    let resource_id = input
        .as_object()
        .and_then(|obj| obj.get("id").and_then(Value::as_str))
        .map(str::trim)
        .filter(|id| !id.is_empty() && id.len() <= MAX_FIELD_LEN && !id.chars().any(char::is_control))
        .unwrap_or_default()
        .to_owned();

    let mut metadata = json!({
        "binding": binding_address,
        "delivery": delivery,
        "method": call.method,
        "path": call.path,
        "declarative": true,
    });
    if let Some(detail) = outcome_detail.filter(|d| !d.is_empty()) {
        metadata["detail"] = json!(detail);
    }

    let event = AuditEvent {
        id: String::new(),
        tenant_id,
        actor_id,
        actor_type,
        impersonator_id,
        session_id,
        category: "app".to_owned(),
        action,
        resource_type: service.name.clone(),
        resource_id,
        outcome: outcome.to_owned(),
        service: service.address.clone(),
        operation: operation_address.to_owned(),
        request_id: call.invocation_id.clone(),
        trace_id: call.trace_id.clone(),
        client_ip: extract_call_client_ip(call),
        user_agent: extract_call_user_agent(call),
        metadata,
        created_at: String::new(),
    };

    if let Err(fault) = host.audit.record(host, event).await {
        eprintln!(
            "declarative operation audit failed for {operation_address}: {}",
            fault.code
        );
        host.record_runtime_fault("audit", operation_address, fault.code)
            .await;
    }
}

pub(crate) fn is_operator(call: &Call) -> bool {
    call.workload.is_none()
        && call
            .principal
            .as_ref()
            .is_some_and(|p| p.superadmin && p.operator_mode)
}

fn call_tenant_id(call: &Call) -> Option<&str> {
    if let Some(principal) = call.principal.as_ref() {
        let tenant = principal.tenant.trim();
        if !tenant.is_empty() {
            return Some(tenant);
        }
    }
    if let Some(workload) = call.workload.as_ref()
        && let Some(tenant) = workload["tenant_id"]
            .as_str()
            .map(str::trim)
            .filter(|t| !t.is_empty())
    {
        return Some(tenant);
    }
    None
}

fn resolve_write_tenant(
    call: &Call,
    requested: &str,
    operator: bool,
) -> Result<String, Fault> {
    if let Some(bound_tenant) = call_tenant_id(call) {
        if !requested.is_empty() && requested != bound_tenant && !operator {
            return Err(Fault::new(
                403,
                "permission_denied",
                "cannot override authenticated tenant for audit event",
            ));
        }
        return Ok(if !requested.is_empty() && operator {
            requested.to_owned()
        } else {
            bound_tenant.to_owned()
        });
    }
    if !requested.is_empty() {
        return Ok(requested.to_owned());
    }
    if operator {
        return Ok(String::new());
    }
    Err(Fault::new(
        403,
        "permission_denied",
        "tenant_id is required to record an audit event",
    ))
}

fn resolve_write_actor(
    call: &Call,
    service: &Service,
    requested: &str,
    operator: bool,
) -> Result<String, Fault> {
    if let Some(principal) = call.principal.as_ref() {
        let bound_actor = principal.user.trim();
        if !bound_actor.is_empty() {
            if !requested.is_empty() && requested != bound_actor && !operator {
                return Err(Fault::new(
                    403,
                    "permission_denied",
                    "cannot override authenticated actor for audit event",
                ));
            }
            return Ok(if !requested.is_empty() && operator {
                requested.to_owned()
            } else {
                bound_actor.to_owned()
            });
        }
    }
    if !requested.is_empty() {
        return Ok(requested.to_owned());
    }
    Ok(call
        .principal_id()
        .filter(|id| !id.is_empty())
        .unwrap_or(service.address.as_str())
        .to_owned())
}

fn resolve_query_tenant(
    call: &Call,
    requested: Option<&str>,
    operator: bool,
) -> Result<Option<String>, Fault> {
    if operator {
        return Ok(requested.map(str::to_owned));
    }
    if let Some(bound_tenant) = call_tenant_id(call) {
        if let Some(req) = requested
            && req != bound_tenant
        {
            return Err(Fault::new(
                403,
                "permission_denied",
                "cannot query audit events for another tenant",
            ));
        }
        return Ok(Some(bound_tenant.to_owned()));
    }
    // Authenticated principal without a tenant cannot query cross-tenant logs.
    if call.principal.is_some() {
        return Err(Fault::new(
            403,
            "permission_denied",
            "tenant scope is required to query audit events",
        ));
    }
    // Background / internal service invocations without a user session must
    // supply an explicit tenant_id so unscoped cross-tenant reads remain
    // operator-only.
    match requested {
        Some(req) => Ok(Some(req.to_owned())),
        None => Err(Fault::new(
            403,
            "permission_denied",
            "tenant_id is required to query audit events",
        )),
    }
}

fn default_actor_type(call: &Call) -> &'static str {
    if let Some(principal) = call.principal.as_ref() {
        if principal.superadmin && principal.operator_mode {
            "operator"
        } else if principal.auth_method == "api_key" {
            "api_key"
        } else {
            "user"
        }
    } else if call.workload.is_some() {
        "workload"
    } else {
        "service"
    }
}

fn resolve_actor_type<'a>(call: &Call, requested: &'a str) -> Result<&'a str, Fault> {
    let trimmed = requested.trim();
    if trimmed.is_empty() {
        return Ok(default_actor_type(call));
    }
    match trimmed {
        "user" | "api_key" | "service" | "workload" | "system" | "operator" => Ok(trimmed),
        _ => Err(Fault::new(
            400,
            "invalid_argument",
            "audit actor_type must be one of user, api_key, service, workload, system, operator",
        )),
    }
}

fn validate_required_token<'a>(
    raw: &'a str,
    _field: &str,
    max_len: usize,
) -> Result<&'a str, Fault> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return Err(Fault::new(
            400,
            "invalid_argument",
            "audit action is required",
        ));
    }
    validate_token(trimmed, _field, max_len)
}

fn validate_optional_token<'a>(
    raw: &'a str,
    field: &str,
    max_len: usize,
) -> Result<&'a str, Fault> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return Ok("");
    }
    validate_token(trimmed, field, max_len)
}

fn validate_token<'a>(trimmed: &'a str, _field: &str, max_len: usize) -> Result<&'a str, Fault> {
    if trimmed.len() > max_len || trimmed.chars().any(char::is_control) {
        return Err(Fault::new(
            400,
            "invalid_argument",
            "audit field is invalid or exceeds maximum length",
        ));
    }
    Ok(trimmed)
}

fn extract_call_client_ip(call: &Call) -> String {
    let Some(headers) = call
        .request
        .as_deref()
        .and_then(|req| req.get("headers"))
        .and_then(Value::as_object)
    else {
        return String::new();
    };
    for key in ["x-forwarded-for", "x-real-ip"] {
        if let Some(first) = headers
            .get(key)
            .and_then(Value::as_array)
            .and_then(|arr| arr.first())
            .and_then(Value::as_str)
        {
            let candidate = first.split(',').next().unwrap_or_default().trim();
            if !candidate.is_empty() && candidate.len() <= MAX_IP_LEN && !candidate.chars().any(char::is_control) {
                return candidate.to_owned();
            }
        }
    }
    String::new()
}

fn extract_call_user_agent(call: &Call) -> String {
    let Some(headers) = call
        .request
        .as_deref()
        .and_then(|req| req.get("headers"))
        .and_then(Value::as_object)
    else {
        return String::new();
    };
    headers
        .get("user-agent")
        .and_then(Value::as_array)
        .and_then(|arr| arr.first())
        .and_then(Value::as_str)
        .map(str::trim)
        .map(|ua| truncate_utf8(ua, MAX_USER_AGENT_LEN).to_owned())
        .unwrap_or_default()
}

fn truncate_utf8(input: &str, max_bytes: usize) -> &str {
    if input.len() <= max_bytes {
        return input;
    }
    let mut end = max_bytes;
    while end > 0 && !input.is_char_boundary(end) {
        end -= 1;
    }
    &input[..end]
}

fn parse_timestamp_us(raw: &str) -> Option<i64> {
    let parsed = OffsetDateTime::parse(raw, &Rfc3339).ok()?;
    i64::try_from(parsed.unix_timestamp_nanos() / 1_000).ok()
}

fn encode_cursor(created_at_us: i64, seq: i64) -> String {
    URL_SAFE_NO_PAD.encode(format!("{created_at_us}:{seq}"))
}

fn decode_cursor(raw: &str) -> Option<(i64, i64)> {
    let bytes = URL_SAFE_NO_PAD.decode(raw).ok()?;
    let text = std::str::from_utf8(&bytes).ok()?;
    let (ts, seq) = text.split_once(':')?;
    Some((ts.parse::<i64>().ok()?, seq.parse::<i64>().ok()?))
}

fn query_memory(mem: &MemoryAudit, filter: &AuditQuery) -> AuditPage {
    let mut matching: Vec<&StoredEvent> = mem
        .events
        .iter()
        .filter(|stored| {
            let ev = &stored.event;
            if let Some(tenant) = &filter.tenant_id
                && &ev.tenant_id != tenant
            {
                return false;
            }
            if let Some(category) = &filter.category
                && &ev.category != category
            {
                return false;
            }
            if let Some(action) = &filter.action
                && &ev.action != action
            {
                return false;
            }
            if let Some(actor_id) = &filter.actor_id
                && &ev.actor_id != actor_id
            {
                return false;
            }
            if let Some(resource_type) = &filter.resource_type
                && &ev.resource_type != resource_type
            {
                return false;
            }
            if let Some(resource_id) = &filter.resource_id
                && &ev.resource_id != resource_id
            {
                return false;
            }
            if let Some(outcome) = &filter.outcome
                && &ev.outcome != outcome
            {
                return false;
            }
            if let Some(since_us) = filter.since_us
                && stored.created_at_us < since_us
            {
                return false;
            }
            if let Some(until_us) = filter.until_us
                && stored.created_at_us > until_us
            {
                return false;
            }
            if let Some((cursor_us, cursor_seq)) = filter.cursor
                && (stored.created_at_us, stored.seq) >= (cursor_us, cursor_seq)
            {
                return false;
            }
            true
        })
        .collect();

    matching.sort_by(|a, b| {
        b.created_at_us
            .cmp(&a.created_at_us)
            .then_with(|| b.seq.cmp(&a.seq))
    });

    let skip = if filter.cursor.is_some() {
        0
    } else {
        filter.offset
    };
    let mut slice: Vec<&StoredEvent> = matching
        .into_iter()
        .skip(skip)
        .take(filter.limit + 1)
        .collect();
    let has_more = slice.len() > filter.limit;
    if has_more {
        slice.pop();
    }
    let next_cursor = if has_more {
        slice
            .last()
            .map(|last| encode_cursor(last.created_at_us, last.seq))
    } else {
        None
    };
    AuditPage {
        events: slice.into_iter().map(|s| s.event.clone()).collect(),
        has_more,
        next_cursor,
    }
}

async fn query_postgres(db: &impl GenericClient, filter: &AuditQuery) -> Result<AuditPage> {
    let mut conditions: Vec<String> = Vec::new();
    let mut params: Vec<Box<dyn ToSql + Sync + Send>> = Vec::new();
    let mut next_param = |val: Box<dyn ToSql + Sync + Send>| -> String {
        params.push(val);
        format!("${}", params.len())
    };

    if let Some(tenant) = &filter.tenant_id {
        let p = next_param(Box::new(tenant.clone()));
        conditions.push(format!("tenant_id = {p}"));
    }
    if let Some(category) = &filter.category {
        let p = next_param(Box::new(category.clone()));
        conditions.push(format!("category = {p}"));
    }
    if let Some(action) = &filter.action {
        let p = next_param(Box::new(action.clone()));
        conditions.push(format!("action = {p}"));
    }
    if let Some(actor_id) = &filter.actor_id {
        let p = next_param(Box::new(actor_id.clone()));
        conditions.push(format!("actor_id = {p}"));
    }
    if let Some(resource_type) = &filter.resource_type {
        let p = next_param(Box::new(resource_type.clone()));
        conditions.push(format!("resource_type = {p}"));
    }
    if let Some(resource_id) = &filter.resource_id {
        let p = next_param(Box::new(resource_id.clone()));
        conditions.push(format!("resource_id = {p}"));
    }
    if let Some(outcome) = &filter.outcome {
        let p = next_param(Box::new(outcome.clone()));
        conditions.push(format!("outcome = {p}"));
    }
    if let Some(since_us) = filter.since_us {
        let p = next_param(Box::new(since_us));
        conditions.push(format!(
            "created_at >= to_timestamp({p}::double precision / 1000000.0)"
        ));
    }
    if let Some(until_us) = filter.until_us {
        let p = next_param(Box::new(until_us));
        conditions.push(format!(
            "created_at <= to_timestamp({p}::double precision / 1000000.0)"
        ));
    }
    if let Some((cursor_us, cursor_seq)) = filter.cursor {
        let p_us = next_param(Box::new(cursor_us));
        let p_seq = next_param(Box::new(cursor_seq));
        conditions.push(format!(
            "(FLOOR(EXTRACT(EPOCH FROM created_at) * 1000000)::bigint, seq) < ({p_us}, {p_seq})"
        ));
    }

    let where_clause = if conditions.is_empty() {
        String::new()
    } else {
        format!("WHERE {}", conditions.join(" AND "))
    };
    let limit_param = next_param(Box::new((filter.limit + 1) as i64));
    let offset_clause = if filter.cursor.is_none() && filter.offset > 0 {
        let offset_param = next_param(Box::new(filter.offset as i64));
        format!(" OFFSET {offset_param}")
    } else {
        String::new()
    };

    let sql = format!(
        "SELECT id, seq, tenant_id, actor_id, actor_type, impersonator_id, session_id,
                category, action, resource_type, resource_id, outcome,
                service, operation, request_id, trace_id, client_ip, user_agent,
                metadata,
                to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS.US\"Z\"'),
                FLOOR(EXTRACT(EPOCH FROM created_at) * 1000000)::bigint
         FROM scenery.audit_events
         {where_clause}
         ORDER BY created_at DESC, seq DESC
         LIMIT {limit_param}{offset_clause}"
    );
    let refs: Vec<&(dyn ToSql + Sync)> = params
        .iter()
        .map(|p| &**p as &(dyn ToSql + Sync))
        .collect();
    let rows = db.query(&sql, &refs).await.context("query audit events")?;

    let has_more = rows.len() > filter.limit;
    let mut events = Vec::with_capacity(rows.len().min(filter.limit));
    let mut last_key = None;
    for row in rows.into_iter().take(filter.limit) {
        let seq: i64 = row.get(1);
        let created_at_us: i64 = row.get(20);
        last_key = Some((created_at_us, seq));
        events.push(AuditEvent {
            id: row.get(0),
            tenant_id: row.get(2),
            actor_id: row.get(3),
            actor_type: row.get(4),
            impersonator_id: row.get(5),
            session_id: row.get(6),
            category: row.get(7),
            action: row.get(8),
            resource_type: row.get(9),
            resource_id: row.get(10),
            outcome: row.get(11),
            service: row.get(12),
            operation: row.get(13),
            request_id: row.get(14),
            trace_id: row.get(15),
            client_ip: row.get(16),
            user_agent: row.get(17),
            metadata: row.get(18),
            created_at: row.get(19),
        });
    }
    let next_cursor = if has_more {
        last_key.map(|(us, seq)| encode_cursor(us, seq))
    } else {
        None
    };
    Ok(AuditPage {
        events,
        has_more,
        next_cursor,
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::host::{Mode, ScopeGuard};
    use crate::plan::Bundle;
    use tokio::sync::watch;
    use tokio_util::sync::CancellationToken;

    fn test_host(development: bool) -> Host {
        let (_tx, rx) = watch::channel(None);
        let bundle: Bundle = serde_json::from_value(json!({
            "version": 1,
            "contract_revision": "contract",
            "programs": [],
            "reports": {"schema_revision": "sha256:fixture", "producer_version": "test"},
            "host": {"Name": "audit-test", "Workers": []},
            "types": {},
            "host_config_keys": [],
        }))
        .unwrap();
        Host::new(
            bundle,
            Value::Null,
            Default::default(),
            "control".into(),
            if development {
                Mode::Test
            } else {
                Mode::Production
            },
            (
                CancellationToken::new(),
                crate::assistant::Gateway::new(None, None, &[]).unwrap(),
            ),
            rx,
        )
        .unwrap()
    }

    fn scope_with_claims(claims: Option<Claims>) -> Scope {
        let guard = ScopeGuard::test();
        let mut call = guard.scope.call.clone();
        call.principal = claims;
        Scope {
            call,
            service: "orders/service/orders".into(),
            operation: "orders/operation/create".into(),
            endpoint: "orders/binding/create".into(),
            token: "tok".into(),
            cancel: CancellationToken::new(),
        }
    }

    #[test]
    fn tenant_isolation_enforces_authenticated_tenant_and_allows_operator_override() {
        let user_scope = scope_with_claims(Some(Claims {
            user: "u1".into(),
            tenant: "t1".into(),
            session: "s1".into(),
            ..Claims::default()
        }));
        assert_eq!(
            resolve_write_tenant(&user_scope.call, "", false).ok(),
            Some("t1".into())
        );
        assert_eq!(
            resolve_write_tenant(&user_scope.call, "t1", false).ok(),
            Some("t1".into())
        );
        assert_eq!(
            resolve_write_tenant(&user_scope.call, "t2", false)
                .err()
                .unwrap()
                .status,
            StatusCode::FORBIDDEN
        );
        assert_eq!(
            resolve_query_tenant(&user_scope.call, None, false).ok(),
            Some(Some("t1".into()))
        );
        assert_eq!(
            resolve_query_tenant(&user_scope.call, Some("t2"), false)
                .err()
                .unwrap()
                .status,
            StatusCode::FORBIDDEN
        );

        let op_scope = scope_with_claims(Some(Claims {
            user: "admin".into(),
            tenant: "t1".into(),
            session: "s-op".into(),
            superadmin: true,
            operator_mode: true,
            ..Claims::default()
        }));
        assert!(is_operator(&op_scope.call));
        assert_eq!(
            resolve_write_tenant(&op_scope.call, "t2", true).ok(),
            Some("t2".into())
        );
        assert_eq!(
            resolve_query_tenant(&op_scope.call, None, true).ok(),
            Some(None)
        );
        assert_eq!(
            resolve_query_tenant(&op_scope.call, Some("t2"), true).ok(),
            Some(Some("t2".into()))
        );

        // Background call with no principal must pass an explicit tenant_id.
        let bg_scope = scope_with_claims(None);
        assert_eq!(
            resolve_query_tenant(&bg_scope.call, None, false)
                .err()
                .unwrap()
                .status,
            StatusCode::FORBIDDEN
        );
        assert_eq!(
            resolve_query_tenant(&bg_scope.call, Some("t9"), false).ok(),
            Some(Some("t9".into()))
        );
    }

    #[tokio::test]
    async fn memory_audit_store_filters_paginates_and_isolates_tenants() {
        let host = test_host(true);
        let mk = |tenant: &str, category: &str, action: &str, actor: &str, res_id: &str| {
            AuditEvent {
                id: String::new(),
                tenant_id: tenant.into(),
                actor_id: actor.into(),
                actor_type: "user".into(),
                impersonator_id: String::new(),
                session_id: String::new(),
                category: category.into(),
                action: action.into(),
                resource_type: "project".into(),
                resource_id: res_id.into(),
                outcome: "success".into(),
                service: "projects/service/projects".into(),
                operation: "projects/operation/update".into(),
                request_id: "req-1".into(),
                trace_id: "trace-1".into(),
                client_ip: "10.0.0.1".into(),
                user_agent: String::new(),
                metadata: json!({"k": "v"}),
                created_at: String::new(),
            }
        };

        host.audit
            .record(&host, mk("t1", "auth", "login_email", "u1", "u1"))
            .await
            .ok()
            .unwrap();
        host.audit
            .record(&host, mk("t1", "app", "project.created", "u1", "p1"))
            .await
            .ok()
            .unwrap();
        host.audit
            .record(&host, mk("t2", "app", "project.created", "u2", "p2"))
            .await
            .ok()
            .unwrap();
        host.audit
            .record(&host, mk("t1", "app", "project.deleted", "u3", "p1"))
            .await
            .ok()
            .unwrap();

        // Tenant t1 never sees t2 events.
        let t1_all = host
            .audit
            .query(
                &host,
                &AuditQuery {
                    tenant_id: Some("t1".into()),
                    limit: 10,
                    ..Default::default()
                },
            )
            .await
            .ok()
            .unwrap();
        assert_eq!(t1_all.events.len(), 3);
        assert!(t1_all.events.iter().all(|e| e.tenant_id == "t1"));
        assert_eq!(t1_all.events[0].action, "project.deleted");
        assert_eq!(t1_all.events[2].action, "login_email");

        // Filter by category and resource_id.
        let t1_auth = host
            .audit
            .query(
                &host,
                &AuditQuery {
                    tenant_id: Some("t1".into()),
                    category: Some("auth".into()),
                    limit: 10,
                    ..Default::default()
                },
            )
            .await
            .ok()
            .unwrap();
        assert_eq!(t1_auth.events.len(), 1);
        assert_eq!(t1_auth.events[0].action, "login_email");

        // Cursor pagination across t1 events (limit = 2).
        let page1 = host
            .audit
            .query(
                &host,
                &AuditQuery {
                    tenant_id: Some("t1".into()),
                    limit: 2,
                    ..Default::default()
                },
            )
            .await
            .ok()
            .unwrap();
        assert_eq!(page1.events.len(), 2);
        assert!(page1.has_more);
        let cursor = decode_cursor(page1.next_cursor.as_deref().unwrap()).unwrap();

        let page2 = host
            .audit
            .query(
                &host,
                &AuditQuery {
                    tenant_id: Some("t1".into()),
                    limit: 2,
                    cursor: Some(cursor),
                    ..Default::default()
                },
            )
            .await
            .ok()
            .unwrap();
        assert_eq!(page2.events.len(), 1);
        assert!(!page2.has_more);
        assert!(page2.next_cursor.is_none());
        assert_eq!(page2.events[0].action, "login_email");

        // Offset pagination works too.
        let off = host
            .audit
            .query(
                &host,
                &AuditQuery {
                    tenant_id: Some("t1".into()),
                    limit: 1,
                    offset: 1,
                    ..Default::default()
                },
            )
            .await
            .ok()
            .unwrap();
        assert_eq!(off.events.len(), 1);
        assert_eq!(off.events[0].action, "project.created");
    }

    #[test]
    fn cursor_roundtrip_and_rejection() {
        let encoded = encode_cursor(1_700_000_000_123_456, 42);
        assert_eq!(decode_cursor(&encoded), Some((1_700_000_000_123_456, 42)));
        assert_eq!(decode_cursor("not-valid!!!"), None);
    }
}
