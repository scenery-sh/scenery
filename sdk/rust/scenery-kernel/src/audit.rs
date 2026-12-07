//! Unified tenant-scoped audit log (`/host/v1/audit`) for both framework auth
//! events and application business events.
//!
//! Uses PostgreSQL (`scenery.audit_events`) when a database URL is configured,
//! and falls back to a bounded in-memory store in development/test mode when
//! no database is configured. Production fails closed if no database is
//! available.

use std::collections::VecDeque;
use std::sync::Mutex;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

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
const DECLARATIVE_AUDIT_TIMEOUT: Duration = Duration::from_secs(2);

pub(crate) const AUDIT_SCHEMA_LOCK_KEY: &str = "scenery.audit.schema";
pub(crate) const AUDIT_SCHEMA_VERSION: i32 = 1;
pub(crate) const AUDIT_SCHEMA_NAME: &str = "unified_audit_and_auth_backfill";
pub(crate) const AUDIT_SCHEMA_CHECKSUM: &str = "audit-postgres-v1";

pub(crate) const AUDIT_SCHEMA_SQL: &str = r#"
CREATE SCHEMA IF NOT EXISTS scenery;

CREATE TABLE IF NOT EXISTS scenery.audit_schema_migrations (
  version INTEGER PRIMARY KEY,
  name TEXT NOT NULL,
  checksum TEXT NOT NULL,
  applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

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

pub(crate) const AUDIT_AUTH_BACKFILL_SQL: &str = r#"
DO $$
BEGIN
  IF to_regclass('scenery.scenery_auth_auth_events') IS NOT NULL THEN
    WITH src AS (
      SELECT
        e.id,
        e.event_type,
        e.user_id,
        e.actor_user_id,
        e.tenant_id,
        e.session_id,
        e.ip_hash,
        e.user_agent,
        e.created_at,
        CASE
          WHEN e.metadata IS NOT NULL
            AND length(e.metadata) > 0
            AND left(btrim(convert_from(e.metadata, 'UTF8')), 1) = '{'
          THEN convert_from(e.metadata, 'UTF8')::jsonb
          ELSE '{}'::jsonb
        END AS meta_json
      FROM scenery.scenery_auth_auth_events e
    )
    INSERT INTO scenery.audit_events (
      id,
      tenant_id,
      actor_id,
      actor_type,
      impersonator_id,
      session_id,
      category,
      action,
      resource_type,
      resource_id,
      outcome,
      service,
      operation,
      request_id,
      trace_id,
      client_ip,
      user_agent,
      metadata,
      created_at
    )
    SELECT
      'auth_' || src.id::text,
      COALESCE(src.tenant_id::text, ''),
      CASE
        WHEN src.event_type IN ('superadmin_granted', 'superadmin_revoked')
        THEN COALESCE(NULLIF(src.meta_json->>'operator', ''), COALESCE(src.actor_user_id::text, COALESCE(src.user_id::text, '')))
        ELSE COALESCE(NULLIF(src.user_id::text, ''), COALESCE(src.actor_user_id::text, ''))
      END,
      CASE
        WHEN src.event_type IN ('superadmin_granted', 'superadmin_revoked') THEN 'operator'
        ELSE 'user'
      END,
      COALESCE(src.actor_user_id::text, ''),
      COALESCE(src.session_id::text, ''),
      'auth',
      src.event_type,
      'auth',
      COALESCE(NULLIF(src.user_id::text, ''), COALESCE(src.session_id::text, '')),
      CASE
        WHEN src.event_type LIKE '%\_failed' ESCAPE '\'
          OR src.event_type LIKE '%\_denied' ESCAPE '\'
        THEN 'failure'
        ELSE 'success'
      END,
      'scenery/auth',
      src.event_type,
      '',
      '',
      COALESCE(src.ip_hash, ''),
      LEFT(COALESCE(src.user_agent, ''), 512),
      src.meta_json,
      src.created_at
    FROM src
    ON CONFLICT (id) DO NOTHING;
  END IF;
END $$;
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

/// Installs `scenery.audit_events` and idempotently backfills historical
/// `scenery.scenery_auth_auth_events` rows under a single shared advisory lock
/// and versioned migration ledger.
pub(crate) async fn install_schema(client: &mut tokio_postgres::Client) -> Result<()> {
    let tx = client
        .transaction()
        .await
        .context("initialize audit schema")?;
    tx.execute(
        "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))",
        &[&AUDIT_SCHEMA_LOCK_KEY],
    )
    .await
    .context("lock audit schema")?;
    let ledger_exists: bool = tx
        .query_one(
            "SELECT to_regclass('scenery.audit_schema_migrations') IS NOT NULL",
            &[],
        )
        .await
        .context("check audit migration ledger")?
        .get(0);
    if ledger_exists {
        let installed: bool = tx
            .query_one(
                "SELECT EXISTS (
                    SELECT 1 FROM scenery.audit_schema_migrations
                    WHERE version = $1 AND checksum = $2
                )",
                &[&AUDIT_SCHEMA_VERSION, &AUDIT_SCHEMA_CHECKSUM],
            )
            .await
            .context("check audit migration version")?
            .get(0);
        if installed {
            tx.commit().await.context("commit audit schema check")?;
            return Ok(());
        }
    }
    tx.batch_execute(AUDIT_SCHEMA_SQL)
        .await
        .context("create audit_events table")?;
    tx.batch_execute(AUDIT_AUTH_BACKFILL_SQL)
        .await
        .context("backfill legacy auth audit events")?;
    tx.execute(
        "INSERT INTO scenery.audit_schema_migrations (version, name, checksum)
         VALUES ($1, $2, $3)
         ON CONFLICT (version) DO UPDATE
           SET name = excluded.name, checksum = excluded.checksum, applied_at = now()",
        &[
            &AUDIT_SCHEMA_VERSION,
            &AUDIT_SCHEMA_NAME,
            &AUDIT_SCHEMA_CHECKSUM,
        ],
    )
    .await
    .context("record audit schema migration")?;
    tx.commit().await.context("commit audit schema")?;
    Ok(())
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
                install_schema(&mut client).await
            })
            .await?;
        Ok(())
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
    source_event_id: Option<&str>,
    event_name: &str,
    claims: &Claims,
    ip_hash: &str,
    user_agent: &str,
    metadata: &Value,
) -> Result<()> {
    let id = match source_event_id.map(str::trim).filter(|id| !id.is_empty()) {
        Some(source) => format!("auth_{source}"),
        None => format!("aud_{}", random_hex::<16>()?),
    };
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
        .query_opt(
            "INSERT INTO scenery.audit_events (
                id, tenant_id, actor_id, actor_type, impersonator_id, session_id,
                category, action, resource_type, resource_id, outcome,
                service, operation, request_id, trace_id, client_ip, user_agent, metadata
             ) VALUES (
                $1, $2, $3, $4, $5, $6,
                $7, $8, $9, $10, $11,
                $12, $13, $14, $15, $16, $17, $18
             )
             ON CONFLICT (id) DO NOTHING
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
    if let Some(row) = row {
        return Ok((row.get(0), row.get(1)));
    }
    Ok((0, event.created_at.clone()))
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
        "auth" => {
            return Err(Fault::new(
                403,
                "permission_denied",
                "audit category 'auth' is reserved for internal auth writers",
            ));
        }
        _ => {
            return Err(Fault::new(
                400,
                "invalid_argument",
                "audit category must be 'app'",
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

/// Captures a declarative audit payload synchronously before a request
/// deadline can cancel the surrounding HTTP future.
pub(crate) struct PendingAudit {
    pub input: Value,
    pub outcome: &'static str,
    pub detail: Option<String>,
}

/// Records an automatic audit event for an operation declared with `audit = true`
/// under its own bounded timeout so it can run safely outside an expired
/// request deadline without blocking indefinitely.
#[allow(clippy::too_many_arguments)]
pub(crate) async fn record_operation_audit_bounded(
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
    let result = tokio::time::timeout(
        DECLARATIVE_AUDIT_TIMEOUT,
        record_operation_audit(
            host,
            call,
            service,
            operation_address,
            binding_address,
            delivery,
            input,
            outcome,
            outcome_detail,
        ),
    )
    .await;
    if result.is_err() {
        eprintln!("declarative operation audit timed out for {operation_address}");
        host.record_runtime_fault("audit", operation_address, "timeout")
            .await;
    }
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
    if let Some(execution_id) = call.execution_id.as_deref().filter(|id| !id.is_empty()) {
        metadata["execution_id"] = json!(execution_id);
    }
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

fn is_trusted_background(call: &Call) -> bool {
    call.principal.is_none() && call.effective_origin().is_trusted_internal()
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
    if operator {
        return Ok(requested.to_owned());
    }
    if is_trusted_background(call) {
        if !requested.is_empty() {
            return Ok(requested.to_owned());
        }
        return Err(Fault::new(
            403,
            "permission_denied",
            "tenant_id is required to record an audit event",
        ));
    }
    Err(Fault::new(
        403,
        "permission_denied",
        "tenant scope is required to record an audit event",
    ))
}

fn resolve_write_actor(
    call: &Call,
    service: &Service,
    requested: &str,
    operator: bool,
) -> Result<String, Fault> {
    if operator {
        if !requested.is_empty() {
            return Ok(requested.to_owned());
        }
        return Ok(call
            .principal_id()
            .filter(|id| !id.is_empty())
            .unwrap_or(service.address.as_str())
            .to_owned());
    }
    if let Some(principal) = call.principal.as_ref() {
        let bound_actor = principal.user.trim();
        if bound_actor.is_empty() {
            return Err(Fault::new(
                403,
                "permission_denied",
                "authenticated actor is required to record an audit event",
            ));
        }
        if !requested.is_empty() && requested != bound_actor {
            return Err(Fault::new(
                403,
                "permission_denied",
                "cannot override authenticated actor for audit event",
            ));
        }
        return Ok(bound_actor.to_owned());
    }
    if is_trusted_background(call) {
        if !requested.is_empty() {
            return Ok(requested.to_owned());
        }
        return Ok(call
            .principal_id()
            .filter(|id| !id.is_empty())
            .unwrap_or(service.address.as_str())
            .to_owned());
    }
    Err(Fault::new(
        403,
        "permission_denied",
        "authenticated actor is required to record an audit event",
    ))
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
    if is_trusted_background(call) {
        return match requested {
            Some(req) => Ok(Some(req.to_owned())),
            None => Err(Fault::new(
                403,
                "permission_denied",
                "tenant_id is required to query audit events",
            )),
        };
    }
    Err(Fault::new(
        403,
        "permission_denied",
        "tenant scope is required to query audit events",
    ))
}

fn default_actor_type(call: &Call) -> &'static str {
    if let Some(principal) = call.principal.as_ref() {
        if principal.superadmin && principal.operator_mode && call.workload.is_none() {
            "operator"
        } else if principal.auth_method == "api_key" {
            "api_key"
        } else {
            "user"
        }
    } else if call.effective_origin().is_trusted_internal() {
        "system"
    } else {
        "anonymous"
    }
}

fn resolve_actor_type(call: &Call, requested: &str) -> Result<&'static str, Fault> {
    let derived = default_actor_type(call);
    let trimmed = requested.trim();
    if trimmed.is_empty() || trimmed == derived {
        return Ok(derived);
    }
    Err(Fault::new(
        403,
        "permission_denied",
        "cannot override host-derived actor_type for audit event",
    ))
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

#[derive(Debug)]
enum QueryParam {
    Text(String),
    Timestamp(SystemTime),
    Int8(i64),
}

impl QueryParam {
    fn as_sql(&self) -> &(dyn ToSql + Sync) {
        match self {
            Self::Text(v) => v,
            Self::Timestamp(v) => v,
            Self::Int8(v) => v,
        }
    }
}

fn micros_to_system_time(us: i64) -> Result<SystemTime> {
    if us >= 0 {
        UNIX_EPOCH
            .checked_add(Duration::from_micros(us as u64))
            .context("timestamp out of range")
    } else {
        UNIX_EPOCH
            .checked_sub(Duration::from_micros(us.unsigned_abs()))
            .context("timestamp out of range")
    }
}

fn build_postgres_query(filter: &AuditQuery) -> Result<(String, Vec<QueryParam>)> {
    let mut conditions: Vec<String> = Vec::new();
    let mut params: Vec<QueryParam> = Vec::new();
    let mut next_param = |val: QueryParam| -> String {
        params.push(val);
        format!("${}", params.len())
    };

    if let Some(tenant) = &filter.tenant_id {
        let p = next_param(QueryParam::Text(tenant.clone()));
        conditions.push(format!("tenant_id = {p}"));
    }
    if let Some(category) = &filter.category {
        let p = next_param(QueryParam::Text(category.clone()));
        conditions.push(format!("category = {p}"));
    }
    if let Some(action) = &filter.action {
        let p = next_param(QueryParam::Text(action.clone()));
        conditions.push(format!("action = {p}"));
    }
    if let Some(actor_id) = &filter.actor_id {
        let p = next_param(QueryParam::Text(actor_id.clone()));
        conditions.push(format!("actor_id = {p}"));
    }
    if let Some(resource_type) = &filter.resource_type {
        let p = next_param(QueryParam::Text(resource_type.clone()));
        conditions.push(format!("resource_type = {p}"));
    }
    if let Some(resource_id) = &filter.resource_id {
        let p = next_param(QueryParam::Text(resource_id.clone()));
        conditions.push(format!("resource_id = {p}"));
    }
    if let Some(outcome) = &filter.outcome {
        let p = next_param(QueryParam::Text(outcome.clone()));
        conditions.push(format!("outcome = {p}"));
    }
    if let Some(since_us) = filter.since_us {
        let ts = micros_to_system_time(since_us)?;
        let p = next_param(QueryParam::Timestamp(ts));
        conditions.push(format!("created_at >= {p}::timestamptz"));
    }
    if let Some(until_us) = filter.until_us {
        let ts = micros_to_system_time(until_us)?;
        let p = next_param(QueryParam::Timestamp(ts));
        conditions.push(format!("created_at <= {p}::timestamptz"));
    }
    if let Some((cursor_us, cursor_seq)) = filter.cursor {
        let ts = micros_to_system_time(cursor_us)?;
        let p_ts = next_param(QueryParam::Timestamp(ts));
        let p_seq = next_param(QueryParam::Int8(cursor_seq));
        conditions.push(format!(
            "(created_at, seq) < ({p_ts}::timestamptz, {p_seq}::bigint)"
        ));
    }

    let where_clause = if conditions.is_empty() {
        String::new()
    } else {
        format!("WHERE {}", conditions.join(" AND "))
    };
    let limit_param = next_param(QueryParam::Int8((filter.limit + 1) as i64));
    let offset_clause = if filter.cursor.is_none() && filter.offset > 0 {
        let offset_param = next_param(QueryParam::Int8(filter.offset as i64));
        format!(" OFFSET {offset_param}::bigint")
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
         LIMIT {limit_param}::bigint{offset_clause}"
    );
    Ok((sql, params))
}

async fn query_postgres(db: &impl GenericClient, filter: &AuditQuery) -> Result<AuditPage> {
    let (sql, params) = build_postgres_query(filter)?;
    let refs: Vec<&(dyn ToSql + Sync)> = params.iter().map(QueryParam::as_sql).collect();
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

        // Anonymous public HTTP scope can NEVER read or write arbitrary tenants or actors.
        let mut public_scope = scope_with_claims(None);
        public_scope.call.origin = crate::host::CallOrigin::PublicHttp;
        assert_eq!(
            resolve_write_tenant(&public_scope.call, "t9", false)
                .err()
                .unwrap()
                .status,
            StatusCode::FORBIDDEN
        );
        assert_eq!(
            resolve_query_tenant(&public_scope.call, Some("t9"), false)
                .err()
                .unwrap()
                .status,
            StatusCode::FORBIDDEN
        );
        let svc: Service = serde_json::from_value(json!({
            "Address": "orders/service/orders",
            "Module": "orders",
            "Name": "orders",
            "Process": "orders",
            "Runtime": "go",
            "Operations": {},
            "Clients": {},
            "Bindings": [],
            "Durable": {},
            "Schedules": [],
            "Stores": {}
        }))
        .unwrap();
        assert_eq!(
            resolve_write_actor(&public_scope.call, &svc, "spoofed-actor", false)
                .err()
                .unwrap()
                .status,
            StatusCode::FORBIDDEN
        );

        // Authenticated non-operator user with missing tenant is rejected on both write and query.
        let no_tenant_user = scope_with_claims(Some(Claims {
            user: "u-no-tenant".into(),
            tenant: String::new(),
            ..Claims::default()
        }));
        assert_eq!(
            resolve_write_tenant(&no_tenant_user.call, "t9", false)
                .err()
                .unwrap()
                .status,
            StatusCode::FORBIDDEN
        );
        assert_eq!(
            resolve_query_tenant(&no_tenant_user.call, Some("t9"), false)
                .err()
                .unwrap()
                .status,
            StatusCode::FORBIDDEN
        );

        // Regular user cannot spoof actor_id or escalate actor_type.
        assert_eq!(
            resolve_write_actor(&user_scope.call, &svc, "u-other", false)
                .err()
                .unwrap()
                .status,
            StatusCode::FORBIDDEN
        );
        assert_eq!(resolve_actor_type(&user_scope.call, "").ok(), Some("user"));
        assert_eq!(
            resolve_actor_type(&user_scope.call, "operator")
                .err()
                .unwrap()
                .status,
            StatusCode::FORBIDDEN
        );
        assert_eq!(
            resolve_actor_type(&user_scope.call, "system")
                .err()
                .unwrap()
                .status,
            StatusCode::FORBIDDEN
        );
        assert_eq!(
            resolve_actor_type(&op_scope.call, "").ok(),
            Some("operator")
        );
        assert_eq!(
            resolve_actor_type(&bg_scope.call, "").ok(),
            Some("system")
        );
        let api_key_scope = scope_with_claims(Some(Claims {
            user: "u1".into(),
            tenant: "t1".into(),
            auth_method: "api_key".into(),
            ..Claims::default()
        }));
        assert_eq!(
            resolve_actor_type(&api_key_scope.call, "").ok(),
            Some("api_key")
        );
    }

    #[test]
    fn postgres_query_binds_timestamptz_and_bigint_matching_pg_types() {
        use tokio_postgres::types::Type;

        let since_us = parse_timestamp_us("2026-12-07T10:15:30.123456Z").unwrap();
        let until_us = parse_timestamp_us("2026-12-07T11:15:30.654321Z").unwrap();
        let filter = AuditQuery {
            tenant_id: Some("tenant-a".into()),
            category: Some("app".into()),
            since_us: Some(since_us),
            until_us: Some(until_us),
            cursor: Some((since_us + 500, 42)),
            limit: 25,
            offset: 0,
            ..Default::default()
        };
        let (sql, params) = build_postgres_query(&filter).unwrap();
        assert!(!sql.contains("double precision"), "unexpected sql: {sql}");
        assert!(sql.contains("created_at >= $3::timestamptz"), "sql: {sql}");
        assert!(sql.contains("created_at <= $4::timestamptz"), "sql: {sql}");
        assert!(
            sql.contains("(created_at, seq) < ($5::timestamptz, $6::bigint)"),
            "sql: {sql}"
        );
        assert!(sql.contains("LIMIT $7::bigint"), "sql: {sql}");
        assert_eq!(params.len(), 7);
        assert!(matches!(params[0], QueryParam::Text(_)));
        assert!(matches!(params[1], QueryParam::Text(_)));
        match params[2] {
            QueryParam::Timestamp(ts) => {
                assert!(<SystemTime as ToSql>::accepts(&Type::TIMESTAMPTZ));
                let micros = ts.duration_since(UNIX_EPOCH).unwrap().as_micros() as i64;
                assert_eq!(micros, since_us);
            }
            ref other => panic!("expected Timestamp for since, got {other:?}"),
        }
        match params[3] {
            QueryParam::Timestamp(ts) => {
                let micros = ts.duration_since(UNIX_EPOCH).unwrap().as_micros() as i64;
                assert_eq!(micros, until_us);
            }
            ref other => panic!("expected Timestamp for until, got {other:?}"),
        }
        assert!(matches!(params[4], QueryParam::Timestamp(_)));
        assert!(matches!(params[5], QueryParam::Int8(42)));
        assert!(matches!(params[6], QueryParam::Int8(26)));
    }

    #[test]
    fn audit_migration_and_backfill_sql_are_consolidated_and_idempotent() {
        assert!(AUDIT_SCHEMA_SQL.contains("scenery.audit_schema_migrations"));
        assert!(AUDIT_SCHEMA_SQL.contains("scenery.audit_events"));
        assert!(AUDIT_AUTH_BACKFILL_SQL.contains("scenery.scenery_auth_auth_events"));
        assert!(AUDIT_AUTH_BACKFILL_SQL.contains("'auth_' || src.id::text"));
        assert!(AUDIT_AUTH_BACKFILL_SQL.contains("ON CONFLICT (id) DO NOTHING"));
        assert!(AUDIT_AUTH_BACKFILL_SQL.contains("superadmin_granted"));
        assert!(AUDIT_AUTH_BACKFILL_SQL.contains("superadmin_revoked"));
        assert!(AUDIT_AUTH_BACKFILL_SQL.contains("src.created_at"));
        let durable_sql = include_str!("durable_schema.sql");
        assert!(
            !durable_sql.contains("CREATE TABLE IF NOT EXISTS scenery.audit_events"),
            "durable_schema.sql must not duplicate audit_events DDL"
        );
    }

    #[tokio::test]
    #[ignore = "requires a local PostgreSQL database in DATABASE_URL"]
    async fn postgres_audit_migration_backfills_idempotently_and_queries_time_ranges() -> Result<()>
    {
        let (mut client, _driver) = crate::durable::connect().await?;
        client
            .batch_execute(
                "CREATE SCHEMA IF NOT EXISTS scenery;
                 CREATE TABLE IF NOT EXISTS scenery.scenery_auth_auth_events (
                   id uuid PRIMARY KEY NOT NULL,
                   event_type text NOT NULL,
                   user_id uuid,
                   actor_user_id uuid,
                   tenant_id uuid,
                   session_id uuid,
                   ip_hash text NOT NULL DEFAULT '',
                   user_agent text NOT NULL DEFAULT '',
                   metadata bytea NOT NULL DEFAULT '{}'::bytea,
                   created_at timestamptz NOT NULL DEFAULT now()
                 );",
            )
            .await?;
        let auth_id = "11111111-1111-4111-8111-111111111111";
        let user_id = "22222222-2222-4222-8222-222222222222";
        let tenant_id = "33333333-3333-4333-8333-333333333333";
        client
            .execute(
                "INSERT INTO scenery.scenery_auth_auth_events
                   (id, event_type, user_id, tenant_id, metadata, created_at)
                 VALUES ($1::uuid, 'login_email', $2::uuid, $3::uuid, '{\"source\":\"legacy\"}'::bytea, '2026-01-15T12:30:45.123456Z'::timestamptz)
                 ON CONFLICT (id) DO NOTHING",
                &[&auth_id, &user_id, &tenant_id],
            )
            .await?;
        install_schema(&mut client).await?;
        // Re-running backfill must remain idempotent.
        client.batch_execute(AUDIT_AUTH_BACKFILL_SQL).await?;
        let expected_id = format!("auth_{auth_id}");
        let count: i64 = client
            .query_one(
                "SELECT count(*) FROM scenery.audit_events WHERE id = $1",
                &[&expected_id],
            )
            .await?
            .get(0);
        assert_eq!(count, 1);

        let since_us = parse_timestamp_us("2026-01-15T12:30:45.000000Z").unwrap();
        let until_us = parse_timestamp_us("2026-01-15T12:30:46.000000Z").unwrap();
        let page = query_postgres(
            &client,
            &AuditQuery {
                tenant_id: Some(tenant_id.into()),
                category: Some("auth".into()),
                since_us: Some(since_us),
                until_us: Some(until_us),
                limit: 10,
                ..Default::default()
            },
        )
        .await?;
        assert!(page.events.iter().any(|e| e.id == expected_id && e.action == "login_email"));
        Ok(())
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
