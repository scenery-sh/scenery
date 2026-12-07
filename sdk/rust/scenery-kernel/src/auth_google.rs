use std::time::Duration;

use anyhow::{Context, Result};
use hyper::StatusCode;
use reqwest::Client;
use serde_json::{Value, json};
use time::OffsetDateTime;
use url::Url;

use crate::auth::Claims;
use crate::auth_sessions::{active_tenant, display_name, sign_in, user};
use crate::browser_auth::{
    AuthResult, Browser, Route, audit, config_url, denied, email, external_origin_with_api,
    has_forwarded_origin, invalid, issue_once, ok, precondition, prefix_with_api, random,
    safe_redirect, text, token_hash, unauthorized,
};
use crate::connections::{limited, valid_audience, verify_id_token};
use crate::host::{Fault, Reply, empty, header};
use crate::values;

const AUTH: &str = "https://accounts.google.com/o/oauth2/v2/auth";
const TOKEN: &str = "https://oauth2.googleapis.com/token";
const JWKS: &str = "https://www.googleapis.com/oauth2/v3/certs";

pub(crate) async fn serve(
    browser: &Browser<'_>,
    route: Route<'_>,
    query: Option<&str>,
) -> AuthResult<Reply> {
    let query = values::query_pairs(query);
    let get = |key: &str| {
        query
            .get(key)
            .and_then(|items| items.first())
            .map_or("", |value| value.trim())
    };
    let client = browser.string("auth.google_client_id");
    let secret = browser.secret("auth.google_client_secret");
    let api = config_url("SCENERY_API_BASE_URL").map_err(Fault::internal)?;
    let app = config_url("SCENERY_PUBLIC_APP_URL").map_err(Fault::internal)?;
    let (api_url, app_url, callback) = resolved_urls(
        browser.host.development,
        browser.headers,
        &browser.authority,
        browser.mount,
        api.as_ref(),
        app.as_ref(),
        browser.trusts_forwarded_headers(),
    );
    let error_path = browser.host.auth_error_redirect_path();
    let fallback = || redirect(&format!("{app_url}{error_path}?error=google_internal"));

    if matches!(route, Route::GoogleStart) {
        if client.is_empty() || secret.is_empty() || api_url.is_empty() {
            return Err(Fault::new(
                503,
                "unavailable",
                "Google OAuth is unavailable",
            ));
        }
        let callback_url = Url::parse(&callback).map_err(Fault::internal)?;
        let state = random::<32>()?;
        let verifier = random::<48>()?;
        let nonce = random::<24>()?;
        let binding = random::<32>()?;
        let db = browser.connect().await?;
        db.execute(
            "DELETE FROM scenery.scenery_auth_oauth_states WHERE expires_at<now()",
            &[],
        )
        .await
        .map_err(Fault::internal)?;
        db.execute(
            "INSERT INTO scenery.scenery_auth_oauth_states (id,state_hash,pkce_verifier,nonce_hash,browser_hash,redirect_path,expires_at)
             VALUES(gen_random_uuid(),$1,$2,$3,$4,$5,now()+interval '10 minutes')",
            &[
                &token_hash(&state),
                &verifier,
                &token_hash(&nonce),
                &token_hash(&binding),
                &safe_redirect(get("redirect_path")),
            ],
        )
        .await
        .map_err(Fault::internal)?;
        let mut reply =
            redirect(authorize(client, &callback, &state, &nonce, &verifier)?.as_str())?;
        set_binding_cookie(&mut reply, &callback_url, &binding);
        return Ok(reply);
    }
    let error = |code: &str| redirect(&format!("{app_url}{error_path}?error={code}"));
    if !get("error").is_empty() {
        return error("google_oauth");
    }
    let (state, code) = (get("state"), get("code"));
    if state.is_empty() || code.is_empty() {
        return error("oauth_state");
    }
    if client.is_empty() || secret.is_empty() || api_url.is_empty() {
        return fallback();
    }
    let Ok(callback_url) = Url::parse(&callback) else {
        return fallback();
    };
    let binding = browser.cookie(&binding_cookie_name(&callback_url));
    if binding.is_empty() {
        return error("oauth_state");
    }
    let Ok(mut db) = browser.connect().await else {
        return fallback();
    };
    let state = match db
        .query_opt(
            "UPDATE scenery.scenery_auth_oauth_states SET consumed_at=now()
        WHERE state_hash=$1 AND browser_hash=$2 AND browser_hash<>'' AND purpose IN ('login', 'operator_elevation')
          AND consumed_at IS NULL AND expires_at>now()
        RETURNING pkce_verifier,nonce_hash,redirect_path,purpose,COALESCE(user_id::text,''),COALESCE(session_id::text,''),reason,FLOOR(EXTRACT(EPOCH FROM created_at))::bigint,client_challenge",
            &[&token_hash(state), &token_hash(binding)],
        )
        .await
    {
        Ok(Some(row)) => row,
        Ok(None) => return error("oauth_state"),
        Err(_) => return fallback(),
    };
    let purpose: String = state.get(3);
    let redirect_path = safe_redirect(state.get(2)).to_owned();
    let is_elevation = purpose == "operator_elevation";
    let error = |code: &str| {
        if is_elevation {
            redirect(&append_query_param(
                &format!("{app_url}{redirect_path}"),
                "operator_error",
                code,
            ))
        } else {
            redirect(&format!("{app_url}{error_path}?error={code}"))
        }
    };
    let clear_error = |code: &str| {
        let mut reply = error(code)?;
        set_binding_cookie(&mut reply, &callback_url, "");
        Ok(reply)
    };
    let clear_fallback = || {
        let mut reply = if is_elevation {
            error("operator_internal")?
        } else {
            fallback()?
        };
        set_binding_cookie(&mut reply, &callback_url, "");
        Ok(reply)
    };
    let http = Client::builder()
        .timeout(Duration::from_secs(15))
        .redirect(reqwest::redirect::Policy::none())
        .build()
        .map_err(Fault::internal)?;
    let token = match exchange(&http, TOKEN, client, &secret, &callback, code, state.get(0)).await {
        Ok(token) => token,
        Err(_) => return clear_error("google_token"),
    };
    let claims = match verify_id_token(&http, JWKS, &token).await {
        Ok(claims) if valid_claims(&claims, client, state.get(1)) => claims,
        _ => return clear_error("google_id_token"),
    };
    if claims["email_verified"] != true {
        return clear_error("google_email_unverified");
    }
    if is_elevation {
        let now = OffsetDateTime::now_utc().unix_timestamp();
        let challenge_created_at: i64 = state.get(7);
        if !valid_step_up_issued_at(&claims, challenge_created_at, now) {
            return clear_error("operator_reauth_required");
        }
        let expected_user: String = state.get(4);
        let expected_session: String = state.get(5);
        let reason: String = state.get(6);
        let client_challenge: String = state.get(8);
        let exchange_code = match finish_operator_elevation(
            browser,
            &mut db,
            &claims,
            &expected_user,
            &expected_session,
            &reason,
            &client_challenge,
        )
        .await
        {
            Ok(code) => code,
            Err(fault) if fault.status == 403 || fault.status == 401 => {
                return clear_error("operator_denied");
            }
            Err(_) => return clear_fallback(),
        };
        // Deliver the single-use exchange code in the URL fragment so it never
        // leaves the browser (not sent to servers or Referer), and never touch
        // the shared app_refresh cookie: only the initiating tab holds the
        // matching PKCE code_verifier in sessionStorage.
        let base_redirect = redirect_path.split('#').next().unwrap_or("/");
        let mut response = redirect(&format!(
            "{app_url}{base_redirect}#operator_exchange={exchange_code}"
        ))?;
        set_binding_cookie(&mut response, &callback_url, "");
        return Ok(response);
    }
    let auth = match finish(browser, &mut db, &claims).await {
        Ok(auth) => auth,
        Err(fault) if fault.code == "failed_precondition" => {
            return clear_error("google_link_precondition");
        }
        Err(_) => return clear_fallback(),
    };
    let mut response = redirect(&format!("{app_url}{redirect_path}"))?;
    set_binding_cookie(&mut response, &callback_url, "");
    for cookie in auth.headers().get_all("set-cookie") {
        response.headers_mut().append("set-cookie", cookie.clone());
    }
    Ok(response)
}

pub(crate) async fn start_operator_step_up(
    browser: &Browser<'_>,
    db: &tokio_postgres::Client,
    claims: &Claims,
    reason: &str,
    redirect_path: &str,
    client_challenge: &str,
) -> AuthResult<Reply> {
    if !valid_client_challenge(client_challenge) {
        return Err(invalid("valid PKCE client_challenge is required for operator step-up"));
    }
    let client = browser.string("auth.google_client_id");
    let secret = browser.secret("auth.google_client_secret");
    let api = config_url("SCENERY_API_BASE_URL").map_err(Fault::internal)?;
    let app = config_url("SCENERY_PUBLIC_APP_URL").map_err(Fault::internal)?;
    let (api_url, _app_url, callback) = resolved_urls(
        browser.host.development,
        browser.headers,
        &browser.authority,
        browser.mount,
        api.as_ref(),
        app.as_ref(),
        browser.trusts_forwarded_headers(),
    );
    if client.is_empty() || secret.is_empty() || api_url.is_empty() {
        return Err(Fault::new(
            503,
            "unavailable",
            "Google OAuth is unavailable",
        ));
    }
    let google_email: String = db
        .query_opt(
            "SELECT email FROM scenery.scenery_auth_auth_identities
             WHERE user_id=$1::text::uuid AND provider='google' LIMIT 1",
            &[&claims.user],
        )
        .await
        .map_err(Fault::internal)?
        .ok_or_else(|| precondition("Google account sign-in is required for operator mode"))?
        .get(0);
    let callback_url = Url::parse(&callback).map_err(Fault::internal)?;
    let state = random::<32>()?;
    let verifier = random::<48>()?;
    let nonce = random::<24>()?;
    let binding = random::<32>()?;
    db.execute(
        "DELETE FROM scenery.scenery_auth_oauth_states WHERE expires_at<now()",
        &[],
    )
    .await
    .map_err(Fault::internal)?;
    db.execute(
        "INSERT INTO scenery.scenery_auth_oauth_states
            (id,state_hash,pkce_verifier,nonce_hash,browser_hash,user_id,session_id,purpose,reason,client_challenge,redirect_path,expires_at)
         VALUES(gen_random_uuid(),$1,$2,$3,$4,$5::text::uuid,$6::text::uuid,'operator_elevation',$7,$8,$9,now()+interval '5 minutes')",
        &[
            &token_hash(&state),
            &verifier,
            &token_hash(&nonce),
            &token_hash(&binding),
            &claims.user,
            &claims.session,
            &reason,
            &client_challenge,
            &safe_redirect(redirect_path),
        ],
    )
    .await
    .map_err(Fault::internal)?;
    let authorize_url = authorize_step_up(
        client,
        &callback,
        &state,
        &nonce,
        &verifier,
        google_email.trim(),
    )?;
    let mut reply = ok(&json!({
        "mode": "step_up",
        "authorize_url": authorize_url.as_str(),
    }));
    set_binding_cookie(&mut reply, &callback_url, &binding);
    Ok(reply)
}

fn authorize_step_up(
    client: &str,
    callback: &str,
    state: &str,
    nonce: &str,
    verifier: &str,
    login_hint: &str,
) -> AuthResult<Url> {
    let mut url = Url::parse(AUTH).map_err(Fault::internal)?;
    {
        let mut query = url.query_pairs_mut();
        // Use Google's documented interactive OIDC prompt values ("select_account consent")
        // instead of undocumented prompt=login / max_age=0 so every Google OAuth client
        // completes interactive re-confirmation and returns a freshly issued ID token.
        query.extend_pairs([
            ("client_id", client),
            ("redirect_uri", callback),
            ("response_type", "code"),
            ("scope", "openid email profile"),
            ("state", state),
            ("nonce", nonce),
            ("code_challenge", &token_hash(verifier)),
            ("code_challenge_method", "S256"),
            ("prompt", "select_account consent"),
        ]);
        if !login_hint.is_empty() {
            query.append_pair("login_hint", login_hint);
        }
    }
    Ok(url)
}

/// Verifies the Google ID token was freshly issued after this step-up challenge
/// began (bound by nonce, state, PKCE, and browser cookie). If Google also
/// includes `auth_time`, validates it is a sensible non-future timestamp.
fn valid_step_up_issued_at(claims: &Value, challenge_created_at: i64, now: i64) -> bool {
    let Some(iat) = claims["iat"].as_i64() else {
        return false;
    };
    if iat < challenge_created_at - 5 || iat > now + 60 || now - iat > 300 {
        return false;
    }
    if let Some(auth_time) = claims.get("auth_time") {
        let Some(auth_time) = auth_time.as_i64() else {
            return false;
        };
        if auth_time > now + 60 {
            return false;
        }
    }
    true
}

fn append_query_param(location: &str, key: &str, value: &str) -> String {
    if let Ok(mut parsed) = Url::parse(location) {
        parsed.query_pairs_mut().append_pair(key, value);
        return parsed.into();
    }
    let sep = if location.contains('?') { '&' } else { '?' };
    format!("{location}{sep}{key}={value}")
}

pub(crate) fn valid_client_challenge(value: &str) -> bool {
    let trimmed = value.trim();
    (43..=128).contains(&trimmed.len())
        && trimmed
            .bytes()
            .all(|byte| byte.is_ascii_alphanumeric() || matches!(byte, b'-' | b'_'))
}

async fn finish_operator_elevation(
    browser: &Browser<'_>,
    db: &mut tokio_postgres::Client,
    claims: &Value,
    expected_user: &str,
    expected_session: &str,
    reason: &str,
    client_challenge: &str,
) -> AuthResult<String> {
    let subject = text(claims, "sub");
    if expected_user.is_empty()
        || expected_session.is_empty()
        || subject.is_empty()
        || !valid_client_challenge(client_challenge)
    {
        return Err(denied("operator re-authentication failed"));
    }
    let tx = db.transaction().await.map_err(Fault::internal)?;
    let linked: Option<String> = tx
        .query_opt(
            "SELECT user_id::text FROM scenery.scenery_auth_auth_identities
             WHERE provider='google' AND provider_subject=$1",
            &[&subject],
        )
        .await
        .map_err(Fault::internal)?
        .map(|row| row.get(0));
    if linked.as_deref() != Some(expected_user) {
        return Err(denied("re-authenticated account does not match signed-in user"));
    }
    let account = user(&tx, expected_user).await?;
    if account.get::<_, bool>("disabled")
        || !account.get::<_, bool>("verified")
        || !account.get::<_, bool>("is_superadmin")
    {
        return Err(denied("superadmin permission is required"));
    }
    let session_row = tx
        .query_opt(
            "SELECT COALESCE(active_tenant_id::text,'')
             FROM scenery.scenery_auth_refresh_sessions
             WHERE id=$1::text::uuid AND user_id=$2::text::uuid
               AND actor_user_id IS NULL AND operator_mode_until IS NULL
               AND revoked_at IS NULL AND expires_at>now()
             FOR UPDATE",
            &[&expected_session, &expected_user],
        )
        .await
        .map_err(Fault::internal)?
        .ok_or_else(|| unauthorized("refresh session is invalid"))?;
    let preferred_tenant: String = session_row.get(0);
    let tenant = active_tenant(&tx, expected_user, &preferred_tenant).await?;
    tx.execute(
        "DELETE FROM scenery.scenery_auth_one_time_tokens
         WHERE purpose='operator_exchange' AND (expires_at<now() OR consumed_at IS NOT NULL)",
        &[],
    )
    .await
    .map_err(Fault::internal)?;
    let audit_claims = Claims {
        user: expected_user.into(),
        tenant: tenant.clone(),
        session: expected_session.into(),
        ..Claims::default()
    };
    let exchange_code = issue_once(
        &tx,
        "operator_exchange",
        &audit_claims,
        "",
        "",
        json!({
            "source_session_id": expected_session,
            "client_challenge": client_challenge.trim(),
            "reason": reason,
            "tenant_id": tenant,
        }),
        60,
    )
    .await?;
    audit(
        &tx,
        browser,
        "operator_step_up_verified",
        &audit_claims,
        &json!({"reason": reason, "method": "google_step_up"}),
    )
    .await?;
    tx.commit().await.map_err(Fault::internal)?;
    Ok(exchange_code)
}

fn authorize(
    client: &str,
    callback: &str,
    state: &str,
    nonce: &str,
    verifier: &str,
) -> AuthResult<Url> {
    let mut url = Url::parse(AUTH).map_err(Fault::internal)?;
    url.query_pairs_mut().extend_pairs([
        ("client_id", client),
        ("redirect_uri", callback),
        ("response_type", "code"),
        ("scope", "openid email profile"),
        ("state", state),
        ("nonce", nonce),
        ("code_challenge", &token_hash(verifier)),
        ("code_challenge_method", "S256"),
        ("prompt", "select_account"),
    ]);
    Ok(url)
}

async fn exchange(
    http: &Client,
    endpoint: &str,
    client: &str,
    secret: &str,
    callback: &str,
    code: &str,
    verifier: &str,
) -> Result<String> {
    let mut response = http
        .post(endpoint)
        .form(&[
            ("code", code),
            ("client_id", client),
            ("client_secret", secret),
            ("redirect_uri", callback),
            ("grant_type", "authorization_code"),
            ("code_verifier", verifier),
        ])
        .send()
        .await?
        .error_for_status()?;
    let json = values::parse(&limited(&mut response, 64 << 10).await?)?;
    json["id_token"]
        .as_str()
        .filter(|token| !token.is_empty())
        .map(str::to_owned)
        .context("provider did not return an identity token")
}

fn valid_claims(claims: &Value, audience: &str, nonce_hash: &str) -> bool {
    matches!(
        claims["iss"].as_str(),
        Some("accounts.google.com" | "https://accounts.google.com")
    ) && valid_audience(claims, audience)
        && claims["sub"]
            .as_str()
            .is_some_and(|sub| !sub.trim().is_empty())
        && claims["nonce"]
            .as_str()
            .is_some_and(|nonce| token_hash(nonce) == nonce_hash)
}

async fn finish(
    browser: &Browser<'_>,
    db: &mut tokio_postgres::Client,
    claims: &Value,
) -> AuthResult<Reply> {
    let address = text(claims, "email");
    let normalized = email(address)?;
    let subject = text(claims, "sub");
    let name = text(claims, "name");
    let avatar = text(claims, "picture");
    let tx = db.transaction().await.map_err(Fault::internal)?;
    // Serialize linking by verified address before inspecting existing identities.
    tx.execute(
        "SELECT pg_advisory_xact_lock(hashtextextended($1, 733))",
        &[&normalized],
    )
    .await
    .map_err(Fault::internal)?;
    let linked = tx.query_opt("SELECT user_id::text FROM scenery.scenery_auth_auth_identities WHERE provider='google' AND provider_subject=$1",
        &[&subject]).await.map_err(Fault::internal)?;
    let user: String = if let Some(linked) = linked {
        let id: String = linked.get(0);
        tx.execute("UPDATE scenery.scenery_auth_users SET display_name=COALESCE(NULLIF($2,''),display_name),
            avatar_url=COALESCE(NULLIF($3,''),avatar_url),updated_at=now() WHERE id=$1::text::uuid",
            &[&id,&name,&avatar]).await.map_err(Fault::internal)?;
        id
    } else {
        let existing = tx
            .query_opt(
                "SELECT id::text,email_verified_at IS NOT NULL AS verified
            FROM scenery.scenery_auth_users WHERE normalized_primary_email=$1 FOR UPDATE",
                &[&normalized],
            )
            .await
            .map_err(Fault::internal)?;
        let id: String = if let Some(existing) = existing {
            let id: String = existing.get(0);
            if !existing.get::<_, bool>("verified") {
                let non_email_linked: bool = tx
                    .query_one(
                        "SELECT EXISTS(SELECT 1 FROM scenery.scenery_auth_auth_identities WHERE user_id=$1::text::uuid AND provider<>'email')",
                        &[&id],
                    )
                    .await
                    .map_err(Fault::internal)?
                    .get(0);
                if non_email_linked {
                    return Err(precondition(
                        "verify the existing account before linking Google",
                    ));
                }
                // Drop unproven email/password identities and verification tokens so an
                // unauthenticated signup cannot lock out or hijack a Google-verified owner.
                tx.execute(
                    "DELETE FROM scenery.scenery_auth_auth_identities WHERE user_id=$1::text::uuid AND provider='email'",
                    &[&id],
                )
                .await
                .map_err(Fault::internal)?;
                tx.execute(
                    "DELETE FROM scenery.scenery_auth_one_time_tokens WHERE user_id=$1::text::uuid AND purpose='email_verification'",
                    &[&id],
                )
                .await
                .map_err(Fault::internal)?;
                tx.execute(
                    "UPDATE scenery.scenery_auth_refresh_sessions
                     SET revoked_at=now(), revoked_reason='identity_reclaimed', updated_at=now()
                     WHERE user_id=$1::text::uuid AND revoked_at IS NULL",
                    &[&id],
                )
                .await
                .map_err(Fault::internal)?;
                tx.execute(
                    "UPDATE scenery.scenery_auth_users
                     SET email_verified_at=now(),
                         display_name=COALESCE(NULLIF($2,''),display_name),
                         avatar_url=COALESCE(NULLIF($3,''),avatar_url),
                         updated_at=now()
                     WHERE id=$1::text::uuid",
                    &[&id, &display_name(&normalized, name), &avatar],
                )
                .await
                .map_err(Fault::internal)?;
            }
            id
        } else {
            tx.query_one("INSERT INTO scenery.scenery_auth_users (id,primary_email,normalized_primary_email,display_name,avatar_url,email_verified_at)
                VALUES(gen_random_uuid(),$1,$2,$3,$4,now()) RETURNING id::text",
                &[&address,&normalized,&display_name(&normalized,name),&avatar]).await.map_err(Fault::internal)?.get(0)
        };
        tx.execute("INSERT INTO scenery.scenery_auth_auth_identities (id,user_id,provider,provider_subject,email,normalized_email)
            VALUES(gen_random_uuid(),$1::text::uuid,'google',$2,$3,$4)",
            &[&id,&subject,&address,&normalized]).await.map_err(Fault::internal)?;
        id
    };
    let reply = sign_in(browser, &tx, &user, "login_google").await?;
    tx.commit().await.map_err(Fault::internal)?;
    Ok(reply)
}

#[allow(clippy::too_many_arguments)]
pub(crate) fn resolved_urls_for(
    development: bool,
    headers: &hyper::HeaderMap,
    authority: &str,
    mount: &str,
    api: Option<&Url>,
    app: Option<&Url>,
    callback_path: &str,
    trust_forwarded: bool,
) -> (String, String, String) {
    let origin = external_origin_with_api(development, headers, authority, api, trust_forwarded);
    let api_url = if trust_forwarded && !origin.is_empty() {
        format!("{origin}{}", prefix_with_api(mount, headers, api, true))
    } else if let Some(api_cfg) = api {
        api_cfg.as_str().trim_end_matches('/').to_owned()
    } else if !origin.is_empty() {
        format!("{origin}{}", prefix_with_api(mount, headers, api, false))
    } else {
        String::new()
    };
    let app_url = if trust_forwarded && has_forwarded_origin(headers) && !origin.is_empty() {
        origin
    } else {
        app.map(|url| url.as_str().trim_end_matches('/').to_owned())
            .unwrap_or_default()
    };
    let callback = if api_url.is_empty() {
        String::new()
    } else {
        format!("{api_url}{callback_path}")
    };
    (api_url, app_url, callback)
}

fn resolved_urls(
    development: bool,
    headers: &hyper::HeaderMap,
    authority: &str,
    mount: &str,
    api: Option<&Url>,
    app: Option<&Url>,
    trust_forwarded: bool,
) -> (String, String, String) {
    resolved_urls_for(
        development,
        headers,
        authority,
        mount,
        api,
        app,
        "/auth/google/callback",
        trust_forwarded,
    )
}

fn binding_cookie_name(callback: &Url) -> String {
    let suffix = &token_hash(callback.authority())[..16];
    if callback.scheme() == "https" {
        format!("__Host-app_oauth_{suffix}")
    } else {
        format!("app_oauth_{suffix}")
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

pub(crate) fn redirect(location: &str) -> AuthResult<Reply> {
    if location.to_ascii_lowercase().contains("scenery")
        || location.contains(['\r', '\n', '\0', '\\'])
    {
        return Err(Fault::new(
            503,
            "unavailable",
            "browser redirect is unavailable",
        ));
    }
    let mut reply = empty(StatusCode::FOUND);
    header(reply.headers_mut(), "location", location);
    Ok(reply)
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[tokio::test]
    async fn authorization_exchange_and_redirect() -> Result<()> {
        use tokio::io::{AsyncReadExt, AsyncWriteExt};
        let callback = "http://localhost/auth/google/callback";
        let url = authorize(
            "example",
            callback,
            "test-state",
            "test-nonce",
            "test-verifier",
        )
        .map_err(|_| anyhow::anyhow!("build authorization URL"))?;
        let query: std::collections::BTreeMap<_, _> = url.query_pairs().collect();
        assert_eq!(query["redirect_uri"], callback);
        assert_eq!(query["code_challenge"], token_hash("test-verifier"));
        assert_eq!(query["state"], "test-state");

        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await?;
        let endpoint = format!("http://{}/token", listener.local_addr()?);
        let server = tokio::spawn(async move {
            let (mut socket, _) = listener.accept().await?;
            let mut request = Vec::new();
            loop {
                let mut chunk = [0; 1024];
                let read = socket.read(&mut chunk).await?;
                if read == 0 {
                    break;
                }
                request.extend_from_slice(&chunk[..read]);
                if request
                    .windows(b"code_verifier=test-verifier".len())
                    .any(|value| value == b"code_verifier=test-verifier")
                {
                    break;
                }
            }
            assert!(String::from_utf8_lossy(&request).contains("grant_type=authorization_code"));
            let body = r#"{"id_token":"fixture"}"#;
            let response = format!(
                "HTTP/1.1 200 OK\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
                body.len()
            );
            socket.write_all(response.as_bytes()).await
        });
        let client = Client::builder().timeout(Duration::from_secs(2)).build()?;
        assert_eq!(
            exchange(
                &client,
                &endpoint,
                "example",
                "secret",
                callback,
                "sample-code",
                "test-verifier"
            )
            .await?,
            "fixture"
        );
        server.await??;
        let claims =
            json!({"iss":"accounts.google.com","sub":"user","aud":"example","nonce":"test-nonce"});
        assert!(valid_claims(&claims, "example", &token_hash("test-nonce")));
        assert!(!valid_claims(
            &claims,
            "example",
            &token_hash("different-nonce")
        ));
        let reply = redirect(&format!(
            "https://example.test{}",
            safe_redirect("/profile")
        ))
        .map_err(|_| anyhow::anyhow!("build callback redirect"))?;
        assert_eq!(reply.headers()["location"], "https://example.test/profile");
        assert_eq!(safe_redirect("//other.test"), "/");
        Ok(())
    }

    #[test]
    fn forwarded_proxy_origin_requires_trusted_proxy_and_blocks_spoofed_forwarded_host() -> Result<()> {
        let mut headers = hyper::HeaderMap::new();
        headers.insert("x-forwarded-proto", "https".parse()?);
        headers.insert("x-forwarded-prefix", "/api".parse()?);
        let api = Url::parse("https://api.example.test/api")?;
        let app = Url::parse("https://blog.example.test")?;
        let (_api_url, app_url, callback) = resolved_urls(
            true,
            &headers,
            "local.clean.tech",
            "",
            Some(&api),
            Some(&app),
            true,
        );
        assert_eq!(
            callback,
            "https://local.clean.tech/api/auth/google/callback"
        );
        assert_eq!(app_url, "https://local.clean.tech");

        // Unproxied direct requests anchor to configured URLs and ignore spoofed X-Forwarded-Host.
        let mut spoofed = hyper::HeaderMap::new();
        spoofed.insert("x-forwarded-host", "evil.example".parse()?);
        spoofed.insert("x-forwarded-proto", "https".parse()?);
        spoofed.insert("x-forwarded-prefix", "/evil".parse()?);
        let (_api_url, direct_app, direct_callback) = resolved_urls(
            false,
            &spoofed,
            "api.example.test",
            "",
            Some(&api),
            Some(&app),
            false,
        );
        assert_eq!(direct_app, "https://blog.example.test");
        assert_eq!(
            direct_callback,
            "https://api.example.test/api/auth/google/callback"
        );

        // When no public app URL is configured and proxy headers are untrusted,
        // app_url stays empty so redirects emit safe app-relative paths (never evil.example).
        let (_api_url, relative_app, _) = resolved_urls(
            false,
            &spoofed,
            "api.example.test",
            "",
            Some(&api),
            None,
            false,
        );
        assert_eq!(relative_app, "");

        // Verified trusted proxy prefix overrides the internal /api mount when present.
        let mut mounted = hyper::HeaderMap::new();
        mounted.insert("x-forwarded-host", "edge.example.test".parse()?);
        mounted.insert("x-forwarded-proto", "https".parse()?);
        mounted.insert("x-forwarded-prefix", "/edge/api".parse()?);
        let (_mounted_api, mounted_app, mounted_callback) = resolved_urls(
            false,
            &mounted,
            "internal.local",
            "/api",
            Some(&api),
            Some(&app),
            true,
        );
        assert_eq!(mounted_app, "https://edge.example.test");
        assert_eq!(
            mounted_callback,
            "https://edge.example.test/edge/api/auth/google/callback"
        );
        assert_eq!(
            prefix_with_api("/api", &hyper::HeaderMap::new(), Some(&api), false),
            "/api"
        );
        Ok(())
    }

    #[test]
    fn binding_cookie_sets_and_clears_without_overwriting_session_cookie() -> Result<()> {
        let https_cb = Url::parse("https://app.example.test/api/auth/google/callback")?;
        let http_cb = Url::parse("http://127.0.0.1:4747/auth/google/callback")?;
        let name = binding_cookie_name(&https_cb);
        assert!(name.starts_with("__Host-app_oauth_"));
        assert!(!name.to_ascii_lowercase().contains("scenery"));

        let mut start_reply = empty(StatusCode::FOUND);
        set_binding_cookie(&mut start_reply, &https_cb, "nonce-token");
        let start_cookie = start_reply.headers()["set-cookie"].to_str()?;
        assert!(start_cookie.starts_with(&format!("{name}=nonce-token;")));
        assert!(start_cookie.contains("Path=/;"));
        assert!(!start_cookie.contains("Domain="));
        assert!(start_cookie.contains("Max-Age=600"));
        assert!(start_cookie.contains("HttpOnly"));
        assert!(start_cookie.contains("SameSite=Lax"));
        assert!(start_cookie.contains("; Secure"));

        let local_name = binding_cookie_name(&http_cb);
        assert!(local_name.starts_with("app_oauth_"));
        let mut local_reply = empty(StatusCode::FOUND);
        set_binding_cookie(&mut local_reply, &http_cb, "local-token");
        let local_cookie = local_reply.headers()["set-cookie"].to_str()?;
        assert!(local_cookie.contains("Path=/auth/google/callback;"));
        assert!(!local_cookie.contains("; Secure"));

        let mut callback_reply = empty(StatusCode::FOUND);
        set_binding_cookie(&mut callback_reply, &https_cb, "");
        callback_reply
            .headers_mut()
            .append("set-cookie", "app_refresh=sess; HttpOnly".parse()?);
        let cookies: Vec<&str> = callback_reply
            .headers()
            .get_all("set-cookie")
            .iter()
            .map(|value| value.to_str().unwrap())
            .collect();
        assert_eq!(cookies.len(), 2);
        assert!(cookies[0].contains("Max-Age=0"));
        assert_eq!(cookies[1], "app_refresh=sess; HttpOnly");
        Ok(())
    }

    #[test]
    fn step_up_authorize_url_and_fresh_token_window() -> Result<()> {
        let callback = "https://app.example.test/api/auth/google/callback";
        let url = authorize_step_up(
            "client-id",
            callback,
            "state-val",
            "nonce-val",
            "verifier-val",
            "ops@example.test",
        )
        .map_err(|_| anyhow::anyhow!("build step-up URL"))?;
        let query: std::collections::BTreeMap<_, _> = url.query_pairs().collect();
        assert_eq!(query["prompt"], "select_account consent");
        assert_eq!(query["login_hint"], "ops@example.test");
        assert_eq!(query["redirect_uri"], callback);

        let challenge_created = 1_800_000_000_i64;
        let now = challenge_created + 15;
        assert!(valid_step_up_issued_at(
            &json!({"iat": challenge_created + 5}),
            challenge_created,
            now
        ));
        assert!(valid_step_up_issued_at(
            &json!({"iat": challenge_created + 5, "auth_time": challenge_created - 3600}),
            challenge_created,
            now
        ));
        assert!(valid_step_up_issued_at(
            &json!({"iat": challenge_created - 5}),
            challenge_created,
            now
        ));
        assert!(!valid_step_up_issued_at(
            &json!({"iat": challenge_created - 6}),
            challenge_created,
            now
        ));
        assert!(!valid_step_up_issued_at(
            &json!({"iat": now - 301}),
            challenge_created - 400,
            now
        ));
        assert!(!valid_step_up_issued_at(
            &json!({"iat": now + 61}),
            challenge_created,
            now
        ));
        assert!(!valid_step_up_issued_at(
            &json!({"iat": challenge_created + 5, "auth_time": now + 61}),
            challenge_created,
            now
        ));
        assert!(!valid_step_up_issued_at(&json!({}), challenge_created, now));
        assert!(valid_client_challenge(&token_hash(
            "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_"
        )));
        assert!(!valid_client_challenge("short"));
        assert!(!valid_client_challenge(
            "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQ="
        ));
        Ok(())
    }
}
