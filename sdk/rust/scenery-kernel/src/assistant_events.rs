use std::collections::VecDeque;
use std::io;
use std::sync::LazyLock;

use bytes::Bytes;
use futures_util::TryStreamExt;
use http_body_util::{BodyExt, StreamBody};
use hyper::body::Frame;
use regex::Regex;
use tokio::io::{AsyncBufReadExt, AsyncReadExt, BufReader};
use tokio_util::io::StreamReader;
use unicode_normalization::UnicodeNormalization;

use super::*;

#[derive(Debug)]
pub(crate) enum Error {
    Invalid,
    TokenExpired,
    HeaderTooLarge,
    Unauthorized,
    Forbidden,
    NotFound,
    ApprovalNotFound,
    Conflict,
    Cancelled,
    ReplicaMismatch,
    Unavailable,
    Internal,
}

impl Error {
    pub(crate) fn reply(self) -> Reply {
        let (status, code, message) = match self {
            Self::Invalid => (
                StatusCode::BAD_REQUEST,
                "invalid_request",
                "invalid assistant request",
            ),
            Self::TokenExpired => (
                StatusCode::GONE,
                "token_expired",
                "assistant token version is expired; reconnect to start a new conversation",
            ),
            Self::HeaderTooLarge => (
                StatusCode::REQUEST_HEADER_FIELDS_TOO_LARGE,
                "request_header_too_large",
                "request headers exceed the declared limit",
            ),
            Self::Unauthorized => (
                StatusCode::UNAUTHORIZED,
                "unauthorized",
                "assistant authentication required",
            ),
            Self::Forbidden => (
                StatusCode::FORBIDDEN,
                "forbidden",
                "assistant request forbidden",
            ),
            Self::NotFound | Self::ApprovalNotFound => (
                StatusCode::NOT_FOUND,
                "not_found",
                "assistant resource not found",
            ),
            Self::Conflict => (
                StatusCode::CONFLICT,
                "conflict",
                "assistant approval is no longer pending",
            ),
            Self::Cancelled => (StatusCode::CONFLICT, "cancelled", "assistant run cancelled"),
            Self::ReplicaMismatch => (
                StatusCode::SERVICE_UNAVAILABLE,
                "assistant_replica_mismatch",
                "assistant conversation is owned by another active replica",
            ),
            Self::Unavailable => (
                StatusCode::SERVICE_UNAVAILABLE,
                "unavailable",
                "assistant runtime unavailable",
            ),
            Self::Internal => (
                StatusCode::INTERNAL_SERVER_ERROR,
                "internal",
                "assistant request failed",
            ),
        };
        let mut reply = json_reply(status, &json!({"code":code,"message":message}));
        header(reply.headers_mut(), "cache-control", "no-store");
        reply
    }
}

const MAX_EVENT: usize = 1 << 20;

#[allow(clippy::too_many_arguments)]
pub(super) async fn stream(
    host: &Arc<Host>,
    plan: &Plan,
    claims: Claims<Conversation>,
    conversation_id: &str,
    principal: &str,
    tenant_id: &str,
    owner_replica: Option<&str>,
    after: u64,
    sse: bool,
) -> Result<Reply, Error> {
    ensure_local_conversation_owner(&host.assistants.replica_id, owner_replica)?;
    let descriptor = host
        .assistants
        .descriptors
        .get(&plan.address)
        .ok_or(Error::Unavailable)?;
    let mut url = descriptor.control_url().ok_or(Error::Unavailable)?;
    url.path_segments_mut()
        .map_err(|_| Error::Unavailable)?
        .clear()
        .extend([
            "scenery",
            "v1",
            "control",
            "sessions",
            &claims.data.private_session_id,
            "events",
        ]);
    // Replay from the beginning to derive exactly the same redacted deltas
    // on reconnect, regardless of where the caller resumes.
    url.query_pairs_mut().append_pair("after", "0");
    let response = host
        .assistants
        .client
        .get(url)
        .timeout(Duration::from_secs(300))
        .header(CONTROL_HEADER, &descriptor.control_token)
        .header("accept", "application/x-ndjson")
        .send()
        .await
        .map_err(|_| Error::Unavailable)?;
    if response.status() != StatusCode::OK
        || !response
            .headers()
            .get("content-type")
            .and_then(|value| value.to_str().ok())
            .is_some_and(|value| value.split(';').next() == Some("application/x-ndjson"))
    {
        return Err(Error::Unavailable);
    }
    // Each line is bounded below; the replay as a whole is not. It restarts
    // from the first event on every connection, so a cap on its total size
    // would end a long conversation for good once its history outgrew it.
    let reader = BufReader::new(StreamReader::new(
        response.bytes_stream().map_err(io::Error::other),
    ));
    let events = EventStream {
        host: host.clone(),
        claims,
        conversation_id: conversation_id.into(),
        principal: principal.into(),
        tenant_id: tenant_id.into(),
        capability_revision: plan.capability_revision.clone(),
        runtime_revision: plan.runtime_revision.clone(),
        name: plan.address.rsplit('/').next().unwrap_or_default().into(),
        server: plan.mcp_server.clone(),
        cursor: 0,
        after,
        redactor: Redactor::default(),
        delta: None,
        ready: VecDeque::new(),
        done: false,
        sse,
        last_db_touch: None,
    };
    let stream =
        futures_util::stream::unfold((reader, events), |(mut reader, mut events)| async move {
            loop {
                if let Some(event) = events.ready.pop_front() {
                    if event["sequence"]
                        .as_u64()
                        .is_some_and(|seq| seq > events.after)
                    {
                        let encoded = crate::values::encode(&event);
                        let frame = if events.sse {
                            format!("data: {encoded}\n\n")
                        } else {
                            format!("{encoded}\n")
                        };
                        return Some((
                            Ok::<_, io::Error>(Frame::data(Bytes::from(frame))),
                            (reader, events),
                        ));
                    }
                    continue;
                }
                if events.done {
                    return None;
                }
                let mut data = Vec::new();
                let mut line = (&mut reader).take((MAX_EVENT + 1) as u64);
                let read = tokio::select! {
                    () = events.host.stop.cancelled() => return None,
                    read = line.read_until(b'\n', &mut data) => read,
                };
                match read {
                    Ok(0) => {
                        events.flush_delta();
                        events.done = true;
                    }
                    Ok(n) if n <= MAX_EVENT && data.last() == Some(&b'\n') => {
                        let event = crate::values::parse(&data)
                            .ok()
                            .and_then(|value| serde_json::from_value(value).ok());
                        let accepted = match event {
                            Some(event) => events.accept(event).await.is_ok(),
                            None => false,
                        };
                        if !accepted {
                            return Some((
                                Err(io::Error::other("invalid assistant event")),
                                (reader, events),
                            ));
                        }
                    }
                    _ => {
                        return Some((
                            Err(io::Error::other("incomplete assistant event")),
                            (reader, events),
                        ));
                    }
                }
            }
        });
    let mut reply = crate::host::empty(StatusCode::OK);
    header(
        reply.headers_mut(),
        "content-type",
        if sse {
            "text/event-stream; charset=utf-8"
        } else {
            "application/x-ndjson; charset=utf-8"
        },
    );
    header(reply.headers_mut(), "cache-control", "no-store");
    header(reply.headers_mut(), "x-accel-buffering", "no");
    header(reply.headers_mut(), "x-contract-compression", "identity");
    *reply.body_mut() = StreamBody::new(stream).boxed_unsync();
    Ok(reply)
}

#[derive(Deserialize)]
struct PrivateEvent {
    kind: String,
    schema_revision: String,
    #[serde(rename = "type")]
    typ: String,
    assistant_address: String,
    runtime_revision: String,
    capability_revision: String,
    private_session_id: String,
    continuation_token: String,
    run_id: String,
    sequence: u64,
    occurred_at: String,
    #[serde(default)]
    capability_name: String,
    #[serde(default)]
    approval_id: String,
    #[serde(default)]
    capability_proposal: Value,
    #[serde(default)]
    approval_wait: Value,
    data: Value,
}

struct EventStream {
    host: Arc<Host>,
    claims: Claims<Conversation>,
    conversation_id: String,
    principal: String,
    tenant_id: String,
    capability_revision: String,
    runtime_revision: String,
    name: String,
    server: String,
    cursor: u64,
    after: u64,
    redactor: Redactor,
    delta: Option<Value>,
    ready: VecDeque<Value>,
    done: bool,
    sse: bool,
    last_db_touch: Option<Instant>,
}

impl EventStream {
    async fn accept(&mut self, event: PrivateEvent) -> Result<(), Error> {
        if event.kind != "scenery.assistant.control.event"
            || event.schema_revision
                != "sha256:0a6e5fc603f3bb2ea15292b5910af273887003be5a7ae604745501b831a65df8"
            || event.assistant_address != self.claims.assistant_address
            || event.runtime_revision != self.runtime_revision
            || event.capability_revision != self.capability_revision
            || event.private_session_id != self.claims.data.private_session_id
            || event.continuation_token != self.claims.data.continuation_token
            || event.sequence <= self.cursor
            || !token::valid_run(&event.run_id)
            || !token::valid_time(&event.occurred_at)
        {
            return Err(Error::Internal);
        }
        self.cursor = event.sequence;
        let run = RunKey::new(
            &event.assistant_address,
            &self.principal,
            &self.tenant_id,
            &self.claims.conversation_digest,
            &event.run_id,
        );
        if !matches!(
            event.typ.as_str(),
            "run.completed" | "run.cancelled" | "run.failed"
        ) {
            let should_db_touch = self
                .last_db_touch
                .is_none_or(|at| at.elapsed() >= Duration::from_secs(10));
            if should_db_touch {
                self.host.assistants.touch_for(&self.host, &run).await;
                self.last_db_touch = Some(Instant::now());
            } else {
                self.host.assistants.touch(&run);
            }
        }
        let capability = &event.capability_name;
        let (typ, data) = match event.typ.as_str() {
            "run.started" => ("run.started", json!({"state":"started"})),
            "text.delta" => {
                let text = event.data["text"].as_str().ok_or(Error::Internal)?;
                let replacement = self.redactor.write(text);
                ("message.delta", json!({"text":replacement}))
            }
            "message.completed" => (
                "message.completed",
                json!({"text": redact(event.data["text"].as_str().unwrap_or_default())}),
            ),
            "capability.proposal" => {
                let proposal = event.capability_proposal;
                let cap = proposal["capability_name"].as_str().unwrap_or(capability);
                let id = proposal["approval_id"]
                    .as_str()
                    .unwrap_or(&event.approval_id);
                let input = proposal.get("input").cloned().unwrap_or(event.data);
                let approval = self.public_approval(&run, cap, id, None).await?;
                (
                    "capability.proposed",
                    json!({"capability":redact(cap),"approval_id":approval,"input":redact_json(input)}),
                )
            }
            "approval.wait" => {
                let id = event.approval_wait["approval_id"]
                    .as_str()
                    .unwrap_or(&event.approval_id);
                let approval = self
                    .public_approval(&run, capability, id, event.data.get("input").cloned())
                    .await?;
                (
                    "approval.required",
                    json!({"capability":redact(capability),"approval_id":approval}),
                )
            }
            "capability.started" => (
                "capability.started",
                json!({"capability":redact(capability)}),
            ),
            "capability.completed" => {
                if event.data["ok"].as_bool() == Some(true) {
                    (
                        "capability.completed",
                        json!({"capability":redact(capability),"state":"completed"}),
                    )
                } else {
                    (
                        "capability.failed",
                        json!({"capability":redact(capability),"state":"failed"}),
                    )
                }
            }
            "run.completed" | "run.cancelled" => {
                self.host.assistants.finish_for(&self.host, &run).await;
                let state = if event.typ == "run.completed" {
                    "completed"
                } else {
                    "cancelled"
                };
                (event.typ.as_str(), json!({"state":state}))
            }
            "run.failed" => {
                self.host.assistants.finish_for(&self.host, &run).await;
                (
                    "run.failed",
                    json!({"code":"assistant_failed","message":"assistant run failed"}),
                )
            }
            "runtime.crashed" | "runtime.restarting" => {
                ("runtime.restarting", json!({"state":"restarting"}))
            }
            _ => return Err(Error::Internal),
        };
        let public = json!({
            "type": format!("assistant.{typ}"), "assistant":self.name, "conversation_id":self.conversation_id,
            "run_id":event.run_id, "sequence":event.sequence, "occurred_at":event.occurred_at, "data":data,
        });
        if typ == "message.delta" {
            if let Some(previous) = self.delta.replace(public) {
                self.ready.push_back(previous);
            }
        } else {
            self.flush_delta();
            self.ready.push_back(public);
        }
        Ok(())
    }

    fn flush_delta(&mut self) {
        if let Some(mut previous) = self.delta.take() {
            let mut text = previous["data"]["text"]
                .as_str()
                .unwrap_or_default()
                .to_owned();
            text.push_str(&self.redactor.flush());
            previous["data"]["text"] = json!(text);
            self.ready.push_back(previous);
        }
    }

    async fn public_approval(
        &self,
        run: &RunKey,
        capability: &str,
        private_id: &str,
        input: Option<Value>,
    ) -> Result<String, Error> {
        let manifest = &self.host.bundle.host.mcp_servers[&self.server];
        // The adapter may prefix imported connection tools with the connection name.
        let local = capability.strip_prefix("scenery__").unwrap_or(capability);
        let approved_tool = manifest
            .capabilities
            .iter()
            .any(|cap| cap.name == local && cap.approval == crate::mcp::Approval::Always);
        if let Some(db) = assistant_db(&self.host).await? {
            let stored_input = if approved_tool { input.clone() } else { None };
            if let Some(row) = db
                .query_opt(
                    "SELECT token, capability, input_json FROM scenery.assistant_approvals
                     WHERE assistant_address = $1
                       AND principal_id = $2
                       AND tenant_id = $3
                       AND conversation_digest = $4
                       AND run_id = $5
                       AND approval_id = $6",
                    &[
                        &run.assistant,
                        &run.principal,
                        &run.tenant,
                        &run.conversation,
                        &run.run,
                        &private_id,
                    ],
                )
                .await
                .map_err(|_| Error::Unavailable)?
            {
                let token: String = row.get(0);
                let existing_cap: String = row.get(1);
                let existing_input: Option<Value> = row.get(2);
                if approved_tool
                    && existing_cap == local
                    && existing_input.is_none()
                    && stored_input.is_some()
                {
                    let _ = db
                        .execute(
                            "UPDATE scenery.assistant_approvals
                             SET input_json = $7, updated_at = now()
                             WHERE assistant_address = $1
                               AND principal_id = $2
                               AND tenant_id = $3
                               AND conversation_digest = $4
                               AND run_id = $5
                               AND approval_id = $6
                               AND input_json IS NULL",
                            &[
                                &run.assistant,
                                &run.principal,
                                &run.tenant,
                                &run.conversation,
                                &run.run,
                                &private_id,
                                &stored_input,
                            ],
                        )
                        .await;
                }
                return Ok(token);
            }
            let sealed = self
                .host
                .assistants
                .key
                .as_ref()
                .ok_or(Error::Unavailable)?
                .seal(
                    &run.assistant,
                    &self.claims.owner_digest,
                    &token::conversation(&self.conversation_id),
                    Approval {
                        run_id: run.run.clone(),
                        approval_id: private_id.into(),
                        decision_context: format!("capability:{}", redact(capability)),
                    },
                )
                .ok_or(Error::Internal)?;
            let row = db
                .query_opt(
                    "INSERT INTO scenery.assistant_approvals (
                        assistant_address, principal_id, tenant_id, conversation_digest, run_id,
                        approval_id, token, capability, input_json, local_tool, decision
                     )
                     SELECT r.assistant_address, r.principal_id, r.tenant_id, r.conversation_digest, r.run_id,
                            $6, $7, $8, $9, $10, 'pending'
                     FROM scenery.assistant_runs r
                     WHERE r.assistant_address = $1
                       AND r.principal_id = $2
                       AND r.tenant_id = $3
                       AND r.conversation_digest = $4
                       AND r.run_id = $5
                     ON CONFLICT (assistant_address, principal_id, tenant_id, conversation_digest, run_id, approval_id)
                     DO UPDATE SET input_json = COALESCE(scenery.assistant_approvals.input_json, excluded.input_json),
                                   updated_at = now()
                     RETURNING token",
                    &[
                        &run.assistant,
                        &run.principal,
                        &run.tenant,
                        &run.conversation,
                        &run.run,
                        &private_id,
                        &sealed,
                        &local,
                        &stored_input,
                        &approved_tool,
                    ],
                )
                .await
                .map_err(|_| Error::Unavailable)?;
            return Ok(row.map_or(sealed, |row| row.get(0)));
        }
        let index = (run.clone(), private_id.into());
        let mut state = self.host.assistants.state.lock().expect("assistant state");
        if let Some(pending) = state.approvals.get_mut(&index) {
            if approved_tool
                && pending.capability == local
                && pending.input.is_none()
                && input.is_some()
            {
                pending.input = input;
            }
            return Ok(pending.token.clone());
        }
        let token = self
            .host
            .assistants
            .key
            .as_ref()
            .ok_or(Error::Unavailable)?
            .seal(
                &run.assistant,
                &self.claims.owner_digest,
                &token::conversation(&self.conversation_id),
                Approval {
                    run_id: run.run.clone(),
                    approval_id: private_id.into(),
                    decision_context: format!("capability:{}", redact(capability)),
                },
            )
            .ok_or(Error::Internal)?;
        if state.runs.contains_key(run) {
            if state.approvals.len() >= MAX_RUNS {
                return Err(Error::Unavailable);
            }
            state.approvals.insert(
                index,
                PendingApproval {
                    token: token.clone(),
                    capability: local.into(),
                    input: if approved_tool { input } else { None },
                    local_tool: approved_tool,
                    decision: Decision::Pending,
                    delivery_claimed_at: None,
                    delivered_at: None,
                },
            );
        }
        Ok(token)
    }
}

static SIGNATURES: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
    r#"(?i)@vercel/connect/eve|node_modules/eve|from "eve[/"]|/eve/v1|/eve/|eve_|eve-|eve|scenery"#
).expect("redaction patterns")
});
static WORD: LazyLock<Regex> = LazyLock::new(|| Regex::new(r"^[\pL\pN\pM_]$").expect("word rune"));

fn word(c: char) -> bool {
    WORD.is_match(c.encode_utf8(&mut [0; 4]))
}

#[derive(Default)]
struct Redactor {
    pending: String,
    previous: Option<char>,
}

impl Redactor {
    fn write(&mut self, text: &str) -> String {
        self.pending.push_str(text);
        self.pending = self.pending.nfkc().collect();
        let safe = self
            .pending
            .char_indices()
            .rev()
            .nth(23)
            .map_or(0, |(offset, _)| offset);
        self.prefix(safe)
    }

    fn flush(&mut self) -> String {
        let text = self.prefix(self.pending.len());
        self.previous = None;
        text
    }

    fn prefix(&mut self, mut limit: usize) -> String {
        let mut output = String::new();
        let mut position = 0;
        for matched in SIGNATURES.find_iter(&self.pending) {
            if matched.start() >= limit {
                break;
            }
            let literal = matched.as_str();
            let before = self.pending[..matched.start()]
                .chars()
                .next_back()
                .or(self.previous)
                .is_some_and(word);
            let after = self.pending[matched.end()..]
                .chars()
                .next()
                .is_some_and(word);
            if literal.eq_ignore_ascii_case("eve") && (before || after)
                || (literal.ends_with('_') || literal.ends_with('-')) && before
            {
                continue;
            }
            if matched.end() > limit {
                limit = matched.start();
                break;
            }
            output.push_str(&self.pending[position..matched.start()]);
            output.push_str("assistant runtime");
            position = matched.end();
        }
        output.push_str(&self.pending[position..limit]);
        self.previous = self.pending[..limit].chars().next_back().or(self.previous);
        self.pending.drain(..limit);
        output
    }
}

fn redact(text: &str) -> String {
    let mut redactor = Redactor {
        pending: text.nfkc().collect(),
        previous: None,
    };
    redactor.flush()
}

fn redact_json(value: Value) -> Value {
    match value {
        Value::String(value) => json!(redact(&value)),
        Value::Array(values) => Value::Array(values.into_iter().map(redact_json).collect()),
        Value::Object(fields) => Value::Object(
            fields
                .into_iter()
                .filter(|(key, _)| {
                    let key = key.to_ascii_lowercase();
                    !["provider", "private", "continuation", "session"]
                        .iter()
                        .any(|word| key.contains(word))
                })
                .map(|(key, value)| (redact(&key), redact_json(value)))
                .collect(),
        ),
        other => other,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::fs::Permissions;
    use std::os::unix::fs::PermissionsExt;

    #[test]
    fn redacts_signatures_across_events_without_removing_word_fragments() {
        let input = "Some long text. The previous evening with EVE and /eve/v1 and SceNery.";
        let expected = "Some long text. The previous evening with assistant runtime and assistant runtime and assistant runtime.";
        for (i, _) in input.char_indices() {
            let mut state = Redactor::default();
            let output = state.write(&input[..i]) + &state.write(&input[i..]) + &state.flush();
            assert_eq!(output, expected, "split at {i}");
        }
    }

    fn test_plan() -> Plan {
        serde_json::from_value(json!({
            "address": "app/assistant/tools",
            "path": "/assistants/tools",
            "mcp_server": "app/mcp_server/tools",
            "authentication": "auth",
            "session_access": "initiator",
            "runtime_revision": "runtime",
            "capability_revision": "capabilities",
            "policy": {
                "BindingAddress": "app/binding/tool",
                "AuthorizationStrategy": "public",
                "AuthorizationRules": [],
                "TotalInvocationTimeoutNanos": 0,
                "MaxRequestHeaderBytes": 0,
                "CORS": "none",
                "AllowedOrigins": [],
                "TransportStatuses": {}
            }
        }))
        .unwrap()
    }

    fn test_gateway(dir: &Path, control_address: &str, plan: &Plan) -> anyhow::Result<Gateway> {
        let runtime = dir.join("descriptors.json");
        let key = dir.join("key");
        let descriptor = json!({"assistants":[{
            "assistant_address": plan.address,
            "control_address": control_address,
            "control_token": "private",
            "runtime_revision": "runtime",
            "capability_revision": "capabilities"
        }]});
        std::fs::write(&runtime, descriptor.to_string())?;
        std::fs::set_permissions(&runtime, Permissions::from_mode(0o600))?;
        std::fs::write(&key, "0123456789abcdef0123456789abcdef")?;
        std::fs::set_permissions(&key, Permissions::from_mode(0o600))?;
        Gateway::new(Some(&runtime), Some(&key), std::slice::from_ref(plan))
    }

    fn test_call(generation: Arc<Generation>) -> anyhow::Result<Call> {
        let mut call = Call::new(
            generation,
            &hyper::HeaderMap::new(),
            "POST",
            "/assistants/tools/v1/conversations",
            Duration::from_secs(5),
        )?;
        call.principal = Some(auth::Claims {
            user: "user-one".into(),
            ..Default::default()
        });
        Ok(call)
    }

    #[tokio::test]
    async fn pending_run_guard_and_idle_eviction_prevent_run_table_leaks() -> anyhow::Result<()> {
        let dir = tempfile::tempdir()?;
        let listener = TcpListener::bind("127.0.0.1:0").await?;
        let address = listener.local_addr()?;
        let respond_immediately = Arc::new(std::sync::atomic::AtomicBool::new(false));
        let server = tokio::spawn({
            let respond_immediately = respond_immediately.clone();
            async move {
                loop {
                    let Ok((socket, _)) = listener.accept().await else {
                        break;
                    };
                    let respond_immediately = respond_immediately.clone();
                    tokio::spawn(async move {
                        let service = hyper::service::service_fn(move |request| {
                            let respond_immediately = respond_immediately.clone();
                            async move {
                                if !respond_immediately.load(std::sync::atomic::Ordering::Relaxed) {
                                    std::future::pending::<()>().await;
                                }
                                let body = crate::transport::read(request.into_body(), 16 << 10)
                                    .await
                                    .unwrap();
                                let input: Value = serde_json::from_slice(&body).unwrap();
                                Ok::<_, std::convert::Infallible>(crate::transport::response(
                                    StatusCode::OK,
                                    json!({
                                        "kind": "scenery.assistant.control.response",
                                        "schema_revision": "sha256:8b0cefb8d74e4097e7c058205e55b26675c671e2922b9df8fcd8a86403390e4d",
                                        "type": "conversation.created",
                                        "request_id": input["request_id"],
                                        "assistant_address": "app/assistant/tools",
                                        "runtime_revision": "runtime",
                                        "capability_revision": "capabilities",
                                        "private_session_id": "private-session",
                                        "continuation_token": "private-continuation",
                                        "run_id": input["run_id"]
                                    })
                                    .to_string(),
                                ))
                            }
                        });
                        let _ = hyper::server::conn::http1::Builder::new()
                            .serve_connection(hyper_util::rt::TokioIo::new(socket), service)
                            .await;
                    });
                }
            }
        });

        let plan = test_plan();
        let gateway = test_gateway(dir.path(), &format!("http://{address}"), &plan)?;
        let generation = Arc::new(Generation {
            number: 1,
            identity: crate::process::BuildIdentity {
                contract_revision: "contract".into(),
                implementation_revision: String::new(),
                build_input_digest: String::new(),
                go_target: "worker".into(),
            },
            workers: BTreeMap::new(),
            retired: CancellationToken::new(),
        });
        let call = test_call(generation.clone())?;

        // Dropping an in-flight `start` future must remove the pre-inserted run.
        let timed_out = tokio::time::timeout(
            Duration::from_millis(25),
            gateway.start(&plan, &call, None, "hello".into()),
        )
        .await;
        assert!(timed_out.is_err());
        assert!(gateway.state.lock().unwrap().runs.is_empty());

        // When MAX_RUNS are all active (< 30s), new starts return 503 Unavailable.
        respond_immediately.store(true, std::sync::atomic::Ordering::Relaxed);
        let now = Instant::now();
        {
            let mut state = gateway.state.lock().unwrap();
            for index in 0..MAX_RUNS {
                state.runs.insert(
                    RunKey::new(
                        &plan.address,
                        "user-one",
                        "tenant-one",
                        "conv",
                        &format!("run_{index:04}"),
                    ),
                    Run {
                        generation: generation.clone(),
                        principal: call.principal.clone(),
                        traceparent: None,
                        started: now,
                        last_active: now,
                    },
                );
            }
        }
        assert!(matches!(
            gateway.start(&plan, &call, None, "hello".into()).await,
            Err(Error::Unavailable)
        ));

        // An active pending approval shields an idle run from 30s eviction until resolved.
        let oldest = RunKey::new(&plan.address, "user-one", "tenant-one", "conv", "run_0000");
        {
            let mut state = gateway.state.lock().unwrap();
            state.runs.get_mut(&oldest).unwrap().last_active = now - Duration::from_secs(35);
            state.approvals.insert(
                (oldest.clone(), "apr_1".into()),
                PendingApproval {
                    token: "tok".into(),
                    capability: "write".into(),
                    input: None,
                    local_tool: false,
                    decision: Decision::Pending,
                    delivery_claimed_at: None,
                    delivered_at: None,
                },
            );
        }
        assert!(matches!(
            gateway.start(&plan, &call, None, "hello".into()).await,
            Err(Error::Unavailable)
        ));
        {
            let mut state = gateway.state.lock().unwrap();
            state
                .approvals
                .get_mut(&(oldest.clone(), "apr_1".into()))
                .unwrap()
                .decision = Decision::Denied;
        }
        assert!(
            gateway
                .start(&plan, &call, None, "hello".into())
                .await
                .is_ok()
        );
        {
            let state = gateway.state.lock().unwrap();
            assert_eq!(state.runs.len(), MAX_RUNS);
            assert!(!state.runs.contains_key(&oldest));
            assert!(state.approvals.is_empty());
        }

        // Making one entry exceed 900s sweeps it during `start` without needing eviction.
        let expired = RunKey::new(&plan.address, "user-one", "tenant-one", "conv", "run_0001");
        gateway
            .state
            .lock()
            .unwrap()
            .runs
            .get_mut(&expired)
            .unwrap()
            .last_active = now - Duration::from_secs(905);
        assert!(
            gateway
                .start(&plan, &call, None, "hello".into())
                .await
                .is_ok()
        );
        assert!(!gateway.state.lock().unwrap().runs.contains_key(&expired));

        // A run with a pending approval must survive the 900s idle sweep and eviction.
        let pending_key = RunKey::new(
            &plan.address,
            "user-one",
            "tenant-one",
            "conv",
            "run_pending",
        );
        {
            let mut state = gateway.state.lock().unwrap();
            state.runs.insert(
                pending_key.clone(),
                Run {
                    generation: generation.clone(),
                    principal: call.principal.clone(),
                    traceparent: None,
                    started: now,
                    last_active: now - Duration::from_secs(1200),
                },
            );
            state.approvals.insert(
                (pending_key.clone(), "apr_pending".into()),
                PendingApproval {
                    token: "tok".into(),
                    capability: "write".into(),
                    input: None,
                    local_tool: false,
                    decision: Decision::Pending,
                    delivery_claimed_at: None,
                    delivered_at: None,
                },
            );
        }
        gateway.sweep();
        assert!(gateway.run(&pending_key).is_some());

        // Transitioning to Approved must not keep a stale run past the 900s idle sweep.
        {
            let mut state = gateway.state.lock().unwrap();
            state.runs.get_mut(&pending_key).unwrap().last_active = now - Duration::from_secs(1200);
            state
                .approvals
                .get_mut(&(pending_key.clone(), "apr_pending".into()))
                .unwrap()
                .decision = Decision::Approved;
        }
        gateway.sweep();
        assert!(gateway.run(&pending_key).is_none());

        server.abort();
        Ok(())
    }

    #[tokio::test]
    async fn approval_resolution_supports_idempotent_retry_and_rejects_conflicts()
    -> anyhow::Result<()> {
        let dir = tempfile::Builder::new()
            .prefix("asst-retry-")
            .tempdir_in("/tmp")?;
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await?;
        let address = listener.local_addr()?;
        let allow_ack = Arc::new(std::sync::atomic::AtomicBool::new(false));
        let server_allow_ack = allow_ack.clone();
        let helper_server = tokio::spawn(async move {
            loop {
                let Ok((socket, _)) = listener.accept().await else {
                    break;
                };
                let allow_ack = server_allow_ack.clone();
                tokio::spawn(async move {
                    let service = hyper::service::service_fn(move |request| {
                        let allow_ack = allow_ack.clone();
                        async move {
                            let body = crate::transport::read(request.into_body(), 16 << 10)
                                .await
                                .unwrap();
                            if !allow_ack.load(std::sync::atomic::Ordering::Relaxed) {
                                // Simulate transient helper failure before ack.
                                return Ok::<_, std::convert::Infallible>(
                                    crate::transport::response(
                                        StatusCode::SERVICE_UNAVAILABLE,
                                        String::new(),
                                    ),
                                );
                            }
                            let input: Value = serde_json::from_slice(&body).unwrap();
                            let reply = json!({
                                "kind": "scenery.assistant.control.response",
                                "schema_revision": "sha256:8b0cefb8d74e4097e7c058205e55b26675c671e2922b9df8fcd8a86403390e4d",
                                "type": "approval.resolved",
                                "request_id": input["request_id"],
                                "assistant_address": input["assistant_address"],
                                "runtime_revision": input["runtime_revision"],
                                "capability_revision": input["capability_revision"],
                                "private_session_id": input["private_session_id"],
                                "continuation_token": input["continuation_token"],
                                "run_id": input["run_id"],
                                "approval_id": input["approval_id"],
                                "decision": input["decision"],
                            })
                            .to_string();
                            Ok::<_, std::convert::Infallible>(crate::transport::response(
                                StatusCode::OK,
                                reply,
                            ))
                        }
                    });
                    let _ = hyper::server::conn::http1::Builder::new()
                        .serve_connection(hyper_util::rt::TokioIo::new(socket), service)
                        .await;
                });
            }
        });

        let plan = test_plan();
        let gateway = test_gateway(dir.path(), &format!("http://{address}"), &plan)?;
        let generation = Arc::new(Generation {
            number: 1,
            identity: crate::process::BuildIdentity {
                contract_revision: "contract".into(),
                implementation_revision: String::new(),
                build_input_digest: String::new(),
                go_target: "worker".into(),
            },
            workers: BTreeMap::new(),
            retired: CancellationToken::new(),
        });
        let owner = token::owner("user-one", "tenant-one");
        let conv_digest = token::conversation("conv-1");
        let sealing_key = gateway.key.as_ref().unwrap();
        let conv_tok = sealing_key
            .seal(
                &plan.address,
                &owner,
                &conv_digest,
                token::Conversation {
                    private_session_id: "private-session".into(),
                    continuation_token: "cont".into(),
                },
            )
            .unwrap();
        let apr_tok = sealing_key
            .seal(
                &plan.address,
                &owner,
                &conv_digest,
                token::Approval {
                    run_id: "run_1".into(),
                    approval_id: "apr_1".into(),
                    decision_context: "ctx".into(),
                },
            )
            .unwrap();
        let conv_claims = sealing_key
            .open::<token::Conversation>(&conv_tok, &plan.address, &owner)
            .unwrap();
        let open_apr = || {
            sealing_key
                .open::<token::Approval>(&apr_tok, &plan.address, &owner)
                .unwrap()
        };
        let run_key = RunKey::new(&plan.address, "user-one", "tenant-one", &conv_digest, "run_1");
        let now = Instant::now();
        {
            let mut state = gateway.state.lock().unwrap();
            state.runs.insert(
                run_key.clone(),
                Run {
                    generation,
                    principal: None,
                    traceparent: None,
                    started: now,
                    last_active: now,
                },
            );
            state.approvals.insert(
                (run_key.clone(), "apr_1".into()),
                PendingApproval {
                    token: apr_tok.clone(),
                    capability: "write".into(),
                    input: Some(json!({})),
                    local_tool: true,
                    decision: Decision::Pending,
                    delivery_claimed_at: None,
                    delivered_at: None,
                },
            );
        }

        // First attempt fails before helper ack: approval stays in ResolvingApprove (undelivered).
        let first = gateway
            .approve(&plan, &conv_claims, "user-one", "tenant-one", open_apr(), true)
            .await;
        assert!(first.is_err());
        {
            let state = gateway.state.lock().unwrap();
            let entry = &state.approvals[&(run_key.clone(), "apr_1".into())];
            assert_eq!(entry.decision, Decision::ResolvingApprove);
            assert!(entry.delivered_at.is_none());
        }

        // Conflicting decision (`deny`) while ResolvingApprove must fail with 409 Conflict.
        let conflict = gateway
            .approve(&plan, &conv_claims, "user-one", "tenant-one", open_apr(), false)
            .await;
        assert!(matches!(conflict, Err(Error::Conflict)));

        // Retrying the SAME decision (`approve`) once helper recovers succeeds and marks delivered.
        allow_ack.store(true, std::sync::atomic::Ordering::Relaxed);
        gateway
            .approve(&plan, &conv_claims, "user-one", "tenant-one", open_apr(), true)
            .await
            .expect("idempotent retry must succeed");
        {
            let state = gateway.state.lock().unwrap();
            let entry = &state.approvals[&(run_key.clone(), "apr_1".into())];
            assert_eq!(entry.decision, Decision::Approved);
            assert!(entry.delivered_at.is_some());
        }

        // Any further attempt after delivery returns 409 Conflict.
        let duplicate = gateway
            .approve(&plan, &conv_claims, "user-one", "tenant-one", open_apr(), true)
            .await;
        assert!(matches!(duplicate, Err(Error::Conflict)));

        helper_server.abort();
        Ok(())
    }

    #[test]
    fn owner_token_isolates_same_user_across_tenants() {
        let dir = tempfile::Builder::new()
            .prefix("asst-tenant-")
            .tempdir_in("/tmp")
            .unwrap();
        let plan = test_plan();
        let gateway = test_gateway(dir.path(), "http://127.0.0.1:9999", &plan).unwrap();
        let key = gateway.key.as_ref().unwrap();
        let owner_t1 = token::owner("user-one", "tenant-a");
        let owner_t2 = token::owner("user-one", "tenant-b");
        assert_ne!(owner_t1, owner_t2);

        let conv_digest = token::conversation("conv-tenant");
        let conv_tok = key
            .seal(
                &plan.address,
                &owner_t1,
                &conv_digest,
                token::Conversation {
                    private_session_id: "sess".into(),
                    continuation_token: "cont".into(),
                },
            )
            .unwrap();
        assert!(key.open::<token::Conversation>(&conv_tok, &plan.address, &owner_t1).is_some());
        assert!(key.open::<token::Conversation>(&conv_tok, &plan.address, &owner_t2).is_none());

        let apr_tok = key
            .seal(
                &plan.address,
                &owner_t1,
                &conv_digest,
                token::Approval {
                    run_id: "run_1".into(),
                    approval_id: "apr_1".into(),
                    decision_context: "ctx".into(),
                },
            )
            .unwrap();
        assert!(key.open::<token::Approval>(&apr_tok, &plan.address, &owner_t1).is_some());
        assert!(key.open::<token::Approval>(&apr_tok, &plan.address, &owner_t2).is_none());
    }

    #[test]
    fn remote_command_payload_and_error_codes_round_trip() {
        let payload = RemoteCommandPayload {
            principal: "user-one".into(),
            tenant_id: "tenant-a".into(),
            conversation_digest: "sha256:abc".into(),
            private_session_id: "sess-1".into(),
            continuation_token: "cont-1".into(),
            run_id: "run_1".into(),
            approval_id: "apr_1".into(),
            decision: "allow".into(),
        };
        let encoded = serde_json::to_value(&payload).unwrap();
        let decoded: RemoteCommandPayload = serde_json::from_value(encoded).unwrap();
        assert_eq!(decoded, payload);
        assert!(matches!(error_from_remote_code(Some(error_to_remote_code(&Error::Conflict))), Error::Conflict));
        assert!(matches!(error_from_remote_code(Some(error_to_remote_code(&Error::NotFound))), Error::NotFound));
        assert!(matches!(error_from_remote_code(Some(error_to_remote_code(&Error::Unavailable))), Error::Unavailable));
        assert!(matches!(error_from_remote_code(None), Error::Unavailable));
    }

    #[test]
    fn stored_principal_round_trip_preserves_identity_and_strips_privilege_flags() {
        let claims = auth::Claims {
            user: "u-1".into(),
            tenant: "t-1".into(),
            session: "s-1".into(),
            actor: "a-1".into(),
            impersonation_id: "imp-1".into(),
            exp: 1_800_000_000,
            nbf: Some(1_700_000_000),
            superadmin: true,
            operator_mode: true,
            org_role: "owner".into(),
            sso_tenant_id: "t-1".into(),
            auth_method: "api_key".into(),
            api_key_id: "ak-1".into(),
            api_key_profile: "partner".into(),
            scopes: vec!["read".into(), "write".into()],
        };
        let json = serde_json::to_value(StoredPrincipal::from_claims(&claims)).unwrap();
        let restored: auth::Claims = serde_json::from_value::<StoredPrincipal>(json)
            .unwrap()
            .into_claims();
        assert_eq!(restored.user, "u-1");
        assert_eq!(restored.tenant, "t-1");
        assert_eq!(restored.session, "s-1");
        assert_eq!(restored.actor, "a-1");
        assert_eq!(restored.impersonation_id, "imp-1");
        assert_eq!(restored.auth_method, "api_key");
        assert_eq!(restored.api_key_id, "ak-1");
        assert_eq!(restored.scopes, vec!["read", "write"]);
        assert!(!restored.superadmin);
        assert!(!restored.operator_mode);
        assert!(restored.org_role.is_empty());
    }

    #[test]
    fn token_v2_round_trips_and_explicitly_rejects_v1_tokens() {
        let dir = tempfile::Builder::new()
            .prefix("asst-token-v2-")
            .tempdir_in("/tmp")
            .unwrap();
        let plan = test_plan();
        let gateway = test_gateway(dir.path(), "http://127.0.0.1:9999", &plan).unwrap();
        let key = gateway.key.as_ref().unwrap();
        let owner = token::owner("user-one", "tenant-a");
        let conv_digest = token::conversation("conv-v2");

        // Newly sealed tokens use version 2 and round-trip cleanly.
        let conv_v2 = key
            .seal(
                &plan.address,
                &owner,
                &conv_digest,
                token::Conversation {
                    private_session_id: "sess-v2".into(),
                    continuation_token: "cont-v2".into(),
                },
            )
            .unwrap();
        let opened = key
            .open_checked::<token::Conversation>(&conv_v2, &plan.address, &owner)
            .expect("v2 conversation token must open");
        assert_eq!(opened.version, token::TOKEN_VERSION);
        assert_eq!(opened.version, 2);

        let apr_v2 = key
            .seal(
                &plan.address,
                &owner,
                &conv_digest,
                token::Approval {
                    run_id: "run_1".into(),
                    approval_id: "apr_1".into(),
                    decision_context: "ctx".into(),
                },
            )
            .unwrap();
        let opened_apr = key
            .open_checked::<token::Approval>(&apr_v2, &plan.address, &owner)
            .expect("v2 approval token must open");
        assert_eq!(opened_apr.version, 2);

        // Legacy v1 tokens (even with the old principal-only owner digest) are
        // explicitly rejected with UnsupportedVersion(1), not silently mismatched.
        let conv_v1 = key
            .seal_v1_for_test(
                &plan.address,
                "sha256:legacy-principal-only-digest",
                &conv_digest,
                token::Conversation {
                    private_session_id: "sess-v1".into(),
                    continuation_token: "cont-v1".into(),
                },
            )
            .unwrap();
        assert_eq!(
            key.open_checked::<token::Conversation>(&conv_v1, &plan.address, &owner)
                .err(),
            Some(token::OpenError::UnsupportedVersion(1))
        );
        let apr_v1 = key
            .seal_v1_for_test(
                &plan.address,
                "sha256:legacy-principal-only-digest",
                &conv_digest,
                token::Approval {
                    run_id: "run_1".into(),
                    approval_id: "apr_1".into(),
                    decision_context: "ctx".into(),
                },
            )
            .unwrap();
        assert_eq!(
            key.open_checked::<token::Approval>(&apr_v1, &plan.address, &owner)
                .err(),
            Some(token::OpenError::UnsupportedVersion(1))
        );
        let reply = Error::TokenExpired.reply();
        assert_eq!(reply.status(), StatusCode::GONE);
    }

    #[tokio::test]
    async fn cross_replica_turn_and_events_reject_without_hitting_local_helper_or_overwriting_owner()
    -> anyhow::Result<()> {
        let dir = tempfile::Builder::new()
            .prefix("asst-owner-")
            .tempdir_in("/tmp")?;
        let listener = TcpListener::bind("127.0.0.1:0").await?;
        let helper_addr = listener.local_addr()?;
        let helper_hits = Arc::new(std::sync::atomic::AtomicUsize::new(0));
        let server_hits = helper_hits.clone();
        let helper_server = tokio::spawn(async move {
            loop {
                let Ok((socket, _)) = listener.accept().await else {
                    break;
                };
                let hits = server_hits.clone();
                tokio::spawn(async move {
                    let service = hyper::service::service_fn(move |_req| {
                        hits.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
                        async {
                            Ok::<_, std::convert::Infallible>(crate::transport::response(
                                StatusCode::INTERNAL_SERVER_ERROR,
                                String::new(),
                            ))
                        }
                    });
                    let _ = hyper::server::conn::http1::Builder::new()
                        .serve_connection(hyper_util::rt::TokioIo::new(socket), service)
                        .await;
                });
            }
        });

        let plan = test_plan();
        let gateway = test_gateway(dir.path(), &format!("http://{helper_addr}"), &plan)?;
        let owner = token::owner("user-one", "tenant-one");
        let conv_digest = token::conversation("conv-owned-elsewhere");
        let conv_tok = gateway
            .key
            .as_ref()
            .unwrap()
            .seal(
                &plan.address,
                &owner,
                &conv_digest,
                token::Conversation {
                    private_session_id: "sess-remote".into(),
                    continuation_token: "cont-remote".into(),
                },
            )
            .unwrap();
        gateway.state.lock().unwrap().conversations.insert(
            conv_tok.clone(),
            ConversationState {
                continuation: "cont-remote".into(),
                owner_replica: "replica-other".into(),
                updated: Some(Instant::now()),
            },
        );

        let bundle: crate::plan::Bundle = serde_json::from_value(json!({
            "version": 1,
            "contract_revision": "contract",
            "programs": [],
            "reports": {"schema_revision": "sha256:fixture", "producer_version": "test"},
            "host": {
                "Name": "test",
                "Workers": [],
                "MCPServers": {
                    "app/mcp_server/tools": {
                        "protocol_version": "2025-11-25",
                        "capabilities": []
                    }
                },
                "Assistants": [{
                    "address": plan.address,
                    "path": plan.path,
                    "mcp_server": plan.mcp_server,
                    "authentication": "auth",
                    "session_access": "initiator",
                    "runtime_revision": "runtime",
                    "capability_revision": "capabilities",
                    "policy": {
                        "BindingAddress": "app/binding/tool",
                        "AuthorizationStrategy": "public",
                        "AuthorizationRules": [],
                        "TotalInvocationTimeoutNanos": 0,
                        "MaxRequestHeaderBytes": 4096,
                        "CORS": "none",
                        "AllowedOrigins": [],
                        "TransportStatuses": {}
                    }
                }]
            },
            "types": {},
            "auth": {"Enabled": true, "GoogleOAuth": {"Enabled": false}, "DevBootstrap": {"Enabled": false, "DefaultTenantID": ""}, "Connections": []},
            "host_config_keys": ["auth.jwt_secret"]
        }))?;
        let generation = Arc::new(Generation {
            number: 1,
            identity: crate::process::BuildIdentity {
                contract_revision: "contract".into(),
                implementation_revision: "impl-1".into(),
                build_input_digest: "digest-1".into(),
                go_target: "worker".into(),
            },
            workers: BTreeMap::new(),
            retired: CancellationToken::new(),
        });
        let (_pub, rx) = tokio::sync::watch::channel(Some(generation));
        let stop = CancellationToken::new();
        let host = Arc::new(Host::new(
            bundle,
            json!({"secrets":{"auth.jwt_secret":base64::Engine::encode(&base64::engine::general_purpose::STANDARD, "test-auth-key")}}),
            Default::default(),
            "unused".into(),
            crate::host::Mode::Production,
            (stop.clone(), gateway),
            rx,
        )?);
        let access = host.auth.issue(auth::Claims {
            user: "user-one".into(),
            tenant: "tenant-one".into(),
            ..Default::default()
        })?;
        let public_listener = TcpListener::bind("127.0.0.1:0").await?;
        let base = format!("http://{}", public_listener.local_addr()?);
        let server_task = tokio::spawn(crate::serve_public(
            crate::PublicListener::Tcp(public_listener),
            host.clone(),
            stop.clone(),
        ));
        let http = reqwest::Client::new();

        // Turn on non-owning replica must return 503 assistant_replica_mismatch.
        let turn_resp = http
            .post(format!("{base}/assistants/tools/v1/conversations/{conv_tok}/turns"))
            .bearer_auth(&access)
            .json(&json!({"message":{"role":"user","content":"hello"}}))
            .send()
            .await?;
        assert_eq!(turn_resp.status(), StatusCode::SERVICE_UNAVAILABLE);
        let turn_body: Value = turn_resp.json().await?;
        assert_eq!(turn_body["code"], "assistant_replica_mismatch");

        // Events on non-owning replica must return 503 assistant_replica_mismatch.
        let events_resp = http
            .get(format!("{base}/assistants/tools/v1/conversations/{conv_tok}/events"))
            .bearer_auth(&access)
            .send()
            .await?;
        assert_eq!(events_resp.status(), StatusCode::SERVICE_UNAVAILABLE);
        let events_body: Value = events_resp.json().await?;
        assert_eq!(events_body["code"], "assistant_replica_mismatch");

        // Local Eve helper must NEVER have been contacted and owner_replica must remain intact.
        assert_eq!(helper_hits.load(std::sync::atomic::Ordering::SeqCst), 0);
        assert_eq!(
            host.assistants.state.lock().unwrap().conversations[&conv_tok].owner_replica,
            "replica-other"
        );
        // Helper guard unit assertions.
        assert!(ensure_local_conversation_owner("r1", None).is_ok());
        assert!(ensure_local_conversation_owner("r1", Some("")).is_ok());
        assert!(ensure_local_conversation_owner("r1", Some("r1")).is_ok());
        assert!(matches!(
            ensure_local_conversation_owner("r1", Some("r2")),
            Err(Error::ReplicaMismatch)
        ));

        stop.cancel();
        let _ = server_task.await;
        helper_server.abort();
        Ok(())
    }

    #[tokio::test]
    async fn concurrent_approval_suppresses_duplicates_and_recovers_lost_ack_approval_not_found()
    -> anyhow::Result<()> {
        let dir = tempfile::Builder::new()
            .prefix("asst-dedup-appr-")
            .tempdir_in("/tmp")?;
        let listener = TcpListener::bind("127.0.0.1:0").await?;
        let address = listener.local_addr()?;
        let helper_calls = Arc::new(std::sync::atomic::AtomicUsize::new(0));
        let mode = Arc::new(std::sync::atomic::AtomicU8::new(0));
        let gate = Arc::new(tokio::sync::Notify::new());
        let entered = Arc::new(tokio::sync::Notify::new());

        let server_calls = helper_calls.clone();
        let server_mode = mode.clone();
        let server_gate = gate.clone();
        let server_entered = entered.clone();
        let helper_server = tokio::spawn(async move {
            loop {
                let Ok((socket, _)) = listener.accept().await else {
                    break;
                };
                let calls = server_calls.clone();
                let mode = server_mode.clone();
                let gate = server_gate.clone();
                let entered = server_entered.clone();
                tokio::spawn(async move {
                    let service = hyper::service::service_fn(move |request| {
                        let calls = calls.clone();
                        let mode = mode.clone();
                        let gate = gate.clone();
                        let entered = entered.clone();
                        async move {
                            calls.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
                            let body = crate::transport::read(request.into_body(), 16 << 10)
                                .await
                                .unwrap();
                            let input: Value = serde_json::from_slice(&body).unwrap();
                            match mode.load(std::sync::atomic::Ordering::SeqCst) {
                                0 => {
                                    // Hold in-flight to test concurrent duplicate suppression,
                                    // then fail to simulate a lost ack.
                                    entered.notify_one();
                                    gate.notified().await;
                                    Ok::<_, std::convert::Infallible>(crate::transport::response(
                                        StatusCode::SERVICE_UNAVAILABLE,
                                        String::new(),
                                    ))
                                }
                                _ => {
                                    // Simulate Eve reporting `approval_not_found` because it already
                                    // applied the approval before the lost ack.
                                    let reply = json!({
                                        "kind": "scenery.assistant.control.response",
                                        "schema_revision": "sha256:8b0cefb8d74e4097e7c058205e55b26675c671e2922b9df8fcd8a86403390e4d",
                                        "type": "error",
                                        "request_id": input["request_id"],
                                        "assistant_address": input["assistant_address"],
                                        "runtime_revision": input["runtime_revision"],
                                        "capability_revision": input["capability_revision"],
                                        "error": {"code": "approval_not_found", "message": "already resolved"}
                                    })
                                    .to_string();
                                    Ok::<_, std::convert::Infallible>(crate::transport::response(
                                        StatusCode::NOT_FOUND,
                                        reply,
                                    ))
                                }
                            }
                        }
                    });
                    let _ = hyper::server::conn::http1::Builder::new()
                        .serve_connection(hyper_util::rt::TokioIo::new(socket), service)
                        .await;
                });
            }
        });

        let plan = test_plan();
        let gateway = Arc::new(test_gateway(dir.path(), &format!("http://{address}"), &plan)?);
        let generation = Arc::new(Generation {
            number: 1,
            identity: crate::process::BuildIdentity {
                contract_revision: "contract".into(),
                implementation_revision: "impl".into(),
                build_input_digest: "digest".into(),
                go_target: "worker".into(),
            },
            workers: BTreeMap::new(),
            retired: CancellationToken::new(),
        });
        let owner = token::owner("user-one", "tenant-one");
        let conv_digest = token::conversation("conv-concurrent");
        let sealing_key = gateway.key.as_ref().unwrap();
        let conv_tok = sealing_key
            .seal(
                &plan.address,
                &owner,
                &conv_digest,
                token::Conversation {
                    private_session_id: "sess-1".into(),
                    continuation_token: "cont-1".into(),
                },
            )
            .unwrap();
        let apr_tok = sealing_key
            .seal(
                &plan.address,
                &owner,
                &conv_digest,
                token::Approval {
                    run_id: "run_1".into(),
                    approval_id: "apr_1".into(),
                    decision_context: "ctx".into(),
                },
            )
            .unwrap();
        let conv_claims = sealing_key
            .open::<token::Conversation>(&conv_tok, &plan.address, &owner)
            .unwrap();
        let open_apr = || {
            sealing_key
                .open::<token::Approval>(&apr_tok, &plan.address, &owner)
                .unwrap()
        };
        let run_key = RunKey::new(&plan.address, "user-one", "tenant-one", &conv_digest, "run_1");
        let now = Instant::now();
        {
            let mut state = gateway.state.lock().unwrap();
            state.runs.insert(
                run_key.clone(),
                Run {
                    generation,
                    principal: None,
                    traceparent: None,
                    started: now,
                    last_active: now,
                },
            );
            state.approvals.insert(
                (run_key.clone(), "apr_1".into()),
                PendingApproval {
                    token: apr_tok.clone(),
                    capability: "write".into(),
                    input: Some(json!({})),
                    local_tool: true,
                    decision: Decision::Pending,
                    delivery_claimed_at: None,
                    delivered_at: None,
                },
            );
        }

        // Launch req1 and wait until it reaches the helper.
        let gw1 = gateway.clone();
        let plan1 = test_plan();
        let conv1 = sealing_key
            .open::<token::Conversation>(&conv_tok, &plan.address, &owner)
            .unwrap();
        let apr1 = open_apr();
        let req1 = tokio::spawn(async move {
            gw1.approve(&plan1, &conv1, "user-one", "tenant-one", apr1, true)
                .await
        });
        entered.notified().await;

        // Concurrent identical req2 MUST be rejected immediately without dispatching a duplicate helper call.
        let req2 = gateway
            .approve(&plan, &conv_claims, "user-one", "tenant-one", open_apr(), true)
            .await;
        assert!(matches!(req2, Err(Error::Conflict)));
        assert_eq!(helper_calls.load(std::sync::atomic::Ordering::SeqCst), 1);

        // Release req1 to fail (lost ack); approval stays ResolvingApprove with claim released.
        gate.notify_one();
        assert!(req1.await?.is_err());
        {
            let state = gateway.state.lock().unwrap();
            let entry = &state.approvals[&(run_key.clone(), "apr_1".into())];
            assert_eq!(entry.decision, Decision::ResolvingApprove);
            assert!(entry.delivered_at.is_none());
            assert!(entry.delivery_claimed_at.is_none());
        }

        // Retry after lost ack: Eve returns `approval_not_found`, handled idempotently!
        mode.store(1, std::sync::atomic::Ordering::SeqCst);
        gateway
            .approve(&plan, &conv_claims, "user-one", "tenant-one", open_apr(), true)
            .await
            .expect("lost-ack retry with approval_not_found must succeed idempotently");
        {
            let state = gateway.state.lock().unwrap();
            let entry = &state.approvals[&(run_key.clone(), "apr_1".into())];
            assert_eq!(entry.decision, Decision::Approved);
            assert!(entry.delivered_at.is_some());
        }

        // Remote error code round-trip preserves ApprovalNotFound and ReplicaMismatch.
        assert!(matches!(
            error_from_remote_code(Some(error_to_remote_code(&Error::ApprovalNotFound))),
            Error::ApprovalNotFound
        ));
        assert!(matches!(
            error_from_remote_code(Some(error_to_remote_code(&Error::ReplicaMismatch))),
            Error::ReplicaMismatch
        ));

        helper_server.abort();
        Ok(())
    }

    #[test]
    fn mcp_db_run_reconstruction_rejects_stale_or_mismatched_generation() {
        let plan = test_plan();
        let make_gen = |number: u64, digest: &str, retired: bool| {
            let token = CancellationToken::new();
            if retired {
                token.cancel();
            }
            Arc::new(Generation {
                number,
                identity: crate::process::BuildIdentity {
                    contract_revision: "contract-v1".into(),
                    implementation_revision: "impl-v1".into(),
                    build_input_digest: digest.into(),
                    go_target: "production".into(),
                },
                workers: BTreeMap::new(),
                retired: token,
            })
        };

        let gen1 = make_gen(1, "build-digest-aaa", false);
        let gen1_peer_replica = make_gen(2, "build-digest-aaa", false);
        let gen2_reloaded = make_gen(2, "build-digest-bbb", false);
        let gen1_retired = make_gen(1, "build-digest-aaa", true);

        let stored_digest = run_generation_digest(&gen1, Some(&plan));
        assert!(stored_digest.starts_with("sha256:"));
        // Same deployment on another replica matches even if local generation number differs.
        assert_eq!(
            stored_digest,
            run_generation_digest(&gen1_peer_replica, Some(&plan))
        );
        assert!(
            reconstruct_db_run(
                Some(gen1_peer_replica),
                Some(&plan),
                &stored_digest,
                None,
                None,
            )
            .is_ok()
        );
        // Host reloaded to a newer build digest must reject the stale DB run.
        assert_eq!(
            reconstruct_db_run(
                Some(gen2_reloaded),
                Some(&plan),
                &stored_digest,
                None,
                None,
            )
            .err(),
            Some(McpRunError::GenerationMismatch)
        );
        // Retired generation or missing/empty digest must also reject.
        assert_eq!(
            reconstruct_db_run(
                Some(gen1_retired),
                Some(&plan),
                &stored_digest,
                None,
                None,
            )
            .err(),
            Some(McpRunError::GenerationMismatch)
        );
        assert_eq!(
            reconstruct_db_run(Some(gen1.clone()), Some(&plan), "", None, None).err(),
            Some(McpRunError::GenerationMismatch)
        );
        assert_eq!(
            reconstruct_db_run(None, Some(&plan), &stored_digest, None, None).err(),
            Some(McpRunError::GenerationMismatch)
        );
        // Changing assistant capability_revision also invalidates the generation digest.
        let mut updated_plan = test_plan();
        updated_plan.capability_revision = "capabilities-v2".into();
        assert_eq!(
            reconstruct_db_run(
                Some(gen1),
                Some(&updated_plan),
                &stored_digest,
                None,
                None,
            )
            .err(),
            Some(McpRunError::GenerationMismatch)
        );
    }

    #[test]
    fn remote_approval_command_uses_deterministic_id_and_atomic_claim_sql() {
        let run_a = RunKey::new("app/assistant/a", "user-1", "tenant-1", "conv-1", "run-1");
        let run_b = RunKey::new("app/assistant/a", "user-1", "tenant-1", "conv-1", "run-2");
        let run_other_tenant =
            RunKey::new("app/assistant/a", "user-1", "tenant-2", "conv-1", "run-1");

        let key_1 = (run_a.clone(), "apr-42".to_owned());
        let id_first = approval_command_id(&key_1);
        let id_retry = approval_command_id(&key_1);
        assert!(id_first.starts_with("approval:"));
        assert_eq!(id_first, id_retry, "retries must reuse the same command id");
        assert_ne!(
            id_first,
            approval_command_id(&(run_a, "apr-43".to_owned())),
            "distinct approval_id must produce distinct command id"
        );
        assert_ne!(
            id_first,
            approval_command_id(&(run_b, "apr-42".to_owned())),
            "distinct run_id must not collide even with identical helper approval_id"
        );
        assert_ne!(
            id_first,
            approval_command_id(&(run_other_tenant, "apr-42".to_owned())),
            "distinct tenant_id must not collide"
        );

        assert!(ASSISTANT_COMMAND_ENQUEUE_SQL.contains("ON CONFLICT (id)"));
        assert!(ASSISTANT_COMMAND_ENQUEUE_SQL.contains("error_code = 'timed_out'"));
        assert!(
            ASSISTANT_COMMAND_CLAIM_SQL
                .contains("SET status = 'running', updated_at = clock_timestamp()")
        );
        assert!(ASSISTANT_COMMAND_CLAIM_SQL.contains("WHERE id = $1 AND status = 'pending'"));
        assert!(
            ASSISTANT_COMMAND_CLAIM_SQL
                .contains("RETURNING assistant_address, command_type, payload_json")
        );
        assert!(ASSISTANT_COMMAND_COMPLETE_SQL.contains("WHERE id = $1 AND status = 'running'"));
        assert!(ASSISTANT_COMMAND_FAIL_SQL.contains("WHERE id = $1 AND status = 'running'"));
        assert!(ASSISTANT_COMMAND_TIMEOUT_SQL.contains("WHERE id = $1 AND status = 'pending'"));
    }
}
