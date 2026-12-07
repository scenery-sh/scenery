use std::sync::Arc;
use std::time::Duration;

use hmac::{Hmac, KeyInit, Mac};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sha2::Sha256;
use tokio_postgres::GenericClient;
use tokio_util::sync::CancellationToken;

use crate::crypto;
use crate::host::{Fault, Host};
use crate::plan::AuthDelivery;

type HmacSha256 = Hmac<Sha256>;

const HTTP_TIMEOUT: Duration = Duration::from_secs(5);
const DEFAULT_RESEND_URL: &str = "https://api.resend.com/emails";
const MAX_OUTBOX_ATTEMPTS: i32 = 6;
const OUTBOX_POLL_INTERVAL: Duration = Duration::from_secs(5);
const OUTBOX_BATCH_SIZE: i64 = 4;
// Lease duration safely exceeds worst-case batch processing time:
// OUTBOX_BATCH_SIZE (4) * (HTTP_TIMEOUT semaphore wait + HTTP_TIMEOUT request) = 40s < 120s.
const OUTBOX_LEASE_SECS: i32 = 120;
const MAX_DEV_CAPTURES: usize = 64;

static DELIVERY_SLOTS: tokio::sync::Semaphore = tokio::sync::Semaphore::const_new(8);

#[derive(Debug, PartialEq, Eq)]
pub(crate) enum DeliveryOutcome {
    /// Local development mode: caller may expose `dev_*_token` inline.
    DevInline,
    /// Production `copyable_link` mode for organization invites: caller returns
    /// the raw invite token to the authenticated inviter.
    CopyableLink,
    /// Out-of-band provider delivery (`webhook` or `resend`), persisted in the
    /// durable outbox and delivered immediately or retried with backoff.
    Delivered,
}

#[derive(Clone, Debug, Serialize, Deserialize, PartialEq, Eq)]
pub(crate) struct OwnedDeliveryEvent {
    pub kind: String,
    pub email: String,
    pub token: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tenant_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub role: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub redirect_path: Option<String>,
    pub expires_in_secs: u64,
}

#[derive(Clone, Debug)]
pub(crate) struct DeliveryEvent<'a> {
    pub kind: &'a str,
    pub email: &'a str,
    pub token: &'a str,
    pub tenant_id: Option<&'a str>,
    pub role: Option<&'a str>,
    pub redirect_path: Option<&'a str>,
    pub expires_in_secs: u64,
}

impl DeliveryEvent<'_> {
    pub(crate) fn to_owned(&self) -> OwnedDeliveryEvent {
        OwnedDeliveryEvent {
            kind: self.kind.to_owned(),
            email: self.email.to_owned(),
            token: self.token.to_owned(),
            tenant_id: self.tenant_id.map(str::to_owned),
            role: self.role.map(str::to_owned),
            redirect_path: self.redirect_path.map(str::to_owned),
            expires_in_secs: self.expires_in_secs,
        }
    }
}

/// Captured auth token delivery recorded in development mode for local
/// inspection and automated testing.
#[derive(Clone, Debug, Serialize, PartialEq, Eq)]
pub(crate) struct CapturedDelivery {
    pub kind: String,
    pub email: String,
    pub token: String,
    pub tenant_id: Option<String>,
    pub role: Option<String>,
    pub redirect_path: Option<String>,
    pub expires_in_secs: u64,
}

/// Post-commit action returned by `enqueue_in_tx` / `enqueue_async_in_tx`.
pub(crate) enum EnqueuedDelivery {
    DevInline(OwnedDeliveryEvent),
    CopyableLink,
    Outbox {
        id: String,
        lease_token: String,
        event: OwnedDeliveryEvent,
    },
    /// Persisted in the outbox with `next_attempt_at = now()` for immediate
    /// background pickup without awaiting external delivery in the request handler.
    OutboxAsync,
}

enum SendError {
    NotConfigured(Fault),
    Transient(String),
    Permanent(String),
}

/// Validates whether auth token delivery is configured for `kind` before a
/// database write runs.
pub(crate) fn ensure_configured(host: &Host, kind: &str) -> Result<(), Fault> {
    if host.development {
        return Ok(());
    }
    let delivery = host_delivery(host);
    validate_provider_configured(&delivery, kind)
}

fn validate_provider_configured(delivery: &AuthDelivery, kind: &str) -> Result<(), Fault> {
    match resolve_mode(delivery) {
        Some("webhook") => {
            if resolve_webhook_url(delivery).is_empty() {
                return Err(Fault::new(
                    503,
                    "delivery_not_configured",
                    "auth token delivery webhook URL is not configured",
                ));
            }
            Ok(())
        }
        Some("resend") => {
            if delivery.from.trim().is_empty() || resolve_resend_api_key(delivery).is_none() {
                return Err(Fault::new(
                    503,
                    "delivery_not_configured",
                    "auth token delivery Resend configuration is incomplete",
                ));
            }
            Ok(())
        }
        Some("copyable_link") if kind == "auth.invite" => Ok(()),
        _ => Err(Fault::new(
            503,
            "delivery_not_configured",
            "auth token delivery is not configured",
        )),
    }
}

/// Atomically records an auth delivery inside the caller's database transaction.
/// For out-of-band modes (`webhook`, `resend`), the event payload is encrypted
/// with AES-256-GCM and persisted in `scenery.scenery_auth_delivery_outbox` so
/// transient provider outages are retried durably with exponential backoff.
pub(crate) async fn enqueue_in_tx(
    host: &Host,
    tx: &impl GenericClient,
    event: &DeliveryEvent<'_>,
) -> Result<EnqueuedDelivery, Fault> {
    enqueue_in_tx_mode(host, tx, event, false).await
}

/// Atomically records an auth delivery inside the caller's DB transaction for
/// asynchronous background delivery (never awaiting external HTTP in the HTTP
/// handler, preventing account-existence timing side channels on password reset).
pub(crate) async fn enqueue_async_in_tx(
    host: &Host,
    tx: &impl GenericClient,
    event: &DeliveryEvent<'_>,
) -> Result<EnqueuedDelivery, Fault> {
    enqueue_in_tx_mode(host, tx, event, true).await
}

async fn enqueue_in_tx_mode(
    host: &Host,
    tx: &impl GenericClient,
    event: &DeliveryEvent<'_>,
    async_only: bool,
) -> Result<EnqueuedDelivery, Fault> {
    let owned = event.to_owned();
    if host.development {
        return Ok(EnqueuedDelivery::DevInline(owned));
    }
    let delivery = host_delivery(host);
    validate_provider_configured(&delivery, event.kind)?;
    match resolve_mode(&delivery) {
        Some("copyable_link") if event.kind == "auth.invite" => {
            Ok(EnqueuedDelivery::CopyableLink)
        }
        Some("webhook" | "resend") => {
            let id: String = tx
                .query_one("SELECT gen_random_uuid()::text", &[])
                .await
                .map_err(Fault::internal)?
                .get(0);
            let plaintext = serde_json::to_vec(&owned).map_err(Fault::internal)?;
            let ciphertext = crypto::seal_auth_secret(
                &host.configuration,
                host.development,
                "",
                "auth_delivery_outbox",
                &id,
                &plaintext,
            )?;
            if async_only {
                tx.execute(
                    "INSERT INTO scenery.scenery_auth_delivery_outbox
                        (id, event_kind, recipient_email, payload_ciphertext, status, attempts, max_attempts, next_attempt_at, lease_token)
                     VALUES ($1::text::uuid, $2, $3, $4, 'pending', 0, $5, now(), '')",
                    &[
                        &id,
                        &owned.kind,
                        &owned.email,
                        &ciphertext,
                        &MAX_OUTBOX_ATTEMPTS,
                    ],
                )
                .await
                .map_err(Fault::internal)?;
                Ok(EnqueuedDelivery::OutboxAsync)
            } else {
                let lease_token = crate::process::random_hex::<16>().map_err(Fault::internal)?;
                // Insert with an initial lease token so the background worker does
                // not race with our immediate post-commit delivery attempt.
                tx.execute(
                    "INSERT INTO scenery.scenery_auth_delivery_outbox
                        (id, event_kind, recipient_email, payload_ciphertext, status, attempts, max_attempts, next_attempt_at, lease_token)
                     VALUES ($1::text::uuid, $2, $3, $4, 'pending', 0, $5, now() + make_interval(secs => $6::int), $7)",
                    &[
                        &id,
                        &owned.kind,
                        &owned.email,
                        &ciphertext,
                        &MAX_OUTBOX_ATTEMPTS,
                        &OUTBOX_LEASE_SECS,
                        &lease_token,
                    ],
                )
                .await
                .map_err(Fault::internal)?;
                Ok(EnqueuedDelivery::Outbox {
                    id,
                    lease_token,
                    event: owned,
                })
            }
        }
        _ => Err(Fault::new(
            503,
            "delivery_not_configured",
            "auth token delivery is not configured",
        )),
    }
}

/// Completes delivery after the caller's DB transaction has committed (and its
/// DB connection has been released). Performs one immediate delivery attempt
/// for `EnqueuedDelivery::Outbox` items, or wakes the background outbox worker
/// without waiting for `EnqueuedDelivery::OutboxAsync`.
pub(crate) async fn finish_delivery(host: &Host, enqueued: EnqueuedDelivery) -> DeliveryOutcome {
    match enqueued {
        EnqueuedDelivery::DevInline(event) => {
            record_dev_capture(host, event);
            DeliveryOutcome::DevInline
        }
        EnqueuedDelivery::CopyableLink => DeliveryOutcome::CopyableLink,
        EnqueuedDelivery::Outbox {
            id,
            lease_token,
            event,
        } => {
            let delivery = host_delivery(host);
            let result = send_once(&delivery, &id, &event).await;
            update_outbox_after_attempt(host, &id, &lease_token, 1, MAX_OUTBOX_ATTEMPTS, result)
                .await;
            DeliveryOutcome::Delivered
        }
        EnqueuedDelivery::OutboxAsync => {
            host.auth_delivery_notify.notify_one();
            DeliveryOutcome::Delivered
        }
    }
}

fn record_dev_capture(host: &Host, event: OwnedDeliveryEvent) {
    let Ok(mut guard) = host.dev_auth_deliveries.lock() else {
        return;
    };
    if guard.len() >= MAX_DEV_CAPTURES {
        guard.remove(0);
    }
    guard.push(CapturedDelivery {
        kind: event.kind,
        email: event.email,
        token: event.token,
        tenant_id: event.tenant_id,
        role: event.role,
        redirect_path: event.redirect_path,
        expires_in_secs: event.expires_in_secs,
    });
}

/// Background worker that drains due `scenery.scenery_auth_delivery_outbox`
/// items with exponential backoff across restarts and replicas.
pub(crate) async fn run(host: Arc<Host>, stop: CancellationToken) {
    let Some(auth) = host.bundle.auth.as_ref().filter(|auth| auth.enabled) else {
        return;
    };
    if host.development || !matches!(resolve_mode(&auth.delivery), Some("webhook" | "resend")) {
        return;
    }
    loop {
        tokio::select! {
            () = stop.cancelled() => return,
            () = host.auth_delivery_notify.notified() => {}
            () = tokio::time::sleep(OUTBOX_POLL_INTERVAL) => {}
        }
        if stop.is_cancelled() {
            return;
        }
        let _ = process_due_outbox_batch(&host).await;
    }
}

/// Claims and processes one batch of due outbox items. Exposed `pub(crate)` so
/// tests can drive retry cycles deterministically without sleeping.
pub(crate) async fn process_due_outbox_batch(host: &Host) -> usize {
    if host.ensure_auth_schema().await.is_err() {
        return 0;
    }
    let delivery = host_delivery(host);
    if !matches!(resolve_mode(&delivery), Some("webhook" | "resend")) {
        return 0;
    }
    let claimed = {
        let Ok(mut db) = host.sessions.acquire().await else {
            return 0;
        };
        let Ok(tx) = db.transaction().await else {
            return 0;
        };
        let rows = match tx
            .query(
                "WITH due AS (
                    SELECT id
                    FROM scenery.scenery_auth_delivery_outbox
                    WHERE status = 'pending' AND next_attempt_at <= now()
                    ORDER BY next_attempt_at ASC
                    LIMIT $2
                    FOR UPDATE SKIP LOCKED
                 )
                 UPDATE scenery.scenery_auth_delivery_outbox AS o
                 SET next_attempt_at = now() + make_interval(secs => $1::int),
                     lease_token = gen_random_uuid()::text,
                     updated_at = now()
                 FROM due
                 WHERE o.id = due.id
                 RETURNING o.id::text, o.payload_ciphertext, o.attempts, o.max_attempts, o.lease_token",
                &[&OUTBOX_LEASE_SECS, &OUTBOX_BATCH_SIZE],
            )
            .await
        {
            Ok(rows) => rows,
            Err(_) => return 0,
        };
        // Opportunistically prune old terminal records (> 7 days).
        let _ = tx
            .execute(
                "DELETE FROM scenery.scenery_auth_delivery_outbox
                 WHERE status IN ('delivered', 'failed')
                   AND updated_at < now() - interval '7 days'",
                &[],
            )
            .await;
        if tx.commit().await.is_err() {
            return 0;
        }
        rows
    };

    let count = claimed.len();
    for row in claimed {
        let id: String = row.get(0);
        let ciphertext: Vec<u8> = row.get(1);
        let attempts: i32 = row.get(2);
        let max_attempts: i32 = row.get(3);
        let lease_token: String = row.get(4);
        let next_attempt_num = attempts.saturating_add(1);
        let event = match decrypt_outbox_payload(host, &id, &ciphertext) {
            Ok(event) => event,
            Err(err) => {
                update_outbox_after_attempt(
                    host,
                    &id,
                    &lease_token,
                    next_attempt_num,
                    max_attempts,
                    Err(SendError::Permanent(err)),
                )
                .await;
                continue;
            }
        };
        let result = send_once(&delivery, &id, &event).await;
        update_outbox_after_attempt(
            host,
            &id,
            &lease_token,
            next_attempt_num,
            max_attempts,
            result,
        )
        .await;
    }
    if count as i64 >= OUTBOX_BATCH_SIZE {
        host.auth_delivery_notify.notify_one();
    }
    count
}

fn decrypt_outbox_payload(
    host: &Host,
    id: &str,
    ciphertext: &[u8],
) -> Result<OwnedDeliveryEvent, String> {
    let plaintext = crypto::open_auth_secret(
        &host.configuration,
        host.development,
        "",
        "auth_delivery_outbox",
        id,
        ciphertext,
    )
    .map_err(|_| "failed to decrypt outbox payload".to_owned())?;
    serde_json::from_slice(&plaintext).map_err(|_| "corrupt outbox payload".to_owned())
}

async fn update_outbox_after_attempt(
    host: &Host,
    id: &str,
    lease_token: &str,
    attempts: i32,
    max_attempts: i32,
    result: Result<(), SendError>,
) {
    let Ok(db) = host.sessions.acquire().await else {
        return;
    };
    match result {
        Ok(()) => {
            let _ = db
                .execute(
                    "UPDATE scenery.scenery_auth_delivery_outbox
                     SET status = 'delivered',
                         attempts = $2,
                         delivered_at = now(),
                         lease_token = '',
                         last_error = '',
                         updated_at = now()
                     WHERE id = $1::text::uuid
                       AND lease_token = $3
                       AND status = 'pending'",
                    &[&id, &attempts, &lease_token],
                )
                .await;
        }
        Err(SendError::Permanent(err)) => {
            let err = truncate_error(&err);
            let _ = db
                .execute(
                    "UPDATE scenery.scenery_auth_delivery_outbox
                     SET status = 'failed',
                         attempts = $2,
                         lease_token = '',
                         last_error = $3,
                         updated_at = now()
                     WHERE id = $1::text::uuid
                       AND lease_token = $4
                       AND status = 'pending'",
                    &[&id, &attempts, &err, &lease_token],
                )
                .await;
        }
        Err(SendError::Transient(err)) => {
            let err = truncate_error(&err);
            if attempts >= max_attempts {
                let _ = db
                    .execute(
                        "UPDATE scenery.scenery_auth_delivery_outbox
                         SET status = 'failed',
                             attempts = $2,
                             lease_token = '',
                             last_error = $3,
                             updated_at = now()
                         WHERE id = $1::text::uuid
                           AND lease_token = $4
                           AND status = 'pending'",
                        &[&id, &attempts, &err, &lease_token],
                    )
                    .await;
            } else {
                let backoff_secs = retry_backoff_seconds(attempts);
                let updated = db
                    .execute(
                        "UPDATE scenery.scenery_auth_delivery_outbox
                         SET status = 'pending',
                             attempts = $2,
                             next_attempt_at = now() + make_interval(secs => $3::int),
                             lease_token = '',
                             last_error = $4,
                             updated_at = now()
                         WHERE id = $1::text::uuid
                           AND lease_token = $5
                           AND status = 'pending'",
                        &[&id, &attempts, &backoff_secs, &err, &lease_token],
                    )
                    .await
                    .unwrap_or(0);
                if updated > 0 {
                    host.auth_delivery_notify.notify_one();
                }
            }
        }
        Err(SendError::NotConfigured(fault)) => {
            let err = truncate_error(fault.code);
            let _ = db
                .execute(
                    "UPDATE scenery.scenery_auth_delivery_outbox
                     SET status = 'failed',
                         attempts = $2,
                         lease_token = '',
                         last_error = $3,
                         updated_at = now()
                     WHERE id = $1::text::uuid
                       AND lease_token = $4
                       AND status = 'pending'",
                    &[&id, &attempts, &err, &lease_token],
                )
                .await;
        }
    }
}

pub(crate) fn retry_backoff_seconds(attempts: i32) -> i32 {
    match attempts {
        ..=1 => 5,
        2 => 15,
        3 => 60,
        4 => 300,
        _ => 900,
    }
}

fn truncate_error(raw: &str) -> String {
    raw.chars().take(240).collect()
}

fn host_delivery(host: &Host) -> AuthDelivery {
    host.bundle
        .auth
        .as_ref()
        .map(|auth| auth.delivery.clone())
        .unwrap_or_default()
}

fn resolve_mode(delivery: &AuthDelivery) -> Option<&str> {
    let mode = delivery.mode.trim();
    if !mode.is_empty() {
        Some(mode)
    } else {
        None
    }
}

fn resolve_webhook_url(delivery: &AuthDelivery) -> String {
    std::env::var("SCENERY_AUTH_DELIVERY_WEBHOOK_URL")
        .ok()
        .map(|v| v.trim().to_owned())
        .filter(|v| !v.is_empty())
        .unwrap_or_else(|| delivery.webhook_url.trim().to_owned())
}

fn resolve_webhook_secret(delivery: &AuthDelivery) -> Option<String> {
    if !delivery.webhook_secret_env.trim().is_empty() {
        std::env::var(delivery.webhook_secret_env.trim()).ok()
    } else {
        std::env::var("SCENERY_AUTH_DELIVERY_WEBHOOK_SECRET").ok()
    }
}

fn resolve_resend_url(delivery: &AuthDelivery) -> String {
    std::env::var("SCENERY_AUTH_DELIVERY_RESEND_URL")
        .ok()
        .map(|v| v.trim().to_owned())
        .filter(|v| !v.is_empty())
        .or_else(|| {
            let configured = delivery.resend_api_url.trim();
            (!configured.is_empty()).then(|| configured.to_owned())
        })
        .unwrap_or_else(|| DEFAULT_RESEND_URL.to_owned())
}

fn resolve_resend_api_key(delivery: &AuthDelivery) -> Option<String> {
    let env_name = if !delivery.resend_api_key_env.trim().is_empty() {
        delivery.resend_api_key_env.trim()
    } else {
        "RESEND_API_KEY"
    };
    std::env::var(env_name)
        .ok()
        .map(|v| v.trim().to_owned())
        .filter(|v| !v.is_empty())
}

async fn send_once(
    delivery: &AuthDelivery,
    delivery_id: &str,
    event: &OwnedDeliveryEvent,
) -> Result<(), SendError> {
    match resolve_mode(delivery) {
        Some("webhook") => {
            let url = resolve_webhook_url(delivery);
            if url.is_empty() {
                return Err(SendError::NotConfigured(Fault::new(
                    503,
                    "delivery_not_configured",
                    "auth token delivery webhook URL is not configured",
                )));
            }
            let secret = resolve_webhook_secret(delivery);
            post_webhook_once(&url, secret.as_deref(), delivery_id, event).await
        }
        Some("resend") => {
            let from = delivery.from.trim();
            let Some(api_key) = resolve_resend_api_key(delivery) else {
                return Err(SendError::NotConfigured(Fault::new(
                    503,
                    "delivery_not_configured",
                    "Resend API key is not configured",
                )));
            };
            if from.is_empty() {
                return Err(SendError::NotConfigured(Fault::new(
                    503,
                    "delivery_not_configured",
                    "Resend sender address is not configured",
                )));
            }
            let url = resolve_resend_url(delivery);
            let app_url = std::env::var("SCENERY_PUBLIC_APP_URL")
                .ok()
                .map(|v| v.trim().trim_end_matches('/').to_owned())
                .unwrap_or_default();
            post_resend_once(&url, &api_key, from, &app_url, delivery_id, event).await
        }
        _ => Err(SendError::NotConfigured(Fault::new(
            503,
            "delivery_not_configured",
            "auth token delivery is not configured",
        ))),
    }
}

fn build_webhook_payload(event: &OwnedDeliveryEvent) -> Value {
    let mut obj = serde_json::Map::new();
    obj.insert("event".into(), json!(event.kind));
    obj.insert("email".into(), json!(event.email));
    obj.insert("token".into(), json!(event.token));
    obj.insert("expires_in_seconds".into(), json!(event.expires_in_secs));
    if let Some(tenant) = event.tenant_id.as_deref().filter(|v| !v.is_empty()) {
        obj.insert("tenant_id".into(), json!(tenant));
    }
    if let Some(role) = event.role.as_deref().filter(|v| !v.is_empty()) {
        obj.insert("role".into(), json!(role));
    }
    if let Some(redirect) = event.redirect_path.as_deref().filter(|v| !v.is_empty()) {
        obj.insert("redirect_path".into(), json!(redirect));
    }
    Value::Object(obj)
}

fn build_resend_payload(from: &str, app_url: &str, event: &OwnedDeliveryEvent) -> Value {
    let (subject, action_label, default_path) = match event.kind.as_str() {
        "auth.email_verification" => (
            "Verify your email address",
            "Verify email",
            "/verify-email",
        ),
        "auth.password_reset" => (
            "Reset your password",
            "Reset password",
            "/reset-password",
        ),
        "auth.invite" => (
            "You have been invited to join a workspace",
            "Accept invitation",
            "/accept-invite",
        ),
        _ => ("Authentication notice", "Continue", "/"),
    };
    let encoded_token: String =
        url::form_urlencoded::byte_serialize(event.token.as_bytes()).collect();
    let link = if !app_url.is_empty() {
        format!("{app_url}{default_path}?token={encoded_token}")
    } else {
        String::new()
    };
    let text = if link.is_empty() {
        format!(
            "{subject}\n\nUse the following single-use token to continue:\n{}\n\nThis token expires in {} minutes.",
            event.token,
            (event.expires_in_secs / 60).max(1)
        )
    } else {
        format!(
            "{subject}\n\n{action_label}: {link}\n\nThis link expires in {} minutes.",
            (event.expires_in_secs / 60).max(1)
        )
    };
    let html = if link.is_empty() {
        format!(
            "<p>{subject}</p><p>Use the following single-use token to continue:</p><p><code>{}</code></p>",
            html_escape(&event.token)
        )
    } else {
        let escaped = html_escape(&link);
        format!(
            "<p>{subject}</p><p><a href=\"{escaped}\">{action_label}</a></p>"
        )
    };
    json!({
        "from": from,
        "to": [event.email],
        "subject": subject,
        "text": text,
        "html": html,
    })
}

fn html_escape(raw: &str) -> String {
    let mut out = String::with_capacity(raw.len());
    for ch in raw.chars() {
        match ch {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            '"' => out.push_str("&quot;"),
            '\'' => out.push_str("&#x27;"),
            _ => out.push(ch),
        }
    }
    out
}

pub(crate) fn sign_payload(secret: &str, body: &[u8]) -> Result<String, Fault> {
    let mut mac = HmacSha256::new_from_slice(secret.as_bytes()).map_err(Fault::internal)?;
    mac.update(body);
    let bytes = mac.finalize().into_bytes();
    Ok(format!("sha256={}", crate::process::hex(&bytes)))
}

fn http_client() -> &'static reqwest::Client {
    static CLIENT: std::sync::OnceLock<reqwest::Client> = std::sync::OnceLock::new();
    CLIENT.get_or_init(|| {
        reqwest::Client::builder()
            .timeout(HTTP_TIMEOUT)
            .redirect(reqwest::redirect::Policy::none())
            .build()
            .expect("auth delivery HTTP client")
    })
}

async fn post_webhook_once(
    url: &str,
    secret: Option<&str>,
    delivery_id: &str,
    event: &OwnedDeliveryEvent,
) -> Result<(), SendError> {
    let _permit = tokio::time::timeout(HTTP_TIMEOUT, DELIVERY_SLOTS.acquire())
        .await
        .map_err(|_| SendError::Transient("delivery semaphore timeout".into()))?
        .map_err(|_| SendError::Transient("delivery semaphore closed".into()))?;
    let body = serde_json::to_vec(&build_webhook_payload(event))
        .map_err(|e| SendError::Permanent(e.to_string()))?;
    let signature = secret
        .filter(|s| !s.is_empty())
        .map(|s| sign_payload(s, &body))
        .transpose()
        .map_err(|_| SendError::Permanent("failed to sign webhook payload".into()))?;
    let mut req = http_client()
        .post(url)
        .header("content-type", "application/json")
        .header("x-scenery-delivery-id", delivery_id)
        .body(body);
    if let Some(ref sig) = signature {
        req = req.header("x-scenery-signature-256", sig.as_str());
    }
    classify_http_result(req.send().await)
}

async fn post_resend_once(
    url: &str,
    api_key: &str,
    from: &str,
    app_url: &str,
    delivery_id: &str,
    event: &OwnedDeliveryEvent,
) -> Result<(), SendError> {
    let _permit = tokio::time::timeout(HTTP_TIMEOUT, DELIVERY_SLOTS.acquire())
        .await
        .map_err(|_| SendError::Transient("delivery semaphore timeout".into()))?
        .map_err(|_| SendError::Transient("delivery semaphore closed".into()))?;
    let body = serde_json::to_vec(&build_resend_payload(from, app_url, event))
        .map_err(|e| SendError::Permanent(e.to_string()))?;
    let req = http_client()
        .post(url)
        .header("content-type", "application/json")
        .header("authorization", format!("Bearer {api_key}"))
        .header("idempotency-key", delivery_id)
        .body(body);
    classify_http_result(req.send().await)
}

fn classify_http_result(
    result: Result<reqwest::Response, reqwest::Error>,
) -> Result<(), SendError> {
    match result {
        Ok(response) if response.status().is_success() => Ok(()),
        Ok(response) => {
            let status = response.status().as_u16();
            if status == 408 || status == 429 || status >= 500 {
                Err(SendError::Transient(format!("upstream returned HTTP {status}")))
            } else {
                Err(SendError::Permanent(format!("upstream rejected with HTTP {status}")))
            }
        }
        Err(err) => Err(SendError::Transient(format!("network error: {err}"))),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use bytes::Bytes;
    use http_body_util::{BodyExt, Full};
    use hyper::service::service_fn;
    use hyper::{Request, Response, StatusCode};
    use hyper_util::rt::TokioIo;
    use std::sync::{Arc, Mutex};
    use tokio::net::TcpListener;

    #[test]
    fn unconfigured_delivery_fails_closed() {
        let cfg = AuthDelivery::default();
        let err = validate_provider_configured(&cfg, "auth.invite")
            .expect_err("unconfigured delivery must fail");
        assert_eq!(err.status, 503);
        assert_eq!(err.code, "delivery_not_configured");
    }

    #[test]
    fn copyable_link_allows_invite_and_rejects_verification_and_password_reset() {
        let cfg = AuthDelivery {
            mode: "copyable_link".into(),
            ..AuthDelivery::default()
        };
        assert!(validate_provider_configured(&cfg, "auth.invite").is_ok());
        for kind in ["auth.email_verification", "auth.password_reset"] {
            let err = validate_provider_configured(&cfg, kind)
                .expect_err("copyable_link must not allow non-invite auth tokens");
            assert_eq!(err.status, 503);
        }
    }

    #[test]
    fn backoff_schedule_increases_monotonically_and_caps() {
        assert_eq!(retry_backoff_seconds(1), 5);
        assert_eq!(retry_backoff_seconds(2), 15);
        assert_eq!(retry_backoff_seconds(3), 60);
        assert_eq!(retry_backoff_seconds(4), 300);
        assert_eq!(retry_backoff_seconds(5), 900);
        assert_eq!(retry_backoff_seconds(10), 900);
        // Lease must safely cover the worst-case serial batch processing window.
        let worst_case_batch_secs = OUTBOX_BATCH_SIZE * (HTTP_TIMEOUT.as_secs() as i64) * 2;
        assert!(i64::from(OUTBOX_LEASE_SECS) >= worst_case_batch_secs * 2);
    }

    #[tokio::test]
    async fn webhook_and_resend_deliver_signed_and_authenticated_payloads() {
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let captured = Arc::new(Mutex::new(Vec::<(String, Option<String>, Option<String>, Vec<u8>)>::new()));
        let captured_srv = captured.clone();
        let statuses = Arc::new(Mutex::new(std::collections::VecDeque::from([
            StatusCode::OK,
            StatusCode::INTERNAL_SERVER_ERROR,
            StatusCode::BAD_REQUEST,
            StatusCode::OK,
        ])));
        let statuses_srv = statuses.clone();
        let server = tokio::spawn(async move {
            while let Ok((stream, _)) = listener.accept().await {
                let captured_conn = captured_srv.clone();
                let statuses_conn = statuses_srv.clone();
                let io = TokioIo::new(stream);
                tokio::spawn(async move {
                    let _ = hyper::server::conn::http1::Builder::new()
                        .serve_connection(
                            io,
                            service_fn(move |req: Request<hyper::body::Incoming>| {
                                let captured_req = captured_conn.clone();
                                let statuses_req = statuses_conn.clone();
                                async move {
                                    let path = req.uri().path().to_owned();
                                    let sig_or_auth = req
                                        .headers()
                                        .get("x-scenery-signature-256")
                                        .or_else(|| req.headers().get("authorization"))
                                        .and_then(|v| v.to_str().ok())
                                        .map(str::to_owned);
                                    let delivery_id = req
                                        .headers()
                                        .get("x-scenery-delivery-id")
                                        .or_else(|| req.headers().get("idempotency-key"))
                                        .and_then(|v| v.to_str().ok())
                                        .map(str::to_owned);
                                    let body = req.into_body().collect().await.unwrap().to_bytes();
                                    captured_req.lock().unwrap().push((
                                        path,
                                        sig_or_auth,
                                        delivery_id,
                                        body.to_vec(),
                                    ));
                                    let status = statuses_req
                                        .lock()
                                        .unwrap()
                                        .pop_front()
                                        .unwrap_or(StatusCode::INTERNAL_SERVER_ERROR);
                                    Ok::<_, hyper::Error>(
                                        Response::builder()
                                            .status(status)
                                            .body(Full::new(Bytes::new()))
                                            .unwrap(),
                                    )
                                }
                            }),
                        )
                        .await;
                });
            }
        });

        let event = OwnedDeliveryEvent {
            kind: "auth.password_reset".into(),
            email: "user@example.com".into(),
            token: "reset-tok-xyz".into(),
            tenant_id: None,
            role: None,
            redirect_path: Some("/reset".into()),
            expires_in_secs: 3600,
        };
        let hook_url = format!("http://{addr}/hook");
        assert!(
            post_webhook_once(&hook_url, Some("whsec-test"), "deliv-1", &event)
                .await
                .is_ok()
        );
        assert!(matches!(
            post_webhook_once(&hook_url, Some("whsec-test"), "deliv-1", &event).await,
            Err(SendError::Transient(_))
        ));
        assert!(matches!(
            post_webhook_once(&hook_url, Some("whsec-test"), "deliv-1", &event).await,
            Err(SendError::Permanent(_))
        ));

        let resend_url = format!("http://{addr}/emails");
        assert!(
            post_resend_once(
                &resend_url,
                "re_test_key",
                "Auth <no-reply@example.com>",
                "https://app.example.com",
                "deliv-2",
                &event,
            )
            .await
            .is_ok()
        );
        server.abort();

        let records = captured.lock().unwrap();
        assert_eq!(records.len(), 4);
        let (_, sig, id, body) = &records[0];
        let expected_sig = sign_payload("whsec-test", body).ok().unwrap();
        assert_eq!(sig.as_deref(), Some(expected_sig.as_str()));
        assert_eq!(id.as_deref(), Some("deliv-1"));
        let parsed: Value = serde_json::from_slice(body).unwrap();
        assert_eq!(parsed["event"], "auth.password_reset");
        assert_eq!(parsed["token"], "reset-tok-xyz");

        let (path, auth, idemp, resend_body) = &records[3];
        assert_eq!(path, "/emails");
        assert_eq!(auth.as_deref(), Some("Bearer re_test_key"));
        assert_eq!(idemp.as_deref(), Some("deliv-2"));
        let resend_json: Value = serde_json::from_slice(resend_body).unwrap();
        assert_eq!(resend_json["from"], "Auth <no-reply@example.com>");
        assert_eq!(resend_json["to"], json!(["user@example.com"]));
        assert_eq!(resend_json["subject"], "Reset your password");
        assert!(
            resend_json["html"]
                .as_str()
                .unwrap()
                .contains("https://app.example.com/reset-password?token=reset-tok-xyz")
        );
    }
}
