use std::collections::HashMap;
use std::sync::{Mutex, OnceLock};
use std::time::{Duration, Instant};

use anyhow::{Context, Result, ensure};
use base64::Engine as _;
use base64::engine::general_purpose::{STANDARD, URL_SAFE_NO_PAD};
use hyper::StatusCode;
use reqwest::Client as HttpClient;
use serde::Deserialize;
use serde_json::{Value, json};
use tokio_postgres::{Client, GenericClient, Transaction, error::SqlState};
use url::Url;

use crate::auth::Claims;
use crate::auth_google::{redirect, resolved_urls_for};
use crate::auth_sessions::{
    SESSION_TTL, create_sso_session, display_name, verify_refresh_cookie_for_session,
};
use crate::browser_auth::{
    AuthResult, Browser, audit, config_url, denied, email, enforce_sso_tenant_scope, invalid, ok,
    random, safe_redirect, text, token_hash, uuid,
};
use crate::connections::{
    limited, ssrf_safe_http_client, trusted_url_with_policy, valid_audience,
    verify_id_token_with_policy,
};
use crate::crypto;
use crate::host::{Fault, Reply, json_reply};
use crate::values;

const MAX_NAME_LEN: usize = 120;
const MAX_CLIENT_ID_LEN: usize = 256;
const MAX_SCOPES_LEN: usize = 256;
const MAX_DOMAINS: usize = 32;
const DISCOVERY_TTL: Duration = Duration::from_secs(300);
const MAX_DISCOVERY_CACHE: usize = 128;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum TokenEndpointAuthMethod {
    ClientSecretBasic,
    ClientSecretPost,
}

#[derive(Clone, Debug, Deserialize)]
pub(crate) struct DiscoveryDocument {
    pub issuer: String,
    pub authorization_endpoint: String,
    pub token_endpoint: String,
    pub jwks_uri: String,
    #[serde(default)]
    pub token_endpoint_auth_methods_supported: Option<Vec<String>>,
}

struct CachedDiscovery {
    doc: DiscoveryDocument,
    expires_at: Instant,
}

fn discovery_cache() -> &'static Mutex<HashMap<String, CachedDiscovery>> {
    static CACHE: OnceLock<Mutex<HashMap<String, CachedDiscovery>>> = OnceLock::new();
    CACHE.get_or_init(|| Mutex::new(HashMap::new()))
}

struct OidcProvider {
    id: String,
    tenant_id: String,
    issuer: String,
    discovery_url: String,
    client_id: String,
    client_secret_ciphertext: Option<Vec<u8>>,
    client_secret_ref: String,
    token_endpoint_auth_method: String,
    email_domains: Vec<String>,
    scopes: String,
    jit_provisioning: bool,
    config_version: i64,
}

/// Constructs a collision-free, PostgreSQL-safe composite identity key binding
/// `(provider_id, issuer, sub)` so changing an IdP or issuer can never reuse
/// prior subject bindings.
pub(crate) fn oidc_identity_subject(provider_id: &str, issuer: &str, subject: &str) -> String {
    let normalized_issuer = issuer.trim().trim_end_matches('/');
    format!(
        "v2:{}:{}:{}",
        provider_id.trim().to_ascii_lowercase(),
        URL_SAFE_NO_PAD.encode(normalized_issuer.as_bytes()),
        URL_SAFE_NO_PAD.encode(subject.as_bytes()),
    )
}

/// Resolves a referenced OIDC client secret strictly within the owning tenant's
/// namespace (`auth.oidc.<tenant_id>.<ref>` or
/// `SCENERY_OIDC_SECRET_<SANITIZED_TENANT_ID>_<REF>`). Never falls back to any
/// shared global namespace so Tenant A can never exfiltrate Tenant B's secret.
pub(crate) fn resolve_tenant_secret_ref(
    config: &Value,
    tenant_id: &str,
    secret_ref: &str,
) -> Result<String, Fault> {
    let tenant_norm = tenant_id.trim().to_ascii_lowercase();
    let secret_ref = secret_ref.trim();
    if tenant_norm.is_empty() || secret_ref.is_empty() {
        return Err(Fault::new(
            503,
            "unavailable",
            "referenced OIDC client secret is not configured",
        ));
    }
    let config_key = format!("auth.oidc.{tenant_norm}.{secret_ref}");
    if let Some(encoded) = config["secrets"][&config_key].as_str()
        && let Ok(bytes) = STANDARD.decode(encoded)
        && let Ok(text) = String::from_utf8(bytes)
    {
        let trimmed = text.trim();
        if !trimmed.is_empty() {
            return Ok(trimmed.to_owned());
        }
    }
    let sanitized_tenant: String = tenant_norm
        .chars()
        .map(|c| {
            if c.is_ascii_alphanumeric() {
                c.to_ascii_uppercase()
            } else {
                '_'
            }
        })
        .collect();
    let sanitized_ref = secret_ref.to_ascii_uppercase().replace('-', "_");
    let env_key = format!("SCENERY_OIDC_SECRET_{sanitized_tenant}_{sanitized_ref}");
    if let Ok(value) = std::env::var(&env_key) {
        let trimmed = value.trim();
        if !trimmed.is_empty() {
            return Ok(trimmed.to_owned());
        }
    }
    Err(Fault::new(
        503,
        "unavailable",
        "referenced OIDC client secret is not configured",
    ))
}

impl OidcProvider {
    fn effective_discovery_url(&self) -> String {
        let explicit = self.discovery_url.trim();
        if !explicit.is_empty() {
            explicit.to_owned()
        } else {
            format!(
                "{}/.well-known/openid-configuration",
                self.issuer.trim_end_matches('/')
            )
        }
    }

    fn resolve_client_secret(&self, browser: &Browser<'_>) -> Result<Option<String>, Fault> {
        if let Some(ciphertext) = self
            .client_secret_ciphertext
            .as_deref()
            .filter(|bytes| !bytes.is_empty())
        {
            let plain = crypto::open_auth_secret(
                &browser.host.configuration,
                browser.host.development,
                &self.tenant_id,
                "oidc_client_secret",
                &self.id,
                ciphertext,
            )?;
            let secret = String::from_utf8(plain)
                .map_err(|_| Fault::internal("stored OIDC client secret is invalid UTF-8"))?;
            return Ok((!secret.is_empty()).then_some(secret));
        }
        let secret_ref = self.client_secret_ref.trim();
        if secret_ref.is_empty() {
            return Ok(None);
        }
        resolve_tenant_secret_ref(&browser.host.configuration, &self.tenant_id, secret_ref)
            .map(Some)
    }
}

// --- Tenant-admin OIDC Provider Management ---

pub(crate) async fn list_providers(
    db: &Client,
    claims: &Claims,
    tenant: &str,
) -> AuthResult<Reply> {
    let tenant = uuid(tenant, "tenant_id is invalid")?;
    enforce_sso_tenant_scope(claims, tenant)?;
    require_owner(db, &claims.user, tenant).await?;
    let rows = db
        .query(
            "SELECT id::text, tenant_id::text, name, issuer, discovery_url, client_id,
                    (client_secret_ciphertext IS NOT NULL AND octet_length(client_secret_ciphertext) > 0),
                    client_secret_ref, email_domains, scopes, jit_provisioning, enabled,
                    to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"'),
                    to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"'),
                    token_endpoint_auth_method
             FROM scenery.scenery_auth_oidc_providers
             WHERE tenant_id = $1::text::uuid
             ORDER BY created_at DESC, id DESC",
            &[&tenant],
        )
        .await
        .map_err(Fault::internal)?;
    let providers: Vec<Value> = rows.iter().map(provider_row_to_json).collect();
    Ok(ok(&json!({ "providers": providers })))
}

pub(crate) async fn create_provider(
    browser: &Browser<'_>,
    db: &mut Client,
    claims: &Claims,
    tenant: &str,
    input: &Value,
) -> AuthResult<Reply> {
    if !claims.actor.is_empty() {
        return Err(denied("impersonation sessions cannot manage OIDC providers"));
    }
    let allow_dev_loopback = browser.host.development;
    let tenant = uuid(tenant, "tenant_id is invalid")?;
    enforce_sso_tenant_scope(claims, tenant)?;
    let name = validate_name(text(input, "name"))?;
    let issuer = validate_issuer_url(text(input, "issuer"), allow_dev_loopback)?;
    let discovery_url = validate_discovery_url_for_issuer(
        &issuer,
        text(input, "discovery_url"),
        allow_dev_loopback,
    )?;
    let client_id = validate_client_id(text(input, "client_id"))?;
    let client_secret = input["client_secret"].as_str().map(str::trim).unwrap_or("");
    let client_secret_ref = validate_secret_ref(text(input, "client_secret_ref"))?;
    if !client_secret.is_empty() && !client_secret_ref.is_empty() {
        return Err(invalid(
            "specify either client_secret or client_secret_ref, not both",
        ));
    }
    let token_endpoint_auth_method =
        validate_token_endpoint_auth_method(text(input, "token_endpoint_auth_method"))?;
    let email_domains = parse_email_domains(input.get("email_domains"))?;
    let scopes = validate_scopes(text(input, "scopes"))?;
    let jit_provisioning = input
        .get("jit_provisioning")
        .and_then(Value::as_bool)
        .unwrap_or(true);
    let enabled = input
        .get("enabled")
        .and_then(Value::as_bool)
        .unwrap_or(true);

    let tx = db.transaction().await.map_err(Fault::internal)?;
    require_owner(&tx, &claims.user, tenant).await?;
    let provider_id: String = tx
        .query_one("SELECT gen_random_uuid()::text", &[])
        .await
        .map_err(Fault::internal)?
        .get(0);
    let ciphertext = if !client_secret.is_empty() {
        Some(crypto::seal_auth_secret(
            &browser.host.configuration,
            browser.host.development,
            tenant,
            "oidc_client_secret",
            &provider_id,
            client_secret.as_bytes(),
        )?)
    } else {
        None
    };
    let row = tx
        .query_one(
            "INSERT INTO scenery.scenery_auth_oidc_providers (
                id, tenant_id, name, issuer, discovery_url, client_id,
                client_secret_ciphertext, client_secret_ref, token_endpoint_auth_method,
                email_domains, scopes, jit_provisioning, enabled
             )
             VALUES ($1::text::uuid, $2::text::uuid, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
             RETURNING id::text, tenant_id::text, name, issuer, discovery_url, client_id,
                       (client_secret_ciphertext IS NOT NULL AND octet_length(client_secret_ciphertext) > 0),
                       client_secret_ref, email_domains, scopes, jit_provisioning, enabled,
                       to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"'),
                       to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"'),
                       token_endpoint_auth_method",
            &[
                &provider_id,
                &tenant,
                &name,
                &issuer,
                &discovery_url,
                &client_id,
                &ciphertext,
                &client_secret_ref,
                &token_endpoint_auth_method,
                &email_domains,
                &scopes,
                &jit_provisioning,
                &enabled,
            ],
        )
        .await
        .map_err(duplicate_issuer)?;
    let mut audit_claims = claims.clone();
    audit_claims.tenant = tenant.into();
    audit(
        &tx,
        browser,
        "oidc_provider_created",
        &audit_claims,
        &json!({ "provider_id": provider_id, "issuer": issuer, "enabled": enabled }),
    )
    .await?;
    tx.commit().await.map_err(Fault::internal)?;
    Ok(json_reply(
        StatusCode::CREATED,
        &json!({ "provider": provider_row_to_json(&row) }),
    ))
}

pub(crate) async fn update_provider(
    browser: &Browser<'_>,
    db: &mut Client,
    claims: &Claims,
    tenant: &str,
    provider_id: &str,
    input: &Value,
) -> AuthResult<Reply> {
    if !claims.actor.is_empty() {
        return Err(denied("impersonation sessions cannot manage OIDC providers"));
    }
    let allow_dev_loopback = browser.host.development;
    let tenant = uuid(tenant, "tenant_id is invalid")?;
    enforce_sso_tenant_scope(claims, tenant)?;
    let provider_id = uuid(provider_id, "provider_id is invalid")?;
    let tx = db.transaction().await.map_err(Fault::internal)?;
    require_owner(&tx, &claims.user, tenant).await?;
    let current = tx
        .query_opt(
            "SELECT name, issuer, discovery_url, client_id, client_secret_ciphertext,
                    client_secret_ref, email_domains, scopes, jit_provisioning, enabled,
                    token_endpoint_auth_method
             FROM scenery.scenery_auth_oidc_providers
             WHERE id = $1::text::uuid AND tenant_id = $2::text::uuid
             FOR UPDATE",
            &[&provider_id, &tenant],
        )
        .await
        .map_err(Fault::internal)?
        .ok_or_else(|| Fault::new(404, "not_found", "OIDC provider not found"))?;

    let current_issuer: String = current.get(1);
    let current_discovery_url: String = current.get(2);
    if input.get("issuer").is_some() {
        let requested_issuer = validate_issuer_url(text(input, "issuer"), allow_dev_loopback)?;
        check_immutable_issuer(&current_issuer, &requested_issuer)?;
    }
    if input.get("discovery_url").is_some() {
        let requested_discovery_url = validate_optional_url(
            text(input, "discovery_url"),
            "discovery_url",
            allow_dev_loopback,
        )?;
        check_immutable_discovery_url(&current_discovery_url, &requested_discovery_url)?;
    }

    let name = if input.get("name").is_some() {
        validate_name(text(input, "name"))?.to_owned()
    } else {
        current.get::<_, String>(0)
    };
    let client_id = if input.get("client_id").is_some() {
        validate_client_id(text(input, "client_id"))?.to_owned()
    } else {
        current.get::<_, String>(3)
    };
    let mut ciphertext: Option<Vec<u8>> = current.get(4);
    let mut secret_ref: String = current.get(5);
    let has_new_secret = input
        .get("client_secret")
        .and_then(Value::as_str)
        .is_some_and(|s| !s.trim().is_empty());
    let has_new_ref = !text(input, "client_secret_ref").is_empty();
    if has_new_secret && has_new_ref {
        return Err(invalid(
            "specify either client_secret or client_secret_ref, not both",
        ));
    }
    if input.get("clear_client_secret").and_then(Value::as_bool) == Some(true) {
        ciphertext = None;
        secret_ref.clear();
    }
    if let Some(raw_secret) = input.get("client_secret").and_then(Value::as_str) {
        let trimmed = raw_secret.trim();
        if trimmed.is_empty() {
            ciphertext = None;
        } else {
            ciphertext = Some(crypto::seal_auth_secret(
                &browser.host.configuration,
                browser.host.development,
                tenant,
                "oidc_client_secret",
                provider_id,
                trimmed.as_bytes(),
            )?);
            secret_ref.clear();
        }
    }
    if input.get("client_secret_ref").is_some() {
        let validated = validate_secret_ref(text(input, "client_secret_ref"))?;
        if !validated.is_empty() {
            ciphertext = None;
        }
        secret_ref = validated.to_owned();
    }
    let token_endpoint_auth_method = if input.get("token_endpoint_auth_method").is_some() {
        validate_token_endpoint_auth_method(text(input, "token_endpoint_auth_method"))?.to_owned()
    } else {
        current.get::<_, String>(10)
    };
    let email_domains = if input.get("email_domains").is_some() {
        parse_email_domains(input.get("email_domains"))?
    } else {
        current.get::<_, Vec<String>>(6)
    };
    let scopes = if input.get("scopes").is_some() {
        validate_scopes(text(input, "scopes"))?
    } else {
        current.get::<_, String>(7)
    };
    let jit_provisioning = input
        .get("jit_provisioning")
        .and_then(Value::as_bool)
        .unwrap_or_else(|| current.get(8));
    let enabled = input
        .get("enabled")
        .and_then(Value::as_bool)
        .unwrap_or_else(|| current.get(9));

    let row = tx
        .query_one(
            "UPDATE scenery.scenery_auth_oidc_providers
             SET name = $3,
                 client_id = $4,
                 client_secret_ciphertext = $5,
                 client_secret_ref = $6,
                 token_endpoint_auth_method = $7,
                 email_domains = $8,
                 scopes = $9,
                 jit_provisioning = $10,
                 enabled = $11,
                 config_version = config_version + 1,
                 updated_at = now()
             WHERE id = $1::text::uuid AND tenant_id = $2::text::uuid
             RETURNING id::text, tenant_id::text, name, issuer, discovery_url, client_id,
                       (client_secret_ciphertext IS NOT NULL AND octet_length(client_secret_ciphertext) > 0),
                       client_secret_ref, email_domains, scopes, jit_provisioning, enabled,
                       to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"'),
                       to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"'),
                       token_endpoint_auth_method",
            &[
                &provider_id,
                &tenant,
                &name,
                &client_id,
                &ciphertext,
                &secret_ref,
                &token_endpoint_auth_method,
                &email_domains,
                &scopes,
                &jit_provisioning,
                &enabled,
            ],
        )
        .await
        .map_err(duplicate_issuer)?;
    let mut audit_claims = claims.clone();
    audit_claims.tenant = tenant.into();
    audit(
        &tx,
        browser,
        "oidc_provider_updated",
        &audit_claims,
        &json!({ "provider_id": provider_id, "issuer": current_issuer, "enabled": enabled }),
    )
    .await?;
    tx.commit().await.map_err(Fault::internal)?;
    Ok(ok(&json!({ "provider": provider_row_to_json(&row) })))
}

pub(crate) async fn delete_provider(
    browser: &Browser<'_>,
    db: &mut Client,
    claims: &Claims,
    tenant: &str,
    provider_id: &str,
) -> AuthResult<Reply> {
    if !claims.actor.is_empty() {
        return Err(denied("impersonation sessions cannot manage OIDC providers"));
    }
    let tenant = uuid(tenant, "tenant_id is invalid")?;
    enforce_sso_tenant_scope(claims, tenant)?;
    let provider_id = uuid(provider_id, "provider_id is invalid")?;
    let tx = db.transaction().await.map_err(Fault::internal)?;
    require_owner(&tx, &claims.user, tenant).await?;
    let deleted = tx
        .execute(
            "DELETE FROM scenery.scenery_auth_oidc_providers
             WHERE id = $1::text::uuid AND tenant_id = $2::text::uuid",
            &[&provider_id, &tenant],
        )
        .await
        .map_err(Fault::internal)?;
    if deleted == 0 {
        return Err(Fault::new(404, "not_found", "OIDC provider not found"));
    }
    let mut audit_claims = claims.clone();
    audit_claims.tenant = tenant.into();
    audit(
        &tx,
        browser,
        "oidc_provider_deleted",
        &audit_claims,
        &json!({ "provider_id": provider_id }),
    )
    .await?;
    tx.commit().await.map_err(Fault::internal)?;
    Ok(ok(&json!({ "ok": true })))
}

// --- Public Discovery & Authorization Code + PKCE Flow ---

pub(crate) async fn discover(browser: &Browser<'_>, query: Option<&str>) -> AuthResult<Reply> {
    let params = values::query_pairs(query);
    let get = |key: &str| {
        params
            .get(key)
            .and_then(|items| items.first())
            .map_or("", |value| value.trim())
    };
    let raw_email = get("email");
    let raw_tenant = get("tenant_id");
    let db = browser.connect().await?;
    let rows = if !raw_email.is_empty() {
        let normalized = email(raw_email)?;
        let domain = email_domain(&normalized)?;
        db.query(
            "SELECT p.id::text, p.tenant_id::text, p.name
             FROM scenery.scenery_auth_oidc_providers AS p
             JOIN scenery.scenery_auth_tenants AS t ON t.id = p.tenant_id
             WHERE p.enabled = true
               AND t.deleted_at IS NULL
               AND $1 = ANY(p.email_domains)
             ORDER BY p.created_at ASC, p.id ASC",
            &[&domain],
        )
        .await
        .map_err(Fault::internal)?
    } else if !raw_tenant.is_empty() {
        let tenant = uuid(raw_tenant, "tenant_id is invalid")?;
        db.query(
            "SELECT p.id::text, p.tenant_id::text, p.name
             FROM scenery.scenery_auth_oidc_providers AS p
             JOIN scenery.scenery_auth_tenants AS t ON t.id = p.tenant_id
             WHERE p.enabled = true
               AND t.deleted_at IS NULL
               AND p.tenant_id = $1::text::uuid
             ORDER BY p.created_at ASC, p.id ASC",
            &[&tenant],
        )
        .await
        .map_err(Fault::internal)?
    } else {
        return Err(invalid("email or tenant_id query parameter is required"));
    };
    let providers: Vec<Value> = rows
        .iter()
        .map(|row| {
            json!({
                "id": row.get::<_, &str>(0),
                "tenant_id": row.get::<_, &str>(1),
                "name": row.get::<_, &str>(2),
            })
        })
        .collect();
    Ok(ok(&json!({ "providers": providers })))
}

pub(crate) async fn serve_start(browser: &Browser<'_>, query: Option<&str>) -> AuthResult<Reply> {
    let params = values::query_pairs(query);
    let get = |key: &str| {
        params
            .get(key)
            .and_then(|items| items.first())
            .map_or("", |value| value.trim())
    };
    let api = config_url("SCENERY_API_BASE_URL").map_err(Fault::internal)?;
    let app = config_url("SCENERY_PUBLIC_APP_URL").map_err(Fault::internal)?;
    let (api_url, app_url, callback) = resolved_urls_for(
        browser.host.development,
        browser.headers,
        &browser.authority,
        browser.mount,
        api.as_ref(),
        app.as_ref(),
        "/auth/oidc/callback",
        browser.trusts_forwarded_headers(),
    );
    let error_path = browser.host.auth_error_redirect_path();
    let error = |code: &str| redirect(&format!("{app_url}{error_path}?error={code}"));
    if api_url.is_empty() {
        return Err(Fault::new(503, "unavailable", "OIDC SSO is unavailable"));
    }
    let callback_url = Url::parse(&callback).map_err(Fault::internal)?;
    let provider_id = get("provider_id");
    let raw_email = get("email");
    let raw_tenant = get("tenant_id");
    let login_hint = if !raw_email.is_empty() {
        Some(email(raw_email)?)
    } else {
        None
    };

    let provider = {
        let db = browser.connect().await?;
        lookup_provider_for_start(&db, provider_id, login_hint.as_deref(), raw_tenant).await?
    };
    let Some(provider) = provider else {
        return error("oidc_provider_not_found");
    };

    let allow_dev_loopback = browser.host.development;
    // Release the DB connection while fetching remote OIDC discovery metadata.
    let http = oidc_http_client(allow_dev_loopback).map_err(Fault::internal)?;
    let doc = match fetch_discovery(
        &http,
        &provider.effective_discovery_url(),
        &provider.issuer,
        allow_dev_loopback,
    )
    .await
    {
        Ok(doc) => doc,
        Err(_) => return error("oidc_discovery"),
    };

    let state = random::<32>()?;
    let verifier = random::<48>()?;
    let nonce = random::<24>()?;
    let binding = random::<32>()?;
    {
        let db = browser.connect().await?;
        db.execute(
            "DELETE FROM scenery.scenery_auth_oauth_states WHERE expires_at < now()",
            &[],
        )
        .await
        .map_err(Fault::internal)?;
        db.execute(
            "INSERT INTO scenery.scenery_auth_oauth_states
                (id, state_hash, pkce_verifier, nonce_hash, browser_hash, purpose,
                 provider_id, tenant_id, provider_issuer, provider_config_version,
                 redirect_path, expires_at)
             VALUES (gen_random_uuid(), $1, $2, $3, $4, 'oidc_login',
                     $5::text::uuid, $6::text::uuid, $7, $8, $9, now() + interval '10 minutes')",
            &[
                &token_hash(&state),
                &verifier,
                &token_hash(&nonce),
                &token_hash(&binding),
                &provider.id,
                &provider.tenant_id,
                &provider.issuer,
                &provider.config_version,
                &safe_redirect(get("redirect_path")),
            ],
        )
        .await
        .map_err(Fault::internal)?;
    }

    let authorize_url = build_authorize_url(
        &doc.authorization_endpoint,
        &provider.client_id,
        &callback,
        &provider.scopes,
        &state,
        &nonce,
        &verifier,
        login_hint.as_deref(),
        allow_dev_loopback,
    )?;
    let mut reply = redirect(authorize_url.as_str())?;
    set_binding_cookie(&mut reply, &callback_url, &binding);
    Ok(reply)
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct OidcLinkTarget {
    pub user_id: String,
    pub session_id: String,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum OidcLinkBindingAction {
    InsertNew,
    AlreadyLinkedToUser,
}

/// Validates that the caller holds a standard non-impersonated, non-operator
/// interactive session before initiating explicit OIDC account linking.
pub(crate) fn validate_link_start_claims(claims: &Claims) -> AuthResult<()> {
    if !claims.actor.is_empty() {
        return Err(denied("impersonation sessions cannot link OIDC providers"));
    }
    if claims.operator_mode {
        return Err(denied("operator mode sessions cannot link OIDC providers"));
    }
    if claims.session.is_empty() || !crate::connections::valid_uuid(&claims.session) {
        return Err(denied(
            "an active interactive session is required to link OIDC",
        ));
    }
    Ok(())
}

/// Parses and validates the OAuth state mode returned on `/auth/oidc/callback`.
pub(crate) fn parse_oidc_state_mode(
    purpose: &str,
    link_user_id: &str,
    link_session_id: &str,
) -> Result<Option<OidcLinkTarget>, &'static str> {
    match purpose {
        "oidc_login" => {
            if !link_user_id.is_empty() || !link_session_id.is_empty() {
                return Err("oidc_state");
            }
            Ok(None)
        }
        "oidc_link" => {
            if !crate::connections::valid_uuid(link_user_id)
                || !crate::connections::valid_uuid(link_session_id)
            {
                return Err("oidc_state");
            }
            Ok(Some(OidcLinkTarget {
                user_id: link_user_id.to_owned(),
                session_id: link_session_id.to_owned(),
            }))
        }
        _ => Err("oidc_state"),
    }
}

/// Verifies that the OIDC ID token's verified email matches the authenticated
/// user's primary email before binding an explicit OIDC identity link.
pub(crate) fn check_link_email_matches(
    user_normalized_email: &str,
    oidc_normalized_email: &str,
) -> AuthResult<()> {
    if user_normalized_email.trim().is_empty()
        || !user_normalized_email
            .trim()
            .eq_ignore_ascii_case(oidc_normalized_email.trim())
    {
        return Err(Fault::new(
            403,
            "oidc_email_mismatch",
            "OIDC account email does not match the signed-in user",
        ));
    }
    Ok(())
}

/// Decides how to bind `(provider_id, issuer, sub)` for an explicit link
/// callback, failing cleanly with `409` if already bound to a different user.
pub(crate) fn decide_oidc_link_binding(
    existing_user_id: Option<&str>,
    target_user_id: &str,
) -> AuthResult<OidcLinkBindingAction> {
    match existing_user_id {
        Some(existing) if existing.eq_ignore_ascii_case(target_user_id) => {
            Ok(OidcLinkBindingAction::AlreadyLinkedToUser)
        }
        Some(_) => Err(Fault::new(
            409,
            "oidc_identity_conflict",
            "OIDC identity is already linked to another user",
        )),
        None => Ok(OidcLinkBindingAction::InsertNew),
    }
}

/// Starts an authenticated explicit OIDC account linking flow for an existing
/// organization member, returning `{ "authorize_url": "..." }` and setting the
/// browser binding cookie.
pub(crate) async fn serve_link_start(
    browser: &Browser<'_>,
    claims: &Claims,
    input: &Value,
) -> AuthResult<Reply> {
    validate_link_start_claims(claims)?;
    let provider_id = uuid(text(input, "provider_id"), "provider_id is invalid")?;
    let redirect_path = safe_redirect(text(input, "redirect_path"));
    let api = config_url("SCENERY_API_BASE_URL").map_err(Fault::internal)?;
    let app = config_url("SCENERY_PUBLIC_APP_URL").map_err(Fault::internal)?;
    let (api_url, _app_url, callback) = resolved_urls_for(
        browser.host.development,
        browser.headers,
        &browser.authority,
        browser.mount,
        api.as_ref(),
        app.as_ref(),
        "/auth/oidc/callback",
        browser.trusts_forwarded_headers(),
    );
    if api_url.is_empty() {
        return Err(Fault::new(503, "unavailable", "OIDC SSO is unavailable"));
    }
    let callback_url = Url::parse(&callback).map_err(Fault::internal)?;

    let (provider, user_email) = {
        let db = browser.connect().await?;
        let Some(provider) = lookup_provider_for_start(&db, provider_id, None, "").await? else {
            return Err(Fault::new(404, "not_found", "OIDC provider not found"));
        };
        enforce_sso_tenant_scope(claims, &provider.tenant_id)?;
        let member_row = db
            .query_opt(
                "SELECT u.normalized_primary_email
                 FROM scenery.scenery_auth_refresh_sessions AS s
                 JOIN scenery.scenery_auth_users AS u ON u.id = s.user_id
                 JOIN scenery.scenery_auth_organization_memberships AS m
                   ON m.user_id = s.user_id AND m.tenant_id = $3::text::uuid
                 JOIN scenery.scenery_auth_tenants AS t ON t.id = m.tenant_id
                 WHERE s.id = $1::text::uuid
                   AND s.user_id = $2::text::uuid
                   AND s.actor_user_id IS NULL
                   AND s.operator_mode_until IS NULL
                   AND (s.sso_tenant_id IS NULL OR s.sso_tenant_id = $3::text::uuid)
                   AND s.revoked_at IS NULL
                   AND s.expires_at > now()
                   AND u.disabled_at IS NULL
                   AND u.email_verified_at IS NOT NULL
                   AND m.disabled_at IS NULL
                   AND t.deleted_at IS NULL",
                &[&claims.session, &claims.user, &provider.tenant_id],
            )
            .await
            .map_err(Fault::internal)?
            .ok_or_else(|| {
                denied("active membership in the provider organization is required")
            })?;
        let normalized_email: String = member_row.get(0);
        if !provider.email_domains.is_empty() {
            let domain = email_domain(&normalized_email)?;
            if !provider
                .email_domains
                .iter()
                .any(|allowed| allowed.eq_ignore_ascii_case(&domain))
            {
                return Err(denied(
                    "user email domain is not allowed by this OIDC provider",
                ));
            }
        }
        (provider, normalized_email)
    };

    let allow_dev_loopback = browser.host.development;
    // Release DB connection before fetching remote OIDC discovery metadata.
    let http = oidc_http_client(allow_dev_loopback).map_err(Fault::internal)?;
    let doc = fetch_discovery(
        &http,
        &provider.effective_discovery_url(),
        &provider.issuer,
        allow_dev_loopback,
    )
    .await
    .map_err(|_| Fault::new(503, "unavailable", "OIDC discovery failed"))?;

    let state = random::<32>()?;
    let verifier = random::<48>()?;
    let nonce = random::<24>()?;
    let binding = random::<32>()?;
    {
        let db = browser.connect().await?;
        db.execute(
            "DELETE FROM scenery.scenery_auth_oauth_states WHERE expires_at < now()",
            &[],
        )
        .await
        .map_err(Fault::internal)?;
        db.execute(
            "INSERT INTO scenery.scenery_auth_oauth_states
                (id, state_hash, pkce_verifier, nonce_hash, browser_hash, purpose,
                 provider_id, tenant_id, provider_issuer, provider_config_version,
                 link_user_id, link_session_id, redirect_path, expires_at)
             VALUES (gen_random_uuid(), $1, $2, $3, $4, 'oidc_link',
                     $5::text::uuid, $6::text::uuid, $7, $8,
                     $9::text::uuid, $10::text::uuid, $11, now() + interval '10 minutes')",
            &[
                &token_hash(&state),
                &verifier,
                &token_hash(&nonce),
                &token_hash(&binding),
                &provider.id,
                &provider.tenant_id,
                &provider.issuer,
                &provider.config_version,
                &claims.user,
                &claims.session,
                &redirect_path,
            ],
        )
        .await
        .map_err(Fault::internal)?;
    }

    let authorize_url = build_authorize_url(
        &doc.authorization_endpoint,
        &provider.client_id,
        &callback,
        &provider.scopes,
        &state,
        &nonce,
        &verifier,
        Some(&user_email),
        allow_dev_loopback,
    )?;
    let mut reply = ok(&json!({ "authorize_url": authorize_url.as_str() }));
    set_binding_cookie(&mut reply, &callback_url, &binding);
    Ok(reply)
}

pub(crate) async fn serve_callback(
    browser: &Browser<'_>,
    query: Option<&str>,
) -> AuthResult<Reply> {
    let params = values::query_pairs(query);
    let get = |key: &str| {
        params
            .get(key)
            .and_then(|items| items.first())
            .map_or("", |value| value.trim())
    };
    let api = config_url("SCENERY_API_BASE_URL").map_err(Fault::internal)?;
    let app = config_url("SCENERY_PUBLIC_APP_URL").map_err(Fault::internal)?;
    let (api_url, app_url, callback) = resolved_urls_for(
        browser.host.development,
        browser.headers,
        &browser.authority,
        browser.mount,
        api.as_ref(),
        app.as_ref(),
        "/auth/oidc/callback",
        browser.trusts_forwarded_headers(),
    );
    let error_path = browser.host.auth_error_redirect_path();
    let error = |code: &str| redirect(&format!("{app_url}{error_path}?error={code}"));
    let fallback = || error("oidc_internal");

    if !get("error").is_empty() {
        return error("oidc_oauth");
    }
    let (state_param, code) = (get("state"), get("code"));
    if state_param.is_empty() || code.is_empty() {
        return error("oidc_state");
    }
    if api_url.is_empty() {
        return fallback();
    }
    let Ok(callback_url) = Url::parse(&callback) else {
        return fallback();
    };
    let binding = browser.cookie(&binding_cookie_name(&callback_url));
    if binding.is_empty() {
        return error("oidc_state");
    }
    let clear_error = |code: &str| {
        let mut reply = error(code)?;
        set_binding_cookie(&mut reply, &callback_url, "");
        Ok(reply)
    };

    // Consume state and load provider configuration, then release DB before
    // outbound OIDC token exchange and JWKS HTTP calls.
    let (verifier, nonce_hash, redirect_path, expected_version, link_target, provider) = {
        let Ok(db) = browser.connect().await else {
            return fallback();
        };
        let state_row = match db
            .query_opt(
                "UPDATE scenery.scenery_auth_oauth_states
                 SET consumed_at = now()
                 WHERE state_hash = $1
                   AND browser_hash = $2
                   AND browser_hash <> ''
                   AND purpose IN ('oidc_login', 'oidc_link')
                   AND consumed_at IS NULL
                   AND expires_at > now()
                 RETURNING pkce_verifier, nonce_hash, redirect_path,
                           COALESCE(provider_id::text, ''), COALESCE(tenant_id::text, ''),
                           provider_issuer, provider_config_version,
                           purpose, COALESCE(link_user_id::text, ''),
                           COALESCE(link_session_id::text, '')",
                &[&token_hash(state_param), &token_hash(binding)],
            )
            .await
        {
            Ok(Some(row)) => row,
            Ok(None) => return clear_error("oidc_state"),
            Err(_) => return clear_error("oidc_internal"),
        };
        let verifier: String = state_row.get(0);
        let nonce_hash: String = state_row.get(1);
        let redirect_path = safe_redirect(state_row.get(2)).to_owned();
        let provider_id: String = state_row.get(3);
        let tenant_id: String = state_row.get(4);
        let expected_issuer: String = state_row.get(5);
        let expected_version: i64 = state_row.get(6);
        let purpose: String = state_row.get(7);
        let link_user_id: String = state_row.get(8);
        let link_session_id: String = state_row.get(9);
        if provider_id.is_empty()
            || tenant_id.is_empty()
            || expected_issuer.is_empty()
            || expected_version <= 0
        {
            return clear_error("oidc_state");
        }
        let link_target = match parse_oidc_state_mode(&purpose, &link_user_id, &link_session_id) {
            Ok(target) => target,
            Err(code) => return clear_error(code),
        };
        if let Some(ref target) = link_target {
            if let Err(fault) =
                verify_link_session_cookie(&*db, browser, target, &tenant_id).await
            {
                let code = if fault.code == "oidc_link_session_mismatch" {
                    "oidc_link_session_mismatch"
                } else {
                    "oidc_internal"
                };
                return clear_error(code);
            }
        }
        let provider = match load_enabled_provider_by_id(&db, &provider_id, &tenant_id).await {
            Ok(Some(provider)) => provider,
            Ok(None) => return clear_error("oidc_provider_disabled"),
            Err(_) => return clear_error("oidc_internal"),
        };
        // Reject in-flight callbacks if the provider's issuer or config changed
        // between start and callback.
        if provider.issuer != expected_issuer || provider.config_version != expected_version {
            return clear_error("oidc_state");
        }
        (
            verifier,
            nonce_hash,
            redirect_path,
            expected_version,
            link_target,
            provider,
        )
    };

    let allow_dev_loopback = browser.host.development;
    let client_secret = match provider.resolve_client_secret(browser) {
        Ok(secret) => secret,
        Err(_) => return clear_error("oidc_config"),
    };
    let http = oidc_http_client(allow_dev_loopback).map_err(Fault::internal)?;
    let doc = match fetch_discovery(
        &http,
        &provider.effective_discovery_url(),
        &provider.issuer,
        allow_dev_loopback,
    )
    .await
    {
        Ok(doc) => doc,
        Err(_) => return clear_error("oidc_discovery"),
    };
    let auth_method = select_token_endpoint_auth_method(
        &provider.token_endpoint_auth_method,
        doc.token_endpoint_auth_methods_supported.as_deref(),
    );
    let id_token = match exchange_code(
        &http,
        &doc.token_endpoint,
        &provider.client_id,
        client_secret.as_deref(),
        auth_method,
        &callback,
        code,
        &verifier,
        allow_dev_loopback,
    )
    .await
    {
        Ok(token) => token,
        Err(_) => return clear_error("oidc_token"),
    };
    let claims = match verify_id_token_with_policy(
        &http,
        &doc.jwks_uri,
        &id_token,
        allow_dev_loopback,
    )
    .await
    {
        Ok(claims) if valid_oidc_claims(&claims, &provider.issuer, &provider.client_id, &nonce_hash) => {
            claims
        }
        _ => return clear_error("oidc_id_token"),
    };

    let raw_email = text(&claims, "email");
    let Ok(normalized_email) = email(raw_email) else {
        return clear_error("oidc_email_missing");
    };
    let email_verified = claims.get("email_verified").and_then(Value::as_bool);
    if email_verified == Some(false) {
        return clear_error("oidc_email_unverified");
    }
    if link_target.is_some() && email_verified != Some(true) {
        return clear_error("oidc_email_unverified");
    }
    if !provider.email_domains.is_empty() {
        let Ok(domain) = email_domain(&normalized_email) else {
            return clear_error("oidc_domain_mismatch");
        };
        if !provider
            .email_domains
            .iter()
            .any(|allowed| allowed.eq_ignore_ascii_case(&domain))
        {
            return clear_error("oidc_domain_mismatch");
        }
    } else if email_verified != Some(true) {
        return clear_error("oidc_email_unverified");
    }

    let Ok(mut db) = browser.connect().await else {
        return clear_error("oidc_internal");
    };
    if let Some(target) = link_target {
        match finish_oidc_link(
            browser,
            &mut db,
            &provider,
            expected_version,
            &target,
            &claims,
            raw_email,
            &normalized_email,
        )
        .await
        {
            Ok(()) => {
                let mut response = redirect(&format!("{app_url}{redirect_path}"))?;
                set_binding_cookie(&mut response, &callback_url, "");
                return Ok(response);
            }
            Err(fault) if fault.code == "oidc_provider_disabled" => {
                return clear_error("oidc_provider_disabled");
            }
            Err(fault) if fault.code == "oidc_provider_changed" => {
                return clear_error("oidc_state");
            }
            Err(fault) if fault.code == "oidc_link_session_mismatch" => {
                return clear_error("oidc_link_session_mismatch");
            }
            Err(fault) if fault.code == "oidc_email_mismatch" => {
                return clear_error("oidc_email_mismatch");
            }
            Err(fault) if fault.code == "oidc_identity_conflict" => {
                return clear_error("oidc_identity_conflict");
            }
            Err(fault) if fault.code == "permission_denied" => {
                return clear_error("oidc_access_denied");
            }
            Err(_) => return clear_error("oidc_internal"),
        }
    }
    let auth_reply = match finish_oidc_sign_in(
        browser,
        &mut db,
        &provider,
        expected_version,
        &claims,
        raw_email,
        &normalized_email,
    )
    .await
    {
        Ok(reply) => reply,
        Err(fault) if fault.code == "oidc_provider_disabled" => {
            return clear_error("oidc_provider_disabled");
        }
        Err(fault) if fault.code == "oidc_provider_changed" => {
            return clear_error("oidc_state");
        }
        Err(fault) if fault.code == "oidc_link_required" => {
            return clear_error("oidc_link_required");
        }
        Err(fault) if fault.code == "failed_precondition" => {
            return clear_error("oidc_link_precondition");
        }
        Err(fault) if fault.code == "permission_denied" => {
            return clear_error("oidc_access_denied");
        }
        Err(_) => return clear_error("oidc_internal"),
    };

    let mut response = redirect(&format!("{app_url}{redirect_path}"))?;
    set_binding_cookie(&mut response, &callback_url, "");
    for cookie in auth_reply.headers().get_all("set-cookie") {
        response.headers_mut().append("set-cookie", cookie.clone());
    }
    Ok(response)
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) enum OidcOnboardingAction {
    /// Existing global account has no matching verified `(provider_id, issuer, sub)`
    /// binding; refuse unauthenticated auto-linking to prevent cross-tenant takeover.
    RequireExplicitLink,
    /// Consume pending invite and provision new user with invite's role + inviter.
    ProvisionInvited { role: &'static str },
    /// Provision new user via JIT with default `'member'` role.
    ProvisionJit,
    /// Neither invited nor JIT-enabled.
    DenyProvisioning,
}

/// Pure decision function for unlinked OIDC callbacks (zero unauthenticated
/// account auto-linking; invited new users onboard even when JIT is disabled).
pub(crate) fn decide_unlinked_oidc_onboarding(
    existing_user: bool,
    pending_invite_role: Option<&'static str>,
    jit_provisioning: bool,
) -> OidcOnboardingAction {
    if existing_user {
        return OidcOnboardingAction::RequireExplicitLink;
    }
    if let Some(role) = pending_invite_role {
        return OidcOnboardingAction::ProvisionInvited { role };
    }
    if jit_provisioning {
        OidcOnboardingAction::ProvisionJit
    } else {
        OidcOnboardingAction::DenyProvisioning
    }
}

pub(crate) fn parse_invite_role(metadata: &[u8]) -> &'static str {
    let parsed: Value = serde_json::from_slice(metadata).unwrap_or(Value::Null);
    if parsed["role"] == "owner" {
        "owner"
    } else {
        "member"
    }
}

struct PendingInvite {
    id: String,
    inviter_id: String,
    role: &'static str,
}

async fn find_pending_invite(
    tx: &Transaction<'_>,
    tenant_id: &str,
    normalized_email: &str,
) -> AuthResult<Option<PendingInvite>> {
    let row = tx
        .query_opt(
            "SELECT id::text, COALESCE(user_id::text, ''), metadata
             FROM scenery.scenery_auth_one_time_tokens
             WHERE purpose = 'invite_acceptance'
               AND tenant_id = $1::text::uuid
               AND normalized_email = $2
               AND consumed_at IS NULL
               AND expires_at > now()
             ORDER BY created_at DESC
             LIMIT 1
             FOR UPDATE",
            &[&tenant_id, &normalized_email],
        )
        .await
        .map_err(Fault::internal)?;
    Ok(row.map(|row| PendingInvite {
        id: row.get(0),
        inviter_id: row.get(1),
        role: parse_invite_role(row.get(2)),
    }))
}

async fn consume_pending_invite(tx: &Transaction<'_>, invite_id: &str) -> AuthResult<()> {
    let updated = tx
        .execute(
            "UPDATE scenery.scenery_auth_one_time_tokens
             SET consumed_at = now()
             WHERE id = $1::text::uuid
               AND consumed_at IS NULL
               AND expires_at > now()",
            &[&invite_id],
        )
        .await
        .map_err(Fault::internal)?;
    if updated != 1 {
        return Err(denied("organization invitation is no longer valid"));
    }
    Ok(())
}

/// Pure snapshot check enforcing that the OIDC provider was neither disabled,
/// deleted, nor modified while an authorization callback was in flight.
pub(crate) fn check_provider_snapshot_unchanged(
    enabled_and_tenant_live: bool,
    live_tenant_id: &str,
    live_issuer: &str,
    live_version: i64,
    expected_tenant_id: &str,
    expected_issuer: &str,
    expected_version: i64,
) -> AuthResult<()> {
    if !enabled_and_tenant_live {
        return Err(Fault::new(
            403,
            "oidc_provider_disabled",
            "OIDC provider has been disabled",
        ));
    }
    if !live_tenant_id.eq_ignore_ascii_case(expected_tenant_id)
        || live_issuer != expected_issuer
        || live_version != expected_version
    {
        return Err(Fault::new(
            409,
            "oidc_provider_changed",
            "OIDC provider configuration changed during authentication",
        ));
    }
    Ok(())
}

/// Locks the OIDC provider row `FOR SHARE` inside the final commit transaction
/// and re-verifies that the provider is still enabled, belongs to the expected
/// tenant and issuer, and matches `expected_version`.
async fn verify_provider_unchanged_in_tx(
    tx: &Transaction<'_>,
    provider: &OidcProvider,
    expected_version: i64,
) -> AuthResult<()> {
    let row = tx
        .query_opt(
            "SELECT p.enabled, p.tenant_id::text, p.issuer, p.config_version,
                    t.deleted_at IS NOT NULL AS tenant_deleted
             FROM scenery.scenery_auth_oidc_providers AS p
             JOIN scenery.scenery_auth_tenants AS t ON t.id = p.tenant_id
             WHERE p.id = $1::text::uuid
             FOR SHARE OF p",
            &[&provider.id],
        )
        .await
        .map_err(Fault::internal)?;
    let Some(row) = row else {
        return Err(Fault::new(
            403,
            "oidc_provider_disabled",
            "OIDC provider is no longer available",
        ));
    };
    let enabled: bool = row.get(0);
    let live_tenant_id: String = row.get(1);
    let live_issuer: String = row.get(2);
    let live_version: i64 = row.get(3);
    let tenant_deleted: bool = row.get(4);
    check_provider_snapshot_unchanged(
        enabled && !tenant_deleted,
        &live_tenant_id,
        &live_issuer,
        live_version,
        &provider.tenant_id,
        &provider.issuer,
        expected_version,
    )
}

async fn verify_link_session_cookie(
    db: &impl GenericClient,
    browser: &Browser<'_>,
    target: &OidcLinkTarget,
    tenant_id: &str,
) -> AuthResult<()> {
    let row = db
        .query_opt(
            "SELECT s.token_hash,
                    CASE WHEN s.previous_token_expires_at > now() THEN s.previous_token_hash ELSE '' END
             FROM scenery.scenery_auth_refresh_sessions AS s
             JOIN scenery.scenery_auth_users AS u ON u.id = s.user_id
             JOIN scenery.scenery_auth_organization_memberships AS m
               ON m.user_id = s.user_id AND m.tenant_id = $3::text::uuid
             JOIN scenery.scenery_auth_tenants AS t ON t.id = m.tenant_id
             WHERE s.id = $1::text::uuid
               AND s.user_id = $2::text::uuid
               AND s.actor_user_id IS NULL
               AND s.operator_mode_until IS NULL
               AND (s.sso_tenant_id IS NULL OR s.sso_tenant_id = $3::text::uuid)
               AND s.revoked_at IS NULL
               AND s.expires_at > now()
               AND u.disabled_at IS NULL
               AND u.email_verified_at IS NOT NULL
               AND m.disabled_at IS NULL
               AND t.deleted_at IS NULL
             FOR SHARE OF s",
            &[&target.session_id, &target.user_id, &tenant_id],
        )
        .await
        .map_err(Fault::internal)?
        .ok_or_else(|| {
            Fault::new(
                401,
                "oidc_link_session_mismatch",
                "matching active session is required to complete OIDC linking",
            )
        })?;
    verify_refresh_cookie_for_session(
        browser,
        &target.session_id,
        row.get::<_, &str>(0),
        row.get::<_, &str>(1),
    )
    .map_err(|_| {
        Fault::new(
            401,
            "oidc_link_session_mismatch",
            "matching active session cookie is required to complete OIDC linking",
        )
    })
}

#[allow(clippy::too_many_arguments)]
async fn finish_oidc_link(
    browser: &Browser<'_>,
    db: &mut Client,
    provider: &OidcProvider,
    expected_version: i64,
    target: &OidcLinkTarget,
    claims: &Value,
    raw_email: &str,
    normalized_email: &str,
) -> AuthResult<()> {
    let subject = text(claims, "sub");
    if subject.is_empty() {
        return Err(invalid("missing OIDC subject"));
    }
    let composite_subject = oidc_identity_subject(&provider.id, &provider.issuer, subject);

    let tx = db.transaction().await.map_err(Fault::internal)?;
    verify_provider_unchanged_in_tx(&tx, provider, expected_version).await?;
    tx.execute(
        "SELECT pg_advisory_xact_lock(hashtextextended($1, 733))",
        &[&normalized_email],
    )
    .await
    .map_err(Fault::internal)?;

    let user_row = tx
        .query_opt(
            "SELECT normalized_primary_email,
                    disabled_at IS NOT NULL AS disabled,
                    email_verified_at IS NOT NULL AS verified
             FROM scenery.scenery_auth_users
             WHERE id = $1::text::uuid
             FOR UPDATE",
            &[&target.user_id],
        )
        .await
        .map_err(Fault::internal)?
        .ok_or_else(|| denied("user is unavailable"))?;
    if user_row.get::<_, bool>("disabled") || !user_row.get::<_, bool>("verified") {
        return Err(denied("user is unavailable"));
    }
    let user_email: String = user_row.get(0);
    check_link_email_matches(&user_email, normalized_email)?;

    // Re-verify inside the final transaction that the caller still holds the
    // matching active authenticated session cookie and active tenant membership.
    verify_link_session_cookie(&tx, browser, target, &provider.tenant_id).await?;

    let existing_binding = tx
        .query_opt(
            "SELECT user_id::text
             FROM scenery.scenery_auth_auth_identities
             WHERE provider = 'oidc' AND provider_subject = $1
             FOR UPDATE",
            &[&composite_subject],
        )
        .await
        .map_err(Fault::internal)?;
    let existing_owner = existing_binding.as_ref().map(|row| row.get::<_, String>(0));
    match decide_oidc_link_binding(existing_owner.as_deref(), &target.user_id)? {
        OidcLinkBindingAction::AlreadyLinkedToUser => {
            tx.execute(
                "UPDATE scenery.scenery_auth_auth_identities
                 SET email = $2, normalized_email = $3, updated_at = now()
                 WHERE provider = 'oidc' AND provider_subject = $1",
                &[&composite_subject, &raw_email, &normalized_email],
            )
            .await
            .map_err(Fault::internal)?;
        }
        OidcLinkBindingAction::InsertNew => {
            tx.execute(
                "INSERT INTO scenery.scenery_auth_auth_identities
                    (id, user_id, provider, provider_subject, email, normalized_email)
                 VALUES (gen_random_uuid(), $1::text::uuid, 'oidc', $2, $3, $4)",
                &[&target.user_id, &composite_subject, &raw_email, &normalized_email],
            )
            .await
            .map_err(|err| {
                if err.code() == Some(&SqlState::UNIQUE_VIOLATION) {
                    Fault::new(
                        409,
                        "oidc_identity_conflict",
                        "OIDC identity is already linked to another user",
                    )
                } else {
                    Fault::internal(err)
                }
            })?;
        }
    }

    let audit_claims = Claims {
        user: target.user_id.clone(),
        tenant: provider.tenant_id.clone(),
        session: target.session_id.clone(),
        ..Claims::default()
    };
    audit(
        &tx,
        browser,
        "oidc_identity_linked",
        &audit_claims,
        &json!({ "provider_id": provider.id, "issuer": provider.issuer }),
    )
    .await?;
    tx.commit().await.map_err(Fault::internal)?;
    Ok(())
}

async fn finish_oidc_sign_in(
    browser: &Browser<'_>,
    db: &mut Client,
    provider: &OidcProvider,
    expected_version: i64,
    claims: &Value,
    raw_email: &str,
    normalized_email: &str,
) -> AuthResult<Reply> {
    let subject = text(claims, "sub");
    if subject.is_empty() {
        return Err(invalid("missing OIDC subject"));
    }
    let composite_subject = oidc_identity_subject(&provider.id, &provider.issuer, subject);
    let name = text(claims, "name");
    let avatar = text(claims, "picture");

    let tx = db.transaction().await.map_err(Fault::internal)?;
    // Re-check provider state under FOR SHARE inside the final transaction so a
    // concurrent disable/modification cannot slip a session past an in-flight callback.
    verify_provider_unchanged_in_tx(&tx, provider, expected_version).await?;
    // Serialize linking by normalized email just like Google/email sign-in.
    tx.execute(
        "SELECT pg_advisory_xact_lock(hashtextextended($1, 733))",
        &[&normalized_email],
    )
    .await
    .map_err(Fault::internal)?;

    let linked = tx
        .query_opt(
            "SELECT i.user_id::text, u.disabled_at IS NOT NULL AS disabled
             FROM scenery.scenery_auth_auth_identities AS i
             JOIN scenery.scenery_auth_users AS u ON u.id = i.user_id
             WHERE i.provider = 'oidc' AND i.provider_subject = $1
             FOR UPDATE OF u",
            &[&composite_subject],
        )
        .await
        .map_err(Fault::internal)?;

    let user_id: String = if let Some(linked_row) = linked {
        if linked_row.get::<_, bool>("disabled") {
            return Err(denied("user is disabled"));
        }
        let id: String = linked_row.get(0);
        tx.execute(
            "UPDATE scenery.scenery_auth_users
             SET display_name = COALESCE(NULLIF($2, ''), display_name),
                 avatar_url = COALESCE(NULLIF($3, ''), avatar_url),
                 updated_at = now()
             WHERE id = $1::text::uuid",
            &[&id, &name, &avatar],
        )
        .await
        .map_err(Fault::internal)?;
        ensure_tenant_membership(
            &tx,
            &id,
            &provider.tenant_id,
            normalized_email,
            provider.jit_provisioning,
        )
        .await?;
        id
    } else {
        let existing = tx
            .query_opt(
                "SELECT id::text
                 FROM scenery.scenery_auth_users
                 WHERE normalized_primary_email = $1
                 FOR UPDATE",
                &[&normalized_email],
            )
            .await
            .map_err(Fault::internal)?;
        let pending_invite = if existing.is_none() {
            find_pending_invite(&tx, &provider.tenant_id, normalized_email).await?
        } else {
            None
        };
        let decision = decide_unlinked_oidc_onboarding(
            existing.is_some(),
            pending_invite.as_ref().map(|inv| inv.role),
            provider.jit_provisioning,
        );
        let id: String = match decision {
            OidcOnboardingAction::RequireExplicitLink => {
                // Never auto-link an existing global account from an unauthenticated
                // tenant OIDC callback by email/membership/invite alone.
                return Err(Fault::new(
                    409,
                    "oidc_link_required",
                    "existing account must sign in and explicitly link this OIDC provider",
                ));
            }
            OidcOnboardingAction::DenyProvisioning => {
                return Err(denied("OIDC just-in-time provisioning is disabled"));
            }
            OidcOnboardingAction::ProvisionInvited { role } => {
                let invite = pending_invite
                    .ok_or_else(|| Fault::internal("missing pending invite for invited OIDC signup"))?;
                consume_pending_invite(&tx, &invite.id).await?;
                let id: String = tx
                    .query_one(
                        "INSERT INTO scenery.scenery_auth_users
                            (id, primary_email, normalized_primary_email, display_name, avatar_url, email_verified_at)
                         VALUES (gen_random_uuid(), $1, $2, $3, $4, now())
                         RETURNING id::text",
                        &[
                            &raw_email,
                            &normalized_email,
                            &display_name(normalized_email, name),
                            &avatar,
                        ],
                    )
                    .await
                    .map_err(Fault::internal)?
                    .get(0);
                tx.execute(
                    "INSERT INTO scenery.scenery_auth_organization_memberships
                        (id, tenant_id, user_id, role, invited_by_user_id, invited_at)
                     VALUES (gen_random_uuid(), $1::text::uuid, $2::text::uuid, $3, NULLIF($4, '')::uuid, now())",
                    &[&provider.tenant_id, &id, &role, &invite.inviter_id],
                )
                .await
                .map_err(Fault::internal)?;
                id
            }
            OidcOnboardingAction::ProvisionJit => {
                let id: String = tx
                    .query_one(
                        "INSERT INTO scenery.scenery_auth_users
                            (id, primary_email, normalized_primary_email, display_name, avatar_url, email_verified_at)
                         VALUES (gen_random_uuid(), $1, $2, $3, $4, now())
                         RETURNING id::text",
                        &[
                            &raw_email,
                            &normalized_email,
                            &display_name(normalized_email, name),
                            &avatar,
                        ],
                    )
                    .await
                    .map_err(Fault::internal)?
                    .get(0);
                tx.execute(
                    "INSERT INTO scenery.scenery_auth_organization_memberships (id, tenant_id, user_id, role)
                     VALUES (gen_random_uuid(), $1::text::uuid, $2::text::uuid, 'member')",
                    &[&provider.tenant_id, &id],
                )
                .await
                .map_err(Fault::internal)?;
                id
            }
        };
        tx.execute(
            "INSERT INTO scenery.scenery_auth_auth_identities
                (id, user_id, provider, provider_subject, email, normalized_email)
             VALUES (gen_random_uuid(), $1::text::uuid, 'oidc', $2, $3, $4)",
            &[&id, &composite_subject, &raw_email, &normalized_email],
        )
        .await
        .map_err(Fault::internal)?;
        id
    };

    let mut session_claims = Claims {
        user: user_id,
        tenant: provider.tenant_id.clone(),
        sso_tenant_id: provider.tenant_id.clone(),
        ..Claims::default()
    };
    let reply = create_sso_session(
        browser,
        &tx,
        &mut session_claims,
        &provider.tenant_id,
        SESSION_TTL,
    )
    .await?;
    audit(
        &tx,
        browser,
        "login_oidc",
        &session_claims,
        &json!({ "provider_id": provider.id, "issuer": provider.issuer }),
    )
    .await?;
    tx.commit().await.map_err(Fault::internal)?;
    Ok(reply)
}

async fn ensure_tenant_membership(
    tx: &Transaction<'_>,
    user_id: &str,
    tenant_id: &str,
    normalized_email: &str,
    jit_provisioning: bool,
) -> AuthResult<()> {
    let active: bool = tx
        .query_one(
            "SELECT EXISTS(
                SELECT 1 FROM scenery.scenery_auth_organization_memberships
                WHERE user_id = $1::text::uuid
                  AND tenant_id = $2::text::uuid
                  AND disabled_at IS NULL
            )",
            &[&user_id, &tenant_id],
        )
        .await
        .map_err(Fault::internal)?
        .get(0);
    if active {
        return Ok(());
    }
    let ever_disabled: bool = tx
        .query_one(
            "SELECT EXISTS(
                SELECT 1 FROM scenery.scenery_auth_organization_memberships
                WHERE user_id = $1::text::uuid
                  AND tenant_id = $2::text::uuid
                  AND disabled_at IS NOT NULL
            )",
            &[&user_id, &tenant_id],
        )
        .await
        .map_err(Fault::internal)?
        .get(0);
    if ever_disabled {
        return Err(denied("workspace access is disabled"));
    }
    if let Some(invite) = find_pending_invite(tx, tenant_id, normalized_email).await? {
        consume_pending_invite(tx, &invite.id).await?;
        tx.execute(
            "INSERT INTO scenery.scenery_auth_organization_memberships
                (id, tenant_id, user_id, role, invited_by_user_id, invited_at)
             VALUES (gen_random_uuid(), $1::text::uuid, $2::text::uuid, $3, NULLIF($4, '')::uuid, now())",
            &[&tenant_id, &user_id, &invite.role, &invite.inviter_id],
        )
        .await
        .map_err(Fault::internal)?;
        return Ok(());
    }
    if !jit_provisioning {
        return Err(denied("workspace access is disabled"));
    }
    tx.execute(
        "INSERT INTO scenery.scenery_auth_organization_memberships (id, tenant_id, user_id, role)
         VALUES (gen_random_uuid(), $1::text::uuid, $2::text::uuid, 'member')",
        &[&tenant_id, &user_id],
    )
    .await
    .map_err(Fault::internal)?;
    Ok(())
}

// --- Discovery, Token Exchange & Claim Validation ---

fn oidc_http_client(allow_dev_loopback: bool) -> Result<HttpClient> {
    ssrf_safe_http_client(allow_dev_loopback, Duration::from_secs(10))
}

pub(crate) async fn fetch_discovery(
    http: &HttpClient,
    discovery_url: &str,
    expected_issuer: &str,
    allow_dev_loopback: bool,
) -> Result<DiscoveryDocument> {
    let cache_key = format!("{allow_dev_loopback}\0{discovery_url}\0{expected_issuer}");
    if let Ok(cache) = discovery_cache().lock()
        && let Some(entry) = cache.get(&cache_key)
        && entry.expires_at > Instant::now()
    {
        return Ok(entry.doc.clone());
    }
    let url = trusted_url_with_policy(discovery_url, allow_dev_loopback)?;
    let mut response = http.get(url).send().await?.error_for_status()?;
    let bytes = limited(&mut response, 64 << 10).await?;
    let doc: DiscoveryDocument = serde_json::from_slice(&bytes)?;
    validate_discovery_document(&doc, expected_issuer, allow_dev_loopback)?;
    if let Ok(mut cache) = discovery_cache().lock() {
        if cache.len() >= MAX_DISCOVERY_CACHE {
            let now = Instant::now();
            cache.retain(|_, v| v.expires_at > now);
            if cache.len() >= MAX_DISCOVERY_CACHE {
                cache.clear();
            }
        }
        cache.insert(
            cache_key,
            CachedDiscovery {
                doc: doc.clone(),
                expires_at: Instant::now() + DISCOVERY_TTL,
            },
        );
    }
    Ok(doc)
}

pub(crate) fn validate_discovery_document(
    doc: &DiscoveryDocument,
    expected_issuer: &str,
    allow_dev_loopback: bool,
) -> Result<()> {
    ensure!(
        doc.issuer.trim_end_matches('/') == expected_issuer.trim_end_matches('/'),
        "OIDC discovery issuer mismatch"
    );
    let _ = trusted_url_with_policy(&doc.authorization_endpoint, allow_dev_loopback)?;
    let _ = trusted_url_with_policy(&doc.token_endpoint, allow_dev_loopback)?;
    let _ = trusted_url_with_policy(&doc.jwks_uri, allow_dev_loopback)?;
    Ok(())
}

pub(crate) fn select_token_endpoint_auth_method(
    configured: &str,
    supported: Option<&[String]>,
) -> TokenEndpointAuthMethod {
    match configured.trim() {
        "client_secret_post" => TokenEndpointAuthMethod::ClientSecretPost,
        "client_secret_basic" => TokenEndpointAuthMethod::ClientSecretBasic,
        _ => match supported {
            // Per OpenID Connect Discovery 1.0 §3, client_secret_basic is the
            // default when token_endpoint_auth_methods_supported is omitted.
            None => TokenEndpointAuthMethod::ClientSecretBasic,
            Some(methods) if methods.is_empty() => TokenEndpointAuthMethod::ClientSecretBasic,
            Some(methods) => {
                let has_basic = methods.iter().any(|m| m == "client_secret_basic");
                let has_post = methods.iter().any(|m| m == "client_secret_post");
                if !has_basic && has_post {
                    TokenEndpointAuthMethod::ClientSecretPost
                } else {
                    TokenEndpointAuthMethod::ClientSecretBasic
                }
            }
        },
    }
}

#[allow(clippy::too_many_arguments)]
pub(crate) fn build_authorize_url(
    authorization_endpoint: &str,
    client_id: &str,
    callback: &str,
    scopes: &str,
    state: &str,
    nonce: &str,
    verifier: &str,
    login_hint: Option<&str>,
    allow_dev_loopback: bool,
) -> AuthResult<Url> {
    let mut url =
        trusted_url_with_policy(authorization_endpoint, allow_dev_loopback).map_err(Fault::internal)?;
    {
        let mut query = url.query_pairs_mut();
        query.extend_pairs([
            ("client_id", client_id),
            ("redirect_uri", callback),
            ("response_type", "code"),
            ("scope", scopes),
            ("state", state),
            ("nonce", nonce),
            ("code_challenge", &token_hash(verifier)),
            ("code_challenge_method", "S256"),
        ]);
        if let Some(hint) = login_hint.filter(|h| !h.is_empty()) {
            query.append_pair("login_hint", hint);
        }
    }
    Ok(url)
}

#[allow(clippy::too_many_arguments)]
pub(crate) async fn exchange_code(
    http: &HttpClient,
    token_endpoint: &str,
    client_id: &str,
    client_secret: Option<&str>,
    auth_method: TokenEndpointAuthMethod,
    callback: &str,
    code: &str,
    verifier: &str,
    allow_dev_loopback: bool,
) -> Result<String> {
    let url = trusted_url_with_policy(token_endpoint, allow_dev_loopback)?;
    let mut form = vec![
        ("grant_type", "authorization_code"),
        ("code", code),
        ("redirect_uri", callback),
        ("code_verifier", verifier),
    ];
    let mut req = http.post(url);
    match (client_secret.filter(|s| !s.is_empty()), auth_method) {
        (Some(secret), TokenEndpointAuthMethod::ClientSecretBasic) => {
            // RFC 6749 §2.3.1: URL-encode client_id and client_secret before Basic encoding.
            let escape = |value: &str| {
                url::form_urlencoded::byte_serialize(value.as_bytes()).collect::<String>()
            };
            req = req.basic_auth(escape(client_id), Some(escape(secret)));
        }
        (Some(secret), TokenEndpointAuthMethod::ClientSecretPost) => {
            form.push(("client_id", client_id));
            form.push(("client_secret", secret));
        }
        (None, _) => {
            form.push(("client_id", client_id));
        }
    }
    let mut response = req.form(&form).send().await?.error_for_status()?;
    let json = values::parse(&limited(&mut response, 64 << 10).await?)?;
    json["id_token"]
        .as_str()
        .filter(|token| !token.is_empty())
        .map(str::to_owned)
        .context("OIDC provider did not return an id_token")
}

pub(crate) fn valid_oidc_claims(
    claims: &Value,
    expected_issuer: &str,
    client_id: &str,
    nonce_hash: &str,
) -> bool {
    let iss_matches = claims["iss"]
        .as_str()
        .is_some_and(|iss| iss.trim_end_matches('/') == expected_issuer.trim_end_matches('/'));
    let sub_ok = claims["sub"]
        .as_str()
        .is_some_and(|sub| !sub.trim().is_empty());
    let nonce_ok = claims["nonce"]
        .as_str()
        .is_some_and(|nonce| token_hash(nonce) == nonce_hash);
    iss_matches && valid_audience(claims, client_id) && sub_ok && nonce_ok
}

// --- DB Lookups & Validators ---

async fn lookup_provider_for_start(
    db: &Client,
    provider_id: &str,
    normalized_email: Option<&str>,
    tenant_id: &str,
) -> AuthResult<Option<OidcProvider>> {
    let rows = if !provider_id.is_empty() {
        let id = uuid(provider_id, "provider_id is invalid")?;
        db.query(
            "SELECT p.id::text, p.tenant_id::text, p.issuer, p.discovery_url, p.client_id,
                    p.client_secret_ciphertext, p.client_secret_ref, p.email_domains,
                    p.scopes, p.jit_provisioning, p.token_endpoint_auth_method, p.config_version
             FROM scenery.scenery_auth_oidc_providers AS p
             JOIN scenery.scenery_auth_tenants AS t ON t.id = p.tenant_id
             WHERE p.id = $1::text::uuid AND p.enabled = true AND t.deleted_at IS NULL",
            &[&id],
        )
        .await
        .map_err(Fault::internal)?
    } else if let Some(addr) = normalized_email {
        let domain = email_domain(addr)?;
        db.query(
            "SELECT p.id::text, p.tenant_id::text, p.issuer, p.discovery_url, p.client_id,
                    p.client_secret_ciphertext, p.client_secret_ref, p.email_domains,
                    p.scopes, p.jit_provisioning, p.token_endpoint_auth_method, p.config_version
             FROM scenery.scenery_auth_oidc_providers AS p
             JOIN scenery.scenery_auth_tenants AS t ON t.id = p.tenant_id
             WHERE p.enabled = true AND t.deleted_at IS NULL AND $1 = ANY(p.email_domains)
             LIMIT 2",
            &[&domain],
        )
        .await
        .map_err(Fault::internal)?
    } else if !tenant_id.is_empty() {
        let tenant = uuid(tenant_id, "tenant_id is invalid")?;
        db.query(
            "SELECT p.id::text, p.tenant_id::text, p.issuer, p.discovery_url, p.client_id,
                    p.client_secret_ciphertext, p.client_secret_ref, p.email_domains,
                    p.scopes, p.jit_provisioning, p.token_endpoint_auth_method, p.config_version
             FROM scenery.scenery_auth_oidc_providers AS p
             JOIN scenery.scenery_auth_tenants AS t ON t.id = p.tenant_id
             WHERE p.tenant_id = $1::text::uuid AND p.enabled = true AND t.deleted_at IS NULL
             LIMIT 2",
            &[&tenant],
        )
        .await
        .map_err(Fault::internal)?
    } else {
        return Err(invalid("provider_id, email, or tenant_id is required"));
    };
    if rows.len() != 1 {
        return Ok(None);
    }
    Ok(Some(row_to_provider(&rows[0])))
}

async fn load_enabled_provider_by_id(
    db: &Client,
    provider_id: &str,
    tenant_id: &str,
) -> Result<Option<OidcProvider>> {
    let row = db
        .query_opt(
            "SELECT p.id::text, p.tenant_id::text, p.issuer, p.discovery_url, p.client_id,
                    p.client_secret_ciphertext, p.client_secret_ref, p.email_domains,
                    p.scopes, p.jit_provisioning, p.token_endpoint_auth_method, p.config_version
             FROM scenery.scenery_auth_oidc_providers AS p
             JOIN scenery.scenery_auth_tenants AS t ON t.id = p.tenant_id
             WHERE p.id = $1::text::uuid
               AND p.tenant_id = $2::text::uuid
               AND p.enabled = true
               AND t.deleted_at IS NULL",
            &[&provider_id, &tenant_id],
        )
        .await?;
    Ok(row.as_ref().map(row_to_provider))
}

fn row_to_provider(row: &tokio_postgres::Row) -> OidcProvider {
    OidcProvider {
        id: row.get(0),
        tenant_id: row.get(1),
        issuer: row.get(2),
        discovery_url: row.get(3),
        client_id: row.get(4),
        client_secret_ciphertext: row.get(5),
        client_secret_ref: row.get(6),
        email_domains: row.get(7),
        scopes: row.get(8),
        jit_provisioning: row.get(9),
        token_endpoint_auth_method: row.get(10),
        config_version: row.get(11),
    }
}

fn provider_row_to_json(row: &tokio_postgres::Row) -> Value {
    let email_domains: Vec<String> = row.get(8);
    json!({
        "id": row.get::<_, &str>(0),
        "tenant_id": row.get::<_, &str>(1),
        "name": row.get::<_, &str>(2),
        "issuer": row.get::<_, &str>(3),
        "discovery_url": row.get::<_, &str>(4),
        "client_id": row.get::<_, &str>(5),
        "has_client_secret": row.get::<_, bool>(6) || !row.get::<_, &str>(7).is_empty(),
        "client_secret_ref": row.get::<_, &str>(7),
        "token_endpoint_auth_method": row.get::<_, &str>(14),
        "email_domains": email_domains,
        "scopes": row.get::<_, &str>(9),
        "jit_provisioning": row.get::<_, bool>(10),
        "enabled": row.get::<_, bool>(11),
        "created_at": row.get::<_, &str>(12),
        "updated_at": row.get::<_, &str>(13),
    })
}

async fn require_owner(db: &impl GenericClient, user_id: &str, tenant_id: &str) -> AuthResult<()> {
    let row = db
        .query_opt(
            "SELECT m.role
             FROM scenery.scenery_auth_organization_memberships AS m
             JOIN scenery.scenery_auth_tenants AS t ON t.id = m.tenant_id
             WHERE m.tenant_id = $1::text::uuid
               AND m.user_id = $2::text::uuid
               AND m.disabled_at IS NULL
               AND t.deleted_at IS NULL",
            &[&tenant_id, &user_id],
        )
        .await
        .map_err(Fault::internal)?
        .ok_or_else(|| denied("workspace access is disabled"))?;
    if row.get::<_, &str>(0) != "owner" {
        return Err(denied("workspace owner permission is required"));
    }
    Ok(())
}

fn validate_name(value: &str) -> AuthResult<&str> {
    if value.len() > MAX_NAME_LEN || value.contains(char::is_control) {
        return Err(invalid("name must be at most 120 printable characters"));
    }
    Ok(value)
}

fn check_immutable_issuer(current_issuer: &str, requested_issuer: &str) -> AuthResult<()> {
    if current_issuer.trim_end_matches('/') != requested_issuer.trim_end_matches('/') {
        return Err(invalid(
            "issuer is immutable; create a new OIDC provider instead",
        ));
    }
    Ok(())
}

pub(crate) fn check_immutable_discovery_url(
    current_discovery_url: &str,
    requested_discovery_url: &str,
) -> AuthResult<()> {
    if current_discovery_url.trim() != requested_discovery_url.trim() {
        return Err(invalid(
            "discovery_url is immutable; create a new OIDC provider instead",
        ));
    }
    Ok(())
}

pub(crate) fn validate_discovery_url_for_issuer(
    issuer: &str,
    discovery_url: &str,
    allow_dev_loopback: bool,
) -> AuthResult<String> {
    let validated = validate_optional_url(discovery_url, "discovery_url", allow_dev_loopback)?;
    if validated.is_empty() {
        return Ok(validated);
    }
    let issuer_url =
        Url::parse(issuer).map_err(|_| invalid("issuer must be a valid public https URL"))?;
    let discovery_parsed = Url::parse(&validated)
        .map_err(|_| invalid("discovery_url must be a valid public https URL"))?;
    if !issuer_url.origin().is_tuple() || issuer_url.origin() != discovery_parsed.origin() {
        return Err(invalid(
            "discovery_url must share the same scheme, host, and port origin as issuer",
        ));
    }
    Ok(validated)
}

fn validate_issuer_url(value: &str, allow_dev_loopback: bool) -> AuthResult<String> {
    if value.is_empty() || value.len() > 512 {
        return Err(invalid("issuer URL is required"));
    }
    let parsed = trusted_url_with_policy(value, allow_dev_loopback)
        .map_err(|_| invalid("issuer must be a valid public https URL"))?;
    if parsed.query().is_some() {
        return Err(invalid("issuer URL must not contain a query string"));
    }
    Ok(parsed.as_str().trim_end_matches('/').to_owned())
}

fn validate_optional_url(
    value: &str,
    _field: &str,
    allow_dev_loopback: bool,
) -> AuthResult<String> {
    if value.is_empty() {
        return Ok(String::new());
    }
    if value.len() > 512 {
        return Err(invalid("URL exceeds maximum length"));
    }
    let parsed = trusted_url_with_policy(value, allow_dev_loopback)
        .map_err(|_| invalid("discovery_url must be a valid public https URL"))?;
    Ok(parsed.into())
}

fn validate_token_endpoint_auth_method(value: &str) -> AuthResult<&str> {
    match value {
        "" | "client_secret_basic" | "client_secret_post" => Ok(value),
        _ => Err(invalid(
            "token_endpoint_auth_method must be empty, client_secret_basic, or client_secret_post",
        )),
    }
}

fn validate_client_id(value: &str) -> AuthResult<&str> {
    if value.is_empty() || value.len() > MAX_CLIENT_ID_LEN || value.contains(char::is_control) {
        return Err(invalid("client_id must be 1 to 256 printable characters"));
    }
    Ok(value)
}

fn validate_secret_ref(value: &str) -> AuthResult<&str> {
    if value.is_empty() {
        return Ok("");
    }
    let valid = value.len() <= 64
        && value
            .bytes()
            .enumerate()
            .all(|(i, b)| {
                b.is_ascii_lowercase()
                    || b.is_ascii_digit()
                    || (i > 0 && matches!(b, b'_' | b'-'))
            });
    if !valid {
        return Err(invalid(
            "client_secret_ref must be 1 to 64 lowercase letters, digits, underscores, or hyphens",
        ));
    }
    Ok(value)
}

fn validate_scopes(raw: &str) -> AuthResult<String> {
    if raw.is_empty() {
        return Ok("openid email profile".into());
    }
    if raw.len() > MAX_SCOPES_LEN || raw.contains(char::is_control) {
        return Err(invalid("scopes must be at most 256 printable characters"));
    }
    let mut parts: Vec<&str> = raw.split_whitespace().collect();
    if parts.is_empty() {
        return Ok("openid email profile".into());
    }
    if !parts.contains(&"openid") {
        parts.insert(0, "openid");
    }
    Ok(parts.join(" "))
}

fn parse_email_domains(value: Option<&Value>) -> AuthResult<Vec<String>> {
    let Some(value) = value else {
        return Ok(Vec::new());
    };
    if value.is_null() {
        return Ok(Vec::new());
    }
    let Some(items) = value.as_array() else {
        return Err(invalid("email_domains must be an array of domain strings"));
    };
    if items.len() > MAX_DOMAINS {
        return Err(invalid("too many email domains"));
    }
    let mut out = Vec::with_capacity(items.len());
    for item in items {
        let Some(raw) = item.as_str() else {
            return Err(invalid("each email domain must be a string"));
        };
        let domain = raw.trim().to_ascii_lowercase();
        if !valid_domain(&domain) {
            return Err(invalid("email domain is invalid"));
        }
        if !out.contains(&domain) {
            out.push(domain);
        }
    }
    Ok(out)
}

fn valid_domain(domain: &str) -> bool {
    !domain.is_empty()
        && domain.len() <= 253
        && domain.contains('.')
        && !domain.starts_with('.')
        && !domain.ends_with('.')
        && domain.split('.').all(|label| {
            !label.is_empty()
                && label.len() <= 63
                && !label.starts_with('-')
                && !label.ends_with('-')
                && label
                    .bytes()
                    .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
        })
}

fn email_domain(normalized_email: &str) -> AuthResult<String> {
    let (_, domain) = normalized_email
        .split_once('@')
        .ok_or_else(|| invalid("email is invalid"))?;
    Ok(domain.to_ascii_lowercase())
}

fn duplicate_issuer(error: tokio_postgres::Error) -> Fault {
    if error.code() == Some(&SqlState::UNIQUE_VIOLATION) {
        Fault::new(
            409,
            "already_exists",
            "an OIDC provider with this issuer already exists for this organization",
        )
    } else {
        Fault::internal(error)
    }
}

fn binding_cookie_name(callback: &Url) -> String {
    let suffix = &token_hash(callback.authority())[..16];
    if callback.scheme() == "https" {
        format!("__Host-app_oidc_{suffix}")
    } else {
        format!("app_oidc_{suffix}")
    }
}

fn set_binding_cookie(reply: &mut Reply, callback: &Url, value: &str) {
    let expiry = if value.is_empty() {
        "Max-Age=0; Expires=Thu, 01 Jan 1970 00:00:00 GMT"
    } else {
        "Max-Age=600"
    };
    let (path, secure) = if callback.scheme() == "https" {
        ("/", "; Secure")
    } else {
        (callback.path(), "")
    };
    let cookie = format!(
        "{}={value}; Path={path}; {expiry}; HttpOnly; SameSite=Lax{secure}",
        binding_cookie_name(callback),
    );
    if let Ok(header_value) = hyper::header::HeaderValue::from_str(&cookie) {
        reply.headers_mut().append("set-cookie", header_value);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use base64::engine::general_purpose::URL_SAFE_NO_PAD;
    use bytes::Bytes;
    use http_body_util::{BodyExt, Full};
    use hyper::service::service_fn;
    use hyper::{Request, Response};
    use hyper_util::rt::TokioIo;
    use ring::rand::SystemRandom;
    use ring::signature::{ECDSA_P256_SHA256_FIXED_SIGNING, EcdsaKeyPair, KeyPair};
    use std::sync::Arc;
    use time::OffsetDateTime;
    use tokio::net::TcpListener;

    #[test]
    fn validates_domains_secret_refs_scopes_and_immutable_issuer() {
        assert_eq!(
            parse_email_domains(Some(&json!(["Acme.COM", "sub.acme.com", "acme.com"])))
                .ok()
                .unwrap(),
            vec!["acme.com".to_string(), "sub.acme.com".to_string()]
        );
        assert!(parse_email_domains(Some(&json!(["localhost"]))).is_err());
        assert!(parse_email_domains(Some(&json!([".bad.com"]))).is_err());
        assert!(parse_email_domains(Some(&json!(["-bad.com"]))).is_err());

        assert_eq!(validate_secret_ref("acme_okta-1").ok().unwrap(), "acme_okta-1");
        assert!(validate_secret_ref("DATABASE_URL").is_err());
        assert!(validate_secret_ref("../escape").is_err());

        assert_eq!(validate_scopes("").ok().unwrap(), "openid email profile");
        assert_eq!(
            validate_scopes("email groups").ok().unwrap(),
            "openid email groups"
        );

        assert!(validate_token_endpoint_auth_method("").is_ok());
        assert!(validate_token_endpoint_auth_method("client_secret_basic").is_ok());
        assert!(validate_token_endpoint_auth_method("client_secret_post").is_ok());
        assert!(validate_token_endpoint_auth_method("private_key_jwt").is_err());

        // Issuer is immutable on PATCH.
        assert!(check_immutable_issuer("https://idp.example.com", "https://idp.example.com/").is_ok());
        let err = check_immutable_issuer("https://idp.example.com", "https://evil.example.com")
            .expect_err("changing issuer on PATCH must fail");
        assert_eq!(err.status, 400);

        // Identity binding keys include (provider_id, issuer, sub) without ambiguity.
        let k1 = oidc_identity_subject("prov-1", "https://idp-a.example.com", "user:1");
        let k2 = oidc_identity_subject("prov-1", "https://idp-b.example.com", "user:1");
        let k3 = oidc_identity_subject("prov-2", "https://idp-a.example.com", "user:1");
        assert_ne!(k1, k2);
        assert_ne!(k1, k3);
        assert!(!k1.contains('\0'));

        // Production URL validator blocks HTTP loopback and private/metadata IPs.
        assert!(validate_issuer_url("https://idp.example.com", false).is_ok());
        assert!(validate_issuer_url("http://127.0.0.1:8080", false).is_err());
        assert!(validate_issuer_url("https://169.254.169.254", false).is_err());
        assert!(validate_issuer_url("https://10.0.0.1", false).is_err());
        assert!(validate_optional_url("https://169.254.169.254/meta", "discovery_url", false).is_err());
    }

    #[test]
    fn unauthenticated_oidc_never_auto_links_existing_users_and_honors_invites_without_jit() {
        // Existing user without an existing OIDC identity MUST NEVER be auto-linked,
        // even when they have a pending invite or JIT is enabled.
        assert_eq!(
            decide_unlinked_oidc_onboarding(true, Some("member"), true),
            OidcOnboardingAction::RequireExplicitLink
        );
        assert_eq!(
            decide_unlinked_oidc_onboarding(true, Some("owner"), false),
            OidcOnboardingAction::RequireExplicitLink
        );
        assert_eq!(
            decide_unlinked_oidc_onboarding(true, None, true),
            OidcOnboardingAction::RequireExplicitLink
        );

        // Brand-new invited user onboards with their actual invited role even when JIT is disabled.
        assert_eq!(
            decide_unlinked_oidc_onboarding(false, Some("owner"), false),
            OidcOnboardingAction::ProvisionInvited { role: "owner" }
        );
        assert_eq!(
            decide_unlinked_oidc_onboarding(false, Some("member"), false),
            OidcOnboardingAction::ProvisionInvited { role: "member" }
        );
        // Uninvited new user requires JIT.
        assert_eq!(
            decide_unlinked_oidc_onboarding(false, None, true),
            OidcOnboardingAction::ProvisionJit
        );
        assert_eq!(
            decide_unlinked_oidc_onboarding(false, None, false),
            OidcOnboardingAction::DenyProvisioning
        );
        assert_eq!(parse_invite_role(br#"{"role":"owner"}"#), "owner");
        assert_eq!(parse_invite_role(br#"{"role":"member"}"#), "member");
        assert_eq!(parse_invite_role(br#"{}"#), "member");
    }

    #[test]
    fn client_secret_ref_is_strictly_scoped_to_owning_tenant() {
        let tenant_a = "11111111-1111-1111-1111-111111111111";
        let tenant_b = "22222222-2222-2222-2222-222222222222";
        let cfg = json!({
            "secrets": {
                "auth.oidc.okta_prod": STANDARD.encode("global-secret-must-never-be-read"),
                format!("auth.oidc.{tenant_a}.okta_prod"): STANDARD.encode("secret-for-tenant-a"),
                format!("auth.oidc.{tenant_b}.okta_prod"): STANDARD.encode("secret-for-tenant-b"),
            }
        });
        assert_eq!(
            resolve_tenant_secret_ref(&cfg, tenant_a, "okta_prod").ok().as_deref(),
            Some("secret-for-tenant-a")
        );
        assert_eq!(
            resolve_tenant_secret_ref(&cfg, tenant_b, "okta_prod").ok().as_deref(),
            Some("secret-for-tenant-b")
        );
        // Tenant A cannot resolve a secret that only exists under Tenant B or globally.
        let cfg_b_only = json!({
            "secrets": {
                "auth.oidc.shared_ref": STANDARD.encode("global-leak"),
                format!("auth.oidc.{tenant_b}.shared_ref"): STANDARD.encode("tenant-b-secret"),
            }
        });
        assert!(resolve_tenant_secret_ref(&cfg_b_only, tenant_a, "shared_ref").is_err());
        assert_eq!(
            resolve_tenant_secret_ref(&cfg_b_only, tenant_b, "shared_ref").ok().as_deref(),
            Some("tenant-b-secret")
        );
    }

    #[test]
    fn selects_token_endpoint_auth_method_per_oidc_discovery_spec() {
        // Default per OIDC Discovery §3 is client_secret_basic when omitted or empty.
        assert_eq!(
            select_token_endpoint_auth_method("", None),
            TokenEndpointAuthMethod::ClientSecretBasic
        );
        assert_eq!(
            select_token_endpoint_auth_method("", Some(&[])),
            TokenEndpointAuthMethod::ClientSecretBasic
        );
        // When both are supported, prefer client_secret_basic.
        let both = vec!["client_secret_post".into(), "client_secret_basic".into()];
        assert_eq!(
            select_token_endpoint_auth_method("", Some(&both)),
            TokenEndpointAuthMethod::ClientSecretBasic
        );
        // When metadata omits basic and advertises post, select post.
        let post_only = vec!["client_secret_post".into()];
        assert_eq!(
            select_token_endpoint_auth_method("", Some(&post_only)),
            TokenEndpointAuthMethod::ClientSecretPost
        );
        // Explicit provider override always wins.
        assert_eq!(
            select_token_endpoint_auth_method("client_secret_post", Some(&both)),
            TokenEndpointAuthMethod::ClientSecretPost
        );
        assert_eq!(
            select_token_endpoint_auth_method("client_secret_basic", Some(&post_only)),
            TokenEndpointAuthMethod::ClientSecretBasic
        );
    }

    #[test]
    fn client_secret_encryption_is_tenant_and_provider_bound() {
        let cfg = json!({
            "secrets": {
                "auth.jwt_secret": STANDARD.encode("super-secret-jwt-key-for-testing")
            }
        });
        let ct = crypto::seal_auth_secret(
            &cfg,
            false,
            "tenant-1",
            "oidc_client_secret",
            "prov-1",
            b"oidc-secret-xyz",
        )
        .ok()
        .unwrap();
        let pt = crypto::open_auth_secret(
            &cfg,
            false,
            "tenant-1",
            "oidc_client_secret",
            "prov-1",
            &ct,
        )
        .ok()
        .unwrap();
        assert_eq!(pt, b"oidc-secret-xyz");
        // Cross-tenant or cross-provider AAD fails closed.
        assert!(
            crypto::open_auth_secret(
                &cfg,
                false,
                "tenant-2",
                "oidc_client_secret",
                "prov-1",
                &ct,
            )
            .is_err()
        );
        assert!(
            crypto::open_auth_secret(
                &cfg,
                false,
                "tenant-1",
                "oidc_client_secret",
                "prov-2",
                &ct,
            )
            .is_err()
        );
    }

    #[tokio::test]
    async fn full_oidc_discovery_pkce_exchange_and_es256_jwks_verification() -> Result<()> {
        let rng = SystemRandom::new();
        let pkcs8 = EcdsaKeyPair::generate_pkcs8(&ECDSA_P256_SHA256_FIXED_SIGNING, &rng)
            .map_err(|_| anyhow::anyhow!("keygen"))?;
        let key_pair = EcdsaKeyPair::from_pkcs8(
            &ECDSA_P256_SHA256_FIXED_SIGNING,
            pkcs8.as_ref(),
            &rng,
        )
        .map_err(|_| anyhow::anyhow!("parse keypair"))?;
        let pub_bytes = key_pair.public_key().as_ref();
        assert_eq!(pub_bytes.len(), 65);
        assert_eq!(pub_bytes[0], 0x04);
        let x_b64 = URL_SAFE_NO_PAD.encode(&pub_bytes[1..33]);
        let y_b64 = URL_SAFE_NO_PAD.encode(&pub_bytes[33..65]);

        let listener = TcpListener::bind("127.0.0.1:0").await?;
        let addr = listener.local_addr()?;
        let issuer = format!("http://{addr}");
        let nonce = "oidc-test-nonce";
        let now = OffsetDateTime::now_utc().unix_timestamp();

        let header = URL_SAFE_NO_PAD.encode(br#"{"alg":"ES256","typ":"JWT","kid":"k-es256"}"#);
        let payload = URL_SAFE_NO_PAD.encode(
            serde_json::to_vec(&json!({
                "iss": issuer,
                "sub": "idp-user-42",
                "aud": "client:abc",
                "nonce": nonce,
                "email": "alice@acme.test",
                "email_verified": true,
                "exp": now + 600,
                "iat": now,
            }))?,
        );
        let signing_input = format!("{header}.{payload}");
        let sig = key_pair
            .sign(&rng, signing_input.as_bytes())
            .map_err(|_| anyhow::anyhow!("sign"))?;
        let id_token = format!("{signing_input}.{}", URL_SAFE_NO_PAD.encode(sig.as_ref()));

        let captured_tokens = Arc::new(Mutex::new(Vec::<(Option<String>, String)>::new()));
        let captured_srv = captured_tokens.clone();
        let issuer_srv = issuer.clone();
        let id_token_srv = id_token.clone();
        let server = tokio::spawn(async move {
            while let Ok((stream, _)) = listener.accept().await {
                let issuer_req = issuer_srv.clone();
                let id_token_req = id_token_srv.clone();
                let x = x_b64.clone();
                let y = y_b64.clone();
                let captured_conn = captured_srv.clone();
                let io = TokioIo::new(stream);
                tokio::spawn(async move {
                    let _ = hyper::server::conn::http1::Builder::new()
                        .serve_connection(
                            io,
                            service_fn(move |req: Request<hyper::body::Incoming>| {
                                let issuer_res = issuer_req.clone();
                                let id_token_res = id_token_req.clone();
                                let x_res = x.clone();
                                let y_res = y.clone();
                                let captured_req = captured_conn.clone();
                                async move {
                                    let path = req.uri().path().to_owned();
                                    let auth_header = req
                                        .headers()
                                        .get("authorization")
                                        .and_then(|v| v.to_str().ok())
                                        .map(str::to_owned);
                                    let body_bytes = req
                                        .into_body()
                                        .collect()
                                        .await
                                        .unwrap()
                                        .to_bytes();
                                    let body = match path.as_str() {
                                        "/.well-known/openid-configuration" => json!({
                                            "issuer": issuer_res,
                                            "authorization_endpoint": format!("{issuer_res}/authorize"),
                                            "token_endpoint": format!("{issuer_res}/token"),
                                            "jwks_uri": format!("{issuer_res}/jwks"),
                                        })
                                        .to_string(),
                                        "/token" => {
                                            captured_req.lock().unwrap().push((
                                                auth_header,
                                                String::from_utf8_lossy(&body_bytes).into_owned(),
                                            ));
                                            json!({
                                                "access_token": "at-1",
                                                "token_type": "Bearer",
                                                "id_token": id_token_res,
                                            })
                                            .to_string()
                                        }
                                        "/jwks" => json!({
                                            "keys": [{
                                                "kty": "EC",
                                                "crv": "P-256",
                                                "alg": "ES256",
                                                "use": "sig",
                                                "kid": "k-es256",
                                                "x": x_res,
                                                "y": y_res,
                                            }]
                                        })
                                        .to_string(),
                                        _ => return Ok::<_, hyper::Error>(
                                            Response::builder()
                                                .status(StatusCode::NOT_FOUND)
                                                .body(Full::new(Bytes::new()))
                                                .unwrap(),
                                        ),
                                    };
                                    Ok::<_, hyper::Error>(
                                        Response::builder()
                                            .status(StatusCode::OK)
                                            .header("content-type", "application/json")
                                            .body(Full::new(Bytes::from(body)))
                                            .unwrap(),
                                    )
                                }
                            }),
                        )
                        .await;
                });
            }
        });

        let discovery_url = format!("{issuer}/.well-known/openid-configuration");
        // Production mode MUST block HTTP loopback discovery.
        let prod_http = oidc_http_client(false)?;
        assert!(
            fetch_discovery(&prod_http, &discovery_url, &issuer, false)
                .await
                .is_err()
        );

        let http = oidc_http_client(true)?;
        let doc = fetch_discovery(&http, &discovery_url, &issuer, true).await?;
        assert_eq!(doc.token_endpoint, format!("{issuer}/token"));
        // Mismatched issuer or prod policy on loopback endpoints must fail closed.
        assert!(
            validate_discovery_document(&doc, "https://other-idp.example", true).is_err()
        );
        assert!(validate_discovery_document(&doc, &issuer, false).is_err());

        let auth_url = build_authorize_url(
            &doc.authorization_endpoint,
            "client:abc",
            "http://127.0.0.1/auth/oidc/callback",
            "openid email profile",
            "st-1",
            nonce,
            "pkce-verifier-1",
            Some("alice@acme.test"),
            true,
        )
        .map_err(|_| anyhow::anyhow!("authorize url"))?;
        let pairs: HashMap<_, _> = auth_url.query_pairs().collect();
        assert_eq!(pairs["code_challenge_method"], "S256");
        assert_eq!(pairs["code_challenge"], token_hash("pkce-verifier-1"));
        assert_eq!(pairs["login_hint"], "alice@acme.test");

        // 1. client_secret_basic (RFC 6749 URL-encoded Basic auth header).
        let exchanged_basic = exchange_code(
            &http,
            &doc.token_endpoint,
            "client:abc",
            Some("sec+ret/1"),
            TokenEndpointAuthMethod::ClientSecretBasic,
            "http://127.0.0.1/auth/oidc/callback",
            "code-123",
            "pkce-verifier-1",
            true,
        )
        .await?;
        // 2. client_secret_post (form body).
        let exchanged_post = exchange_code(
            &http,
            &doc.token_endpoint,
            "client:abc",
            Some("sec+ret/1"),
            TokenEndpointAuthMethod::ClientSecretPost,
            "http://127.0.0.1/auth/oidc/callback",
            "code-456",
            "pkce-verifier-1",
            true,
        )
        .await?;
        assert_eq!(exchanged_basic, exchanged_post);

        let verified = verify_id_token_with_policy(&http, &doc.jwks_uri, &exchanged_basic, true).await?;
        assert!(valid_oidc_claims(
            &verified,
            &issuer,
            "client:abc",
            &token_hash(nonce),
        ));
        assert!(!valid_oidc_claims(
            &verified,
            &issuer,
            "wrong-client",
            &token_hash(nonce),
        ));
        assert!(!valid_oidc_claims(
            &verified,
            &issuer,
            "client:abc",
            &token_hash("wrong-nonce"),
        ));
        server.abort();

        let recorded = captured_tokens.lock().unwrap();
        assert_eq!(recorded.len(), 2);
        // Basic auth encodes client%3Aabc:sec%2Bret%2F1 in Authorization header and omits client_secret from body.
        let expected_basic = format!(
            "Basic {}",
            STANDARD.encode("client%3Aabc:sec%2Bret%2F1")
        );
        assert_eq!(recorded[0].0.as_deref(), Some(expected_basic.as_str()));
        assert!(!recorded[0].1.contains("client_secret="));
        assert!(!recorded[0].1.contains("client_id="));
        // Post auth omits Authorization header and sends client_id + client_secret in form body.
        assert_eq!(recorded[1].0, None);
        let post_params: HashMap<String, String> =
            url::form_urlencoded::parse(recorded[1].1.as_bytes())
                .into_owned()
                .collect();
        assert_eq!(post_params["client_id"], "client:abc");
        assert_eq!(post_params["client_secret"], "sec+ret/1");
        Ok(())
    }

    #[test]
    fn discovery_url_is_immutable_on_patch_and_same_origin_as_issuer_on_create() {
        let issuer = "https://idp.example.com/tenant/acme";

        // POST: empty discovery_url is allowed (defaults to {issuer}/.well-known/openid-configuration).
        assert_eq!(
            validate_discovery_url_for_issuer(issuer, "", false)
                .ok()
                .as_deref(),
            Some("")
        );
        // POST: same-origin custom path (including explicit default port :443) is allowed.
        assert!(
            validate_discovery_url_for_issuer(
                issuer,
                "https://idp.example.com/custom/.well-known/openid-configuration",
                false
            )
            .is_ok()
        );
        assert!(
            validate_discovery_url_for_issuer(
                issuer,
                "https://idp.example.com:443/custom/.well-known/openid-configuration",
                false
            )
            .is_ok()
        );

        // POST: cross-origin discovery_url (different host, port, or scheme) MUST be rejected with 400.
        for bad in [
            "https://evil.example.com/.well-known/openid-configuration",
            "https://sub.idp.example.com/.well-known/openid-configuration",
            "https://idp.example.com:8443/.well-known/openid-configuration",
            "http://127.0.0.1:9000/.well-known/openid-configuration",
        ] {
            let err = validate_discovery_url_for_issuer(issuer, bad, false)
                .expect_err("cross-origin discovery_url must be rejected on POST");
            assert_eq!(err.status, 400, "url={bad}");
            assert_eq!(err.code, "invalid_argument", "url={bad}");
        }
        // Even in dev loopback mode, different port or host is cross-origin and rejected.
        let dev_err = validate_discovery_url_for_issuer(
            "http://127.0.0.1:8080",
            "http://127.0.0.1:9090/.well-known/openid-configuration",
            true,
        )
        .expect_err("different port on loopback must be rejected");
        assert_eq!(dev_err.status, 400);
        assert_eq!(dev_err.code, "invalid_argument");

        // PATCH: unchanged discovery_url is allowed; any modification is rejected with 400.
        assert!(check_immutable_discovery_url("", "").is_ok());
        assert!(
            check_immutable_discovery_url(
                "https://idp.example.com/meta",
                "https://idp.example.com/meta"
            )
            .is_ok()
        );
        for (current, requested) in [
            ("", "https://evil.example.com/.well-known/openid-configuration"),
            ("", "https://idp.example.com/custom-meta"),
            ("https://idp.example.com/meta", ""),
            (
                "https://idp.example.com/meta",
                "https://evil.example.com/meta",
            ),
        ] {
            let err = check_immutable_discovery_url(current, requested)
                .expect_err("changing discovery_url on PATCH must fail");
            assert_eq!(err.status, 400);
            assert_eq!(err.code, "invalid_argument");
        }
    }

    #[test]
    fn provider_snapshot_recheck_aborts_when_disabled_or_modified() {
        let tenant_a = "11111111-1111-1111-1111-111111111111";
        let tenant_b = "22222222-2222-2222-2222-222222222222";
        let issuer = "https://idp.example.com";

        // Matching enabled snapshot succeeds.
        assert!(
            check_provider_snapshot_unchanged(true, tenant_a, issuer, 3, tenant_a, issuer, 3)
                .is_ok()
        );

        // Disabled provider or deleted tenant aborts with oidc_provider_disabled.
        let disabled =
            check_provider_snapshot_unchanged(false, tenant_a, issuer, 3, tenant_a, issuer, 3)
                .expect_err("disabled provider must abort");
        assert_eq!(disabled.code, "oidc_provider_disabled");

        // Bumped config_version during in-flight callback aborts with oidc_provider_changed.
        let bumped =
            check_provider_snapshot_unchanged(true, tenant_a, issuer, 4, tenant_a, issuer, 3)
                .expect_err("modified config_version must abort");
        assert_eq!(bumped.code, "oidc_provider_changed");

        // Changed issuer or tenant_id aborts with oidc_provider_changed.
        let issuer_changed = check_provider_snapshot_unchanged(
            true,
            tenant_a,
            "https://other.example.com",
            3,
            tenant_a,
            issuer,
            3,
        )
        .expect_err("changed issuer must abort");
        assert_eq!(issuer_changed.code, "oidc_provider_changed");

        let tenant_changed =
            check_provider_snapshot_unchanged(true, tenant_b, issuer, 3, tenant_a, issuer, 3)
                .expect_err("changed tenant must abort");
        assert_eq!(tenant_changed.code, "oidc_provider_changed");
    }

    #[test]
    fn authenticated_oidc_link_flow_enforces_session_email_and_conflict_rules() {
        let user_a = "11111111-1111-1111-1111-111111111111";
        let user_b = "22222222-2222-2222-2222-222222222222";
        let session_a = "33333333-3333-3333-3333-333333333333";
        let tenant_a = "44444444-4444-4444-4444-444444444444";

        // Start claims: standard interactive session allowed; impersonation/operator/missing session rejected.
        let valid_claims = Claims {
            user: user_a.into(),
            tenant: tenant_a.into(),
            session: session_a.into(),
            ..Claims::default()
        };
        assert!(validate_link_start_claims(&valid_claims).is_ok());

        let impersonated = Claims {
            actor: user_b.into(),
            ..valid_claims.clone()
        };
        assert_eq!(
            validate_link_start_claims(&impersonated).unwrap_err().status,
            403
        );
        let operator = Claims {
            operator_mode: true,
            ..valid_claims.clone()
        };
        assert_eq!(
            validate_link_start_claims(&operator).unwrap_err().status,
            403
        );
        let no_session = Claims {
            session: String::new(),
            ..valid_claims.clone()
        };
        assert_eq!(
            validate_link_start_claims(&no_session).unwrap_err().status,
            403
        );

        // State mode validation prevents mixing login and link states or forging partial link state.
        assert_eq!(parse_oidc_state_mode("oidc_login", "", ""), Ok(None));
        assert!(parse_oidc_state_mode("oidc_login", user_a, session_a).is_err());
        assert_eq!(
            parse_oidc_state_mode("oidc_link", user_a, session_a),
            Ok(Some(OidcLinkTarget {
                user_id: user_a.into(),
                session_id: session_a.into(),
            }))
        );
        assert!(parse_oidc_state_mode("oidc_link", "", session_a).is_err());
        assert!(parse_oidc_state_mode("oidc_link", user_a, "").is_err());
        assert!(parse_oidc_state_mode("oidc_link", "not-a-uuid", session_a).is_err());
        assert!(parse_oidc_state_mode("login", "", "").is_err());

        // Email matching prevents linking an IdP identity belonging to another email.
        assert!(check_link_email_matches("alice@acme.test", "ALICE@acme.test").is_ok());
        let mismatch = check_link_email_matches("alice@acme.test", "bob@acme.test")
            .expect_err("mismatched email must be rejected");
        assert_eq!(mismatch.status, 403);
        assert_eq!(mismatch.code, "oidc_email_mismatch");

        // Identity binding conflict returns 409 when already linked to another user,
        // allows idempotent re-link for the same user, and inserts when unbound.
        assert_eq!(
            decide_oidc_link_binding(None, user_a).ok(),
            Some(OidcLinkBindingAction::InsertNew)
        );
        assert_eq!(
            decide_oidc_link_binding(Some(user_a), user_a).ok(),
            Some(OidcLinkBindingAction::AlreadyLinkedToUser)
        );
        let conflict = decide_oidc_link_binding(Some(user_b), user_a)
            .expect_err("OIDC identity already owned by another user must return 409");
        assert_eq!(conflict.status, 409);
        assert_eq!(conflict.code, "oidc_identity_conflict");
    }
}
