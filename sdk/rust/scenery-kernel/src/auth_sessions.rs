use argon2::password_hash::{PasswordHash, PasswordHasher, PasswordVerifier, SaltString};
use argon2::{Algorithm, Argon2, Params, Version};
use serde_json::{Value, json};
use subtle::ConstantTimeEq;
use tokio_postgres::{Client, GenericClient, Row, Transaction, error::SqlState};

use crate::auth::Claims;
use crate::browser_auth::{
    AuthResult, Browser, audit, consume_once, denied, email, invalid, issue_once, ok, precondition,
    random, safe_redirect, text, token_hash, unauthorized, uuid,
};
use crate::host::{Fault, Reply};

static PASSWORD_SLOTS: tokio::sync::Semaphore = tokio::sync::Semaphore::const_new(2);

pub(crate) const SESSION_TTL: u64 = 30 * 86400;
pub(crate) const OPERATOR_MODE_TTL: u64 = 3600;

#[derive(Clone, Copy)]
pub(crate) enum OperatorExpiry {
    None,
    SecondsFromNow(u64),
    EpochSeconds(f64),
}

pub(crate) async fn signup(browser: &Browser<'_>, input: &Value) -> AuthResult<Reply> {
    let address = text(input, "email");
    let normalized = email(address)?;
    let password = input["password"].as_str().unwrap_or_default();
    if !(10..=1024).contains(&password.len()) {
        return Err(invalid("password must contain between 10 and 1024 bytes"));
    }
    crate::auth_delivery::ensure_configured(browser.host, "auth.email_verification")?;
    // The session goes back to the pool while this request waits for a
    // hashing slot: a signup flood must not pin every database session.
    {
        let db = browser.connect().await?;
        rate_limit(browser, &db, "signup_email", &normalized).await?;
    }
    let password = password.to_owned();
    let permit = PASSWORD_SLOTS.acquire().await.map_err(Fault::internal)?;
    let hash = tokio::task::spawn_blocking(move || {
        let _permit = permit;
        hash_password(&password)
    })
    .await
    .map_err(Fault::internal)??;
    let redirect = safe_redirect(text(input, "redirect_path"));
    let (enqueued, token) = {
        let mut db = browser.connect().await?;
        let tx = db.transaction().await.map_err(Fault::internal)?;
        tx.execute(
            "DELETE FROM scenery.scenery_auth_users AS u
             WHERE u.email_verified_at IS NULL
               AND (
                   u.created_at < now() - interval '24 hours'
                   OR (
                       u.normalized_primary_email = $1
                       AND NOT EXISTS (
                           SELECT 1 FROM scenery.scenery_auth_one_time_tokens AS t
                           WHERE t.user_id = u.id
                             AND t.purpose = 'email_verification'
                             AND t.consumed_at IS NULL
                             AND t.expires_at > now()
                       )
                   )
               )
               AND NOT EXISTS (
                   SELECT 1 FROM scenery.scenery_auth_auth_identities AS i
                   WHERE i.user_id = u.id AND i.provider <> 'email'
               )
               AND NOT EXISTS (
                   SELECT 1 FROM scenery.scenery_auth_organization_memberships AS m
                   WHERE m.user_id = u.id
               )",
            &[&normalized],
        )
        .await
        .map_err(Fault::internal)?;
        let user = tx.query_one("INSERT INTO scenery.scenery_auth_users (id,primary_email,normalized_primary_email,display_name)
            VALUES (gen_random_uuid(),$1,$2,$3) RETURNING id::text",
            &[&address,&normalized,&display_name(&normalized,text(input,"display_name"))]).await.map_err(duplicate_email)?;
        let user: String = user.get(0);
        tx.execute("INSERT INTO scenery.scenery_auth_auth_identities (id,user_id,provider,provider_subject,email,normalized_email,password_hash)
            VALUES(gen_random_uuid(),$1::text::uuid,'email',$2,$3,$2,$4)", &[&user,&normalized,&address,&hash]).await.map_err(duplicate_email)?;
        let claims = Claims {
            user: user.clone(),
            ..Claims::default()
        };
        let token = issue_once(
            &tx,
            "email_verification",
            &claims,
            address,
            &normalized,
            json!({"redirect_path":redirect}),
            86400,
        )
        .await?;
        let enqueued = crate::auth_delivery::enqueue_in_tx(
            browser.host,
            &tx,
            &crate::auth_delivery::DeliveryEvent {
                kind: "auth.email_verification",
                email: address,
                token: &token,
                tenant_id: None,
                role: None,
                redirect_path: Some(redirect),
                expires_in_secs: 86400,
            },
        )
        .await?;
        audit(&tx, browser, "signup_email", &claims, &json!({})).await?;
        tx.commit().await.map_err(Fault::internal)?;
        (enqueued, token)
    };
    // Release the pooled DB connection before performing external HTTP delivery
    // so a slow webhook/email provider cannot exhaust the shared auth pool.
    let outcome = crate::auth_delivery::finish_delivery(browser.host, enqueued).await;
    let mut reply = json!({"requires_email_verification":true, "email":address});
    if outcome == crate::auth_delivery::DeliveryOutcome::DevInline {
        reply["dev_verification_token"] = json!(token);
    }
    Ok(ok(&reply))
}

/// Initiates a password reset flow for an email address.
/// Always returns a generic 200 response outside development (anti-enumeration)
/// while enforcing rate limiting and durable outbox delivery for active accounts.
pub(crate) async fn request_password_reset(
    browser: &Browser<'_>,
    input: &Value,
) -> AuthResult<Reply> {
    let address = text(input, "email");
    let normalized = email(address)?;
    let redirect = safe_redirect(text(input, "redirect_path"));
    crate::auth_delivery::ensure_configured(browser.host, "auth.password_reset")?;
    let enqueued_token = {
        let mut db = browser.connect().await?;
        rate_limit(browser, &db, "password_reset_request", &normalized).await?;
        let tx = db.transaction().await.map_err(Fault::internal)?;
        let existing = tx
            .query_opt(
                "SELECT u.id::text, u.primary_email, u.disabled_at IS NOT NULL AS disabled
                 FROM scenery.scenery_auth_users AS u
                 WHERE u.normalized_primary_email = $1
                 FOR UPDATE",
                &[&normalized],
            )
            .await
            .map_err(Fault::internal)?;
        let issued = if let Some(row) = existing
            && !row.get::<_, bool>("disabled")
        {
            let user_id: String = row.get(0);
            let primary_email: String = row.get(1);
            // Invalidate any prior outstanding password reset tokens for this user.
            tx.execute(
                "UPDATE scenery.scenery_auth_one_time_tokens
                 SET consumed_at = now()
                 WHERE purpose = 'password_reset'
                   AND user_id = $1::text::uuid
                   AND consumed_at IS NULL",
                &[&user_id],
            )
            .await
            .map_err(Fault::internal)?;
            let claims = Claims {
                user: user_id,
                ..Claims::default()
            };
            let token = issue_once(
                &tx,
                "password_reset",
                &claims,
                &primary_email,
                &normalized,
                json!({"redirect_path": redirect}),
                3600,
            )
            .await?;
            let enqueued = crate::auth_delivery::enqueue_async_in_tx(
                browser.host,
                &tx,
                &crate::auth_delivery::DeliveryEvent {
                    kind: "auth.password_reset",
                    email: &primary_email,
                    token: &token,
                    tenant_id: None,
                    role: None,
                    redirect_path: Some(redirect),
                    expires_in_secs: 3600,
                },
            )
            .await?;
            audit(&tx, browser, "password_reset_requested", &claims, &json!({})).await?;
            Some((enqueued, token))
        } else {
            None
        };
        tx.commit().await.map_err(Fault::internal)?;
        issued
    };
    let mut reply = json!({"ok": true});
    if let Some((enqueued, token)) = enqueued_token {
        // Never await external email delivery in the request handler so
        // response timing cannot distinguish existing vs unknown accounts.
        let outcome = crate::auth_delivery::finish_delivery(browser.host, enqueued).await;
        if outcome == crate::auth_delivery::DeliveryOutcome::DevInline {
            reply["dev_reset_token"] = json!(token);
        }
    }
    Ok(ok(&reply))
}

/// Completes a password reset using a single-use token, updates the user's
/// Argon2id password hash, revokes all active refresh sessions, and records
/// an auth audit event.
pub(crate) async fn confirm_password_reset(
    browser: &Browser<'_>,
    input: &Value,
) -> AuthResult<Reply> {
    let token = text(input, "token");
    if token.is_empty() {
        return Err(invalid("token is required"));
    }
    let password = input["password"].as_str().unwrap_or_default();
    if !(10..=1024).contains(&password.len()) {
        return Err(invalid("password must contain between 10 and 1024 bytes"));
    }
    let token_digest = token_hash(token);
    let ip_hash = browser.ip_hash();
    // Cheap indexed pre-check before acquiring Argon2id slots so invalid/expired
    // tokens cannot exhaust PASSWORD_SLOTS.
    {
        let db = browser.connect().await?;
        if let Some((purpose, subject, key_ip)) = password_reset_confirm_ip_bucket(&ip_hash) {
            record_rate_limit_attempt(&db, &purpose, &subject, &key_ip).await?;
        }
        let exists = db
            .query_opt(
                "SELECT COALESCE(user_id::text, '')
                 FROM scenery.scenery_auth_one_time_tokens
                 WHERE purpose = 'password_reset'
                   AND token_hash = $1
                   AND consumed_at IS NULL
                   AND expires_at > now()",
                &[&token_digest],
            )
            .await
            .map_err(Fault::internal)?;
        let Some(user_id) = exists
            .as_ref()
            .map(|row| row.get::<_, String>(0))
            .filter(|uid| !uid.is_empty())
        else {
            return Err(invalid("token is invalid or expired"));
        };
        if let Some((purpose, subject, key_ip)) = password_reset_confirm_account_bucket(&user_id) {
            record_rate_limit_attempt(&db, &purpose, &subject, &key_ip).await?;
        }
    }
    let password = password.to_owned();
    let permit = PASSWORD_SLOTS.acquire().await.map_err(Fault::internal)?;
    let hash = tokio::task::spawn_blocking(move || {
        let _permit = permit;
        hash_password(&password)
    })
    .await
    .map_err(Fault::internal)??;

    let revoked_sessions = {
        let mut db = browser.connect().await?;
        let tx = db.transaction().await.map_err(Fault::internal)?;
        // Unify lock ordering with request_password_reset & login/OAuth:
        // read user_id/email without FOR UPDATE first, acquire advisory email
        // lock, lock scenery_auth_users FOR UPDATE, and ONLY THEN atomically
        // consume the one-time token.
        let token_lookup = tx
            .query_opt(
                "SELECT COALESCE(user_id::text, ''), normalized_email
                 FROM scenery.scenery_auth_one_time_tokens
                 WHERE purpose = 'password_reset'
                   AND token_hash = $1
                   AND consumed_at IS NULL
                   AND expires_at > now()",
                &[&token_digest],
            )
            .await
            .map_err(Fault::internal)?
            .ok_or_else(|| invalid("token is invalid or expired"))?;
        let user_id: String = token_lookup.get(0);
        let token_email: String = token_lookup.get(1);
        if user_id.is_empty() {
            return Err(invalid("token is invalid or expired"));
        }
        if !token_email.is_empty() {
            tx.execute(
                "SELECT pg_advisory_xact_lock(hashtextextended($1, 733))",
                &[&token_email],
            )
            .await
            .map_err(Fault::internal)?;
        }
        let account = tx
            .query_opt(
                "SELECT primary_email, normalized_primary_email, disabled_at IS NOT NULL AS disabled
                 FROM scenery.scenery_auth_users
                 WHERE id = $1::text::uuid
                 FOR UPDATE",
                &[&user_id],
            )
            .await
            .map_err(Fault::internal)?
            .ok_or_else(|| invalid("token is invalid or expired"))?;
        if account.get::<_, bool>("disabled") {
            return Err(denied("user is disabled"));
        }
        let primary_email: String = account.get(0);
        let normalized_email: String = account.get(1);
        if normalized_email != token_email {
            tx.execute(
                "SELECT pg_advisory_xact_lock(hashtextextended($1, 733))",
                &[&normalized_email],
            )
            .await
            .map_err(Fault::internal)?;
        }
        // Authoritative atomic single-use token consumption after locking user.
        let consumed = tx
            .query_opt(
                "UPDATE scenery.scenery_auth_one_time_tokens
                 SET consumed_at = now()
                 WHERE purpose = 'password_reset'
                   AND token_hash = $1
                   AND user_id = $2::text::uuid
                   AND consumed_at IS NULL
                   AND expires_at > now()
                 RETURNING id::text",
                &[&token_digest, &user_id],
            )
            .await
            .map_err(Fault::internal)?;
        if consumed.is_none() {
            return Err(invalid("token is invalid or expired"));
        }
        let updated = tx
            .execute(
                "UPDATE scenery.scenery_auth_auth_identities
                 SET password_hash = $2, updated_at = now()
                 WHERE user_id = $1::text::uuid AND provider = 'email'",
                &[&user_id, &hash],
            )
            .await
            .map_err(Fault::internal)?;
        if updated == 0 {
            tx.execute(
                "INSERT INTO scenery.scenery_auth_auth_identities
                    (id, user_id, provider, provider_subject, email, normalized_email, password_hash)
                 VALUES (gen_random_uuid(), $1::text::uuid, 'email', $2, $3, $2, $4)",
                &[&user_id, &normalized_email, &primary_email, &hash],
            )
            .await
            .map_err(Fault::internal)?;
        }
        tx.execute(
            "UPDATE scenery.scenery_auth_users
             SET email_verified_at = COALESCE(email_verified_at, now()), updated_at = now()
             WHERE id = $1::text::uuid",
            &[&user_id],
        )
        .await
        .map_err(Fault::internal)?;
        tx.execute(
            "UPDATE scenery.scenery_auth_one_time_tokens
             SET consumed_at = now()
             WHERE purpose = 'password_reset'
               AND user_id = $1::text::uuid
               AND consumed_at IS NULL",
            &[&user_id],
        )
        .await
        .map_err(Fault::internal)?;
        let revoked_rows = tx
            .query(
                "UPDATE scenery.scenery_auth_refresh_sessions
                 SET revoked_at = now(), revoked_reason = 'password_reset', updated_at = now()
                 WHERE user_id = $1::text::uuid AND revoked_at IS NULL
                 RETURNING id::text",
                &[&user_id],
            )
            .await
            .map_err(Fault::internal)?;
        let revoked_ids: Vec<String> = revoked_rows.iter().map(|row| row.get(0)).collect();
        let claims = Claims {
            user: user_id,
            ..Claims::default()
        };
        audit(
            &tx,
            browser,
            "password_reset_completed",
            &claims,
            &json!({"revoked_sessions": revoked_ids.len()}),
        )
        .await?;
        tx.commit().await.map_err(Fault::internal)?;
        revoked_ids
    };
    for session_id in &revoked_sessions {
        browser.host.live_hub.revoke_session(session_id);
    }
    let mut reply = ok(&json!({"ok": true}));
    browser.set_cookie(&mut reply, "", 0);
    browser.set_media_cookie(&mut reply, "", 0);
    Ok(reply)
}

pub(crate) async fn verify_email(
    browser: &Browser<'_>,
    db: &mut Client,
    input: &Value,
) -> AuthResult<Reply> {
    let token = text(input, "token");
    if token.is_empty() {
        return Err(invalid("token is required"));
    }
    let tx = db.transaction().await.map_err(Fault::internal)?;
    let consumed = consume_once(&tx, "email_verification", token).await?;
    let user: String = consumed.get(0);
    tx.execute("UPDATE scenery.scenery_auth_users SET email_verified_at=COALESCE(email_verified_at,now()), updated_at=now() WHERE id=$1::text::uuid",
        &[&user]).await.map_err(Fault::internal)?;
    let reply = sign_in(browser, &tx, &user, "email_verified").await?;
    tx.commit().await.map_err(Fault::internal)?;
    Ok(reply)
}

pub(crate) async fn login(browser: &Browser<'_>, input: &Value) -> AuthResult<Reply> {
    let normalized = email(text(input, "email"))?;
    let wrong = || unauthorized("email or password is invalid");
    let password = input["password"].as_str().unwrap_or_default().to_owned();
    // Verification needs the stored hash, so the session is released
    // between reading it and recording the sign-in.
    let identity = {
        let db = browser.connect().await?;
        rate_limit(browser, &db, "login_email", &normalized).await?;
        if password.len() > 1024 {
            return Err(wrong());
        }
        db.query_opt(
            "SELECT user_id::text,password_hash,id::text FROM scenery.scenery_auth_auth_identities
        WHERE provider='email' AND provider_subject=$1",
            &[&normalized],
        )
        .await
        .map_err(Fault::internal)?
        .ok_or_else(wrong)?
    };
    let hash: String = identity.get(1);
    let check_hash = hash.clone();
    let permit = PASSWORD_SLOTS.acquire().await.map_err(Fault::internal)?;
    let upgrade = tokio::task::spawn_blocking(move || {
        let _permit = permit;
        password_check(&password, &check_hash)
    })
    .await
    .map_err(Fault::internal)??;
    let identity_id: String = identity.get(2);
    let user_id: String = identity.get(0);
    let mut db = browser.connect().await?;
    let tx = db.transaction().await.map_err(Fault::internal)?;
    // Serialize against concurrent Google account reclamation on the same address
    // and re-check that the password identity still exists with the verified hash.
    tx.execute(
        "SELECT pg_advisory_xact_lock(hashtextextended($1, 733))",
        &[&normalized],
    )
    .await
    .map_err(Fault::internal)?;
    let current_hash: String = tx
        .query_opt(
            "SELECT password_hash FROM scenery.scenery_auth_auth_identities
             WHERE id=$1::text::uuid AND user_id=$2::text::uuid AND provider='email' AND provider_subject=$3
             FOR UPDATE",
            &[&identity_id, &user_id, &normalized],
        )
        .await
        .map_err(Fault::internal)?
        .ok_or_else(wrong)?
        .get(0);
    if !bool::from(current_hash.as_bytes().ct_eq(hash.as_bytes())) {
        return Err(wrong());
    }
    if let Some(updated) = upgrade {
        tx.execute("UPDATE scenery.scenery_auth_auth_identities SET password_hash=$2,updated_at=now() WHERE id=$1::text::uuid",
            &[&identity_id,&updated]).await.map_err(Fault::internal)?;
    }
    let reply = sign_in(browser, &tx, &user_id, "login_email").await?;
    tx.commit().await.map_err(Fault::internal)?;
    Ok(reply)
}

pub(crate) async fn dev_email_session(
    browser: &Browser<'_>,
    db: &mut Client,
    address: &str,
    tenant: &str,
) -> AuthResult<Reply> {
    let normalized = email(address)?;
    let tenant = uuid(tenant, "tenant_id is invalid")?;
    let tx = db.transaction().await.map_err(Fault::internal)?;
    let user = tx.query_one(
        "INSERT INTO scenery.scenery_auth_users (id,primary_email,normalized_primary_email,display_name,email_verified_at)
         VALUES (gen_random_uuid(),$1,$2,$3,now())
         ON CONFLICT (normalized_primary_email) WHERE normalized_primary_email <> ''
         DO UPDATE SET normalized_primary_email=EXCLUDED.normalized_primary_email
         RETURNING id::text,disabled_at IS NOT NULL",
        &[&address, &normalized, &display_name(&normalized, "")],
    ).await.map_err(Fault::internal)?;
    if user.get::<_, bool>(1) {
        return Err(denied("default user is disabled"));
    }
    let user: String = user.get(0);
    let workspace = tx
        .query_one(
            "INSERT INTO scenery.scenery_auth_tenants (id,name)
         VALUES ($1::text::uuid,'Development Workspace')
         ON CONFLICT (id) DO UPDATE SET name=scenery.scenery_auth_tenants.name
         RETURNING id::text,deleted_at IS NOT NULL",
            &[&tenant],
        )
        .await
        .map_err(Fault::internal)?;
    if workspace.get::<_, bool>(1) {
        return Err(precondition("default tenant is deleted"));
    }
    let tenant: String = workspace.get(0);
    tx.execute(
        "INSERT INTO scenery.scenery_auth_organization_memberships (id,tenant_id,user_id,role)
         VALUES (gen_random_uuid(),$1::text::uuid,$2::text::uuid,'owner')
         ON CONFLICT (user_id,tenant_id) WHERE disabled_at IS NULL DO NOTHING",
        &[&tenant, &user],
    )
    .await
    .map_err(Fault::internal)?;
    let mut claims = Claims {
        user,
        tenant,
        ..Claims::default()
    };
    let reply = create_session(browser, &tx, &mut claims, "", SESSION_TTL).await?;
    tx.commit().await.map_err(Fault::internal)?;
    Ok(reply)
}

pub(crate) async fn sign_in(
    browser: &Browser<'_>,
    tx: &Transaction<'_>,
    user: &str,
    event: &str,
) -> AuthResult<Reply> {
    let tenant = active_tenant(tx, user, "").await?;
    let mut claims = Claims {
        user: user.into(),
        tenant,
        ..Claims::default()
    };
    let reply = create_session(browser, tx, &mut claims, "", SESSION_TTL).await?;
    audit(tx, browser, event, &claims, &json!({})).await?;
    Ok(reply)
}

pub(crate) async fn refresh(browser: &Browser<'_>, db: &mut Client) -> AuthResult<Reply> {
    let raw = browser.refresh_token();
    let id = session_id(raw).ok_or_else(|| {
        unauthorized(if raw.is_empty() {
            "refresh session is missing"
        } else {
            "refresh session is invalid"
        })
    })?;
    let tx = db.transaction().await.map_err(Fault::internal)?;
    let session = tx
        .query_opt(
            "SELECT user_id::text, COALESCE(active_tenant_id::text,''),
        COALESCE(actor_user_id::text,''), COALESCE(impersonation_id::text,''), impersonation_reason,
        (revoked_at IS NULL AND expires_at>now()), token_hash,
        CASE WHEN previous_token_expires_at>now() THEN previous_token_hash ELSE '' END,
        GREATEST(0, FLOOR(EXTRACT(EPOCH FROM expires_at-now())))::bigint,
        COALESCE(source_session_id::text,''),
        (operator_mode_until IS NOT NULL),
        COALESCE(sso_tenant_id::text,'')
        FROM scenery.scenery_auth_refresh_sessions WHERE id=$1::text::uuid FOR UPDATE",
            &[&id],
        )
        .await
        .map_err(Fault::internal)?
        .ok_or_else(|| unauthorized("refresh session is invalid"))?;
    if !session.get::<_, bool>(5) {
        return Err(unauthorized("refresh session is expired"));
    }
    let actor: String = session.get(2);
    let source_session_id: String = session.get(9);
    let has_operator_window: bool = session.get(10);
    let sso_tenant_id: String = session.get(11);
    // Standard cookie refresh (/auth/refresh) is strictly limited to
    // unprivileged browser sessions. Elevated operator and impersonation
    // sessions are tab-isolated and refresh exclusively through
    // POST /auth/operator/refresh.
    if has_operator_window || !actor.is_empty() || !source_session_id.is_empty() {
        return Err(unauthorized("refresh session is invalid"));
    }
    let hash = token_hash(raw);
    let matching = [session.get::<_, String>(6), session.get(7)]
        .iter()
        .any(|expected| bool::from(expected.as_bytes().ct_eq(hash.as_bytes())));
    if !matching {
        revoke(&tx, id, "refresh_replay").await?;
        revoke_derived_sessions(&tx, id, "refresh_replay").await?;
        tx.commit().await.map_err(Fault::internal)?;
        return Err(unauthorized("refresh session is invalid"));
    }
    let mut claims = Claims {
        user: session.get(0),
        tenant: session.get(1),
        session: id.into(),
        sso_tenant_id: sso_tenant_id.clone(),
        ..Claims::default()
    };
    if !sso_tenant_id.is_empty() {
        // Tenant-OIDC sessions stay strictly pinned to their IdP tenant.
        claims.tenant = sso_tenant_id;
    } else {
        claims.tenant = active_tenant(&tx, &claims.user, &claims.tenant).await?;
    }
    let next = format!("{id}.{}", random::<32>()?);
    tx.execute("UPDATE scenery.scenery_auth_refresh_sessions SET previous_token_hash=token_hash,
        previous_token_expires_at=now()+interval '30 seconds', token_hash=$2, active_tenant_id=$3::text::uuid,
        rotated_at=now(), updated_at=now() WHERE id=$1::text::uuid", &[&id,&token_hash(&next),&claims.tenant])
        .await.map_err(Fault::internal)?;
    let data = bootstrap(browser, &tx, &claims, "").await?;
    audit(&tx, browser, "refresh", &claims, &json!({})).await?;
    tx.commit().await.map_err(Fault::internal)?;
    let mut reply = ok(&data);
    browser.set_cookie(&mut reply, &next, session.get::<_, i64>(8) as u64);
    Ok(reply)
}

pub(crate) async fn logout(browser: &Browser<'_>, db: &Client) -> AuthResult<Reply> {
    let raw = browser.refresh_token();
    if let Some(id) = session_id(raw) {
        let changed = db.execute("UPDATE scenery.scenery_auth_refresh_sessions SET revoked_at=now(),revoked_reason='logout',updated_at=now()
            WHERE id=$1::text::uuid AND revoked_at IS NULL
              AND actor_user_id IS NULL AND operator_mode_until IS NULL AND source_session_id IS NULL
              AND (token_hash=$2 OR (previous_token_hash=$2 AND previous_token_expires_at>now()))", &[&id,&token_hash(raw)])
            .await.map_err(Fault::internal)?;
        if changed > 0 {
            revoke_derived_sessions(db, id, "logout").await?;
            browser.host.live_hub.revoke_session(id);
        }
    }
    let mut reply = ok(&json!({"ok":true}));
    browser.set_cookie(&mut reply, "", 0);
    browser.set_media_cookie(&mut reply, "", 0);
    Ok(reply)
}

const MEDIA_ACCESS_TTL_SECS: i64 = 3600;

/// Issues a short-lived HttpOnly `app_media_access` cookie bound strictly to a
/// standard non-elevated root session with an active organization membership,
/// so browser `<img>`/`<video>`/`<audio>` elements can fetch declared
/// `media_cookie` / `session_or_media_cookie` GET/HEAD routes without placing
/// bearer tokens in query strings or leaking impersonation across tabs.
pub(crate) async fn issue_media_access(
    browser: &Browser<'_>,
    db: &Client,
    claims: &Claims,
) -> AuthResult<Reply> {
    if claims.operator_mode || !claims.actor.is_empty() || !claims.impersonation_id.is_empty() {
        return Err(denied("media access cookie requires a standard non-elevated session"));
    }
    if claims
        .check_root_media_session(db)
        .await
        .map_err(Fault::internal)?
        .is_none()
    {
        return Err(denied("active standard workspace membership is required"));
    }
    let (token, exp) = browser
        .host
        .auth
        .issue_media_token(claims, MEDIA_ACCESS_TTL_SECS)
        .map_err(Fault::internal)?;
    let expires_at = time::OffsetDateTime::from_unix_timestamp(exp)
        .map(crate::host::stamp)
        .map_err(Fault::internal)?;
    let mut reply = ok(&json!({ "expires_at": expires_at }));
    browser.set_media_cookie(&mut reply, &token, MEDIA_ACCESS_TTL_SECS as u64);
    Ok(reply)
}

pub(crate) fn verify_refresh_secret_for_session(
    raw: &str,
    expected_session_id: &str,
    token_hash_stored: &str,
    prev_hash_stored: &str,
) -> AuthResult<()> {
    let Some(id) = session_id(raw) else {
        return Err(unauthorized("refresh credential is required"));
    };
    if id != expected_session_id {
        return Err(unauthorized("refresh credential does not match"));
    }
    let hash = token_hash(raw);
    let matching = [token_hash_stored, prev_hash_stored].iter().any(|expected| {
        !expected.is_empty() && bool::from(expected.as_bytes().ct_eq(hash.as_bytes()))
    });
    if !matching {
        return Err(unauthorized("refresh credential is invalid"));
    }
    Ok(())
}

pub(crate) fn verify_refresh_cookie_for_session(
    browser: &Browser<'_>,
    expected_session_id: &str,
    token_hash_stored: &str,
    prev_hash_stored: &str,
) -> AuthResult<()> {
    verify_refresh_secret_for_session(
        browser.refresh_token(),
        expected_session_id,
        token_hash_stored,
        prev_hash_stored,
    )
}

pub(crate) async fn verify_root_cookie_session(
    browser: &Browser<'_>,
    db: &impl GenericClient,
    root_session_id: &str,
    expected_user: &str,
) -> AuthResult<u64> {
    if root_session_id.is_empty() {
        return Err(unauthorized("refresh session cookie is required"));
    }
    let root = db
        .query_opt(
            "SELECT token_hash,
                    CASE WHEN previous_token_expires_at>now() THEN previous_token_hash ELSE '' END,
                    GREATEST(1, FLOOR(EXTRACT(EPOCH FROM expires_at-now())))::bigint
             FROM scenery.scenery_auth_refresh_sessions
             WHERE id=$1::text::uuid AND user_id=$2::text::uuid
               AND actor_user_id IS NULL AND operator_mode_until IS NULL
               AND sso_tenant_id IS NULL
               AND revoked_at IS NULL AND expires_at>now()",
            &[&root_session_id, &expected_user],
        )
        .await
        .map_err(Fault::internal)?
        .ok_or_else(|| unauthorized("refresh session is invalid"))?;
    verify_refresh_cookie_for_session(
        browser,
        root_session_id,
        root.get::<_, &str>(0),
        root.get::<_, &str>(1),
    )?;
    Ok((root.get::<_, i64>(2) as u64).min(SESSION_TTL).max(1))
}

pub(crate) async fn start_operator_mode(
    browser: &Browser<'_>,
    db: &mut Client,
    claims: &Claims,
    input: &Value,
) -> AuthResult<Reply> {
    if !claims.actor.is_empty() {
        return Err(denied("cannot start operator mode while impersonating"));
    }
    if claims.operator_mode {
        return Err(precondition("operator mode is already active"));
    }
    let reason = text(input, "reason");
    if reason.len() > 500 || reason.contains(char::is_control) {
        return Err(invalid("reason must be at most 500 printable bytes"));
    }
    let redirect_path = safe_redirect(text(input, "redirect_path"));
    let client_challenge = text(input, "client_challenge");
    let account = user(db, &claims.user).await?;
    if account.get::<_, bool>("disabled")
        || !account.get::<_, bool>("verified")
        || !account.get::<_, bool>("is_superadmin")
    {
        return Err(denied("superadmin permission is required"));
    }
    // Bind elevation to the caller's live unprivileged browser session cookie
    // without overwriting or revoking it, so other tabs stay unprivileged.
    let remaining_ttl =
        verify_root_cookie_session(browser, db, &claims.session, &claims.user).await?;
    let google_enabled = browser
        .host
        .bundle
        .auth
        .as_ref()
        .is_some_and(|plan| plan.google_o_auth.enabled);
    if google_enabled {
        return crate::auth_google::start_operator_step_up(
            browser,
            db,
            claims,
            reason,
            redirect_path,
            client_challenge,
        )
        .await;
    }
    if !browser.host.development {
        return Err(precondition(
            "operator mode requires Google OAuth re-authentication in production",
        ));
    }
    let tx = db.transaction().await.map_err(Fault::internal)?;
    let operator_ttl = OPERATOR_MODE_TTL.min(remaining_ttl);
    let mut next = Claims {
        user: claims.user.clone(),
        tenant: claims.tenant.clone(),
        ..Claims::default()
    };
    let (mut data, raw) = create_session_record(
        browser,
        &tx,
        &mut next,
        "",
        OperatorExpiry::SecondsFromNow(operator_ttl),
        reason,
        &claims.session,
        operator_ttl,
    )
    .await?;
    audit(
        &tx,
        browser,
        "operator_mode_enabled",
        &next,
        &json!({"reason": reason, "method": "development", "source_session_id": claims.session}),
    )
    .await?;
    tx.commit().await.map_err(Fault::internal)?;
    data["mode"] = json!("active");
    data["operator_refresh_token"] = json!(raw);
    Ok(ok(&data))
}

pub(crate) async fn exchange_operator_mode(
    browser: &Browser<'_>,
    db: &mut Client,
    claims: &Claims,
    input: &Value,
) -> AuthResult<Reply> {
    if !claims.actor.is_empty() || claims.operator_mode {
        return Err(precondition("must exchange from a standard session"));
    }
    let code = text(input, "code");
    let code_verifier = text(input, "code_verifier");
    if code.is_empty()
        || !(43..=128).contains(&code_verifier.len())
        || !code_verifier
            .bytes()
            .all(|byte| byte.is_ascii_alphanumeric() || matches!(byte, b'-' | b'.' | b'_' | b'~'))
    {
        return Err(invalid("code and valid PKCE code_verifier are required"));
    }
    let account = user(db, &claims.user).await?;
    if account.get::<_, bool>("disabled")
        || !account.get::<_, bool>("verified")
        || !account.get::<_, bool>("is_superadmin")
    {
        return Err(denied("superadmin permission is required"));
    }
    let tx = db.transaction().await.map_err(Fault::internal)?;
    let remaining_ttl =
        verify_root_cookie_session(browser, &tx, &claims.session, &claims.user).await?;
    let consumed = tx
        .query_opt(
            "UPDATE scenery.scenery_auth_one_time_tokens SET consumed_at=now()
             WHERE token_hash=$1 AND purpose='operator_exchange'
               AND user_id=$2::text::uuid AND consumed_at IS NULL AND expires_at>now()
             RETURNING metadata",
            &[&token_hash(code), &claims.user],
        )
        .await
        .map_err(Fault::internal)?
        .ok_or_else(|| unauthorized("operator exchange code is invalid or expired"))?;
    let metadata: Value =
        serde_json::from_slice(consumed.get::<_, &[u8]>(0)).map_err(Fault::internal)?;
    let expected_source = text(&metadata, "source_session_id");
    let expected_challenge = text(&metadata, "client_challenge");
    let reason = text(&metadata, "reason");
    let preferred_tenant = text(&metadata, "tenant_id");
    if expected_source.is_empty()
        || expected_source != claims.session
        || expected_challenge.is_empty()
        || !bool::from(
            expected_challenge
                .as_bytes()
                .ct_eq(token_hash(code_verifier).as_bytes()),
        )
    {
        tx.commit().await.map_err(Fault::internal)?;
        return Err(denied("operator exchange verification failed"));
    }
    let tenant = active_tenant(&tx, &claims.user, &preferred_tenant).await?;
    let operator_ttl = OPERATOR_MODE_TTL.min(remaining_ttl);
    let mut next = Claims {
        user: claims.user.clone(),
        tenant,
        ..Claims::default()
    };
    let (mut data, raw) = create_session_record(
        browser,
        &tx,
        &mut next,
        "",
        OperatorExpiry::SecondsFromNow(operator_ttl),
        reason,
        &claims.session,
        operator_ttl,
    )
    .await?;
    audit(
        &tx,
        browser,
        "operator_mode_enabled",
        &next,
        &json!({"reason": reason, "method": "google_step_up", "source_session_id": claims.session}),
    )
    .await?;
    tx.commit().await.map_err(Fault::internal)?;
    data["mode"] = json!("active");
    data["operator_refresh_token"] = json!(raw);
    Ok(ok(&data))
}

pub(crate) async fn refresh_operator_mode(
    browser: &Browser<'_>,
    db: &mut Client,
    input: &Value,
) -> AuthResult<Reply> {
    let raw = text(input, "operator_refresh_token");
    let id = session_id(raw).ok_or_else(|| unauthorized("operator refresh token is invalid"))?;
    let tx = db.transaction().await.map_err(Fault::internal)?;
    let session = tx
        .query_opt(
            "SELECT user_id::text, COALESCE(active_tenant_id::text,''),
        COALESCE(actor_user_id::text,''), COALESCE(impersonation_id::text,''), impersonation_reason,
        (revoked_at IS NULL AND expires_at>now()), token_hash,
        CASE WHEN previous_token_expires_at>now() THEN previous_token_hash ELSE '' END,
        COALESCE(source_session_id::text,''),
        (operator_mode_until IS NOT NULL AND operator_mode_until>now()),
        CASE WHEN previous_token_expires_at IS NOT NULL AND previous_token_expires_at<=now()
             THEN previous_token_hash ELSE '' END
        FROM scenery.scenery_auth_refresh_sessions WHERE id=$1::text::uuid FOR UPDATE",
            &[&id],
        )
        .await
        .map_err(Fault::internal)?
        .ok_or_else(|| unauthorized("operator session is invalid"))?;
    let operator_active: bool = session.get(9);
    let source_session_id: String = session.get(8);
    if !session.get::<_, bool>(5) || !operator_active || source_session_id.is_empty() {
        return Err(unauthorized("operator session is expired"));
    }
    let mut claims = Claims {
        user: session.get(0),
        tenant: session.get(1),
        session: id.into(),
        actor: session.get(2),
        impersonation_id: session.get(3),
        ..Claims::default()
    };
    let (root_session_id, operator_user, parent_live) = if claims.actor.is_empty() {
        (source_session_id.clone(), claims.user.clone(), true)
    } else {
        let parent = tx
            .query_opt(
                "SELECT COALESCE(source_session_id::text,''),
                        (revoked_at IS NULL AND expires_at>now()
                         AND operator_mode_until IS NOT NULL AND operator_mode_until>now())
                 FROM scenery.scenery_auth_refresh_sessions
                 WHERE id=$1::text::uuid AND user_id=$2::text::uuid AND actor_user_id IS NULL",
                &[&source_session_id, &claims.actor],
            )
            .await
            .map_err(Fault::internal)?
            .ok_or_else(|| unauthorized("operator session is no longer active"))?;
        (
            parent.get::<_, String>(0),
            claims.actor.clone(),
            parent.get::<_, bool>(1),
        )
    };
    // Verify the live root browser cookie session BEFORE checking replay or
    // mutating/revoking any privileged session row so a caller knowing only
    // the session ID from a JWT cannot revoke an active operator chain.
    verify_root_cookie_session(browser, &tx, &root_session_id, &operator_user).await?;
    let hash = token_hash(raw);
    let current_hash: String = session.get(6);
    let prev_live_hash: String = session.get(7);
    let prev_expired_hash: String = session.get(10);
    let matching = [current_hash.as_str(), prev_live_hash.as_str()]
        .iter()
        .any(|expected| {
            !expected.is_empty() && bool::from(expected.as_bytes().ct_eq(hash.as_bytes()))
        });
    if !matching {
        // Only revoke on provable replay of a previously issued rotated token;
        // reject unknown secrets with 401 without disrupting the live session.
        if !prev_expired_hash.is_empty()
            && bool::from(prev_expired_hash.as_bytes().ct_eq(hash.as_bytes()))
        {
            revoke(&tx, id, "operator_refresh_replay").await?;
            revoke_derived_sessions(&tx, id, "operator_refresh_replay").await?;
            tx.commit().await.map_err(Fault::internal)?;
        }
        return Err(unauthorized("operator refresh token is invalid"));
    }
    if !claims.actor.is_empty() {
        if !parent_live {
            revoke(&tx, id, "operator_mode_expired").await?;
            tx.commit().await.map_err(Fault::internal)?;
            return Err(unauthorized("operator session is no longer active"));
        }
        let target = user(&tx, &claims.user).await?;
        let target_member: bool = tx
            .query_one(
                "SELECT EXISTS (
                    SELECT 1 FROM scenery.scenery_auth_organization_memberships m
                    JOIN scenery.scenery_auth_tenants t ON t.id = m.tenant_id
                    WHERE m.tenant_id=$1::text::uuid AND m.user_id=$2::text::uuid
                      AND m.disabled_at IS NULL AND t.deleted_at IS NULL
                )",
                &[&claims.tenant, &claims.user],
            )
            .await
            .map_err(Fault::internal)?
            .get(0);
        if target.get::<_, bool>("disabled")
            || target.get::<_, bool>("is_superadmin")
            || !target_member
        {
            revoke(&tx, id, "operator_mode_expired").await?;
            tx.commit().await.map_err(Fault::internal)?;
            return Err(unauthorized("operator session is no longer active"));
        }
    }
    let operator_account = user(&tx, &operator_user).await?;
    if operator_account.get::<_, bool>("disabled")
        || !operator_account.get::<_, bool>("verified")
        || !operator_account.get::<_, bool>("is_superadmin")
    {
        revoke(&tx, id, "superadmin_revoked").await?;
        revoke_derived_sessions(&tx, id, "superadmin_revoked").await?;
        tx.commit().await.map_err(Fault::internal)?;
        return Err(unauthorized("operator session is no longer active"));
    }
    if claims.actor.is_empty() {
        claims.tenant = active_tenant(&tx, &claims.user, &claims.tenant).await?;
    }
    let next = format!("{id}.{}", random::<32>()?);
    tx.execute(
        "UPDATE scenery.scenery_auth_refresh_sessions SET previous_token_hash=token_hash,
         previous_token_expires_at=now()+interval '30 seconds', token_hash=$2,
         active_tenant_id=$3::text::uuid, rotated_at=now(), updated_at=now()
         WHERE id=$1::text::uuid",
        &[&id, &token_hash(&next), &claims.tenant],
    )
    .await
    .map_err(Fault::internal)?;
    let mut data = bootstrap(browser, &tx, &claims, session.get(4)).await?;
    audit(&tx, browser, "operator_refresh", &claims, &json!({})).await?;
    tx.commit().await.map_err(Fault::internal)?;
    data["operator_refresh_token"] = json!(next);
    Ok(ok(&data))
}

pub(crate) async fn stop_operator_mode(
    browser: &Browser<'_>,
    db: &mut Client,
    claims: &Claims,
    input: &Value,
) -> AuthResult<Reply> {
    if !claims.superadmin || !claims.operator_mode {
        return Err(precondition("operator mode is not active"));
    }
    let raw_operator = text(input, "operator_refresh_token");
    let tx = db.transaction().await.map_err(Fault::internal)?;
    let current = tx
        .query_opt(
            "SELECT token_hash,
                    CASE WHEN previous_token_expires_at>now() THEN previous_token_hash ELSE '' END,
                    (operator_mode_until IS NOT NULL AND operator_mode_until>now()),
                    COALESCE(source_session_id::text,'')
             FROM scenery.scenery_auth_refresh_sessions
             WHERE id=$1::text::uuid AND user_id=$2::text::uuid
               AND revoked_at IS NULL AND expires_at>now()
             FOR UPDATE",
            &[&claims.session, &claims.user],
        )
        .await
        .map_err(Fault::internal)?
        .ok_or_else(|| unauthorized("operator session is invalid"))?;
    if !current.get::<_, bool>(2) {
        return Err(precondition("operator mode is not active"));
    }
    verify_refresh_secret_for_session(
        raw_operator,
        &claims.session,
        current.get::<_, &str>(0),
        current.get::<_, &str>(1),
    )?;
    let source_id: String = current.get(3);
    let (root_session_id, operator_user) = if claims.actor.is_empty() {
        (source_id.clone(), claims.user.clone())
    } else {
        let parent = tx
            .query_opt(
                "SELECT COALESCE(source_session_id::text,'')
                 FROM scenery.scenery_auth_refresh_sessions
                 WHERE id=$1::text::uuid AND user_id=$2::text::uuid AND actor_user_id IS NULL
                   AND revoked_at IS NULL AND expires_at>now()",
                &[&source_id, &claims.actor],
            )
            .await
            .map_err(Fault::internal)?
            .ok_or_else(|| unauthorized("operator session is no longer active"))?;
        (parent.get::<_, String>(0), claims.actor.clone())
    };
    verify_root_cookie_session(browser, &tx, &root_session_id, &operator_user).await?;
    if claims.actor.is_empty() {
        revoke(&tx, &claims.session, "operator_mode_stopped").await?;
        revoke_derived_sessions(&tx, &claims.session, "operator_mode_stopped").await?;
    } else {
        revoke(&tx, &claims.session, "operator_mode_stopped").await?;
        if !source_id.is_empty() {
            revoke(&tx, &source_id, "operator_mode_stopped").await?;
            revoke_derived_sessions(&tx, &source_id, "operator_mode_stopped").await?;
        }
        audit(&tx, browser, "impersonation_stopped", claims, &json!({})).await?;
    }
    audit(&tx, browser, "operator_mode_disabled", claims, &json!({})).await?;
    tx.commit().await.map_err(Fault::internal)?;
    // Normal browser session cookie stays untouched; the tab simply drops its
    // isolated in-memory operator token and returns to its normal session.
    Ok(ok(&json!({"ok": true})))
}

pub(crate) async fn me(browser: &Browser<'_>, db: &Client, claims: &Claims) -> AuthResult<Reply> {
    let reason = impersonation_reason(db, claims).await?;
    Ok(ok(&bootstrap(browser, db, claims, &reason).await?))
}

pub(crate) async fn impersonation_reason(
    db: &impl GenericClient,
    claims: &Claims,
) -> AuthResult<String> {
    if claims.actor.is_empty() {
        return Ok(String::new());
    }
    let value = db.query_one("SELECT impersonation_reason FROM scenery.scenery_auth_refresh_sessions WHERE id=$1::text::uuid",
        &[&claims.session]).await.map_err(Fault::internal)?;
    Ok(value.get(0))
}

pub(crate) async fn revoke(db: &impl GenericClient, id: &str, reason: &str) -> AuthResult<()> {
    db.execute("UPDATE scenery.scenery_auth_refresh_sessions SET revoked_at=now(),revoked_reason=$2,updated_at=now()
        WHERE id=$1::text::uuid AND revoked_at IS NULL", &[&id,&reason]).await.map_err(Fault::internal)?;
    Ok(())
}

pub(crate) async fn revoke_derived_sessions(
    db: &impl GenericClient,
    source_id: &str,
    reason: &str,
) -> AuthResult<()> {
    db.execute(
        "WITH RECURSIVE derived AS (
            SELECT id FROM scenery.scenery_auth_refresh_sessions
            WHERE source_session_id=$1::text::uuid AND revoked_at IS NULL
            UNION ALL
            SELECT child.id FROM scenery.scenery_auth_refresh_sessions AS child
            JOIN derived ON child.source_session_id = derived.id
            WHERE child.revoked_at IS NULL
        )
        UPDATE scenery.scenery_auth_refresh_sessions SET revoked_at=now(),revoked_reason=$2,updated_at=now()
        WHERE id IN (SELECT id FROM derived)",
        &[&source_id, &reason],
    )
    .await
    .map_err(Fault::internal)?;
    Ok(())
}

pub(crate) async fn create_session(
    browser: &Browser<'_>,
    db: &impl GenericClient,
    claims: &mut Claims,
    reason: &str,
    ttl: u64,
) -> AuthResult<Reply> {
    create_session_with_operator(
        browser,
        db,
        claims,
        reason,
        OperatorExpiry::None,
        "",
        "",
        ttl,
    )
    .await
}

/// Creates a tenant-locked SSO session whose `sso_tenant_id` prevents switching
/// into any other organization or elevating into global operator mode.
pub(crate) async fn create_sso_session(
    browser: &Browser<'_>,
    db: &impl GenericClient,
    claims: &mut Claims,
    sso_tenant_id: &str,
    ttl: u64,
) -> AuthResult<Reply> {
    claims.sso_tenant_id = sso_tenant_id.into();
    let (data, raw) = create_session_record_with_sso(
        browser,
        db,
        claims,
        "",
        OperatorExpiry::None,
        "",
        "",
        sso_tenant_id,
        ttl,
    )
    .await?;
    let mut reply = ok(&data);
    browser.set_cookie(&mut reply, &raw, ttl);
    Ok(reply)
}

#[allow(clippy::too_many_arguments)]
pub(crate) async fn create_session_with_operator(
    browser: &Browser<'_>,
    db: &impl GenericClient,
    claims: &mut Claims,
    impersonation_reason: &str,
    operator_expiry: OperatorExpiry,
    operator_reason: &str,
    source_session_id: &str,
    ttl: u64,
) -> AuthResult<Reply> {
    let (data, raw) = create_session_record(
        browser,
        db,
        claims,
        impersonation_reason,
        operator_expiry,
        operator_reason,
        source_session_id,
        ttl,
    )
    .await?;
    let mut reply = ok(&data);
    browser.set_cookie(&mut reply, &raw, ttl);
    Ok(reply)
}

#[allow(clippy::too_many_arguments)]
pub(crate) async fn create_session_record(
    browser: &Browser<'_>,
    db: &impl GenericClient,
    claims: &mut Claims,
    impersonation_reason: &str,
    operator_expiry: OperatorExpiry,
    operator_reason: &str,
    source_session_id: &str,
    ttl: u64,
) -> AuthResult<(Value, String)> {
    create_session_record_with_sso(
        browser,
        db,
        claims,
        impersonation_reason,
        operator_expiry,
        operator_reason,
        source_session_id,
        "",
        ttl,
    )
    .await
}

#[allow(clippy::too_many_arguments)]
async fn create_session_record_with_sso(
    browser: &Browser<'_>,
    db: &impl GenericClient,
    claims: &mut Claims,
    impersonation_reason: &str,
    operator_expiry: OperatorExpiry,
    operator_reason: &str,
    source_session_id: &str,
    sso_tenant_id: &str,
    ttl: u64,
) -> AuthResult<(Value, String)> {
    claims.session = db
        .query_one("SELECT gen_random_uuid()::text", &[])
        .await
        .map_err(Fault::internal)?
        .get(0);
    let raw = format!("{}.{}", claims.session, random::<32>()?);
    let (op_secs, op_epoch): (Option<i32>, Option<f64>) = match operator_expiry {
        OperatorExpiry::None => (None, None),
        OperatorExpiry::SecondsFromNow(secs) => (Some(secs as i32), None),
        OperatorExpiry::EpochSeconds(epoch) => (None, Some(epoch)),
    };
    db.execute(
        "INSERT INTO scenery.scenery_auth_refresh_sessions (
            id,user_id,active_tenant_id,token_hash,expires_at,user_agent,ip_hash,
            actor_user_id,impersonation_id,impersonation_reason,
            operator_mode_until,operator_mode_reason,source_session_id,sso_tenant_id
        ) VALUES (
            $1::text::uuid,$2::text::uuid,$3::text::uuid,$4,now()+make_interval(secs => $5::int),
            $6,$7,NULLIF($8,'')::uuid,NULLIF($9,'')::uuid,$10,
            CASE
                WHEN $11::int IS NOT NULL THEN now()+make_interval(secs => $11::int)
                WHEN $12::double precision IS NOT NULL THEN to_timestamp($12::double precision)
                ELSE NULL
            END,
            $13,NULLIF($14,'')::uuid,NULLIF($15,'')::uuid
        )",
        &[
            &claims.session,
            &claims.user,
            &claims.tenant,
            &token_hash(&raw),
            &(ttl as i32),
            &browser.user_agent(),
            &browser.ip_hash(),
            &claims.actor,
            &claims.impersonation_id,
            &impersonation_reason,
            &op_secs,
            &op_epoch,
            &operator_reason,
            &source_session_id,
            &sso_tenant_id,
        ],
    )
    .await
    .map_err(Fault::internal)?;
    let data = bootstrap(browser, db, claims, impersonation_reason).await?;
    Ok((data, raw))
}

pub(crate) async fn user(db: &impl GenericClient, id: &str) -> AuthResult<Row> {
    db.query_opt("SELECT id::text, primary_email, normalized_primary_email, display_name, avatar_url,
        email_verified_at IS NOT NULL AS verified, disabled_at IS NOT NULL AS disabled, is_superadmin
        FROM scenery.scenery_auth_users WHERE id=$1::text::uuid", &[&id]).await.map_err(Fault::internal)?
        .ok_or_else(|| unauthorized("unknown user"))
}

async fn memberships(db: &impl GenericClient, user: &str) -> AuthResult<Vec<Row>> {
    db.query(
        "SELECT t.id::text,t.name,m.role
        FROM scenery.scenery_auth_organization_memberships m
        JOIN scenery.scenery_auth_tenants t ON t.id=m.tenant_id
        WHERE m.user_id=$1::text::uuid AND m.disabled_at IS NULL AND t.deleted_at IS NULL
        ORDER BY lower(t.name),t.name,m.tenant_id",
        &[&user],
    )
    .await
    .map_err(Fault::internal)
}

pub(crate) async fn bootstrap(
    browser: &Browser<'_>,
    db: &impl GenericClient,
    claims: &Claims,
    reason: &str,
) -> AuthResult<Value> {
    let user = user(db, &claims.user).await?;
    if user.get::<_, bool>("disabled") {
        return Err(denied("user is disabled"));
    }
    let orgs = memberships(db, &claims.user).await?;
    if !claims.sso_tenant_id.is_empty()
        && !claims.sso_tenant_id.eq_ignore_ascii_case(&claims.tenant)
    {
        return Err(denied("SSO session is restricted to its identity provider organization"));
    }
    if !orgs
        .iter()
        .any(|org| org.get::<_, &str>(0) == claims.tenant)
    {
        return Err(denied("workspace access is disabled"));
    }
    let organizations: Vec<_> = orgs
        .iter()
        .filter(|org| {
            claims.sso_tenant_id.is_empty()
                || org.get::<_, &str>(0).eq_ignore_ascii_case(&claims.sso_tenant_id)
        })
        .map(|org| {
            json!({
                "tenant_id":org.get::<_,&str>(0), "tenant_name":org.get::<_,&str>(1).trim(), "role":org.get::<_,&str>(2)
            })
        })
        .collect();
    let impersonation = if claims.actor.is_empty() {
        json!({})
    } else {
        json!({"active":true, "actor_user_id":claims.actor, "impersonation_id":claims.impersonation_id, "reason":reason})
    };
    let user_is_superadmin = claims.sso_tenant_id.is_empty()
        && user.get::<_, bool>("is_superadmin")
        && user.get::<_, bool>("verified");
    let eligible = if claims.actor.is_empty() {
        user_is_superadmin
    } else {
        let actor = self::user(db, &claims.actor).await?;
        !actor.get::<_, bool>("disabled")
            && actor.get::<_, bool>("verified")
            && actor.get::<_, bool>("is_superadmin")
    };
    let (session_operator_active, expires_at, operator_reason) = if claims.session.is_empty() {
        (false, String::new(), String::new())
    } else if let Some(row) = db
        .query_opt(
            "SELECT
                s.operator_mode_until IS NOT NULL
                    AND s.operator_mode_until > now()
                    AND (
                        (s.actor_user_id IS NULL
                            AND s.source_session_id IS NOT NULL
                            AND src.id IS NOT NULL
                            AND src.user_id = s.user_id
                            AND src.actor_user_id IS NULL
                            AND src.operator_mode_until IS NULL
                            AND src.revoked_at IS NULL
                            AND src.expires_at > now())
                        OR (s.actor_user_id IS NOT NULL
                            AND src.id IS NOT NULL
                            AND src.user_id = s.actor_user_id
                            AND src.actor_user_id IS NULL
                            AND src.revoked_at IS NULL
                            AND src.expires_at > now()
                            AND src.operator_mode_until IS NOT NULL
                            AND src.operator_mode_until > now()
                            AND root.id IS NOT NULL
                            AND root.user_id = s.actor_user_id
                            AND root.actor_user_id IS NULL
                            AND root.operator_mode_until IS NULL
                            AND root.revoked_at IS NULL
                            AND root.expires_at > now())
                    ),
                COALESCE(to_char(s.operator_mode_until AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"'), ''),
                s.operator_mode_reason
            FROM scenery.scenery_auth_refresh_sessions AS s
            LEFT JOIN scenery.scenery_auth_refresh_sessions AS src
                ON s.source_session_id = src.id
            LEFT JOIN scenery.scenery_auth_refresh_sessions AS root
                ON src.source_session_id = root.id
            WHERE s.id = $1::text::uuid",
            &[&claims.session],
        )
        .await
        .map_err(Fault::internal)?
    {
        (row.get(0), row.get(1), row.get(2))
    } else {
        (false, String::new(), String::new())
    };
    let active = eligible && session_operator_active;
    let step_up_required = browser
        .host
        .bundle
        .auth
        .as_ref()
        .is_some_and(|plan| plan.google_o_auth.enabled)
        || !browser.host.development;
    let operator_mode = if active {
        json!({
            "eligible": true,
            "active": true,
            "step_up_required": step_up_required,
            "expires_at": expires_at,
            "reason": operator_reason,
        })
    } else {
        json!({
            "eligible": eligible,
            "active": false,
            "step_up_required": eligible && step_up_required,
        })
    };
    let token = browser
        .host
        .auth
        .issue(claims.clone())
        .map_err(Fault::internal)?;
    Ok(
        json!({"token":token, "current_tenant_id":claims.tenant, "organizations":organizations,
            "impersonation":impersonation, "operator_mode":operator_mode, "user":{
                "id":claims.user, "email":user.get::<_,&str>("primary_email").trim(),
                "display_name":user.get::<_,&str>("display_name").trim(), "avatar_url":user.get::<_,&str>("avatar_url").trim(),
                "email_verified":user.get::<_,bool>("verified"), "is_superadmin":user_is_superadmin
            }
        }),
    )
}

pub(crate) async fn active_tenant(
    tx: &Transaction<'_>,
    id: &str,
    preferred: &str,
) -> AuthResult<String> {
    // Serialize personal workspace creation across simultaneous logins.
    tx.execute(
        "SELECT pg_advisory_xact_lock(hashtextextended($1, 732))",
        &[&id],
    )
    .await
    .map_err(Fault::internal)?;
    let user = user(tx, id).await?;
    if !user.get::<_, bool>("verified") {
        return Err(precondition("email verification is required"));
    }
    if user.get::<_, bool>("disabled") {
        return Err(denied("user is disabled"));
    }
    let orgs = memberships(tx, id).await?;
    if let Some(org) = orgs
        .iter()
        .find(|row| row.get::<_, &str>(0) == preferred)
        .or_else(|| orgs.first())
    {
        return Ok(org.get(0));
    }
    let name = user.get::<_, &str>("display_name").trim();
    let name = if name.is_empty() || name.eq_ignore_ascii_case("my") {
        "My"
    } else {
        name
    };
    let tenant: String = tx.query_one("INSERT INTO scenery.scenery_auth_tenants (id,name) VALUES(gen_random_uuid(),$1) RETURNING id::text",
        &[&format!("{name} Workspace")]).await.map_err(Fault::internal)?.get(0);
    tx.execute(
        "INSERT INTO scenery.scenery_auth_organization_memberships (id,tenant_id,user_id,role)
        VALUES(gen_random_uuid(),$1::text::uuid,$2::text::uuid,'owner')",
        &[&tenant, &id],
    )
    .await
    .map_err(Fault::internal)?;
    Ok(tenant)
}

pub(crate) fn display_name<'a>(email: &'a str, explicit: &'a str) -> &'a str {
    if explicit.is_empty() {
        email.split_once('@').map_or("User", |(name, _)| name)
    } else {
        explicit
    }
}

fn session_id(token: &str) -> Option<&str> {
    let (id, secret) = token.split_once('.')?;
    (!secret.is_empty()).then_some(())?;
    uuid(id, "invalid session id").ok()
}

fn duplicate_email(error: tokio_postgres::Error) -> Fault {
    if error.code() == Some(&SqlState::UNIQUE_VIOLATION) {
        Fault::new(409, "already_exists", "email is already registered")
    } else {
        Fault::internal(error)
    }
}

const AUTH_ATTEMPT_LIMIT: i32 = 20;

/// Computes the IP-scoped rate-limit bucket for password reset confirmation.
/// Returns `None` when no verified client IP is available so missing client IPs
/// never collapse into a single shared empty bucket across all users.
pub(crate) fn password_reset_confirm_ip_bucket(
    ip_hash: &str,
) -> Option<(&'static str, &'static str, String)> {
    let trimmed = ip_hash.trim();
    if trimmed.is_empty() {
        None
    } else {
        Some(("password_reset_confirm", "", trimmed.to_owned()))
    }
}

/// Computes the per-account rate-limit bucket applied after an indexed token
/// lookup resolves a valid unexpired password reset token to `user_id`,
/// bounding Argon2id attempts per account even when client IP is unavailable.
pub(crate) fn password_reset_confirm_account_bucket(
    user_id: &str,
) -> Option<(String, String, &'static str)> {
    let trimmed = user_id.trim();
    if trimmed.is_empty() {
        None
    } else {
        Some((
            format!("password_reset_confirm_account:{trimmed}"),
            trimmed.to_owned(),
            "",
        ))
    }
}

async fn record_rate_limit_attempt(
    db: &Client,
    purpose: &str,
    subject: &str,
    ip_hash: &str,
) -> AuthResult<()> {
    // Never collapse an empty subject + empty ip_hash into a global lockout bucket.
    if subject.is_empty() && ip_hash.is_empty() {
        return Ok(());
    }
    let count: i32 = db
        .query_one(
            "INSERT INTO scenery.scenery_auth_auth_attempts AS attempts (id,purpose,normalized_email,ip_hash,attempt_count)
             VALUES(gen_random_uuid(),$1,$2,$3,1) ON CONFLICT(purpose,normalized_email,ip_hash)
             DO UPDATE SET attempt_count=CASE WHEN attempts.window_started_at<now()-interval '15 minutes' THEN 1 ELSE attempts.attempt_count+1 END,
             window_started_at=CASE WHEN attempts.window_started_at<now()-interval '15 minutes' THEN now() ELSE attempts.window_started_at END,
             last_attempt_at=now() RETURNING attempt_count",
            &[&purpose, &subject, &ip_hash],
        )
        .await
        .map_err(Fault::internal)?
        .get(0);
    if count > AUTH_ATTEMPT_LIMIT {
        return Err(Fault::new(
            429,
            "resource_exhausted",
            "too many auth attempts; try again later",
        ));
    }
    Ok(())
}

async fn rate_limit(
    browser: &Browser<'_>,
    db: &Client,
    purpose: &str,
    email: &str,
) -> AuthResult<()> {
    record_rate_limit_attempt(db, purpose, email, &browser.ip_hash()).await
}

fn hash_password(password: &str) -> AuthResult<String> {
    let mut salt = [0u8; 16];
    getrandom::fill(&mut salt).map_err(Fault::internal)?;
    let salt = SaltString::encode_b64(&salt).map_err(Fault::internal)?;
    let params = Params::new(65536, 2, 1, Some(32)).map_err(Fault::internal)?;
    let hash = Argon2::new(Algorithm::Argon2id, Version::V0x13, params)
        .hash_password(password.as_bytes(), &salt)
        .map_err(Fault::internal)?;
    Ok(hash.to_string())
}

fn password_check(password: &str, digest: &str) -> AuthResult<Option<String>> {
    let wrong = || unauthorized("email or password is invalid");
    let digest = PasswordHash::new(digest).map_err(|_| wrong())?;
    let parameters = Params::try_from(&digest).map_err(|_| wrong())?;
    if digest.algorithm.as_str() != "argon2id"
        || digest.version != Some(19)
        || parameters.m_cost() > 262144
        || parameters.t_cost() > 8
        || parameters.p_cost() > 8
    {
        return Err(wrong());
    }
    Argon2::default()
        .verify_password(password.as_bytes(), &digest)
        .map_err(|_| wrong())?;
    let standard = parameters.m_cost() == 65536
        && parameters.t_cost() == 2
        && parameters.p_cost() == 1
        && digest.hash.is_some_and(|hash| hash.len() == 32);
    if standard || password.len() < 10 {
        Ok(None)
    } else {
        hash_password(password).map(Some)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn password_format_and_verification() {
        let hash = hash_password("sample password").unwrap_or_else(|_| panic!("password hash"));
        assert!(hash.starts_with("$argon2id$v=19$m=65536,t=2,p=1$"));
        assert!(matches!(password_check("sample password", &hash), Ok(None)));
        assert!(password_check("wrong password", &hash).is_err());
    }

    #[test]
    fn verify_refresh_secret_matches_current_or_previous_hash_for_same_session() {
        let session_id = "11111111-1111-1111-1111-111111111111";
        let current = format!("{session_id}.current-secret");
        let previous = format!("{session_id}.previous-secret");
        let other = "22222222-2222-2222-2222-222222222222.current-secret";
        let current_hash = token_hash(&current);
        let prev_hash = token_hash(&previous);
        assert!(
            verify_refresh_secret_for_session(&current, session_id, &current_hash, &prev_hash)
                .is_ok()
        );
        assert!(
            verify_refresh_secret_for_session(&previous, session_id, &current_hash, &prev_hash)
                .is_ok()
        );
        assert!(
            verify_refresh_secret_for_session(&previous, session_id, &current_hash, "").is_err()
        );
        assert!(
            verify_refresh_secret_for_session(other, session_id, &current_hash, &prev_hash)
                .is_err()
        );
        assert!(
            verify_refresh_secret_for_session("", session_id, &current_hash, &prev_hash).is_err()
        );
    }

    #[test]
    fn password_reset_confirm_rate_limit_avoids_empty_ip_bucket_and_bounds_per_account() {
        use std::collections::HashMap;

        fn charge(
            counts: &mut HashMap<(String, String, String), i32>,
            bucket: Option<(String, String, String)>,
        ) -> Result<(), u16> {
            let Some(key) = bucket else {
                return Ok(());
            };
            let entry = counts.entry(key).or_insert(0);
            *entry += 1;
            if *entry > AUTH_ATTEMPT_LIMIT {
                Err(429)
            } else {
                Ok(())
            }
        }

        let mut counts: HashMap<(String, String, String), i32> = HashMap::new();

        // 1. Missing client IP (e.g. production Unix socket without trusted proxy XFF):
        //    ip_hash is empty -> NO shared global ("", "") IP bucket is created.
        assert_eq!(password_reset_confirm_ip_bucket(""), None);
        assert_eq!(password_reset_confirm_ip_bucket("   "), None);

        // Simulate 100 invalid-token attempts arriving with missing client IP.
        for _ in 0..100 {
            let ip_bucket = password_reset_confirm_ip_bucket("")
                .map(|(p, s, ip)| (p.to_owned(), s.to_owned(), ip));
            assert!(charge(&mut counts, ip_bucket).is_ok());
        }
        assert!(
            counts.is_empty(),
            "invalid tokens with missing client IP must not populate any shared global bucket"
        );

        // 2. Valid user A attempting to confirm their valid token with missing client IP
        //    is NOT locked out by the 100 invalid-token attempts, and IS bounded per-account.
        let user_a = "11111111-1111-1111-1111-111111111111";
        let user_b = "22222222-2222-2222-2222-222222222222";
        for _ in 0..AUTH_ATTEMPT_LIMIT {
            let acct = password_reset_confirm_account_bucket(user_a)
                .map(|(p, s, ip)| (p, s, ip.to_owned()));
            assert_eq!(
                acct.as_ref().map(|(p, _, _)| p.as_str()),
                Some("password_reset_confirm_account:11111111-1111-1111-1111-111111111111")
            );
            assert!(charge(&mut counts, acct).is_ok());
        }
        // 21st attempt against user A's valid token is rate-limited (429).
        let acct_a_over = password_reset_confirm_account_bucket(user_a)
            .map(|(p, s, ip)| (p, s, ip.to_owned()));
        assert_eq!(charge(&mut counts, acct_a_over), Err(429));

        // Unrelated valid user B is completely unaffected by user A's per-account limit.
        let acct_b = password_reset_confirm_account_bucket(user_b)
            .map(|(p, s, ip)| (p, s, ip.to_owned()));
        assert!(charge(&mut counts, acct_b).is_ok());

        // 3. Verified non-empty client IP IS charged to its own isolated IP bucket.
        let ip_a = token_hash("198.51.100.10");
        let ip_b = token_hash("198.51.100.20");
        for _ in 0..AUTH_ATTEMPT_LIMIT {
            let bucket = password_reset_confirm_ip_bucket(&ip_a)
                .map(|(p, s, ip)| (p.to_owned(), s.to_owned(), ip));
            assert!(charge(&mut counts, bucket).is_ok());
        }
        let ip_a_over = password_reset_confirm_ip_bucket(&ip_a)
            .map(|(p, s, ip)| (p.to_owned(), s.to_owned(), ip));
        assert_eq!(charge(&mut counts, ip_a_over), Err(429));
        let ip_b_ok = password_reset_confirm_ip_bucket(&ip_b)
            .map(|(p, s, ip)| (p.to_owned(), s.to_owned(), ip));
        assert!(charge(&mut counts, ip_b_ok).is_ok());
    }
}
