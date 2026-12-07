use std::collections::{BTreeMap, HashMap};
use std::path::Path;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use anyhow::{Result, ensure};
use hyper::body::Incoming;
use hyper::{Method, Request, StatusCode};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use tokio::net::TcpListener;
use tokio::task::JoinSet;
use tokio_util::sync::CancellationToken;

use crate::assistant_token::{self as token, Approval, Claims, Conversation, Key};
use crate::auth;
use crate::host::{Call, Host, Reply, header, json_reply};
use crate::plan::Policy;
use crate::supervisor::Generation;

const CONTROL_PATH: &str = "/scenery/v1/control";
const CONTROL_HEADER: &str = "x-scenery-assistant-control-token";
const CONTROL_LIMIT: usize = 16 << 20;
const MAX_CONVERSATIONS: usize = 256;
const MAX_RUNS: usize = 4096;
const RUN_IDLE_EVICT: Duration = Duration::from_secs(30);
const RUN_SWEEP_TTL: Duration = Duration::from_secs(900);
const ASSISTANT_COMMAND_CHANNEL: &str = "scenery_assistant_commands";
const REMOTE_COMMAND_TIMEOUT: Duration = Duration::from_secs(15);
const APPROVAL_DELIVERY_LEASE: Duration = Duration::from_secs(15);
const COMMAND_QUERY_TIMEOUT: Duration = Duration::from_secs(5);

const ASSISTANT_COMMAND_ENQUEUE_SQL: &str = "
WITH upserted AS (
    INSERT INTO scenery.assistant_commands (
        id, target_replica, assistant_address, command_type, payload_json
    ) VALUES ($1, $2, $3, $4, $5)
    ON CONFLICT (id) DO UPDATE
        SET target_replica = EXCLUDED.target_replica,
            assistant_address = EXCLUDED.assistant_address,
            command_type = EXCLUDED.command_type,
            payload_json = EXCLUDED.payload_json,
            status = 'pending',
            error_code = NULL,
            updated_at = clock_timestamp(),
            completed_at = NULL
        WHERE scenery.assistant_commands.status = 'failed'
          AND scenery.assistant_commands.error_code = 'timed_out'
    RETURNING target_replica
)
SELECT pg_notify($6, target_replica) FROM upserted";

const ASSISTANT_COMMAND_TIMEOUT_SQL: &str = "
UPDATE scenery.assistant_commands
SET status = 'failed',
    error_code = 'timed_out',
    updated_at = clock_timestamp(),
    completed_at = now()
WHERE id = $1 AND status = 'pending'";

const ASSISTANT_COMMAND_CLAIM_SQL: &str = "
UPDATE scenery.assistant_commands
SET status = 'running', updated_at = clock_timestamp()
WHERE id = $1 AND status = 'pending'
RETURNING assistant_address, command_type, payload_json";

const ASSISTANT_COMMAND_COMPLETE_SQL: &str = "
UPDATE scenery.assistant_commands
SET status = 'completed', updated_at = clock_timestamp(), completed_at = now()
WHERE id = $1 AND status = 'running'";

const ASSISTANT_COMMAND_FAIL_SQL: &str = "
UPDATE scenery.assistant_commands
SET status = 'failed', error_code = $2, updated_at = clock_timestamp(), completed_at = now()
WHERE id = $1 AND status = 'running'";

/// Computes a deterministic command identifier for a remote approval resolution
/// so retries across replicas converge on a single `scenery.assistant_commands`
/// row instead of invoking Eve twice.
fn approval_command_id(key: &(RunKey, String)) -> String {
    let mut hasher = Sha256::new();
    hasher.update(b"scenery.assistant.approval-command\0");
    for part in [
        key.0.assistant.as_str(),
        key.0.principal.as_str(),
        key.0.tenant.as_str(),
        key.0.conversation.as_str(),
        key.0.run.as_str(),
        key.1.as_str(),
    ] {
        hasher.update((part.len() as u64).to_be_bytes());
        hasher.update(part.as_bytes());
        hasher.update(b"\0");
    }
    format!("approval:{}", crate::process::hex(&hasher.finalize()))
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum McpRunError {
    NotFound,
    GenerationMismatch,
}

/// Computes a deterministic digest binding an assistant run to the active
/// build generation and assistant plan revisions. Two replicas running the
/// same deployment compute the same digest; reloading a host to a new
/// generation changes it so stale DB runs cannot execute on a newer generation.
pub(crate) fn run_generation_digest(generation: &Generation, plan: Option<&Plan>) -> String {
    let mut hasher = Sha256::new();
    hasher.update(b"scenery.assistant-generation\0");
    for part in [
        generation.identity.contract_revision.as_str(),
        generation.identity.implementation_revision.as_str(),
        generation.identity.build_input_digest.as_str(),
        generation.identity.go_target.as_str(),
        plan.map_or("", |p| p.runtime_revision.as_str()),
        plan.map_or("", |p| p.capability_revision.as_str()),
    ] {
        hasher.update((part.len() as u64).to_be_bytes());
        hasher.update(part.as_bytes());
        hasher.update(b"\0");
    }
    format!("sha256:{}", crate::process::hex(&hasher.finalize()))
}

fn reconstruct_db_run(
    generation: Option<Arc<Generation>>,
    plan: Option<&Plan>,
    stored_generation_digest: &str,
    principal_json: Option<Value>,
    traceparent: Option<String>,
) -> Result<Run, McpRunError> {
    let generation = generation
        .filter(|current| !current.retired.is_cancelled())
        .ok_or(McpRunError::GenerationMismatch)?;
    let expected_digest = run_generation_digest(&generation, plan);
    if stored_generation_digest.is_empty() || stored_generation_digest != expected_digest {
        return Err(McpRunError::GenerationMismatch);
    }
    let principal_claims = match principal_json {
        Some(value) => Some(
            serde_json::from_value::<StoredPrincipal>(value)
                .map_err(|_| McpRunError::NotFound)?
                .into_claims(),
        ),
        None => None,
    };
    let now = Instant::now();
    Ok(Run {
        generation,
        principal: principal_claims,
        traceparent,
        started: now,
        last_active: now,
    })
}

pub(super) fn ensure_local_conversation_owner(
    local_replica_id: &str,
    owner_replica: Option<&str>,
) -> Result<(), Error> {
    if let Some(owner) = owner_replica
        && !owner.is_empty()
        && owner != local_replica_id
    {
        return Err(Error::ReplicaMismatch);
    }
    Ok(())
}

#[derive(Deserialize)]
pub(crate) struct Plan {
    pub(crate) address: String,
    pub path: String,
    pub mcp_server: String,
    authentication: String,
    session_access: String,
    runtime_revision: String,
    capability_revision: String,
    pub policy: Policy,
}

impl Plan {
    pub(crate) fn verify(&self, servers: &BTreeMap<String, crate::mcp::Manifest>) -> Result<()> {
        ensure!(
            servers.contains_key(&self.mcp_server)
                && self.path.starts_with('/')
                && !self.path.ends_with('/')
                && !self.path.to_ascii_lowercase().contains("scenery")
                && self.session_access == "initiator"
                && !self.authentication.is_empty()
                && !self.runtime_revision.is_empty()
                && !self.capability_revision.is_empty(),
            "invalid assistant plan"
        );
        Ok(())
    }

    pub(crate) fn route<'a>(&self, method: &Method, path: &'a str) -> Option<Route<'a>> {
        let path = path
            .strip_prefix(&self.path)?
            .strip_prefix("/v1/conversations")?;
        if path.is_empty() && method == Method::POST {
            return Some(Route::Create);
        }
        let (conversation, action) = path.strip_prefix('/')?.split_once('/')?;
        match (method, action) {
            (&Method::POST, "turns") => Some(Route::Turn(conversation)),
            (&Method::GET, "events") => Some(Route::Events(conversation)),
            (&Method::POST, action) => {
                let (collection, rest) = action.split_once('/')?;
                match collection {
                    "approvals" if !rest.is_empty() && !rest.contains('/') => {
                        Some(Route::Approve(conversation, rest))
                    }
                    "runs" => {
                        let id = rest.strip_suffix("/cancel")?;
                        (!id.is_empty() && !id.contains('/'))
                            .then_some(Route::Cancel(conversation, id))
                    }
                    _ => None,
                }
            }
            _ => None,
        }
    }
}

pub(crate) enum Route<'a> {
    Create,
    Turn(&'a str),
    Events(&'a str),
    Approve(&'a str, &'a str),
    Cancel(&'a str, &'a str),
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub(crate) struct Descriptor {
    pub assistant_address: String,
    control_address: String,
    control_token: String,
    #[serde(default, deserialize_with = "optional_address")]
    mcp_listen_address: Option<std::net::SocketAddr>,
    #[serde(default)]
    pub mcp_bridge_secret: String,
    runtime_revision: String,
    pub capability_revision: String,
    #[serde(default = "required")]
    required: bool,
}

fn optional_address<'de, D>(input: D) -> std::result::Result<Option<std::net::SocketAddr>, D::Error>
where
    D: serde::Deserializer<'de>,
{
    let value = String::deserialize(input)?;
    if value.is_empty() {
        Ok(None)
    } else {
        value.parse().map(Some).map_err(serde::de::Error::custom)
    }
}

fn required() -> bool {
    true
}

impl Descriptor {
    fn control_url(&self) -> Option<url::Url> {
        let url = url::Url::parse(&self.control_address).ok()?;
        if url.scheme() != "http"
            || url.port_or_known_default().is_none()
            || url.query().is_some()
            || url.fragment().is_some()
            || url.path() != "/"
            || !url.username().is_empty()
            || url.password().is_some()
        {
            return None;
        }
        match url.host()? {
            url::Host::Ipv4(ip) if ip.is_loopback() => Some(url),
            url::Host::Ipv6(ip) if ip.is_loopback() => Some(url),
            // Use the loopback address explicitly so host name resolution is never needed.
            url::Host::Domain("localhost") => {
                let mut url = url;
                url.set_host(Some("127.0.0.1")).ok()?;
                Some(url)
            }
            _ => None,
        }
    }
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct RuntimeConfig {
    assistants: Vec<Descriptor>,
}

#[derive(Clone, Hash, PartialEq, Eq)]
pub(crate) struct RunKey {
    pub assistant: String,
    pub principal: String,
    pub tenant: String,
    pub conversation: String,
    pub run: String,
}

impl RunKey {
    pub(crate) fn new(
        assistant: &str,
        principal: &str,
        tenant: &str,
        conversation: &str,
        run: &str,
    ) -> Self {
        Self {
            assistant: assistant.into(),
            principal: principal.into(),
            tenant: tenant.into(),
            conversation: conversation.into(),
            run: run.into(),
        }
    }
}

#[derive(Clone)]
pub(crate) struct Run {
    pub generation: Arc<Generation>,
    pub principal: Option<auth::Claims>,
    pub traceparent: Option<String>,
    started: Instant,
    last_active: Instant,
}

#[derive(Default)]
struct ConversationState {
    continuation: String,
    owner_replica: String,
    updated: Option<Instant>,
}

struct StoredConversation {
    continuation_token: String,
    owner_replica: String,
}

#[derive(Clone)]
struct PendingApproval {
    token: String,
    capability: String,
    input: Option<Value>,
    local_tool: bool,
    decision: Decision,
    delivery_claimed_at: Option<Instant>,
    delivered_at: Option<Instant>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Decision {
    Pending,
    ResolvingApprove,
    ResolvingDeny,
    Approved,
    Consumed,
    Denied,
}

impl Decision {
    fn is_awaiting_resolution(self) -> bool {
        matches!(
            self,
            Self::Pending | Self::ResolvingApprove | Self::ResolvingDeny
        )
    }
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
struct RemoteCommandPayload {
    principal: String,
    tenant_id: String,
    conversation_digest: String,
    private_session_id: String,
    continuation_token: String,
    run_id: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    approval_id: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    decision: String,
}

#[derive(Serialize, Deserialize)]
struct StoredPrincipal {
    user: String,
    tenant: String,
    session: String,
    actor: String,
    impersonation_id: String,
    exp: i64,
    nbf: Option<i64>,
    auth_method: String,
    api_key_id: String,
    #[serde(default)]
    api_key_profile: String,
    #[serde(default)]
    sso_tenant_id: String,
    scopes: Vec<String>,
}

impl StoredPrincipal {
    fn from_claims(claims: &auth::Claims) -> Self {
        Self {
            user: claims.user.clone(),
            tenant: claims.tenant.clone(),
            session: claims.session.clone(),
            actor: claims.actor.clone(),
            impersonation_id: claims.impersonation_id.clone(),
            exp: claims.exp,
            nbf: claims.nbf,
            auth_method: claims.auth_method.clone(),
            api_key_id: claims.api_key_id.clone(),
            api_key_profile: claims.api_key_profile.clone(),
            sso_tenant_id: claims.sso_tenant_id.clone(),
            scopes: claims.scopes.clone(),
        }
    }

    fn into_claims(self) -> auth::Claims {
        // Privilege flags are never persisted; MCP dispatch re-evaluates them live from DB.
        auth::Claims {
            user: self.user,
            tenant: self.tenant,
            session: self.session,
            actor: self.actor,
            impersonation_id: self.impersonation_id,
            exp: self.exp,
            nbf: self.nbf,
            superadmin: false,
            operator_mode: false,
            org_role: String::new(),
            sso_tenant_id: self.sso_tenant_id,
            auth_method: self.auth_method,
            api_key_id: self.api_key_id,
            api_key_profile: self.api_key_profile,
            scopes: self.scopes,
        }
    }
}

async fn assistant_db(host: &Host) -> Result<Option<crate::database::Session>, Error> {
    match crate::plan::host_database_configured() {
        Ok(false) => return Ok(None),
        Ok(true) => {}
        Err(_) => return Err(Error::Unavailable),
    }
    host.engine
        .ensure_schema()
        .await
        .map_err(|_| Error::Unavailable)?;
    let session = host
        .sessions
        .acquire()
        .await
        .map_err(|_| Error::Unavailable)?;
    Ok(Some(session))
}

#[derive(Default)]
struct State {
    runs: HashMap<RunKey, Run>,
    conversations: HashMap<String, ConversationState>,
    approvals: HashMap<(RunKey, String), PendingApproval>,
}

pub(crate) struct Gateway {
    pub key: Option<Key>,
    pub replica_id: String,
    descriptors: BTreeMap<String, Descriptor>,
    client: reqwest::Client,
    state: Arc<Mutex<State>>,
}

impl Gateway {
    pub(crate) fn new(
        config_file: Option<&Path>,
        key_file: Option<&Path>,
        plans: &[Plan],
    ) -> Result<Self> {
        let mut descriptors = BTreeMap::new();
        if let Some(config) = config_file.filter(|_| !plans.is_empty()) {
            let raw = token::read_private(config, 256 << 10)
                .ok_or_else(|| anyhow::anyhow!("assistant descriptor file is unavailable"))?;
            let config: RuntimeConfig = crate::values::parse(raw.as_bytes())
                .ok()
                .and_then(|data| serde_json::from_value(data).ok())
                .ok_or_else(|| anyhow::anyhow!("invalid assistant runtime descriptors"))?;
            for descriptor in config.assistants {
                ensure!(
                    descriptor.control_url().is_some()
                        && !descriptor.control_token.is_empty()
                        && descriptor
                            .mcp_listen_address
                            .is_none_or(|addr| addr.ip().is_loopback() && addr.port() != 0)
                        && descriptor.mcp_listen_address.is_none()
                            == descriptor.mcp_bridge_secret.is_empty()
                        && plans
                            .iter()
                            .any(|p| p.address == descriptor.assistant_address
                                && p.capability_revision == descriptor.capability_revision
                                && p.runtime_revision == descriptor.runtime_revision),
                    "invalid assistant runtime descriptor",
                );
                ensure!(
                    descriptors
                        .insert(descriptor.assistant_address.clone(), descriptor)
                        .is_none(),
                    "duplicate assistant runtime descriptor"
                );
            }
        }
        let replica_id =
            crate::process::random_hex::<8>().unwrap_or_else(|_| std::process::id().to_string());
        Ok(Self {
            key: (!plans.is_empty()).then(|| Key::load(key_file)).flatten(),
            replica_id,
            descriptors,
            client: reqwest::Client::builder()
                .no_proxy()
                .redirect(reqwest::redirect::Policy::none())
                .connect_timeout(Duration::from_secs(3))
                .build()?,
            state: Arc::new(Mutex::new(State::default())),
        })
    }

    pub(crate) async fn listeners(
        host: &Arc<Host>,
        stop: &CancellationToken,
        servers: &mut JoinSet<Result<()>>,
    ) -> Result<()> {
        for descriptor in host.assistants.descriptors.values() {
            let Some(address) = descriptor.mcp_listen_address else {
                continue;
            };
            let listener = match TcpListener::bind(address).await {
                Ok(listener) => listener,
                Err(error) if !descriptor.required => {
                    eprintln!("optional assistant tools unavailable: {error}");
                    continue;
                }
                Err(error) => return Err(error.into()),
            };
            let address = descriptor.assistant_address.clone();
            let app = host.clone();
            let stop = stop.clone();
            servers.spawn(serve_tools(app, address, listener, stop));
        }
        if !host.assistants.descriptors.is_empty() {
            let host_sweep = host.clone();
            let stop_sweep = stop.clone();
            servers.spawn(async move {
                let mut tick = tokio::time::interval(Duration::from_secs(10));
                loop {
                    tokio::select! {
                        () = stop_sweep.cancelled() => return Ok(()),
                        _ = tick.tick() => host_sweep.assistants.sweep_for(&host_sweep).await,
                    }
                }
            });
            if matches!(crate::plan::host_database_configured(), Ok(true)) {
                let host_cmd = host.clone();
                let stop_cmd = stop.clone();
                servers.spawn(async move {
                    run_command_listener(host_cmd, stop_cmd).await;
                    Ok(())
                });
            }
        }
        Ok(())
    }

    #[cfg(test)]
    pub(crate) fn run(&self, key: &RunKey) -> Option<Run> {
        let mut state = self.state.lock().expect("assistant state");
        let State {
            runs, approvals, ..
        } = &mut *state;
        let run = runs.get_mut(key).filter(|run| {
            !run.generation.retired.is_cancelled()
                && run.started.elapsed() < Duration::from_secs(3600)
                && (has_active_approval(approvals, key)
                    || run.last_active.elapsed() < RUN_SWEEP_TTL)
        })?;
        run.last_active = Instant::now();
        Some(run.clone())
    }

    /// Looks up an active assistant run for an MCP tool assertion, returning
    /// both the tenant-scoped `RunKey` and the `Run` metadata. Rejects runs
    /// reconstructed from Postgres when the host has reloaded to a different
    /// generation.
    pub(crate) async fn run_for_mcp(
        &self,
        host: &Host,
        assistant: &str,
        principal: &str,
        conversation: &str,
        run_id: &str,
    ) -> Result<(RunKey, Run), McpRunError> {
        match crate::plan::host_database_configured() {
            Ok(false) => {
                let mut state = self.state.lock().expect("assistant state");
                let State {
                    runs, approvals, ..
                } = &mut *state;
                let found_key = runs
                    .iter()
                    .find(|(key, run)| {
                        key.assistant == assistant
                            && key.principal == principal
                            && key.conversation == conversation
                            && key.run == run_id
                            && run.started.elapsed() < Duration::from_secs(3600)
                            && (has_active_approval(approvals, key)
                                || run.last_active.elapsed() < RUN_SWEEP_TTL)
                    })
                    .map(|(key, _)| key.clone())
                    .ok_or(McpRunError::NotFound)?;
                let run = runs.get_mut(&found_key).ok_or(McpRunError::NotFound)?;
                if run.generation.retired.is_cancelled() {
                    return Err(McpRunError::GenerationMismatch);
                }
                run.last_active = Instant::now();
                return Ok((found_key, run.clone()));
            }
            Err(_) => return Err(McpRunError::NotFound),
            Ok(true) => {}
        }
        let db = assistant_db(host)
            .await
            .ok()
            .flatten()
            .ok_or(McpRunError::NotFound)?;
        let plan = host
            .bundle
            .host
            .assistants
            .iter()
            .find(|plan| plan.address == assistant);
        let current_generation = host
            .generation()
            .filter(|current| !current.retired.is_cancelled());
        let expected_digest = current_generation
            .as_ref()
            .map(|generation| run_generation_digest(generation, plan))
            .unwrap_or_default();
        let row = db
            .query_opt(
                "UPDATE scenery.assistant_runs r
                 SET last_active_at = CASE
                     WHEN r.generation_digest = $5 AND $5 <> '' THEN now()
                     ELSE r.last_active_at
                 END
                 WHERE r.assistant_address = $1
                   AND r.principal_id = $2
                   AND r.conversation_digest = $3
                   AND r.run_id = $4
                   AND r.started_at > now() - interval '3600 seconds'
                   AND (
                     r.last_active_at > now() - interval '900 seconds'
                     OR EXISTS (
                       SELECT 1 FROM scenery.assistant_approvals a
                       WHERE a.assistant_address = r.assistant_address
                         AND a.principal_id = r.principal_id
                         AND a.tenant_id = r.tenant_id
                         AND a.conversation_digest = r.conversation_digest
                         AND a.run_id = r.run_id
                         AND a.decision IN ('pending', 'resolving_approve', 'resolving_deny')
                     )
                   )
                 RETURNING r.tenant_id, r.principal_json, r.traceparent, r.generation_digest",
                &[&assistant, &principal, &conversation, &run_id, &expected_digest],
            )
            .await
            .ok()
            .flatten()
            .ok_or(McpRunError::NotFound)?;
        let tenant: String = row.get(0);
        let principal_json: Option<Value> = row.get(1);
        let traceparent: Option<String> = row.get(2);
        let stored_generation_digest: String = row.get(3);
        let run = reconstruct_db_run(
            current_generation,
            plan,
            &stored_generation_digest,
            principal_json,
            traceparent,
        )?;
        let key = RunKey::new(assistant, principal, &tenant, conversation, run_id);
        Ok((key, run))
    }

    pub(crate) fn touch(&self, key: &RunKey) {
        if let Some(run) = self
            .state
            .lock()
            .expect("assistant state")
            .runs
            .get_mut(key)
        {
            run.last_active = Instant::now();
        }
    }

    pub(crate) async fn touch_for(&self, host: &Host, key: &RunKey) {
        self.touch(key);
        if let Ok(Some(db)) = assistant_db(host).await {
            let _ = db
                .execute(
                    "UPDATE scenery.assistant_runs
                     SET last_active_at = now()
                     WHERE assistant_address = $1
                       AND principal_id = $2
                       AND tenant_id = $3
                       AND conversation_digest = $4
                       AND run_id = $5",
                    &[
                        &key.assistant,
                        &key.principal,
                        &key.tenant,
                        &key.conversation,
                        &key.run,
                    ],
                )
                .await;
        }
    }

    fn finish(&self, key: &RunKey) {
        let mut state = self.state.lock().expect("assistant state");
        state.runs.remove(key);
        state.approvals.retain(|(run, _), _| run != key);
    }

    async fn finish_for(&self, host: &Host, key: &RunKey) {
        self.finish(key);
        if let Ok(Some(db)) = assistant_db(host).await {
            let _ = db
                .execute(
                    "DELETE FROM scenery.assistant_runs
                     WHERE assistant_address = $1
                       AND principal_id = $2
                       AND tenant_id = $3
                       AND conversation_digest = $4
                       AND run_id = $5",
                    &[
                        &key.assistant,
                        &key.principal,
                        &key.tenant,
                        &key.conversation,
                        &key.run,
                    ],
                )
                .await;
        }
    }

    #[cfg(test)]
    pub(crate) fn insert_test_run(
        &self,
        key: RunKey,
        generation: Arc<Generation>,
        principal: Option<auth::Claims>,
    ) {
        let now = Instant::now();
        self.state.lock().expect("assistant state").runs.insert(
            key,
            Run {
                generation,
                principal,
                traceparent: None,
                started: now,
                last_active: now,
            },
        );
    }

    pub(crate) fn clear_runs(&self) {
        let mut state = self.state.lock().expect("assistant state");
        state.runs.clear();
        state.approvals.clear();
    }

    fn sweep(&self) {
        let mut state = self.state.lock().expect("assistant state");
        Self::sweep_locked(&mut state);
    }

    async fn sweep_for(&self, host: &Host) {
        self.sweep();
        if let Ok(Some(db)) = assistant_db(host).await {
            let _ = db
                .execute(
                    "DELETE FROM scenery.assistant_runs r
                     WHERE r.started_at <= now() - interval '3600 seconds'
                        OR (
                          r.last_active_at <= now() - interval '900 seconds'
                          AND NOT EXISTS (
                            SELECT 1 FROM scenery.assistant_approvals a
                            WHERE a.assistant_address = r.assistant_address
                              AND a.principal_id = r.principal_id
                              AND a.tenant_id = r.tenant_id
                              AND a.conversation_digest = r.conversation_digest
                              AND a.run_id = r.run_id
                              AND a.decision IN ('pending', 'resolving_approve', 'resolving_deny')
                          )
                        )",
                    &[],
                )
                .await;
            let _ = db
                .execute(
                    "DELETE FROM scenery.assistant_conversations
                     WHERE updated_at <= now() - interval '7 days'",
                    &[],
                )
                .await;
            let _ = db
                .execute(
                    "DELETE FROM scenery.assistant_commands
                     WHERE created_at <= now() - interval '5 minutes'",
                    &[],
                )
                .await;
        }
    }

    fn sweep_locked(state: &mut State) {
        let State {
            runs, approvals, ..
        } = state;
        runs.retain(|key, run| {
            !run.generation.retired.is_cancelled()
                && run.started.elapsed() < Duration::from_secs(3600)
                && (has_active_approval(approvals, key)
                    || run.last_active.elapsed() < RUN_SWEEP_TTL)
        });
        approvals.retain(|(key, _), _| runs.contains_key(key));
    }

    pub(crate) fn consume_approval(&self, key: &RunKey, capability: &str, input: &Value) -> bool {
        let mut state = self.state.lock().expect("assistant state");
        let Some(approval) = state.approvals.iter_mut().find_map(|((run, _), approval)| {
            (key == run
                && matches!(
                    approval.decision,
                    Decision::ResolvingApprove | Decision::Approved
                )
                && approval.capability == capability
                && approval.input.as_ref() == Some(input))
            .then_some(approval)
        }) else {
            return false;
        };
        approval.decision = Decision::Consumed;
        approval.delivered_at.get_or_insert_with(Instant::now);
        true
    }

    /// Atomically consumes an approved pending tool approval across replicas
    /// when a host database is configured, or falls back to local state otherwise.
    pub(crate) async fn consume_approval_for(
        &self,
        host: &Host,
        key: &RunKey,
        capability: &str,
        input: &Value,
    ) -> bool {
        match crate::plan::host_database_configured() {
            Ok(false) => return self.consume_approval(key, capability, input),
            Err(_) => return false,
            Ok(true) => {}
        }
        let Ok(Some(db)) = assistant_db(host).await else {
            return false;
        };
        let row = db
            .query_opt(
                "UPDATE scenery.assistant_approvals
                 SET decision = 'consumed',
                     delivered_at = COALESCE(delivered_at, now()),
                     updated_at = now()
                 WHERE ctid = (
                   SELECT ctid FROM scenery.assistant_approvals
                   WHERE assistant_address = $1
                     AND principal_id = $2
                     AND tenant_id = $3
                     AND conversation_digest = $4
                     AND run_id = $5
                     AND decision IN ('resolving_approve', 'approved')
                     AND capability = $6
                     AND input_json = $7
                   LIMIT 1
                   FOR UPDATE SKIP LOCKED
                 )
                 RETURNING 1",
                &[
                    &key.assistant,
                    &key.principal,
                    &key.tenant,
                    &key.conversation,
                    &key.run,
                    &capability,
                    input,
                ],
            )
            .await;
        if matches!(row, Ok(Some(_))) {
            let _ = self.consume_approval(key, capability, input);
            true
        } else {
            false
        }
    }

    pub(crate) async fn serve(
        host: &Arc<Host>,
        plan: &Plan,
        route: Route<'_>,
        request: Request<Incoming>,
        mount: &str,
        generation: Arc<Generation>,
    ) -> Reply {
        if plan.policy.max_request_header_bytes > 0
            && request
                .headers()
                .iter()
                .map(|(name, value)| name.as_str().len() + value.as_bytes().len() + 4)
                .sum::<usize>()
                > plan.policy.max_request_header_bytes
        {
            return Error::HeaderTooLarge.reply();
        }
        let mut call = match Call::new(
            generation,
            request.headers(),
            request.method().as_str(),
            request.uri().path(),
            crate::gateway::timeout(&plan.policy),
        ) {
            Ok(call) => call,
            Err(_) => return Error::Internal.reply(),
        };
        call.origin = crate::host::CallOrigin::PublicHttp;
        let authority = request
            .uri()
            .authority()
            .map(|value| value.as_str().to_owned())
            .unwrap_or_else(|| {
                request
                    .headers()
                    .get("host")
                    .and_then(|value| value.to_str().ok())
                    .unwrap_or_default()
                    .trim()
                    .to_owned()
            });
        if let Err(fault) = host
            .authenticate_http_policy(&mut call, request.headers(), &authority, &plan.policy, false)
            .await
        {
            return if fault.status == 403 {
                Error::Forbidden.reply()
            } else {
                Error::Unauthorized.reply()
            };
        }
        if plan.policy.authz_check.is_some()
            || Host::authorize(&call, &plan.policy, &Value::Null).is_err()
        {
            return Error::Forbidden.reply();
        }
        host.assistants
            .handle(host, plan, route, request, mount, call)
            .await
            .unwrap_or_else(Error::reply)
    }

    async fn handle(
        &self,
        host: &Arc<Host>,
        plan: &Plan,
        route: Route<'_>,
        request: Request<Incoming>,
        mount: &str,
        call: Call,
    ) -> Result<Reply, Error> {
        if matches!(route, Route::Events(_) | Route::Cancel(_, _)) {
            crate::http_timeout::request_body_finished(request.extensions());
        }
        let principal = call.principal_id().ok_or(Error::Unauthorized)?;
        let tenant_id = call.tenant_id();
        let owner = token::owner(principal, tenant_id);
        if matches!(route, Route::Create) {
            let message = read_message(request).await?;
            let (run, digest, response) = self
                .start_with_host(Some(host), plan, &call, None, message)
                .await?;
            let conversation = self
                .key
                .as_ref()
                .ok_or(Error::Unavailable)?
                .seal(
                    &plan.address,
                    &owner,
                    &digest,
                    Conversation {
                        private_session_id: response.private_session_id,
                        continuation_token: response.continuation_token.clone(),
                    },
                )
                .ok_or(Error::Internal)?;
            self.remember_continuation_for(
                host,
                &plan.address,
                principal,
                tenant_id,
                &conversation,
                response.continuation_token,
            )
            .await?;
            let url = format!(
                "{mount}{}/v1/conversations/{conversation}/events",
                plan.path
            );
            return Ok(public(
                json!({"conversation_id":conversation,"run_id":run,"events_url":url}),
            ));
        }
        let conversation_id = match route {
            Route::Turn(id) | Route::Events(id) | Route::Approve(id, _) | Route::Cancel(id, _) => {
                id
            }
            Route::Create => unreachable!(),
        };
        let mut claims = self
            .key
            .as_ref()
            .ok_or(Error::Unavailable)?
            .open_checked::<Conversation>(conversation_id, &plan.address, &owner)
            .map_err(|err| match err {
                token::OpenError::UnsupportedVersion(_) => Error::TokenExpired,
                token::OpenError::Invalid => Error::NotFound,
            })?;
        let stored_conversation = self
            .load_conversation_for(host, conversation_id, principal, tenant_id)
            .await?;
        let stored_owner = stored_conversation
            .as_ref()
            .map(|entry| entry.owner_replica.as_str());
        if let Some(stored) = stored_conversation.as_ref()
            && !stored.continuation_token.is_empty()
        {
            claims.data.continuation_token = stored.continuation_token.clone();
        }
        match route {
            Route::Turn(_) => {
                ensure_local_conversation_owner(&self.replica_id, stored_owner)?;
                let message = read_message(request).await?;
                let (run, _, response) = self
                    .start_with_host(Some(host), plan, &call, Some(&claims), message)
                    .await?;
                self.remember_continuation_for(
                    host,
                    &plan.address,
                    principal,
                    tenant_id,
                    conversation_id,
                    response.continuation_token,
                )
                .await?;
                Ok(public(json!({"run_id":run})))
            }
            Route::Events(_) => {
                let after =
                    url::form_urlencoded::parse(request.uri().query().unwrap_or("").as_bytes())
                        .find(|(key, _)| key == "after")
                        .map_or(Ok(0), |(_, value)| value.trim().parse::<u64>())
                        .map_err(|_| Error::Invalid)?;
                let sse = request
                    .headers()
                    .get("accept")
                    .and_then(|value| value.to_str().ok())
                    .is_some_and(|value| {
                        value
                            .split(',')
                            .any(|media| media.trim() == "text/event-stream")
                    });
                events::stream(
                    host,
                    plan,
                    claims,
                    conversation_id,
                    principal,
                    tenant_id,
                    stored_owner,
                    after,
                    sse,
                )
                .await
            }
            Route::Approve(_, id) => {
                let approval = self
                    .key
                    .as_ref()
                    .ok_or(Error::Unavailable)?
                    .open_checked::<Approval>(id, &plan.address, &owner)
                    .map_err(|err| match err {
                        token::OpenError::UnsupportedVersion(_) => Error::TokenExpired,
                        token::OpenError::Invalid => Error::NotFound,
                    })?;
                if approval.conversation_digest != token::conversation(conversation_id) {
                    return Err(Error::NotFound);
                }
                let input = read_request(request).await?;
                let allow = match input
                    .get("decision")
                    .and_then(Value::as_str)
                    .filter(|_| single_field(&input))
                {
                    Some("approve") => true,
                    Some("deny") => false,
                    _ => return Err(Error::Invalid),
                };
                self.approve_for(host, plan, &claims, principal, tenant_id, approval, allow)
                    .await?;
                Ok(public(
                    json!({"approval_id":id,"decision":if allow {"approve"} else {"deny"}}),
                ))
            }
            Route::Cancel(_, run_id) => {
                if !token::valid_run(run_id) {
                    return Err(Error::NotFound);
                }
                let run = RunKey::new(
                    &plan.address,
                    principal,
                    tenant_id,
                    &claims.conversation_digest,
                    run_id,
                );
                let owner_replica = self
                    .lookup_owner_replica(host, &run, conversation_id)
                    .await?;
                if let Some(target_replica) = owner_replica
                    .as_deref()
                    .filter(|owner| !owner.is_empty() && *owner != self.replica_id)
                {
                    let payload = RemoteCommandPayload {
                        principal: principal.to_owned(),
                        tenant_id: tenant_id.to_owned(),
                        conversation_digest: claims.conversation_digest.clone(),
                        private_session_id: claims.data.private_session_id.clone(),
                        continuation_token: claims.data.continuation_token.clone(),
                        run_id: run_id.to_owned(),
                        approval_id: String::new(),
                        decision: String::new(),
                    };
                    self.dispatch_remote_command(
                        host,
                        target_replica,
                        &plan.address,
                        "run.cancel",
                        &payload,
                        None,
                    )
                    .await?;
                } else {
                    let control = self.control(
                        plan,
                        "run.cancel",
                        principal,
                        &claims.conversation_digest,
                    )?;
                    let response = control
                        .session(&claims)
                        .field("run_id", json!(run_id))
                        .send("run.cancelled")
                        .await?;
                    if response.run_id != run_id
                        || response.private_session_id != claims.data.private_session_id
                    {
                        return Err(Error::Internal);
                    }
                }
                self.finish_for(host, &run).await;
                Ok(public(json!({"run_id":run_id,"state":"cancelled"})))
            }
            Route::Create => unreachable!(),
        }
    }

    #[cfg_attr(not(test), allow(dead_code))]
    async fn start(
        &self,
        plan: &Plan,
        call: &Call,
        claims: Option<&Claims<Conversation>>,
        message: String,
    ) -> Result<(String, String, ControlResponse), Error> {
        self.start_with_host(None, plan, call, claims, message)
            .await
    }

    async fn start_with_host(
        &self,
        host: Option<&Arc<Host>>,
        plan: &Plan,
        call: &Call,
        claims: Option<&Claims<Conversation>>,
        message: String,
    ) -> Result<(String, String, ControlResponse), Error> {
        if self.key.is_none() {
            return Err(Error::Unavailable);
        }
        let principal = call.principal_id().ok_or(Error::Unauthorized)?;
        let tenant_id = call.tenant_id();
        let run = format!(
            "run_{}",
            crate::process::random_hex::<16>().map_err(|_| Error::Internal)?
        );
        let digest = claims.map_or_else(
            || token::conversation(&run),
            |claims| claims.conversation_digest.clone(),
        );
        let (request, response) = if claims.is_none() {
            ("conversation.create", "conversation.created")
        } else {
            ("conversation.turn", "conversation.turn.accepted")
        };
        let mut control = self.control(plan, request, principal, &digest)?;
        if let Some(claims) = claims {
            control = control.session(claims);
        }
        let run_key = RunKey::new(&plan.address, principal, tenant_id, &digest, &run);
        let traceparent = Some(format!("00-{}-{}-01", call.trace_id, call.span_id));
        let stored_principal = call.principal.clone().map(|mut p| {
            // Never cache privilege flags across the lifetime of a run;
            // MCP tool dispatch re-evaluates them live from the DB session.
            p.superadmin = false;
            p.operator_mode = false;
            p
        });
        {
            let mut state = self.state.lock().expect("assistant state");
            if state.runs.len() >= MAX_RUNS {
                Self::sweep_locked(&mut state);
                while state.runs.len() >= MAX_RUNS {
                    let State {
                        runs, approvals, ..
                    } = &mut *state;
                    let Some(evicted) = runs
                        .iter()
                        .filter(|(key, existing)| {
                            !has_active_approval(approvals, key)
                                && existing.last_active.elapsed() >= RUN_IDLE_EVICT
                        })
                        .min_by_key(|(_, existing)| existing.last_active)
                        .map(|(key, _)| key.clone())
                    else {
                        return Err(Error::Unavailable);
                    };
                    runs.remove(&evicted);
                    approvals.retain(|(key, _), _| key != &evicted);
                }
            }
            let now = Instant::now();
            state.runs.insert(
                run_key.clone(),
                Run {
                    generation: call.generation.clone(),
                    principal: stored_principal.clone(),
                    traceparent: traceparent.clone(),
                    started: now,
                    last_active: now,
                },
            );
        }
        let mut db_cleanup_host: Option<Arc<Host>> = None;
        if let Some(host) = host
            && let Some(db) = assistant_db(host).await?
        {
            let generation_digest = run_generation_digest(&call.generation, Some(plan));
            let principal_json = stored_principal
                .as_ref()
                .map(|p| serde_json::to_value(StoredPrincipal::from_claims(p)))
                .transpose()
                .map_err(|_| Error::Internal)?;
            db.execute(
                "INSERT INTO scenery.assistant_runs (
                    assistant_address, principal_id, tenant_id, conversation_digest, run_id,
                    owner_replica, generation_digest, principal_json, traceparent, started_at, last_active_at
                 ) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, now(), now())
                 ON CONFLICT (assistant_address, principal_id, tenant_id, conversation_digest, run_id)
                 DO UPDATE SET owner_replica = excluded.owner_replica,
                               generation_digest = excluded.generation_digest,
                               principal_json = excluded.principal_json,
                               traceparent = excluded.traceparent,
                               last_active_at = now()",
                &[
                    &run_key.assistant,
                    &run_key.principal,
                    &run_key.tenant,
                    &run_key.conversation,
                    &run_key.run,
                    &self.replica_id,
                    &generation_digest,
                    &principal_json,
                    &traceparent,
                ],
            )
            .await
            .map_err(|_| Error::Unavailable)?;
            db_cleanup_host = Some(Arc::clone(host));
        }
        struct PendingRun<'a> {
            gateway: &'a Gateway,
            host: Option<Arc<Host>>,
            key: Option<RunKey>,
        }
        impl Drop for PendingRun<'_> {
            fn drop(&mut self) {
                if let Some(key) = self.key.take() {
                    self.gateway.finish(&key);
                    if let Some(host) = self.host.take() {
                        tokio::spawn(async move {
                            host.assistants.finish_for(&host, &key).await;
                        });
                    }
                }
            }
        }
        let mut pending = PendingRun {
            gateway: self,
            host: db_cleanup_host,
            key: Some(run_key),
        };
        let response = control
            .field("run_id", json!(run))
            .field("message", json!(message))
            .send(response)
            .await
            .and_then(|result| {
                if result.run_id != run
                    || result.private_session_id.is_empty()
                    || result.continuation_token.is_empty()
                    || claims.is_some_and(|claims| {
                        claims.data.private_session_id != result.private_session_id
                    })
                {
                    return Err(Error::Internal);
                }
                Ok(result)
            })?;
        pending.key = None;
        Ok((run, digest, response))
    }

    async fn load_conversation_for(
        &self,
        host: &Host,
        conversation_id: &str,
        principal: &str,
        tenant_id: &str,
    ) -> Result<Option<StoredConversation>, Error> {
        if let Some(db) = assistant_db(host).await? {
            let digest = token::conversation(conversation_id);
            let row = db
                .query_opt(
                    "SELECT continuation_token, owner_replica FROM scenery.assistant_conversations
                     WHERE conversation_digest = $1
                       AND principal_id = $2
                       AND tenant_id = $3",
                    &[&digest, &principal, &tenant_id],
                )
                .await
                .map_err(|_| Error::Unavailable)?;
            if let Some(row) = row {
                return Ok(Some(StoredConversation {
                    continuation_token: row.get(0),
                    owner_replica: row.get(1),
                }));
            }
            return Ok(None);
        }
        Ok(self
            .state
            .lock()
            .expect("assistant state")
            .conversations
            .get(conversation_id)
            .map(|state| StoredConversation {
                continuation_token: state.continuation.clone(),
                owner_replica: state.owner_replica.clone(),
            }))
    }

    fn remember_continuation(&self, id: &str, continuation: String) {
        let mut state = self.state.lock().expect("assistant state");
        if let Some(existing) = state.conversations.get_mut(id) {
            if !existing.owner_replica.is_empty() && existing.owner_replica != self.replica_id {
                return;
            }
            existing.continuation = continuation;
            existing.owner_replica = self.replica_id.clone();
            existing.updated = Some(Instant::now());
            return;
        }
        if state.conversations.len() >= MAX_CONVERSATIONS
            && let Some(oldest) = state
                .conversations
                .iter()
                .min_by_key(|(_, state)| state.updated)
                .map(|(id, _)| id.clone())
        {
            state.conversations.remove(&oldest);
        }
        state.conversations.insert(
            id.into(),
            ConversationState {
                continuation,
                owner_replica: self.replica_id.clone(),
                updated: Some(Instant::now()),
            },
        );
    }

    async fn remember_continuation_for(
        &self,
        host: &Host,
        assistant_address: &str,
        principal: &str,
        tenant_id: &str,
        id: &str,
        continuation: String,
    ) -> Result<(), Error> {
        if let Some(db) = assistant_db(host).await? {
            let digest = token::conversation(id);
            let affected = db
                .execute(
                    "INSERT INTO scenery.assistant_conversations (
                        conversation_digest, assistant_address, principal_id, tenant_id,
                        owner_replica, continuation_token, updated_at
                     ) VALUES ($1, $2, $3, $4, $5, $6, now())
                     ON CONFLICT (conversation_digest)
                     DO UPDATE SET owner_replica = excluded.owner_replica,
                                   continuation_token = excluded.continuation_token,
                                   updated_at = now()
                     WHERE scenery.assistant_conversations.principal_id = excluded.principal_id
                       AND scenery.assistant_conversations.tenant_id = excluded.tenant_id
                       AND (
                         scenery.assistant_conversations.owner_replica = ''
                         OR scenery.assistant_conversations.owner_replica = excluded.owner_replica
                       )",
                    &[
                        &digest,
                        &assistant_address,
                        &principal,
                        &tenant_id,
                        &self.replica_id,
                        &continuation,
                    ],
                )
                .await
                .map_err(|_| Error::Unavailable)?;
            if affected == 0 {
                return Err(Error::ReplicaMismatch);
            }
        }
        self.remember_continuation(id, continuation);
        Ok(())
    }

    async fn lookup_owner_replica(
        &self,
        host: &Host,
        run: &RunKey,
        conversation_id: &str,
    ) -> Result<Option<String>, Error> {
        let Some(db) = assistant_db(host).await? else {
            return Ok(None);
        };
        if let Some(row) = db
            .query_opt(
                "SELECT owner_replica FROM scenery.assistant_runs
                 WHERE assistant_address = $1
                   AND principal_id = $2
                   AND tenant_id = $3
                   AND conversation_digest = $4
                   AND run_id = $5",
                &[
                    &run.assistant,
                    &run.principal,
                    &run.tenant,
                    &run.conversation,
                    &run.run,
                ],
            )
            .await
            .map_err(|_| Error::Unavailable)?
        {
            let owner: String = row.get(0);
            if !owner.is_empty() {
                return Ok(Some(owner));
            }
        }
        let digest = token::conversation(conversation_id);
        let row = db
            .query_opt(
                "SELECT owner_replica FROM scenery.assistant_conversations
                 WHERE conversation_digest = $1
                   AND principal_id = $2
                   AND tenant_id = $3",
                &[&digest, &run.principal, &run.tenant],
            )
            .await
            .map_err(|_| Error::Unavailable)?;
        Ok(row
            .map(|r| r.get::<_, String>(0))
            .filter(|owner| !owner.is_empty()))
    }

    async fn dispatch_remote_command(
        &self,
        host: &Host,
        target_replica: &str,
        assistant_address: &str,
        command_type: &str,
        payload: &RemoteCommandPayload,
        deterministic_id: Option<&str>,
    ) -> Result<(), Error> {
        let Some(mut db) = assistant_db(host).await? else {
            return Err(Error::Unavailable);
        };
        let cmd_id = match deterministic_id {
            Some(id) => id.to_owned(),
            None => crate::process::random_hex::<16>().map_err(|_| Error::Internal)?,
        };
        let payload_json = serde_json::to_value(payload).map_err(|_| Error::Internal)?;
        db.discard();
        tokio::time::timeout(
            COMMAND_QUERY_TIMEOUT,
            db.execute(
                ASSISTANT_COMMAND_ENQUEUE_SQL,
                &[
                    &cmd_id,
                    &target_replica,
                    &assistant_address,
                    &command_type,
                    &payload_json,
                    &ASSISTANT_COMMAND_CHANNEL,
                ],
            ),
        )
        .await
        .map_err(|_| Error::Unavailable)?
        .map_err(|_| Error::Unavailable)?;
        db.mark_reusable();
        drop(db);

        let deadline = tokio::time::Instant::now() + REMOTE_COMMAND_TIMEOUT;
        let mut poll_delay = Duration::from_millis(50);
        loop {
            if tokio::time::Instant::now() >= deadline {
                if let Ok(Some(mut db)) = assistant_db(host).await {
                    db.discard();
                    if matches!(
                        tokio::time::timeout(
                            COMMAND_QUERY_TIMEOUT,
                            db.execute(ASSISTANT_COMMAND_TIMEOUT_SQL, &[&cmd_id]),
                        )
                        .await,
                        Ok(Ok(_))
                    ) {
                        db.mark_reusable();
                    }
                }
                return Err(Error::Unavailable);
            }
            tokio::select! {
                () = host.stop.cancelled() => return Err(Error::Unavailable),
                () = tokio::time::sleep(poll_delay) => {}
            }
            poll_delay = (poll_delay * 2).min(Duration::from_millis(250));
            let Some(mut db) = assistant_db(host).await? else {
                return Err(Error::Unavailable);
            };
            db.discard();
            let row = tokio::time::timeout(
                COMMAND_QUERY_TIMEOUT,
                db.query_opt(
                    "SELECT status, error_code FROM scenery.assistant_commands WHERE id = $1",
                    &[&cmd_id],
                ),
            )
            .await
            .map_err(|_| Error::Unavailable)?
            .map_err(|_| Error::Unavailable)?;
            db.mark_reusable();
            let Some(row) = row else {
                return Err(Error::Unavailable);
            };
            let status: String = row.get(0);
            let error_code: Option<String> = row.get(1);
            match status.as_str() {
                "completed" => return Ok(()),
                "failed" => return Err(error_from_remote_code(error_code.as_deref())),
                _ => {}
            }
        }
    }

    async fn execute_local_command(
        &self,
        host: &Host,
        assistant_address: &str,
        command_type: &str,
        payload: &RemoteCommandPayload,
    ) -> Result<(), Error> {
        let plan = host
            .bundle
            .host
            .assistants
            .iter()
            .find(|p| p.address == assistant_address)
            .ok_or(Error::NotFound)?;
        let control = self.control(
            plan,
            command_type,
            &payload.principal,
            &payload.conversation_digest,
        )?;
        match command_type {
            "approval.resolve" => {
                let response = control
                    .field("private_session_id", json!(payload.private_session_id))
                    .field("continuation_token", json!(payload.continuation_token))
                    .field("run_id", json!(payload.run_id))
                    .field("approval_id", json!(payload.approval_id))
                    .field("decision", json!(payload.decision))
                    .send("approval.resolved")
                    .await?;
                if response.run_id != payload.run_id
                    || response.approval_id != payload.approval_id
                    || response.private_session_id != payload.private_session_id
                    || response.decision != payload.decision
                {
                    return Err(Error::Internal);
                }
                Ok(())
            }
            "run.cancel" => {
                let response = control
                    .field("private_session_id", json!(payload.private_session_id))
                    .field("continuation_token", json!(payload.continuation_token))
                    .field("run_id", json!(payload.run_id))
                    .send("run.cancelled")
                    .await?;
                if response.run_id != payload.run_id
                    || response.private_session_id != payload.private_session_id
                {
                    return Err(Error::Internal);
                }
                Ok(())
            }
            _ => Err(Error::Internal),
        }
    }

    #[cfg(test)]
    async fn approve(
        &self,
        plan: &Plan,
        claims: &Claims<Conversation>,
        principal: &str,
        tenant_id: &str,
        approval: Claims<Approval>,
        allow: bool,
    ) -> Result<(), Error> {
        self.approve_with_host(None, plan, claims, principal, tenant_id, approval, allow)
            .await
    }

    #[allow(clippy::too_many_arguments)]
    async fn approve_for(
        &self,
        host: &Arc<Host>,
        plan: &Plan,
        claims: &Claims<Conversation>,
        principal: &str,
        tenant_id: &str,
        approval: Claims<Approval>,
        allow: bool,
    ) -> Result<(), Error> {
        self.approve_with_host(
            Some(host),
            plan,
            claims,
            principal,
            tenant_id,
            approval,
            allow,
        )
        .await
    }

    #[allow(clippy::too_many_arguments)]
    async fn approve_with_host(
        &self,
        host: Option<&Arc<Host>>,
        plan: &Plan,
        claims: &Claims<Conversation>,
        principal: &str,
        tenant_id: &str,
        approval: Claims<Approval>,
        allow: bool,
    ) -> Result<(), Error> {
        let run = RunKey::new(
            &plan.address,
            principal,
            tenant_id,
            &claims.conversation_digest,
            &approval.data.run_id,
        );
        let key = (run.clone(), approval.data.approval_id.clone());
        let resolving_decision = if allow {
            Decision::ResolvingApprove
        } else {
            Decision::ResolvingDeny
        };
        let resolving_sql = if allow {
            "resolving_approve"
        } else {
            "resolving_deny"
        };
        let local_tool: bool;
        let is_retry: bool;
        let mut owner_replica: Option<String> = None;
        let db_session = match host {
            Some(host) => assistant_db(host).await?,
            None => None,
        };
        let use_db = db_session.is_some();
        if let Some(db) = db_session {
            if let Some(row) = db
                .query_opt(
                    "UPDATE scenery.assistant_runs
                     SET last_active_at = now()
                     WHERE assistant_address = $1
                       AND principal_id = $2
                       AND tenant_id = $3
                       AND conversation_digest = $4
                       AND run_id = $5
                     RETURNING owner_replica",
                    &[
                        &key.0.assistant,
                        &key.0.principal,
                        &key.0.tenant,
                        &key.0.conversation,
                        &key.0.run,
                    ],
                )
                .await
                .map_err(|_| Error::Unavailable)?
            {
                let replica: String = row.get(0);
                if !replica.is_empty() {
                    owner_replica = Some(replica);
                }
            }
            // Atomically claim delivery with a 15-second `delivery_claimed_at` lease
            // so concurrent identical approval requests can NEVER dispatch duplicate
            // helper calls simultaneously, while sequential retries or crashed claims
            // recover cleanly once released or expired.
            let row = db
                .query_opt(
                    "WITH prev AS (
                       SELECT decision AS prev_decision
                       FROM scenery.assistant_approvals
                       WHERE assistant_address = $1
                         AND principal_id = $2
                         AND tenant_id = $3
                         AND conversation_digest = $4
                         AND run_id = $5
                         AND approval_id = $6
                       FOR UPDATE
                     )
                     UPDATE scenery.assistant_approvals a
                     SET decision = $7,
                         delivery_claimed_at = clock_timestamp(),
                         updated_at = now()
                     FROM prev
                     WHERE a.assistant_address = $1
                       AND a.principal_id = $2
                       AND a.tenant_id = $3
                       AND a.conversation_digest = $4
                       AND a.run_id = $5
                       AND a.approval_id = $6
                       AND (
                         a.decision = 'pending'
                         OR (
                           a.decision = $7
                           AND a.delivered_at IS NULL
                           AND (
                             a.delivery_claimed_at IS NULL
                             OR a.delivery_claimed_at < clock_timestamp() - interval '15 seconds'
                           )
                         )
                       )
                       AND (NOT $8 OR NOT a.local_tool OR a.input_json IS NOT NULL)
                     RETURNING a.local_tool, (prev.prev_decision = $7)",
                    &[
                        &key.0.assistant,
                        &key.0.principal,
                        &key.0.tenant,
                        &key.0.conversation,
                        &key.0.run,
                        &key.1,
                        &resolving_sql,
                        &allow,
                    ],
                )
                .await
                .map_err(|_| Error::Unavailable)?;
            let Some(row) = row else {
                return Err(Error::Conflict);
            };
            local_tool = row.get(0);
            is_retry = row.get(1);
            if let Ok(mut state) = self.state.lock()
                && let Some(pending) = state.approvals.get_mut(&key)
            {
                pending.decision = resolving_decision;
                pending.delivery_claimed_at = Some(Instant::now());
            }
        } else {
            let mut state = self.state.lock().expect("assistant state");
            if let Some(active) = state.runs.get_mut(&key.0) {
                active.last_active = Instant::now();
            }
            let pending = state
                .approvals
                .get_mut(&key)
                .filter(|pending| {
                    pending.decision == Decision::Pending
                        || (pending.decision == resolving_decision
                            && pending.delivered_at.is_none()
                            && pending
                                .delivery_claimed_at
                                .is_none_or(|claimed| claimed.elapsed() >= APPROVAL_DELIVERY_LEASE))
                })
                .ok_or(Error::Conflict)?;
            local_tool = pending.local_tool;
            if allow && local_tool && pending.input.is_none() {
                return Err(Error::Conflict);
            }
            is_retry = pending.decision == resolving_decision;
            pending.decision = resolving_decision;
            pending.delivery_claimed_at = Some(Instant::now());
        }

        let decision = if allow { "allow" } else { "deny" };
        let delivery = if let (Some(host), Some(target_replica)) = (
            host.filter(|_| use_db),
            owner_replica
                .as_deref()
                .filter(|owner| !owner.is_empty() && *owner != self.replica_id),
        ) {
            let payload = RemoteCommandPayload {
                principal: principal.to_owned(),
                tenant_id: tenant_id.to_owned(),
                conversation_digest: claims.conversation_digest.clone(),
                private_session_id: claims.data.private_session_id.clone(),
                continuation_token: claims.data.continuation_token.clone(),
                run_id: approval.data.run_id.clone(),
                approval_id: approval.data.approval_id.clone(),
                decision: decision.to_owned(),
            };
            let command_id = approval_command_id(&key);
            self.dispatch_remote_command(
                host,
                target_replica,
                &plan.address,
                "approval.resolve",
                &payload,
                Some(&command_id),
            )
            .await
        } else {
            let control = self.control(
                plan,
                "approval.resolve",
                principal,
                &claims.conversation_digest,
            );
            match control {
                Ok(control) => {
                    match control
                        .session(claims)
                        .field("run_id", json!(approval.data.run_id))
                        .field("approval_id", json!(approval.data.approval_id))
                        .field("decision", json!(decision))
                        .send("approval.resolved")
                        .await
                    {
                        Ok(response) => {
                            if response.run_id == approval.data.run_id
                                && response.approval_id == approval.data.approval_id
                                && response.private_session_id == claims.data.private_session_id
                                && response.decision == decision
                            {
                                Ok(())
                            } else {
                                Err(Error::Internal)
                            }
                        }
                        Err(err) => Err(err),
                    }
                }
                Err(err) => Err(err),
            }
        };

        // When re-delivering a `resolving_*` approval after a lost ack, Eve may
        // report `approval_not_found` because it already resolved the approval
        // locally; treat that exact retry case idempotently rather than failing.
        let delivery = match delivery {
            Ok(()) => Ok(()),
            Err(Error::ApprovalNotFound) if is_retry => Ok(()),
            Err(err) => Err(err),
        };

        if let Err(err) = delivery {
            self.release_approval_claim(host, use_db, &key, resolving_sql)
                .await;
            return Err(err);
        }

        // Helper confirmed delivery: finalize approval state and persist `delivered_at`.
        // Propagate DB write failures instead of discarding them.
        let final_decision = match (allow, local_tool) {
            (true, true) => Decision::Approved,
            (true, false) => Decision::Consumed,
            (false, _) => Decision::Denied,
        };
        let final_sql = match (allow, local_tool) {
            (true, true) => "approved",
            (true, false) => "consumed",
            (false, _) => "denied",
        };
        if let Some(host) = host
            && use_db
        {
            let db = match assistant_db(host).await {
                Ok(Some(db)) => db,
                _ => {
                    self.release_approval_claim(Some(host), false, &key, resolving_sql)
                        .await;
                    return Err(Error::Unavailable);
                }
            };
            if db
                .execute(
                    "UPDATE scenery.assistant_approvals
                     SET decision = $7,
                         delivered_at = COALESCE(delivered_at, now()),
                         delivery_claimed_at = NULL,
                         updated_at = now()
                     WHERE assistant_address = $1
                       AND principal_id = $2
                       AND tenant_id = $3
                       AND conversation_digest = $4
                       AND run_id = $5
                       AND approval_id = $6
                       AND decision = $8",
                    &[
                        &key.0.assistant,
                        &key.0.principal,
                        &key.0.tenant,
                        &key.0.conversation,
                        &key.0.run,
                        &key.1,
                        &final_sql,
                        &resolving_sql,
                    ],
                )
                .await
                .is_err()
            {
                self.release_approval_claim(Some(host), false, &key, resolving_sql)
                    .await;
                return Err(Error::Unavailable);
            }
        }
        let mut state = self.state.lock().expect("assistant state");
        if let Some(pending) = state.approvals.get_mut(&key)
            && pending.decision == resolving_decision
        {
            pending.decision = final_decision;
            pending.delivery_claimed_at = None;
            pending.delivered_at = Some(Instant::now());
        }
        Ok(())
    }

    async fn release_approval_claim(
        &self,
        host: Option<&Arc<Host>>,
        use_db: bool,
        key: &(RunKey, String),
        resolving_sql: &str,
    ) {
        if let Ok(mut state) = self.state.lock()
            && let Some(pending) = state.approvals.get_mut(key)
            && pending.delivered_at.is_none()
        {
            pending.delivery_claimed_at = None;
        }
        if let Some(host) = host
            && use_db
            && let Ok(Some(mut db)) = assistant_db(host).await
        {
            db.discard();
            if matches!(
                tokio::time::timeout(
                    COMMAND_QUERY_TIMEOUT,
                    db.execute(
                        "UPDATE scenery.assistant_approvals
                         SET delivery_claimed_at = NULL, updated_at = now()
                         WHERE assistant_address = $1
                           AND principal_id = $2
                           AND tenant_id = $3
                           AND conversation_digest = $4
                           AND run_id = $5
                           AND approval_id = $6
                           AND decision = $7
                           AND delivered_at IS NULL",
                        &[
                            &key.0.assistant,
                            &key.0.principal,
                            &key.0.tenant,
                            &key.0.conversation,
                            &key.0.run,
                            &key.1,
                            &resolving_sql,
                        ],
                    ),
                )
                .await,
                Ok(Ok(_))
            ) {
                db.mark_reusable();
            }
        }
    }

    fn control<'a>(
        &'a self,
        plan: &Plan,
        typ: &str,
        principal: &str,
        digest: &str,
    ) -> Result<Control<'a>, Error> {
        let descriptor = self
            .descriptors
            .get(&plan.address)
            .ok_or(Error::Unavailable)?;
        let request_id = crate::process::random_hex::<16>().map_err(|_| Error::Internal)?;
        Ok(Control {
            descriptor,
            client: &self.client,
            input: json!({
                "kind": "scenery.assistant.control.request",
                "schema_revision": "sha256:eb03bc81084232c8d046780dd51041a069f8bc8cc5fc979f5a6d7106d17dd953",
                "type": typ, "request_id":request_id, "principal":principal, "conversation_digest":digest,
                "assistant_address":plan.address, "runtime_revision":plan.runtime_revision, "capability_revision":plan.capability_revision
            }),
        })
    }
}

async fn serve_tools(
    host: Arc<Host>,
    address: String,
    listener: TcpListener,
    stop: CancellationToken,
) -> Result<()> {
    let gateway = Arc::new(crate::mcp::Gateway::default());
    let mut connections = JoinSet::new();
    loop {
        tokio::select! {
            () = stop.cancelled() => break,
            completed = connections.join_next(), if !connections.is_empty() => { let _ = completed; }
            result = listener.accept() => {
                let (socket, remote) = match result {
                    Ok(pair) => pair,
                    Err(error) => {
                        crate::transport::accept_failed(error).await?;
                        continue;
                    }
                };
                if !remote.ip().is_loopback() { continue; }
                let host = host.clone();
                let address = address.clone();
                let gateway = gateway.clone();
                connections.spawn(async move {
                    let service = hyper::service::service_fn(|request| async {
                        let descriptor = &host.assistants.descriptors[&address];
                        let plan = host.bundle.host.assistants.iter().find(|plan| plan.address == address).expect("verified assistant");
                        let manifest = &host.bundle.host.mcp_servers[&plan.mcp_server];
                        Ok::<_, std::convert::Infallible>(gateway.serve(&host, descriptor, manifest, request).await)
                    });
                    let _ = hyper::server::conn::http1::Builder::new()
                        .serve_connection(hyper_util::rt::TokioIo::new(socket), service).await;
                });
            }
        }
    }
    connections.shutdown().await;
    Ok(())
}

struct Control<'a> {
    descriptor: &'a Descriptor,
    client: &'a reqwest::Client,
    input: Value,
}

impl Control<'_> {
    fn session(mut self, claims: &Claims<Conversation>) -> Self {
        self.input["private_session_id"] = json!(claims.data.private_session_id);
        self.input["continuation_token"] = json!(claims.data.continuation_token);
        self
    }

    fn field(mut self, key: &str, value: Value) -> Self {
        self.input[key] = value;
        self
    }

    async fn send(self, expected: &str) -> Result<ControlResponse, Error> {
        let url = self
            .descriptor
            .control_url()
            .ok_or(Error::Unavailable)?
            .join(CONTROL_PATH)
            .map_err(|_| Error::Unavailable)?;
        let response = self
            .client
            .post(url)
            .timeout(Duration::from_secs(15))
            .header(CONTROL_HEADER, &self.descriptor.control_token)
            .json(&self.input)
            .send()
            .await
            .map_err(|_| Error::Unavailable)?;
        let status = response.status();
        let data = crate::transport::read_response(response, CONTROL_LIMIT)
            .await
            .map_err(|_| Error::Internal)?;
        let output: ControlResponse =
            serde_json::from_value(crate::values::parse(&data).map_err(|_| Error::Internal)?)
                .map_err(|_| Error::Internal)?;
        if output.kind != "scenery.assistant.control.response"
            || output.schema_revision
                != "sha256:8b0cefb8d74e4097e7c058205e55b26675c671e2922b9df8fcd8a86403390e4d"
            || self.input["request_id"] != output.request_id
            || output.assistant_address != self.descriptor.assistant_address
            || output.runtime_revision != self.descriptor.runtime_revision
            || output.capability_revision != self.descriptor.capability_revision
        {
            return Err(Error::Unavailable);
        }
        if output.typ == "error" {
            return Err(match output.error["code"].as_str() {
                Some("approval_not_found") => Error::ApprovalNotFound,
                Some(code) if code.ends_with("_not_found") => Error::NotFound,
                Some("cancelled") => Error::Cancelled,
                Some("conflict") => Error::Conflict,
                _ => Error::Unavailable,
            });
        }
        if !status.is_success() || expected != output.typ {
            return Err(Error::Internal);
        }
        Ok(output)
    }
}

#[derive(Deserialize)]
struct ControlResponse {
    kind: String,
    schema_revision: String,
    #[serde(rename = "type")]
    typ: String,
    request_id: String,
    assistant_address: String,
    runtime_revision: String,
    capability_revision: String,
    #[serde(default)]
    private_session_id: String,
    #[serde(default)]
    continuation_token: String,
    #[serde(default)]
    run_id: String,
    #[serde(default)]
    approval_id: String,
    #[serde(default)]
    decision: String,
    #[serde(default)]
    error: Value,
}

async fn read_request(request: Request<Incoming>) -> Result<Value, Error> {
    let bytes = crate::transport::read_request(request, 128 << 10)
        .await
        .map_err(|_| Error::Invalid)?;
    crate::values::parse(&bytes).map_err(|_| Error::Invalid)
}

fn single_field(input: &Value) -> bool {
    input.as_object().is_some_and(|object| object.len() == 1)
}

async fn read_message(request: Request<Incoming>) -> Result<String, Error> {
    let input = read_request(request).await?;
    let msg = input["message"]
        .as_object()
        .filter(|map| map.len() == 2)
        .ok_or(Error::Invalid)?;
    if !single_field(&input) || msg.get("role").and_then(Value::as_str) != Some("user") {
        return Err(Error::Invalid);
    }
    Ok(msg
        .get("content")
        .and_then(Value::as_str)
        .filter(|text| !text.trim().is_empty() && text.len() <= 64 << 10)
        .ok_or(Error::Invalid)?
        .to_owned())
}

fn public(value: Value) -> Reply {
    let mut reply = json_reply(StatusCode::OK, &value);
    header(reply.headers_mut(), "cache-control", "no-store");
    reply
}

fn has_active_approval(
    approvals: &HashMap<(RunKey, String), PendingApproval>,
    key: &RunKey,
) -> bool {
    approvals
        .iter()
        .any(|((run, _), pending)| run == key && pending.decision.is_awaiting_resolution())
}

fn error_to_remote_code(error: &Error) -> &'static str {
    match error {
        Error::NotFound => "not_found",
        Error::ApprovalNotFound => "approval_not_found",
        Error::Conflict => "conflict",
        Error::Cancelled => "cancelled",
        Error::Invalid => "invalid",
        Error::TokenExpired => "token_expired",
        Error::ReplicaMismatch => "assistant_replica_mismatch",
        Error::Forbidden => "forbidden",
        Error::Unauthorized => "unauthorized",
        Error::HeaderTooLarge => "header_too_large",
        Error::Internal => "internal",
        Error::Unavailable => "unavailable",
    }
}

fn error_from_remote_code(code: Option<&str>) -> Error {
    match code {
        Some("not_found") => Error::NotFound,
        Some("approval_not_found") => Error::ApprovalNotFound,
        Some("conflict") => Error::Conflict,
        Some("cancelled") => Error::Cancelled,
        Some("invalid") => Error::Invalid,
        Some("token_expired") => Error::TokenExpired,
        Some("assistant_replica_mismatch") => Error::ReplicaMismatch,
        Some("forbidden") => Error::Forbidden,
        Some("unauthorized") => Error::Unauthorized,
        Some("header_too_large") => Error::HeaderTooLarge,
        Some("internal") => Error::Internal,
        _ => Error::Unavailable,
    }
}

/// Listens on PostgreSQL `LISTEN scenery_assistant_commands` for cross-replica
/// `approval.resolve` and `run.cancel` commands addressed to this replica's
/// loopback Eve helper and updates each command's completion status in Postgres.
async fn run_command_listener(host: Arc<Host>, stop: CancellationToken) {
    const INITIAL_BACKOFF: Duration = Duration::from_millis(250);
    const MAX_BACKOFF: Duration = Duration::from_secs(5);
    const POLL_INTERVAL: Duration = Duration::from_millis(500);
    let mut backoff = INITIAL_BACKOFF;
    loop {
        if stop.is_cancelled() {
            break;
        }
        let schema_ready = tokio::select! {
            () = stop.cancelled() => break,
            result = host.engine.ensure_schema() => result,
        };
        if let Err(error) = schema_ready {
            eprintln!("assistant command listener schema ensure failed: {error:#}");
            tokio::select! {
                () = stop.cancelled() => break,
                () = tokio::time::sleep(backoff) => {}
            }
            backoff = (backoff * 2).min(MAX_BACKOFF);
            continue;
        }
        let connected = tokio::select! {
            () = stop.cancelled() => break,
            result = crate::durable::connect_with_notifications() => result,
        };
        let (client, wakeup, driver) = match connected {
            Ok(parts) => parts,
            Err(error) => {
                eprintln!("assistant command listener connect failed: {error:#}");
                tokio::select! {
                    () = stop.cancelled() => break,
                    () = tokio::time::sleep(backoff) => {}
                }
                backoff = (backoff * 2).min(MAX_BACKOFF);
                continue;
            }
        };
        let listen_sql = format!("LISTEN {ASSISTANT_COMMAND_CHANNEL}");
        let listen_result = tokio::select! {
            () = stop.cancelled() => {
                driver.abort();
                break;
            }
            result = tokio::time::timeout(COMMAND_QUERY_TIMEOUT, client.batch_execute(&listen_sql)) => result,
        };
        match listen_result {
            Ok(Ok(())) => {}
            Ok(Err(error)) => {
                eprintln!("assistant command LISTEN failed: {error}");
                driver.abort();
                tokio::select! {
                    () = stop.cancelled() => break,
                    () = tokio::time::sleep(backoff) => {}
                }
                backoff = (backoff * 2).min(MAX_BACKOFF);
                continue;
            }
            Err(_) => {
                eprintln!("assistant command LISTEN timed out");
                driver.abort();
                tokio::select! {
                    () = stop.cancelled() => break,
                    () = tokio::time::sleep(backoff) => {}
                }
                backoff = (backoff * 2).min(MAX_BACKOFF);
                continue;
            }
        }
        backoff = INITIAL_BACKOFF;
        if let Err(error) = process_pending_commands(&host, &client).await {
            eprintln!("assistant command initial processing failed: {error:#}");
            driver.abort();
            tokio::select! {
                () = stop.cancelled() => break,
                () = tokio::time::sleep(backoff) => {}
            }
            backoff = (backoff * 2).min(MAX_BACKOFF);
            continue;
        }
        let mut poll = tokio::time::interval(POLL_INTERVAL);
        poll.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
        poll.tick().await;
        loop {
            tokio::select! {
                biased;
                () = stop.cancelled() => {
                    driver.abort();
                    return;
                }
                active = wakeup.notified() => {
                    if !active {
                        break;
                    }
                    if let Err(error) = process_pending_commands(&host, &client).await {
                        eprintln!("assistant command processing failed: {error:#}");
                        break;
                    }
                }
                _ = poll.tick() => {
                    if let Err(error) = process_pending_commands(&host, &client).await {
                        eprintln!("assistant command poll failed: {error:#}");
                        break;
                    }
                }
            }
        }
        driver.abort();
        tokio::select! {
            () = stop.cancelled() => break,
            () = tokio::time::sleep(backoff) => {}
        }
        backoff = (backoff * 2).min(MAX_BACKOFF);
    }
}

async fn process_pending_commands(
    host: &Host,
    client: &tokio_postgres::Client,
) -> anyhow::Result<()> {
    let rows = tokio::time::timeout(
        COMMAND_QUERY_TIMEOUT,
        client.query(
            "SELECT id
             FROM scenery.assistant_commands
             WHERE target_replica = $1 AND status = 'pending'
             ORDER BY created_at ASC
             LIMIT 16",
            &[&host.assistants.replica_id],
        ),
    )
    .await
    .map_err(|_| anyhow::anyhow!("assistant command query timed out"))??;
    for row in rows {
        let id: String = row.get(0);
        // Atomically transition pending -> running BEFORE invoking Eve so an
        // already-claimed, completed, or sender-timed-out command is never
        // executed twice or after sender failure.
        let Some(claimed) = tokio::time::timeout(
            COMMAND_QUERY_TIMEOUT,
            client.query_opt(ASSISTANT_COMMAND_CLAIM_SQL, &[&id]),
        )
        .await
        .map_err(|_| anyhow::anyhow!("assistant command claim timed out"))??
        else {
            continue;
        };
        let assistant_address: String = claimed.get(0);
        let command_type: String = claimed.get(1);
        let payload_json: Value = claimed.get(2);
        let result = match serde_json::from_value::<RemoteCommandPayload>(payload_json) {
            Ok(payload) => {
                host.assistants
                    .execute_local_command(host, &assistant_address, &command_type, &payload)
                    .await
            }
            Err(_) => Err(Error::Internal),
        };
        match result {
            Ok(()) => {
                tokio::time::timeout(
                    COMMAND_QUERY_TIMEOUT,
                    client.execute(ASSISTANT_COMMAND_COMPLETE_SQL, &[&id]),
                )
                .await
                .map_err(|_| anyhow::anyhow!("assistant command completion update timed out"))??;
            }
            Err(error) => {
                let code = error_to_remote_code(&error);
                tokio::time::timeout(
                    COMMAND_QUERY_TIMEOUT,
                    client.execute(ASSISTANT_COMMAND_FAIL_SQL, &[&id, &code]),
                )
                .await
                .map_err(|_| anyhow::anyhow!("assistant command failure update timed out"))??;
            }
        }
    }
    Ok(())
}

pub(crate) use events::Error;

#[path = "assistant_events.rs"]
mod events;
