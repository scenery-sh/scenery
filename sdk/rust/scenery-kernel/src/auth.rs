use anyhow::{Context, Result, ensure};
use base64::Engine;
use base64::engine::general_purpose::{STANDARD, URL_SAFE_NO_PAD};
use hmac::{Hmac, KeyInit, Mac};
use hyper::HeaderMap;
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sha2::Sha256;
use time::OffsetDateTime;

use crate::plan::Auth;
use crate::values::base64url;

type Signature = Hmac<Sha256>;

#[derive(Clone, Default, Deserialize, Serialize)]
#[serde(default)]
pub(crate) struct Claims {
    #[serde(rename = "sub")]
    pub user: String,
    #[serde(rename = "tenant_id")]
    pub tenant: String,
    #[serde(rename = "sid")]
    pub session: String,
    #[serde(rename = "actor_sub")]
    pub actor: String,
    pub impersonation_id: String,
    pub(crate) exp: i64,
    pub(crate) nbf: Option<i64>,
    // Authoritative session privilege flags populated live from PostgreSQL
    // (`check_session`), never serialized into or trusted from JWT claims.
    #[serde(skip)]
    pub superadmin: bool,
    #[serde(skip)]
    pub operator_mode: bool,
    #[serde(skip)]
    pub org_role: String,
    #[serde(skip)]
    pub sso_tenant_id: String,
    // Authoritative authentication method and API-key attributes populated by
    // the host authenticator, never serialized into or trusted from JWT claims.
    #[serde(skip)]
    pub auth_method: String,
    #[serde(skip)]
    pub api_key_id: String,
    #[serde(skip)]
    pub api_key_profile: String,
    #[serde(skip)]
    pub scopes: Vec<String>,
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub(crate) struct SessionState {
    pub superadmin: bool,
    pub operator_mode: bool,
    pub org_role: String,
    pub sso_tenant_id: String,
}

pub(crate) struct Authentication {
    secret: Vec<u8>,
    dev_secret: String,
    dev_tenant: Option<String>,
    dev_email: String,
}

pub(crate) enum DevBootstrap<'a> {
    Token(String),
    Email { email: &'a str, tenant: String },
}

/// DEV_USER is the synthetic user a development sign-in without claims names.
const DEV_USER: &str = "dev-user";

impl Authentication {
    pub(crate) fn new(plan: Option<&Auth>, config: &Value, development: bool) -> Result<Self> {
        let mut secret = Vec::new();
        let mut dev_tenant = None;
        let mut dev_email = String::new();
        if let Some(plan) = plan.filter(|plan| plan.enabled) {
            if let Some(encoded) = config["secrets"]["auth.jwt_secret"].as_str() {
                let decoded = STANDARD.decode(encoded)?;
                secret = match std::str::from_utf8(&decoded) {
                    Ok(text) => text.trim().as_bytes().to_vec(),
                    Err(_) => decoded.trim_ascii().to_vec(),
                };
            }
            ensure!(
                development || !secret.is_empty(),
                "authentication requires auth.jwt_secret in the production configuration snapshot"
            );
            if development && plan.dev_bootstrap.enabled {
                dev_email = plan.dev_bootstrap.default_user_email.trim().into();
                let value = plan.dev_bootstrap.default_tenant_id.trim();
                dev_tenant = Some(if value.is_empty() {
                    "00000000-0000-0000-0000-000000000001".into()
                } else {
                    value.into()
                });
            }
        }
        if development && plan.is_some_and(|plan| plan.enabled) && secret.is_empty() {
            secret = crate::process::random_hex::<32>()?.into_bytes();
        }
        Ok(Self {
            secret,
            dev_secret: crate::process::random_hex::<32>()?,
            dev_tenant,
            dev_email,
        })
    }

    pub(crate) fn dev_bootstrap_enabled(&self) -> bool {
        self.dev_tenant.is_some()
    }

    pub(crate) fn bootstrap(&self, input: &Value) -> Result<DevBootstrap<'_>> {
        let default = self
            .dev_tenant
            .as_deref()
            .context("development identity is disabled")?;
        let claim = |name, fallback: &str| -> Result<String> {
            let value = input
                .get(name)
                .map(|value| value.as_str().context("invalid identity claim"))
                .transpose()?
                .unwrap_or_default()
                .trim();
            ensure!(
                value.len() <= 200 && !value.contains(char::is_control),
                "invalid identity claim"
            );
            Ok(if value.is_empty() {
                fallback.into()
            } else {
                value.into()
            })
        };
        let user = claim("user_id", "")?;
        let tenant = claim("tenant_id", default)?;
        if user.is_empty() && !self.dev_email.is_empty() {
            return Ok(DevBootstrap::Email {
                email: &self.dev_email,
                tenant,
            });
        }
        let claims = Claims {
            user: if user.is_empty() {
                DEV_USER.into()
            } else {
                user
            },
            tenant,
            exp: OffsetDateTime::now_utc().unix_timestamp() + 86400,
            ..Claims::default()
        };
        Ok(DevBootstrap::Token(sign(
            &claims,
            self.dev_secret.as_bytes(),
        )?))
    }

    pub(crate) fn issue(&self, mut claims: Claims) -> Result<String> {
        ensure!(
            !self.secret.is_empty(),
            "authentication signing is disabled"
        );
        claims.exp = OffsetDateTime::now_utc().unix_timestamp() + 900;
        sign(&claims, &self.secret)
    }

    /// Signs a short-lived, domain-separated media access token bound strictly
    /// to a standard non-elevated root session. Uses a derived HMAC key and
    /// non-JWT 2-segment format so it can never be accepted as a bearer JWT.
    pub(crate) fn issue_media_token(&self, claims: &Claims, ttl_secs: i64) -> Result<(String, i64)> {
        ensure!(
            !self.secret.is_empty(),
            "authentication signing is disabled"
        );
        ensure!(
            !claims.user.is_empty()
                && !claims.tenant.is_empty()
                && !claims.session.is_empty()
                && claims.actor.is_empty()
                && claims.impersonation_id.is_empty()
                && !claims.operator_mode,
            "media access requires a standard root session"
        );
        let exp = OffsetDateTime::now_utc().unix_timestamp() + ttl_secs;
        let payload = MediaAccessToken {
            user: claims.user.clone(),
            tenant: claims.tenant.clone(),
            session: claims.session.clone(),
            purpose: MEDIA_ACCESS_PURPOSE.into(),
            exp,
        };
        let encoded = base64url(&serde_json::to_vec(&payload)?);
        let key = self.media_signing_key()?;
        let mut mac = Signature::new_from_slice(&key)?;
        mac.update(encoded.as_bytes());
        let sig = base64url(&mac.finalize().into_bytes());
        Ok((format!("{encoded}.{sig}"), exp))
    }

    /// Verifies the `app_media_access` HttpOnly cookie using the domain-separated
    /// signing key. Callers must still verify the referenced root session and
    /// active membership live in DB via `check_root_media_session`.
    pub(crate) fn verify_media_cookie(&self, headers: &HeaderMap) -> Result<Claims> {
        let token = cookie(headers, MEDIA_ACCESS_COOKIE)
            .map(str::trim)
            .filter(|value| !value.is_empty())
            .context("media access cookie required")?;
        ensure!(
            !self.secret.is_empty() && token.len() <= 8 << 10,
            "invalid media access cookie"
        );
        let (encoded, signature) = token.split_once('.').context("invalid media access cookie")?;
        ensure!(!signature.contains('.'), "invalid media access cookie");
        let key = self.media_signing_key()?;
        let mut mac = Signature::new_from_slice(&key)?;
        mac.update(encoded.as_bytes());
        mac.verify_slice(&URL_SAFE_NO_PAD.decode(signature)?)?;
        let payload: MediaAccessToken =
            serde_json::from_slice(&URL_SAFE_NO_PAD.decode(encoded)?)?;
        let now = OffsetDateTime::now_utc().unix_timestamp();
        ensure!(
            payload.purpose == MEDIA_ACCESS_PURPOSE
                && payload.exp > now
                && !payload.user.trim().is_empty()
                && !payload.tenant.trim().is_empty()
                && !payload.session.trim().is_empty(),
            "invalid media access cookie"
        );
        Ok(Claims {
            user: payload.user.trim().into(),
            tenant: payload.tenant.trim().into(),
            session: payload.session.trim().into(),
            actor: String::new(),
            impersonation_id: String::new(),
            exp: payload.exp,
            nbf: None,
            superadmin: false,
            operator_mode: false,
            org_role: String::new(),
            sso_tenant_id: String::new(),
            auth_method: "media_cookie".into(),
            api_key_id: String::new(),
            api_key_profile: String::new(),
            scopes: Vec::new(),
        })
    }

    fn media_signing_key(&self) -> Result<[u8; 32]> {
        let mut mac = Signature::new_from_slice(&self.secret)?;
        mac.update(b"scenery:media-access:v1");
        Ok(mac.finalize().into_bytes().into())
    }

    pub(crate) fn credentials(&self, headers: &HeaderMap, private: bool) -> Result<Claims> {
        self.credentials_with_cookie(headers, private, true)
    }

    /// Reads credentials strictly from the Authorization header (never cookies),
    /// preventing ambient cookie CSRF on privileged operator and impersonation routes.
    pub(crate) fn bearer_credentials(&self, headers: &HeaderMap, private: bool) -> Result<Claims> {
        self.credentials_with_cookie(headers, private, false)
    }

    fn credentials_with_cookie(
        &self,
        headers: &HeaderMap,
        private: bool,
        allow_cookie: bool,
    ) -> Result<Claims> {
        let token = headers
            .get("authorization")
            .and_then(|value| value.to_str().ok())
            .and_then(|value| {
                value
                    .strip_prefix("Bearer ")
                    .or_else(|| value.strip_prefix("Token "))
            })
            .map(str::trim)
            .or_else(|| allow_cookie.then(|| cookie(headers, "app_access").map(str::trim))?)
            .context("authentication required")?;
        // Explicit development identities stay private; the default one also
        // signs in a developing app's browser.
        if let Some(tenant) = &self.dev_tenant
            && let Ok(claims) = verify(token, self.dev_secret.as_bytes())
            && (private || claims.user == DEV_USER && &claims.tenant == tenant)
        {
            return Ok(claims);
        }
        verify(token, &self.secret)
    }
}

impl Claims {
    pub(crate) fn data(&self) -> Value {
        json!({
            "UserID": self.user, "TenantID": self.tenant, "SessionID": self.session,
            "ActorUserID": self.actor, "ImpersonationID": self.impersonation_id,
            "Superadmin": self.superadmin, "OperatorMode": self.operator_mode,
            "OrgRole": self.org_role,
            "AuthMethod": self.auth_method,
            "APIKeyID": self.api_key_id,
            "APIKeyProfile": self.api_key_profile,
            "Scopes": self.scopes,
        })
    }

    /// Validates that the referenced session is a live standard root session
    /// (never operator mode or impersonation) and that the user, organization
    /// membership, and tenant are all currently active, returning the live
    /// organization role when valid.
    pub(crate) async fn check_root_media_session(
        &self,
        client: &tokio_postgres::Client,
    ) -> Result<Option<String>> {
        if !self.actor.is_empty() || !self.impersonation_id.is_empty() || self.operator_mode {
            return Ok(None);
        }
        let row = client
            .query_opt(
                "SELECT m.role
                 FROM scenery.scenery_auth_refresh_sessions AS s
                 JOIN scenery.scenery_auth_users AS u ON s.user_id = u.id
                 JOIN scenery.scenery_auth_organization_memberships AS m
                   ON m.user_id = s.user_id AND m.tenant_id = s.active_tenant_id
                 JOIN scenery.scenery_auth_tenants AS t ON t.id = s.active_tenant_id
                 WHERE s.id = CAST(NULLIF($1::text, '') AS uuid)
                   AND s.user_id::text = $2
                   AND s.active_tenant_id::text = $3
                   AND s.actor_user_id IS NULL
                   AND s.impersonation_id IS NULL
                   AND s.operator_mode_until IS NULL
                   AND s.source_session_id IS NULL
                   AND s.revoked_at IS NULL
                   AND s.expires_at > now()
                   AND (s.sso_tenant_id IS NULL OR s.active_tenant_id = s.sso_tenant_id)
                   AND u.disabled_at IS NULL
                   AND m.disabled_at IS NULL
                   AND t.deleted_at IS NULL",
                &[&self.session, &self.user, &self.tenant],
            )
            .await?;
        Ok(row.map(|row| row.get(0)))
    }

    /// Validates that the session, subject, active tenant membership, and any
    /// parent source sessions are live, and returns live privilege flags from DB.
    pub(crate) async fn check_session(
        &self,
        client: &tokio_postgres::Client,
    ) -> Result<Option<SessionState>> {
        self.check_session_with_membership(client, true).await
    }

    /// Validates that the session, subject, and any parent source sessions
    /// (normal browser session -> operator session -> impersonation session)
    /// are live, and returns live privilege flags from DB. When
    /// `require_active_membership` is true, an active non-disabled organization
    /// membership in `active_tenant_id` (on a non-deleted tenant) is also
    /// required so disabling a member revokes access immediately.
    pub(crate) async fn check_session_with_membership(
        &self,
        client: &tokio_postgres::Client,
        require_active_membership: bool,
    ) -> Result<Option<SessionState>> {
        let row = client
            .query_opt(
                "SELECT
                    CASE
                        WHEN s.sso_tenant_id IS NOT NULL THEN false
                        WHEN s.actor_user_id IS NULL THEN (u.is_superadmin AND u.email_verified_at IS NOT NULL)
                        ELSE (COALESCE(a.is_superadmin, false) AND a.email_verified_at IS NOT NULL)
                    END AS superadmin,
                    CASE
                        WHEN s.sso_tenant_id IS NOT NULL THEN false
                        WHEN s.actor_user_id IS NULL THEN
                            (u.is_superadmin AND u.email_verified_at IS NOT NULL
                             AND s.operator_mode_until IS NOT NULL AND s.operator_mode_until > now()
                             AND s.source_session_id IS NOT NULL
                             AND src.id IS NOT NULL AND src.user_id = s.user_id
                             AND src.actor_user_id IS NULL AND src.operator_mode_until IS NULL
                             AND src.revoked_at IS NULL AND src.expires_at > now())
                        ELSE
                            (COALESCE(a.is_superadmin, false) AND a.email_verified_at IS NOT NULL
                             AND s.operator_mode_until IS NOT NULL AND s.operator_mode_until > now()
                             AND src.id IS NOT NULL AND src.user_id = s.actor_user_id
                             AND src.actor_user_id IS NULL
                             AND src.revoked_at IS NULL AND src.expires_at > now()
                             AND src.operator_mode_until IS NOT NULL AND src.operator_mode_until > now()
                             AND root.id IS NOT NULL AND root.user_id = s.actor_user_id
                             AND root.actor_user_id IS NULL AND root.operator_mode_until IS NULL
                             AND root.revoked_at IS NULL AND root.expires_at > now())
                    END AS operator_mode,
                    COALESCE(CASE WHEN t.id IS NOT NULL THEN m.role ELSE '' END, '') AS org_role,
                    COALESCE(s.sso_tenant_id::text, '') AS sso_tenant_id
                FROM scenery.scenery_auth_refresh_sessions AS s
                JOIN scenery.scenery_auth_users AS u ON s.user_id = u.id
                LEFT JOIN scenery.scenery_auth_users AS a ON s.actor_user_id = a.id
                LEFT JOIN scenery.scenery_auth_organization_memberships AS m
                    ON m.user_id = s.user_id AND m.tenant_id = s.active_tenant_id AND m.disabled_at IS NULL
                LEFT JOIN scenery.scenery_auth_tenants AS t
                    ON t.id = m.tenant_id AND t.deleted_at IS NULL
                LEFT JOIN scenery.scenery_auth_refresh_sessions AS src
                    ON s.source_session_id = src.id
                LEFT JOIN scenery.scenery_auth_refresh_sessions AS root
                    ON src.source_session_id = root.id
                WHERE s.id = CAST(NULLIF($1::text, '') AS uuid)
                  AND s.user_id::text = $2 AND s.active_tenant_id::text = $3
                  AND COALESCE(s.actor_user_id::text, '') = $4
                  AND COALESCE(s.impersonation_id::text, '') = $5
                  AND s.revoked_at IS NULL AND s.expires_at > now() AND u.disabled_at IS NULL
                  AND (s.sso_tenant_id IS NULL OR s.active_tenant_id = s.sso_tenant_id)
                  AND (
                    NOT $6::boolean
                    OR (m.user_id IS NOT NULL AND t.id IS NOT NULL)
                  )
                  AND (
                    (s.actor_user_id IS NULL AND s.operator_mode_until IS NULL)
                    OR (
                        s.actor_user_id IS NULL
                        AND s.operator_mode_until IS NOT NULL
                        AND s.source_session_id IS NOT NULL
                        AND src.id IS NOT NULL
                        AND src.user_id = s.user_id
                        AND src.actor_user_id IS NULL
                        AND src.operator_mode_until IS NULL
                        AND src.revoked_at IS NULL
                        AND src.expires_at > now()
                    )
                    OR (
                        s.actor_user_id IS NOT NULL
                        AND a.id IS NOT NULL
                        AND a.disabled_at IS NULL
                        AND a.is_superadmin
                        AND a.email_verified_at IS NOT NULL
                        AND NOT u.is_superadmin
                        AND m.user_id IS NOT NULL
                        AND t.id IS NOT NULL
                        AND s.source_session_id IS NOT NULL
                        AND src.id IS NOT NULL
                        AND src.user_id = s.actor_user_id
                        AND src.actor_user_id IS NULL
                        AND src.revoked_at IS NULL
                        AND src.expires_at > now()
                        AND src.operator_mode_until IS NOT NULL
                        AND src.operator_mode_until > now()
                        AND src.source_session_id IS NOT NULL
                        AND root.id IS NOT NULL
                        AND root.user_id = s.actor_user_id
                        AND root.actor_user_id IS NULL
                        AND root.operator_mode_until IS NULL
                        AND root.revoked_at IS NULL
                        AND root.expires_at > now()
                        AND s.operator_mode_until IS NOT NULL
                        AND s.operator_mode_until > now()
                    )
                  )",
                &[
                    &self.session,
                    &self.user,
                    &self.tenant,
                    &self.actor,
                    &self.impersonation_id,
                    &require_active_membership,
                ],
            )
            .await?;
        Ok(row.map(|row| SessionState {
            superadmin: row.get(0),
            operator_mode: row.get(1),
            org_role: row.get(2),
            sso_tenant_id: row.get(3),
        }))
    }
}

fn sign(claims: &Claims, key: &[u8]) -> Result<String> {
    let header = base64url(br#"{"alg":"HS256","typ":"JWT"}"#);
    let mut payload = serde_json::to_value(claims)?;
    payload["iat"] = json!(OffsetDateTime::now_utc().unix_timestamp());
    let payload = base64url(&serde_json::to_vec(&payload)?);
    let content = format!("{header}.{payload}");
    let mut mac = Signature::new_from_slice(key)?;
    mac.update(content.as_bytes());
    Ok(format!(
        "{content}.{}",
        base64url(&mac.finalize().into_bytes())
    ))
}

fn verify(token: &str, key: &[u8]) -> Result<Claims> {
    ensure!(
        !key.is_empty() && token.len() <= 16 << 10,
        "invalid access token"
    );
    let (message, signature) = token.rsplit_once('.').context("invalid access token")?;
    let mut mac = Signature::new_from_slice(key)?;
    mac.update(message.as_bytes());
    mac.verify_slice(&URL_SAFE_NO_PAD.decode(signature)?)?;
    let (header, payload) = message.split_once('.').context("invalid access token")?;
    let header = crate::values::parse(&URL_SAFE_NO_PAD.decode(header)?)?;
    ensure!(
        header["alg"] == "HS256",
        "unsupported access token algorithm"
    );
    let payload = crate::values::parse(&URL_SAFE_NO_PAD.decode(payload)?)?;
    let mut claims: Claims = serde_json::from_value(payload)?;
    claims.user = claims.user.trim().into();
    claims.tenant = claims.tenant.trim().into();
    claims.session = claims.session.trim().into();
    claims.actor = claims.actor.trim().into();
    claims.impersonation_id = claims.impersonation_id.trim().into();
    claims.auth_method = "session".into();
    let now = OffsetDateTime::now_utc().unix_timestamp();
    ensure!(
        claims.exp > now
            && claims.nbf.is_none_or(|nbf| nbf <= now)
            && !claims.user.is_empty()
            && !claims.tenant.is_empty(),
        "invalid access token"
    );
    Ok(claims)
}

pub(crate) const MEDIA_ACCESS_COOKIE: &str = "app_media_access";
const MEDIA_ACCESS_PURPOSE: &str = "media_access";

#[derive(Deserialize, Serialize)]
struct MediaAccessToken {
    #[serde(rename = "sub")]
    user: String,
    #[serde(rename = "tenant_id")]
    tenant: String,
    #[serde(rename = "sid")]
    session: String,
    purpose: String,
    exp: i64,
}

/// Extracts an API key credential from `X-API-Key` or from `Authorization`
/// (`Bearer <key>` / `ApiKey <key>`) when the value starts with any configured
/// key prefix and is not a dotted JWT.
pub(crate) fn extract_api_key<'a>(headers: &'a HeaderMap, configured_prefix: &str) -> Option<&'a str> {
    let prefix = if configured_prefix.trim().is_empty() {
        "ak_"
    } else {
        configured_prefix.trim()
    };
    extract_api_key_with_prefixes(headers, &[prefix])
}

/// Extracts an API key credential matching any configured profile prefix.
pub(crate) fn extract_api_key_with_prefixes<'a>(
    headers: &'a HeaderMap,
    prefixes: &[&str],
) -> Option<&'a str> {
    if let Some(raw) = headers
        .get("x-api-key")
        .and_then(|value| value.to_str().ok())
        .map(str::trim)
        .filter(|value| !value.is_empty())
    {
        return valid_api_key_syntax(raw).then_some(raw);
    }
    let auth = headers
        .get("authorization")
        .and_then(|value| value.to_str().ok())?;
    let token = auth
        .strip_prefix("Bearer ")
        .or_else(|| auth.strip_prefix("ApiKey "))
        .map(str::trim)?;
    let matches_prefix = if prefixes.is_empty() {
        token.starts_with("ak_")
    } else {
        prefixes.iter().any(|prefix| {
            let p = prefix.trim();
            !p.is_empty() && token.starts_with(p)
        })
    };
    if matches_prefix && !token.contains('.') && valid_api_key_syntax(token) {
        Some(token)
    } else {
        None
    }
}

fn valid_api_key_syntax(raw: &str) -> bool {
    !raw.is_empty()
        && raw.len() <= 256
        && raw
            .bytes()
            .all(|byte| byte.is_ascii_graphic() && !byte.is_ascii_whitespace())
}

pub(crate) fn cookie<'a>(headers: &'a HeaderMap, name: &str) -> Option<&'a str> {
    headers
        .get_all("cookie")
        .iter()
        .filter_map(|value| value.to_str().ok())
        .flat_map(|value| value.split(';'))
        .filter_map(|pair| pair.trim().split_once('='))
        .find(|(key, _)| *key == name)
        .map(|(_, value)| {
            value
                .strip_prefix('"')
                .and_then(|value| value.strip_suffix('"'))
                .unwrap_or(value)
        })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn explicit_development_identities_are_only_consumed_privately() {
        let auth = Authentication {
            secret: b"prod key".to_vec(),
            dev_secret: "dev key".into(),
            dev_tenant: Some("example".into()),
            dev_email: "developer@example.test".into(),
        };
        let DevBootstrap::Token(token) = auth.bootstrap(&json!({"user_id": "owner"})).unwrap()
        else {
            panic!("explicit user should get a synthetic token");
        };
        let mut headers = HeaderMap::new();
        headers.insert("authorization", format!("Bearer {token}").parse().unwrap());
        let claims = auth.credentials(&headers, true).unwrap();
        assert_eq!(
            (claims.user.as_str(), claims.tenant.as_str()),
            ("owner", "example")
        );
        assert!(auth.credentials(&headers, false).is_err());

        // Without a configured email the default identity is synthetic.
        let auth = Authentication {
            dev_email: String::new(),
            ..auth
        };
        let DevBootstrap::Token(token) = auth.bootstrap(&json!({})).unwrap() else {
            panic!("the default identity should get a synthetic token");
        };
        let mut headers = HeaderMap::new();
        headers.insert("authorization", format!("Bearer {token}").parse().unwrap());
        let claims = auth.credentials(&headers, false).unwrap();
        assert_eq!(
            (claims.user.as_str(), claims.tenant.as_str()),
            (DEV_USER, "example")
        );
    }

    #[test]
    fn production_rejects_whitespace_jwt_secret_and_trims_valid_secret() {
        let plan = Auth {
            bootstrap_sql: String::new(),
            enabled: true,
            error_redirect_path: String::new(),
            google_o_auth: crate::plan::GoogleOAuth { enabled: false },
            oidc: crate::plan::Oidc { enabled: false },
            email_password: crate::plan::EmailPassword { enabled: false },
            api_keys: crate::plan::ApiKeys::default(),
            delivery: crate::plan::AuthDelivery::default(),
            dev_bootstrap: crate::plan::Bootstrap {
                enabled: false,
                default_user_email: String::new(),
                default_tenant_id: String::new(),
            },
            connections: vec![],
        };
        let whitespace = json!({"secrets": {"auth.jwt_secret": STANDARD.encode("  \t\n  ")}});
        assert!(Authentication::new(Some(&plan), &whitespace, false).is_err());
        assert!(Authentication::new(Some(&plan), &whitespace, true).is_ok());

        let trailing = json!({"secrets": {"auth.jwt_secret": STANDARD.encode("prod-secret\n")}});
        let trimmed = json!({"secrets": {"auth.jwt_secret": STANDARD.encode("prod-secret")}});
        let issuer = Authentication::new(Some(&plan), &trailing, false).unwrap();
        let verifier = Authentication::new(Some(&plan), &trimmed, false).unwrap();
        let token = issuer
            .issue(Claims {
                user: "user-1".into(),
                tenant: "tenant-1".into(),
                ..Claims::default()
            })
            .unwrap();
        let mut headers = HeaderMap::new();
        headers.insert("authorization", format!("Bearer {token}").parse().unwrap());
        let claims = verifier.credentials(&headers, false).unwrap();
        assert_eq!(claims.user, "user-1");
    }

    #[test]
    fn jwt_never_serializes_or_trusts_operator_flags_and_bearer_rejects_cookie() {
        let secret = b"prod-secret";
        let token = sign(
            &Claims {
                user: "user-1".into(),
                tenant: "tenant-1".into(),
                exp: OffsetDateTime::now_utc().unix_timestamp() + 900,
                superadmin: true,
                operator_mode: true,
                ..Claims::default()
            },
            secret,
        )
        .unwrap();
        let payload_b64 = token.split('.').nth(1).unwrap();
        let payload: Value =
            serde_json::from_slice(&URL_SAFE_NO_PAD.decode(payload_b64).unwrap()).unwrap();
        assert!(payload.get("superadmin").is_none());
        assert!(payload.get("operator_mode").is_none());

        // Even a crafted JWT containing superadmin/operator_mode fields must decode both false.
        let header = base64url(br#"{"alg":"HS256","typ":"JWT"}"#);
        let forged_payload = base64url(
            &serde_json::to_vec(&json!({
                "sub": "user-1",
                "tenant_id": "tenant-1",
                "exp": OffsetDateTime::now_utc().unix_timestamp() + 900,
                "superadmin": true,
                "operator_mode": true,
            }))
            .unwrap(),
        );
        let content = format!("{header}.{forged_payload}");
        let mut mac = Signature::new_from_slice(secret).unwrap();
        mac.update(content.as_bytes());
        let forged = format!("{content}.{}", base64url(&mac.finalize().into_bytes()));
        let verified = verify(&forged, secret).unwrap();
        assert!(!verified.superadmin);
        assert!(!verified.operator_mode);

        let auth = Authentication {
            secret: secret.to_vec(),
            dev_secret: "dev".into(),
            dev_tenant: None,
            dev_email: String::new(),
        };
        let mut cookie_headers = HeaderMap::new();
        cookie_headers.insert("cookie", format!("app_access={token}").parse().unwrap());
        assert!(auth.credentials(&cookie_headers, false).is_ok());
        assert!(auth.bearer_credentials(&cookie_headers, false).is_err());
    }

    #[test]
    fn media_access_cookie_is_domain_separated_from_jwt() {
        let auth = Authentication {
            secret: b"prod-secret".to_vec(),
            dev_secret: "dev".into(),
            dev_tenant: None,
            dev_email: String::new(),
        };
        let session_claims = Claims {
            user: "user-1".into(),
            tenant: "tenant-1".into(),
            session: "session-1".into(),
            superadmin: true,
            operator_mode: false,
            auth_method: "session".into(),
            ..Claims::default()
        };
        // Elevated operator or impersonation sessions cannot mint media cookies.
        assert!(
            auth.issue_media_token(
                &Claims {
                    operator_mode: true,
                    ..session_claims.clone()
                },
                3600
            )
            .is_err()
        );
        assert!(
            auth.issue_media_token(
                &Claims {
                    actor: "admin-1".into(),
                    ..session_claims.clone()
                },
                3600
            )
            .is_err()
        );
        let (media_token, _) = auth.issue_media_token(&session_claims, 3600).unwrap();
        // Media token must never be accepted as a bearer access JWT.
        let mut bearer_headers = HeaderMap::new();
        bearer_headers.insert(
            "authorization",
            format!("Bearer {media_token}").parse().unwrap(),
        );
        assert!(auth.credentials(&bearer_headers, false).is_err());

        // Access JWT must never be accepted as a media cookie.
        let jwt = auth.issue(session_claims.clone()).unwrap();
        let mut forged_media_headers = HeaderMap::new();
        forged_media_headers.insert(
            "cookie",
            format!("{MEDIA_ACCESS_COOKIE}={jwt}").parse().unwrap(),
        );
        assert!(auth.verify_media_cookie(&forged_media_headers).is_err());

        // Valid media cookie verifies with auth_method = media_cookie and zero operator privileges.
        let mut media_headers = HeaderMap::new();
        media_headers.insert(
            "cookie",
            format!("{MEDIA_ACCESS_COOKIE}={media_token}").parse().unwrap(),
        );
        let verified = auth.verify_media_cookie(&media_headers).unwrap();
        assert_eq!(verified.user, "user-1");
        assert_eq!(verified.tenant, "tenant-1");
        assert_eq!(verified.session, "session-1");
        assert_eq!(verified.auth_method, "media_cookie");
        assert!(!verified.superadmin);
        assert!(!verified.operator_mode);
    }

    #[test]
    fn extract_api_key_reads_x_api_key_and_prefixed_bearer_only() {
        let mut h = HeaderMap::new();
        h.insert("x-api-key", "ak_deadbeef".parse().unwrap());
        assert_eq!(extract_api_key(&h, "ak_"), Some("ak_deadbeef"));

        let mut h = HeaderMap::new();
        h.insert("authorization", "Bearer ak_deadbeef".parse().unwrap());
        assert_eq!(extract_api_key(&h, "ak_"), Some("ak_deadbeef"));

        // Standard 3-segment JWT must never be misread as an API key even if prefix matches.
        let mut h = HeaderMap::new();
        h.insert("authorization", "Bearer ak_head.payload.sig".parse().unwrap());
        assert_eq!(extract_api_key(&h, "ak_"), None);

        // Wrong prefix in Authorization header is ignored so session auth handles it.
        let mut h = HeaderMap::new();
        h.insert("authorization", "Bearer other_deadbeef".parse().unwrap());
        assert_eq!(extract_api_key(&h, "ak_"), None);
    }
}
