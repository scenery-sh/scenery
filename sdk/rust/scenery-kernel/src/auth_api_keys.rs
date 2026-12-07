use std::collections::BTreeMap;
use std::time::Duration;

use hyper::StatusCode;
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use tokio_postgres::{Client, GenericClient};

use crate::auth::Claims;
use crate::browser_auth::{
    AuthResult, Browser, audit, denied, enforce_sso_tenant_scope, invalid, ok, text, uuid,
};
use crate::host::{Fault, Host, Reply, json_reply};

const MAX_KEY_NAME_LEN: usize = 120;
const MAX_SCOPES: usize = 32;
const MAX_SCOPE_LEN: usize = 64;
const MAX_EXPIRY_DAYS: i64 = 3650;
const API_KEY_AUTH_WAIT: Duration = Duration::from_millis(500);

/// Lists non-sensitive metadata for all API keys belonging to the caller's
/// active organization.
pub(crate) async fn list(
    browser: &Browser<'_>,
    db: &Client,
    claims: &Claims,
) -> AuthResult<Reply> {
    enforce_sso_tenant_scope(claims, &claims.tenant)?;
    require_active_member(db, &claims.user, &claims.tenant).await?;
    let rows = db
        .query(
            "SELECT id::text, name, profile, key_prefix, scopes, created_by_user_id::text,
                    to_char(last_used_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"'),
                    to_char(expires_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"'),
                    to_char(revoked_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"'),
                    to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"')
             FROM scenery.scenery_auth_api_keys
             WHERE tenant_id = $1::text::uuid
             ORDER BY created_at DESC, id DESC",
            &[&claims.tenant],
        )
        .await
        .map_err(Fault::internal)?;
    let keys: Vec<Value> = rows.iter().map(row_to_json).collect();
    let _ = browser;
    Ok(ok(&json!({ "api_keys": keys })))
}

/// Creates a tenant-scoped API key bound to the authenticated caller and
/// returns the raw secret value once. Requested scopes, prefix, quota, and
/// rate limits are governed by the selected API key profile (defaulting to
/// `"default"` for flat `auth.api_keys` configuration).
pub(crate) async fn create(
    browser: &Browser<'_>,
    db: &mut Client,
    claims: &Claims,
    input: &Value,
) -> AuthResult<Reply> {
    if !claims.actor.is_empty() {
        return Err(denied("impersonation sessions cannot create API keys"));
    }
    enforce_sso_tenant_scope(claims, &claims.tenant)?;
    let name = text(input, "name");
    if name.is_empty() || name.len() > MAX_KEY_NAME_LEN || name.contains(char::is_control) {
        return Err(invalid("name must be 1 to 120 printable characters"));
    }
    let requested_profile = text(input, "profile");
    let profile = browser
        .host
        .api_key_profile(requested_profile)
        .ok_or_else(|| {
            if requested_profile.is_empty() {
                invalid("profile is required")
            } else {
                invalid("unknown API key profile")
            }
        })?;
    let scopes = parse_scopes(input.get("scopes"))?;
    let expires_in_days = parse_expires_in_days(input.get("expires_in_days"))?;

    let prefix = profile.key_prefix;
    let allowed_scopes = Some(profile.allowed_scopes);
    let secret = crate::process::random_hex::<32>().map_err(Fault::internal)?;
    let raw_key = format!("{prefix}{secret}");
    let display_prefix: String = raw_key.chars().take(12).collect();
    let key_hash = sha256_hex(&raw_key);

    let tx = db.transaction().await.map_err(Fault::internal)?;
    let role = require_active_member(&tx, &claims.user, &claims.tenant).await?;
    authorize_requested_scopes(&scopes, &role, allowed_scopes)?;
    let max_active = profile.max_active_per_tenant;
    if max_active > 0 {
        // Lock the tenant row for update so concurrent key creations cannot
        // exceed max_active_per_tenant under READ COMMITTED isolation.
        tx.execute(
            "SELECT 1 FROM scenery.scenery_auth_tenants WHERE id = $1::text::uuid FOR UPDATE",
            &[&claims.tenant],
        )
        .await
        .map_err(Fault::internal)?;
        let active_count: i64 = tx
            .query_one(
                "SELECT count(*)
                 FROM scenery.scenery_auth_api_keys
                 WHERE tenant_id = $1::text::uuid
                   AND profile = $2
                   AND revoked_at IS NULL
                   AND (expires_at IS NULL OR expires_at > now())",
                &[&claims.tenant, &profile.name],
            )
            .await
            .map_err(Fault::internal)?
            .get(0);
        if active_count >= i64::from(max_active) {
            return Err(Fault::new(
                409,
                "resource_exhausted",
                "organization has reached the active API key limit",
            ));
        }
    }
    let sso_tenant_id = (!claims.sso_tenant_id.is_empty()).then_some(claims.sso_tenant_id.as_str());
    let row = tx
        .query_one(
            "INSERT INTO scenery.scenery_auth_api_keys
                (tenant_id, created_by_user_id, profile, sso_tenant_id, name, key_prefix, key_hash, scopes, expires_at)
             VALUES (
                $1::text::uuid,
                $2::text::uuid,
                $3,
                $4::text::uuid,
                $5,
                $6,
                $7,
                $8,
                CASE WHEN $9::bigint IS NULL THEN NULL
                     ELSE now() + make_interval(days => $9::bigint::int)
                END
             )
             RETURNING id::text, name, profile, key_prefix, scopes, created_by_user_id::text,
                       to_char(last_used_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"'),
                       to_char(expires_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"'),
                       to_char(revoked_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"'),
                       to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"')",
            &[
                &claims.tenant,
                &claims.user,
                &profile.name,
                &sso_tenant_id,
                &name,
                &display_prefix,
                &key_hash,
                &scopes,
                &expires_in_days,
            ],
        )
        .await
        .map_err(Fault::internal)?;
    let key_id: &str = row.get(0);
    audit(
        &tx,
        browser,
        "api_key_created",
        claims,
        &json!({ "api_key_id": key_id, "profile": profile.name, "scopes": scopes }),
    )
    .await?;
    tx.commit().await.map_err(Fault::internal)?;
    Ok(json_reply(
        StatusCode::CREATED,
        &json!({
            "api_key": row_to_json(&row),
            "key": raw_key,
        }),
    ))
}

/// Revokes an API key in the caller's active organization. Allowed for the
/// key's creator or any active organization owner (or profile `revoke_roles`).
pub(crate) async fn revoke(
    browser: &Browser<'_>,
    db: &mut Client,
    claims: &Claims,
    key_id: &str,
) -> AuthResult<Reply> {
    if !claims.actor.is_empty() {
        return Err(denied("impersonation sessions cannot revoke API keys"));
    }
    enforce_sso_tenant_scope(claims, &claims.tenant)?;
    let key_id = uuid(key_id, "api key id is invalid")?;
    let tx = db.transaction().await.map_err(Fault::internal)?;
    let role = require_active_member(&tx, &claims.user, &claims.tenant).await?;
    let existing = tx
        .query_opt(
            "SELECT created_by_user_id::text, profile
             FROM scenery.scenery_auth_api_keys
             WHERE id = $1::text::uuid AND tenant_id = $2::text::uuid
             FOR UPDATE",
            &[&key_id, &claims.tenant],
        )
        .await
        .map_err(Fault::internal)?
        .ok_or_else(|| Fault::new(404, "not_found", "API key not found"))?;
    let creator: String = existing.get(0);
    let profile_name: String = existing.get(1);
    let revoke_roles = browser
        .host
        .api_key_profile(&profile_name)
        .map(|profile| profile.revoke_roles)
        .unwrap_or_else(|| browser.host.api_key_revoke_roles());
    if !can_revoke_key(&claims.user, &creator, &role, revoke_roles) {
        return Err(denied(
            "insufficient permissions to revoke this API key",
        ));
    }
    tx.execute(
        "UPDATE scenery.scenery_auth_api_keys
         SET revoked_at = COALESCE(revoked_at, now())
         WHERE id = $1::text::uuid AND tenant_id = $2::text::uuid",
        &[&key_id, &claims.tenant],
    )
    .await
    .map_err(Fault::internal)?;
    audit(
        &tx,
        browser,
        "api_key_revoked",
        claims,
        &json!({ "api_key_id": key_id, "profile": profile_name }),
    )
    .await?;
    tx.commit().await.map_err(Fault::internal)?;
    browser.host.live_hub.revoke_api_key(key_id);
    Ok(ok(&json!({ "ok": true })))
}

/// Authenticates an API key against PostgreSQL on every request, verifying
/// key revocation, expiry, profile validity, live creator account status, live
/// organization membership, live tenant status, live role-to-scope entitlement,
/// and optional per-profile per-key rate limits.
/// Uses bounded concurrency and the bounded host database session pool so
/// unauthenticated key floods cannot exhaust database backends.
pub(crate) async fn authenticate_api_key(host: &Host, raw_key: &str) -> Result<Claims, Fault> {
    let invalid = || Fault::new(401, "unauthenticated", "invalid or missing authentication");
    let unavailable = || Fault::new(503, "unavailable", "service is unavailable");
    let _permit = tokio::time::timeout(
        API_KEY_AUTH_WAIT,
        host.api_key_auth_permits.acquire(),
    )
    .await
    .map_err(|_| unavailable())?
    .map_err(|_| unavailable())?;
    let key_hash = sha256_hex(raw_key);
    host.ensure_auth_schema().await.map_err(Fault::internal)?;
    let conn = host.sessions.acquire().await.map_err(|_| unavailable())?;
    let Some(row) = conn
        .query_opt(
            "SELECT k.id::text,
                    k.tenant_id::text,
                    k.created_by_user_id::text,
                    k.profile,
                    k.scopes,
                    m.role,
                    (k.last_used_at IS NULL OR k.last_used_at < now() - interval '1 minute'),
                    COALESCE(k.sso_tenant_id::text, '')
             FROM scenery.scenery_auth_api_keys AS k
             JOIN scenery.scenery_auth_users AS u ON u.id = k.created_by_user_id
             JOIN scenery.scenery_auth_organization_memberships AS m
               ON m.user_id = k.created_by_user_id AND m.tenant_id = k.tenant_id
             JOIN scenery.scenery_auth_tenants AS t ON t.id = k.tenant_id
             WHERE k.key_hash = $1
               AND k.revoked_at IS NULL
               AND (k.expires_at IS NULL OR k.expires_at > now())
               AND u.disabled_at IS NULL
               AND m.disabled_at IS NULL
               AND t.deleted_at IS NULL",
            &[&key_hash],
        )
        .await
        .map_err(Fault::internal)?
    else {
        return Err(invalid());
    };
    let key_id: String = row.get(0);
    let tenant_id: String = row.get(1);
    let user_id: String = row.get(2);
    let profile_name: String = row.get(3);
    let stored_scopes: Vec<String> = row.get(4);
    let member_role: String = row.get(5);
    let touch_last_used: bool = row.get(6);
    let sso_tenant_id: String = row.get(7);
    let Some(profile) = host.api_key_profile(&profile_name) else {
        return Err(invalid());
    };
    if !raw_key.starts_with(profile.key_prefix) {
        return Err(invalid());
    }
    let effective_scopes = filter_effective_scopes(
        stored_scopes,
        &member_role,
        Some(profile.allowed_scopes),
    );
    let claims = Claims {
        user: user_id,
        tenant: tenant_id,
        session: String::new(),
        actor: String::new(),
        impersonation_id: String::new(),
        exp: 0,
        nbf: None,
        superadmin: false,
        operator_mode: false,
        org_role: member_role,
        sso_tenant_id,
        auth_method: "api_key".into(),
        api_key_id: key_id.clone(),
        api_key_profile: profile.name.to_owned(),
        scopes: effective_scopes,
    };
    if let Some(limit) = profile.rate_limit {
        enforce_profile_rate_limit(host, profile.name, limit, &claims)?;
    }
    if touch_last_used {
        let _ = conn
            .execute(
                "UPDATE scenery.scenery_auth_api_keys
                 SET last_used_at = now()
                 WHERE id = $1::text::uuid
                   AND (last_used_at IS NULL OR last_used_at < now() - interval '1 minute')",
                &[&key_id],
            )
            .await;
    }
    Ok(claims)
}

pub(crate) fn profile_rate_limit_table_key(
    profile_name: &str,
    limit: &crate::plan::RateLimit,
    tenant_id: &str,
) -> String {
    let default_bucket = format!("api_key_profile:{profile_name}");
    let configured = limit.bucket.trim();
    if configured.is_empty() || configured == default_bucket {
        format!("api_key_profile:{profile_name}:{tenant_id}")
    } else {
        format!("bucket:{configured}:{tenant_id}")
    }
}

pub(crate) fn enforce_profile_rate_limit(
    host: &Host,
    profile_name: &str,
    limit: &crate::plan::RateLimit,
    claims: &Claims,
) -> Result<(), Fault> {
    let mut effective = limit.clone();
    if effective.key.trim().is_empty() {
        effective.key = "api_key".into();
    }
    let bucket_key = profile_rate_limit_table_key(profile_name, &effective, &claims.tenant);
    match host.rate_limiter.check_at(
        &bucket_key,
        &effective,
        Some(claims),
        None,
        std::time::Instant::now(),
    ) {
        crate::rate_limit::LimitOutcome::Allowed => Ok(()),
        crate::rate_limit::LimitOutcome::Limited(retry_after) => {
            Err(Fault::rate_limited(retry_after))
        }
        crate::rate_limit::LimitOutcome::ClientIpUnavailable => Err(Fault::internal(
            "API key rate limit subject could not be resolved",
        )),
        crate::rate_limit::LimitOutcome::Unavailable => Err(Fault::service_unavailable(1)),
    }
}

fn scope_permitted_for_role(
    scope: &str,
    role: &str,
    allowed_scopes: Option<&BTreeMap<String, Vec<String>>>,
) -> bool {
    let Some(policy) = allowed_scopes else {
        return false;
    };
    policy
        .get(scope)
        .is_some_and(|roles| roles.iter().any(|permitted| permitted == role))
}

fn authorize_requested_scopes(
    scopes: &[String],
    role: &str,
    allowed_scopes: Option<&BTreeMap<String, Vec<String>>>,
) -> AuthResult<()> {
    for scope in scopes {
        if !scope_permitted_for_role(scope, role, allowed_scopes) {
            return Err(denied("requested API key scope is not permitted for your organization role"));
        }
    }
    Ok(())
}

fn filter_effective_scopes(
    stored: Vec<String>,
    role: &str,
    allowed_scopes: Option<&BTreeMap<String, Vec<String>>>,
) -> Vec<String> {
    stored
        .into_iter()
        .filter(|scope| scope_permitted_for_role(scope, role, allowed_scopes))
        .collect()
}

async fn require_active_member(
    db: &impl GenericClient,
    user: &str,
    tenant: &str,
) -> AuthResult<String> {
    let record = db
        .query_opt(
            "SELECT m.role
             FROM scenery.scenery_auth_organization_memberships AS m
             JOIN scenery.scenery_auth_tenants AS t ON t.id = m.tenant_id
             WHERE m.tenant_id = $1::text::uuid
               AND m.user_id = $2::text::uuid
               AND m.disabled_at IS NULL
               AND t.deleted_at IS NULL",
            &[&tenant, &user],
        )
        .await
        .map_err(Fault::internal)?
        .ok_or_else(|| denied("workspace access is disabled"))?;
    Ok(record.get(0))
}

fn parse_scopes(value: Option<&Value>) -> AuthResult<Vec<String>> {
    let Some(value) = value else {
        return Ok(Vec::new());
    };
    if value.is_null() {
        return Ok(Vec::new());
    }
    let Some(items) = value.as_array() else {
        return Err(invalid("scopes must be an array of strings"));
    };
    if items.len() > MAX_SCOPES {
        return Err(invalid("too many scopes"));
    }
    let mut out = Vec::with_capacity(items.len());
    for item in items {
        let Some(raw) = item.as_str() else {
            return Err(invalid("each scope must be a string"));
        };
        let scope = raw.trim();
        if scope.is_empty()
            || scope.len() > MAX_SCOPE_LEN
            || !scope
                .bytes()
                .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || matches!(b, b':' | b'.' | b'_' | b'-'))
        {
            return Err(invalid("scope contains invalid characters"));
        }
        if !out.iter().any(|existing| existing == scope) {
            out.push(scope.to_owned());
        }
    }
    Ok(out)
}

fn parse_expires_in_days(value: Option<&Value>) -> AuthResult<Option<i64>> {
    let Some(value) = value else {
        return Ok(None);
    };
    if value.is_null() {
        return Ok(None);
    }
    let Some(days) = value.as_i64() else {
        return Err(invalid("expires_in_days must be an integer"));
    };
    if !(1..=MAX_EXPIRY_DAYS).contains(&days) {
        return Err(invalid("expires_in_days must be between 1 and 3650"));
    }
    Ok(Some(days))
}

fn can_revoke_key(caller_user: &str, creator_user: &str, role: &str, revoke_roles: &[String]) -> bool {
    if revoke_roles.is_empty() {
        return creator_user == caller_user || role == "owner";
    }
    revoke_roles.iter().any(|allowed| match allowed.as_str() {
        "creator" => creator_user == caller_user,
        other => other == role,
    })
}

fn sha256_hex(raw: &str) -> String {
    let digest = Sha256::digest(raw.as_bytes());
    let mut out = String::with_capacity(digest.len() * 2);
    for byte in digest {
        use std::fmt::Write as _;
        let _ = write!(&mut out, "{byte:02x}");
    }
    out
}

fn row_to_json(row: &tokio_postgres::Row) -> Value {
    let scopes: Vec<String> = row.get(4);
    let last_used_at: Option<String> = row.get(6);
    let expires_at: Option<String> = row.get(7);
    let revoked_at: Option<String> = row.get(8);
    let created_at: String = row.get(9);
    json!({
        "id": row.get::<_, &str>(0),
        "name": row.get::<_, &str>(1),
        "profile": row.get::<_, &str>(2),
        "key_prefix": row.get::<_, &str>(3),
        "scopes": scopes,
        "created_by_user_id": row.get::<_, &str>(5),
        "last_used_at": last_used_at,
        "expires_at": expires_at,
        "revoked_at": revoked_at,
        "created_at": created_at,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_valid_and_rejects_invalid_scopes_and_expiry() {
        assert_eq!(parse_scopes(None).ok().unwrap(), Vec::<String>::new());
        assert_eq!(
            parse_scopes(Some(&json!(["maps:read", "maps:read", "projects:write"])))
                .ok()
                .unwrap(),
            vec!["maps:read".to_string(), "projects:write".to_string()]
        );
        assert!(parse_scopes(Some(&json!("maps:read"))).is_err());
        assert!(parse_scopes(Some(&json!(["UPPER"]))).is_err());
        assert!(parse_scopes(Some(&json!([""]))).is_err());
        assert!(parse_scopes(Some(&json!(["bad scope"]))).is_err());

        assert_eq!(parse_expires_in_days(None).ok().unwrap(), None);
        assert_eq!(parse_expires_in_days(Some(&json!(null))).ok().unwrap(), None);
        assert_eq!(
            parse_expires_in_days(Some(&json!(30))).ok().unwrap(),
            Some(30)
        );
        assert!(parse_expires_in_days(Some(&json!(0))).is_err());
        assert!(parse_expires_in_days(Some(&json!(-1))).is_err());
        assert!(parse_expires_in_days(Some(&json!(3651))).is_err());
        assert!(parse_expires_in_days(Some(&json!("30"))).is_err());
    }

    #[test]
    fn enforces_server_scope_policy_at_mint_and_runtime() {
        let mut policy = BTreeMap::new();
        policy.insert(
            "maps:read".to_string(),
            vec!["member".to_string(), "owner".to_string()],
        );
        policy.insert("billing:write".to_string(), vec!["owner".to_string()]);

        // Member can request maps:read, cannot escalate to billing:write or undeclared scope.
        assert!(authorize_requested_scopes(&["maps:read".into()], "member", Some(&policy)).is_ok());
        assert!(
            authorize_requested_scopes(&["billing:write".into()], "member", Some(&policy)).is_err()
        );
        assert!(
            authorize_requested_scopes(&["undeclared".into()], "owner", Some(&policy)).is_err()
        );
        // Empty policy rejects any non-empty scope.
        assert!(authorize_requested_scopes(&["maps:read".into()], "owner", None).is_err());
        assert!(authorize_requested_scopes(&[], "member", None).is_ok());

        // Demoting an owner to member strips owner-only scopes at runtime.
        assert_eq!(
            filter_effective_scopes(
                vec!["maps:read".into(), "billing:write".into()],
                "member",
                Some(&policy),
            ),
            vec!["maps:read".to_string()]
        );
    }

    #[test]
    fn revoke_roles_policy_defaults_to_creator_or_owner_and_supports_owner_only() {
        // Default (empty) allows creator or owner, denies unrelated member.
        assert!(can_revoke_key("u1", "u1", "member", &[]));
        assert!(can_revoke_key("u2", "u1", "owner", &[]));
        assert!(!can_revoke_key("u2", "u1", "member", &[]));

        // Owner-only denies even the creator when they are only a member.
        let owner_only = vec!["owner".to_string()];
        assert!(!can_revoke_key("u1", "u1", "member", &owner_only));
        assert!(can_revoke_key("u2", "u1", "owner", &owner_only));
        assert!(can_revoke_key("u1", "u1", "owner", &owner_only));
    }

    #[test]
    fn named_profiles_preserve_flat_compat_and_enforce_isolated_per_key_rate_limits() {
        use crate::plan::{ApiKeyProfile, ApiKeys, RateLimit};
        use crate::rate_limit::{LimitOutcome, RateLimiter};
        use hyper::HeaderMap;

        // 1. Flat config maps to "default" profile transparently.
        let mut flat_scopes = BTreeMap::new();
        flat_scopes.insert("maps:read".into(), vec!["member".into(), "owner".into()]);
        let flat = ApiKeys {
            enabled: true,
            key_prefix: "flat_".into(),
            allowed_scopes: flat_scopes,
            max_active_per_tenant: 5,
            revoke_roles: vec!["owner".into()],
            rate_limit: None,
            profiles: BTreeMap::new(),
        };
        let resolved_empty = flat.resolve_profile("").expect("empty maps to default");
        assert_eq!(resolved_empty.name, "default");
        assert_eq!(resolved_empty.key_prefix, "flat_");
        assert_eq!(resolved_empty.max_active_per_tenant, 5);
        assert!(flat.resolve_profile("default").is_some());
        assert!(flat.resolve_profile("unknown").is_none());
        assert_eq!(flat.all_key_prefixes(), vec!["flat_"]);

        // 2. Named profiles expose distinct prefixes, quotas, scopes, and rate limits.
        let mut pub_scopes = BTreeMap::new();
        pub_scopes.insert("maps:read".into(), vec!["member".into(), "owner".into()]);
        let mut svc_scopes = BTreeMap::new();
        svc_scopes.insert("maps:write".into(), vec!["owner".into()]);
        let mut profiles = BTreeMap::new();
        profiles.insert(
            "public".into(),
            ApiKeyProfile {
                key_prefix: "pk_".into(),
                allowed_scopes: pub_scopes,
                max_active_per_tenant: 20,
                revoke_roles: vec![],
                rate_limit: Some(RateLimit {
                    bucket: "api_key_profile:public".into(),
                    per_minute: 60,
                    limit: 60,
                    window_seconds: 60,
                    burst: 2,
                    key: "api_key".into(),
                }),
            },
        );
        profiles.insert(
            "service".into(),
            ApiKeyProfile {
                key_prefix: "sk_".into(),
                allowed_scopes: svc_scopes,
                max_active_per_tenant: 3,
                revoke_roles: vec!["owner".into()],
                rate_limit: None,
            },
        );
        let multi = ApiKeys {
            enabled: true,
            profiles,
            ..ApiKeys::default()
        };
        assert!(multi.resolve_profile("").is_none());
        let pub_prof = multi.resolve_profile("public").unwrap();
        let svc_prof = multi.resolve_profile("service").unwrap();
        assert_eq!(pub_prof.key_prefix, "pk_");
        assert_eq!(svc_prof.key_prefix, "sk_");
        assert_eq!(svc_prof.max_active_per_tenant, 3);
        assert_eq!(multi.all_key_prefixes(), vec!["pk_", "sk_"]);

        // Multi-prefix Bearer extraction matches configured profile prefixes only.
        let prefixes = multi.all_key_prefixes();
        let mut h_pk = HeaderMap::new();
        h_pk.insert("authorization", "Bearer pk_abc123".parse().unwrap());
        assert_eq!(
            crate::auth::extract_api_key_with_prefixes(&h_pk, &prefixes),
            Some("pk_abc123")
        );
        let mut h_sk = HeaderMap::new();
        h_sk.insert("authorization", "Bearer sk_xyz789".parse().unwrap());
        assert_eq!(
            crate::auth::extract_api_key_with_prefixes(&h_sk, &prefixes),
            Some("sk_xyz789")
        );
        let mut h_other = HeaderMap::new();
        h_other.insert("authorization", "Bearer ak_unlisted".parse().unwrap());
        assert_eq!(
            crate::auth::extract_api_key_with_prefixes(&h_other, &prefixes),
            None
        );

        // Per-key rate limit isolates key A from key B within the same profile.
        let limiter = RateLimiter::new(16);
        let rl = pub_prof.rate_limit.unwrap();
        let key_a = Claims {
            user: "u1".into(),
            tenant: "t1".into(),
            auth_method: "api_key".into(),
            api_key_id: "key-a".into(),
            api_key_profile: "public".into(),
            ..Claims::default()
        };
        let key_b = Claims {
            api_key_id: "key-b".into(),
            ..key_a.clone()
        };
        let t0 = std::time::Instant::now();
        let table_t1 = profile_rate_limit_table_key("public", rl, &key_a.tenant);
        assert_eq!(table_t1, "api_key_profile:public:t1");
        assert_eq!(
            limiter.check_at(&table_t1, rl, Some(&key_a), None, t0),
            LimitOutcome::Allowed
        );
        assert_eq!(
            limiter.check_at(&table_t1, rl, Some(&key_a), None, t0),
            LimitOutcome::Allowed
        );
        assert!(matches!(
            limiter.check_at(&table_t1, rl, Some(&key_a), None, t0),
            LimitOutcome::Limited(_)
        ));
        assert_eq!(
            limiter.check_at(&table_t1, rl, Some(&key_b), None, t0),
            LimitOutcome::Allowed
        );

        // Tenant table isolation: Tenant A saturating all slots in its table
        // can NEVER starve or evict Tenant B's keys on the same profile.
        let small_limiter = RateLimiter::new(2);
        let t1_k1 = Claims {
            tenant: "tenant-a".into(),
            api_key_id: "a-1".into(),
            ..key_a.clone()
        };
        let t1_k2 = Claims {
            api_key_id: "a-2".into(),
            ..t1_k1.clone()
        };
        let t1_k3 = Claims {
            api_key_id: "a-3".into(),
            ..t1_k1.clone()
        };
        let t2_k1 = Claims {
            tenant: "tenant-b".into(),
            api_key_id: "b-1".into(),
            ..key_a.clone()
        };
        let table_a = profile_rate_limit_table_key("public", rl, &t1_k1.tenant);
        let table_b = profile_rate_limit_table_key("public", rl, &t2_k1.tenant);
        assert_ne!(table_a, table_b);
        assert_eq!(
            small_limiter.check_at(&table_a, rl, Some(&t1_k1), None, t0),
            LimitOutcome::Allowed
        );
        assert_eq!(
            small_limiter.check_at(&table_a, rl, Some(&t1_k2), None, t0),
            LimitOutcome::Allowed
        );
        // Tenant A's 3rd key hits Tenant A's 2-slot cap.
        assert!(matches!(
            small_limiter.check_at(&table_a, rl, Some(&t1_k3), None, t0),
            LimitOutcome::Limited(_)
        ));
        // Tenant B is completely isolated and unaffected.
        assert_eq!(
            small_limiter.check_at(&table_b, rl, Some(&t2_k1), None, t0),
            LimitOutcome::Allowed
        );

        // Rust plan verification rejects mixing flat policy fields with profiles.default.
        let mut conflicting_profiles = BTreeMap::new();
        conflicting_profiles.insert(
            "default".into(),
            ApiKeyProfile {
                key_prefix: "dk_".into(),
                ..ApiKeyProfile::default()
            },
        );
        for conflicting in [
            ApiKeys {
                enabled: true,
                key_prefix: "ak_".into(),
                profiles: conflicting_profiles.clone(),
                ..ApiKeys::default()
            },
            ApiKeys {
                enabled: true,
                max_active_per_tenant: 5,
                profiles: conflicting_profiles.clone(),
                ..ApiKeys::default()
            },
            ApiKeys {
                enabled: true,
                revoke_roles: vec!["owner".into()],
                profiles: conflicting_profiles.clone(),
                ..ApiKeys::default()
            },
            ApiKeys {
                enabled: true,
                allowed_scopes: BTreeMap::from([("maps:read".into(), vec!["member".into()])]),
                profiles: conflicting_profiles,
                ..ApiKeys::default()
            },
        ] {
            assert!(conflicting.verify().is_err());
            assert!(conflicting.resolve_profile("default").is_none());
            assert!(conflicting.resolve_profile("").is_none());
        }
    }
}
