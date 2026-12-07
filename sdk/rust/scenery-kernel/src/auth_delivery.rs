use std::time::Duration;

use hmac::{Hmac, KeyInit, Mac};
use serde_json::{Value, json};
use sha2::Sha256;

use crate::host::{Fault, Host};
use crate::plan::AuthDelivery;

type HmacSha256 = Hmac<Sha256>;

const WEBHOOK_TIMEOUT: Duration = Duration::from_secs(5);
static DELIVERY_SLOTS: tokio::sync::Semaphore = tokio::sync::Semaphore::const_new(8);

#[derive(Debug, PartialEq, Eq)]
pub(crate) enum DeliveryOutcome {
    /// Local development mode: caller may expose `dev_*_token` inline.
    DevInline,
    /// Production `copyable_link` mode for organization invites: caller returns
    /// the raw invite token to the authenticated inviter.
    CopyableLink,
    /// Production `webhook` mode: token was delivered out-of-band.
    Delivered,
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

/// Validates whether auth token delivery is configured for `kind` before a
/// database write runs.
pub(crate) fn ensure_configured(host: &Host, kind: &str) -> Result<(), Fault> {
    if host.development {
        return Ok(());
    }
    let delivery = host
        .bundle
        .auth
        .as_ref()
        .map(|auth| &auth.delivery)
        .cloned()
        .unwrap_or_default();
    match resolve_mode(&delivery) {
        Some("webhook") => Ok(()),
        Some("copyable_link") if kind == "auth.invite" => Ok(()),
        _ => Err(Fault::new(
            503,
            "delivery_not_configured",
            "auth token delivery is not configured",
        )),
    }
}

/// Delivers an issued invite or email-verification token according to the
/// host's auth delivery configuration. Outside development, fails closed if no
/// delivery channel is configured or if webhook delivery fails.
pub(crate) async fn deliver(host: &Host, event: DeliveryEvent<'_>) -> Result<DeliveryOutcome, Fault> {
    if host.development {
        return Ok(DeliveryOutcome::DevInline);
    }
    let delivery = host
        .bundle
        .auth
        .as_ref()
        .map(|auth| &auth.delivery)
        .cloned()
        .unwrap_or_default();
    deliver_with_config(&delivery, event).await
}

fn resolve_mode(delivery: &AuthDelivery) -> Option<&str> {
    let mode = delivery.mode.trim();
    if !mode.is_empty() {
        return Some(mode);
    }
    None
}

async fn deliver_with_config(
    delivery: &AuthDelivery,
    event: DeliveryEvent<'_>,
) -> Result<DeliveryOutcome, Fault> {
    match resolve_mode(delivery) {
        Some("copyable_link") if event.kind == "auth.invite" => Ok(DeliveryOutcome::CopyableLink),
        Some("webhook") => {
            let url = std::env::var("SCENERY_AUTH_DELIVERY_WEBHOOK_URL")
                .ok()
                .map(|v| v.trim().to_owned())
                .filter(|v| !v.is_empty())
                .unwrap_or_else(|| delivery.webhook_url.trim().to_owned());
            if url.is_empty() {
                return Err(Fault::new(
                    503,
                    "delivery_not_configured",
                    "auth token delivery webhook URL is not configured",
                ));
            }
            let secret = if !delivery.webhook_secret_env.trim().is_empty() {
                std::env::var(delivery.webhook_secret_env.trim()).ok()
            } else {
                std::env::var("SCENERY_AUTH_DELIVERY_WEBHOOK_SECRET").ok()
            };
            post_webhook(&url, secret.as_deref(), &event).await?;
            Ok(DeliveryOutcome::Delivered)
        }
        _ => Err(Fault::new(
            503,
            "delivery_not_configured",
            "auth token delivery is not configured",
        )),
    }
}

fn build_payload(event: &DeliveryEvent<'_>) -> Value {
    let mut obj = serde_json::Map::new();
    obj.insert("event".into(), json!(event.kind));
    obj.insert("email".into(), json!(event.email));
    obj.insert("token".into(), json!(event.token));
    obj.insert("expires_in_seconds".into(), json!(event.expires_in_secs));
    if let Some(tenant) = event.tenant_id.filter(|v| !v.is_empty()) {
        obj.insert("tenant_id".into(), json!(tenant));
    }
    if let Some(role) = event.role.filter(|v| !v.is_empty()) {
        obj.insert("role".into(), json!(role));
    }
    if let Some(redirect) = event.redirect_path.filter(|v| !v.is_empty()) {
        obj.insert("redirect_path".into(), json!(redirect));
    }
    Value::Object(obj)
}

pub(crate) fn sign_payload(secret: &str, body: &[u8]) -> Result<String, Fault> {
    let mut mac = HmacSha256::new_from_slice(secret.as_bytes()).map_err(Fault::internal)?;
    mac.update(body);
    let bytes = mac.finalize().into_bytes();
    Ok(format!("sha256={}", crate::process::hex(&bytes)))
}

fn webhook_client() -> &'static reqwest::Client {
    static CLIENT: std::sync::OnceLock<reqwest::Client> = std::sync::OnceLock::new();
    CLIENT.get_or_init(|| {
        reqwest::Client::builder()
            .timeout(WEBHOOK_TIMEOUT)
            .redirect(reqwest::redirect::Policy::none())
            .build()
            .expect("auth delivery webhook HTTP client")
    })
}

async fn post_webhook(
    url: &str,
    secret: Option<&str>,
    event: &DeliveryEvent<'_>,
) -> Result<(), Fault> {
    let _permit = tokio::time::timeout(WEBHOOK_TIMEOUT, DELIVERY_SLOTS.acquire())
        .await
        .map_err(|_| Fault::new(503, "delivery_busy", "auth token delivery is busy"))?
        .map_err(Fault::internal)?;
    let body = serde_json::to_vec(&build_payload(event)).map_err(Fault::internal)?;
    let signature = secret
        .filter(|s| !s.is_empty())
        .map(|s| sign_payload(s, &body))
        .transpose()?;
    let client = webhook_client();
    let mut last_err = None;
    for attempt in 0..2 {
        let mut req = client
            .post(url)
            .header("content-type", "application/json")
            .body(body.clone());
        if let Some(ref sig) = signature {
            req = req.header("x-scenery-signature-256", sig.as_str());
        }
        match req.send().await {
            Ok(response) if response.status().is_success() => return Ok(()),
            Ok(response) if response.status().is_server_error() && attempt == 0 => {
                last_err = Some(Fault::new(
                    502,
                    "delivery_failed",
                    "auth token delivery webhook rejected the request",
                ));
            }
            Ok(_) => {
                return Err(Fault::new(
                    502,
                    "delivery_failed",
                    "auth token delivery webhook rejected the request",
                ));
            }
            Err(_) => {
                last_err = Some(Fault::new(
                    502,
                    "delivery_failed",
                    "auth token delivery webhook failed",
                ));
            }
        }
        if attempt == 0 {
            tokio::time::sleep(Duration::from_millis(250)).await;
        }
    }
    Err(last_err.unwrap_or_else(|| {
        Fault::new(502, "delivery_failed", "auth token delivery webhook failed")
    }))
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

    #[tokio::test]
    async fn unconfigured_delivery_fails_closed() {
        let cfg = AuthDelivery::default();
        let err = deliver_with_config(
            &cfg,
            DeliveryEvent {
                kind: "auth.invite",
                email: "user@example.com",
                token: "tok-123",
                tenant_id: Some("tenant-1"),
                role: Some("member"),
                redirect_path: None,
                expires_in_secs: 3600,
            },
        )
        .await
        .expect_err("unconfigured delivery must fail");
        assert_eq!(err.status, 503);
        assert_eq!(err.code, "delivery_not_configured");
    }

    #[tokio::test]
    async fn copyable_link_allows_invite_and_rejects_signup_verification() {
        let cfg = AuthDelivery {
            mode: "copyable_link".into(),
            webhook_url: String::new(),
            webhook_secret_env: String::new(),
        };
        let invite = deliver_with_config(
            &cfg,
            DeliveryEvent {
                kind: "auth.invite",
                email: "user@example.com",
                token: "tok-invite",
                tenant_id: Some("tenant-1"),
                role: Some("member"),
                redirect_path: None,
                expires_in_secs: 3600,
            },
        )
        .await
        .ok()
        .expect("invite copyable_link");
        assert_eq!(invite, DeliveryOutcome::CopyableLink);

        let verify_err = deliver_with_config(
            &cfg,
            DeliveryEvent {
                kind: "auth.email_verification",
                email: "user@example.com",
                token: "tok-verify",
                tenant_id: None,
                role: None,
                redirect_path: Some("/"),
                expires_in_secs: 3600,
            },
        )
        .await
        .expect_err("signup verification must not expose copyable_link");
        assert_eq!(verify_err.status, 503);
    }

    #[tokio::test]
    async fn webhook_delivers_signed_payload_and_fails_on_non_2xx() {
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let captured = Arc::new(Mutex::new(Vec::<(Option<String>, Vec<u8>)>::new()));
        let captured_srv = captured.clone();
        let statuses = Arc::new(Mutex::new(std::collections::VecDeque::from([
            StatusCode::OK,
            StatusCode::INTERNAL_SERVER_ERROR,
            StatusCode::INTERNAL_SERVER_ERROR,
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
                                    let sig = req
                                        .headers()
                                        .get("x-scenery-signature-256")
                                        .and_then(|v| v.to_str().ok())
                                        .map(str::to_owned);
                                    let body = req.into_body().collect().await.unwrap().to_bytes();
                                    captured_req.lock().unwrap().push((sig, body.to_vec()));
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

        let event = DeliveryEvent {
            kind: "auth.invite",
            email: "new@example.com",
            token: "secret-tok",
            tenant_id: Some("tenant-1"),
            role: Some("owner"),
            redirect_path: None,
            expires_in_secs: 86400,
        };
        let url = format!("http://{addr}/hook");
        assert!(
            post_webhook(&url, Some("whsec-test"), &event)
                .await
                .is_ok(),
            "200 webhook succeeds"
        );
        let err = post_webhook(&url, Some("whsec-test"), &event)
            .await
            .expect_err("500 webhook fails after retry");
        assert_eq!(err.status, 502);
        assert_eq!(err.code, "delivery_failed");
        server.abort();

        let records = captured.lock().unwrap();
        assert_eq!(records.len(), 3);
        let (sig, body) = &records[0];
        let expected_sig = sign_payload("whsec-test", body).ok().unwrap();
        assert_eq!(sig.as_deref(), Some(expected_sig.as_str()));
        let parsed: Value = serde_json::from_slice(body).unwrap();
        assert_eq!(parsed["event"], "auth.invite");
        assert_eq!(parsed["token"], "secret-tok");
        assert_eq!(parsed["email"], "new@example.com");
    }
}
